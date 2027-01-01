package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func sendInference(g *providerGateway, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(`{"model":"`+g.model+`"}`))
	r.Host = "127.0.0.1:18765"
	r.Header.Set("Content-Type", "application/json")
	for _, name := range []string{"User-Agent", "X-Opencode-Session", "Authorization", "Cookie", "X-Test"} {
		r.Header.Set(name, "guest-secret")
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestGatewayJobHeaders(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "synthetic-go")
	t.Setenv("OPENAI_API_KEY", "synthetic-openai")
	var previous string
	for _, model := range []string{goModel, goModel, openModel} {
		g, err := newProviderGateway(model)
		must(t, err)
		var session string
		calls := 0
		g.transport.RegisterProtocol("https", transport(func(r *http.Request) (*http.Response, error) {
			calls++
			for name, values := range r.Header {
				if strings.Contains(strings.Join(values, ","), "guest-secret") {
					t.Errorf("forwarded guest header %s", name)
				}
			}
			id := r.Header.Get("X-Opencode-Session")
			if model == goModel {
				if r.UserAgent() != "Doov/1.0" || len(id) < 20 || id == previous || session != "" && id != session {
					t.Error("missing, shared or unstable Go identity")
				}
				session = id
			} else if id != "" || r.UserAgent() != "" {
				t.Error("Go headers sent to OpenAI")
			}
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		}))
		sendInference(g, "/v1/responses")
		if model == goModel {
			sendInference(g, "/v1/chat/completions")
			if calls != 2 || session == "" {
				t.Fatal("missing Go requests or session")
			}
			previous = session
		} else if calls != 1 {
			t.Fatal("missing OpenAI request")
		}
	}
}

func TestGatewayDiagnostics(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "synthetic-go")
	g, err := newProviderGateway(goModel)
	must(t, err)
	var status int
	var failure error
	const secret = "https://private.invalid/prompt synthetic-go"
	g.transport.RegisterProtocol("https", transport(func(*http.Request) (*http.Response, error) {
		if failure != nil {
			return nil, failure
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(secret))}, nil
	}))
	for _, tc := range []struct {
		status int
		err    error
		want   inferenceFailure
	}{
		{400, nil, providerRejected}, {401, nil, providerAuth}, {403, nil, providerForbidden},
		{404, nil, providerModel}, {429, nil, providerRateLimit}, {503, nil, providerService},
		{504, nil, providerTimeout}, {0, context.DeadlineExceeded, providerTimeout},
		{0, errors.New(secret), providerService},
	} {
		status, failure = tc.status, tc.err
		w := sendInference(g, "/v1/responses")
		if w.Body.Len() != 0 || g.failure.Load() != tc.want || strings.Contains(inferenceMessage(tc.want), secret) {
			t.Errorf("unsafe or incorrect diagnostic for %s", tc.want)
		}
	}
	status, failure = 200, nil
	sendInference(g, "/v1/responses")
	if g.failure.Load() != inferenceFailure("") {
		t.Fatal("successful retry retained an earlier diagnostic")
	}
}

func TestRunnerProviderFailure(t *testing.T) {
	c := runnerConfig(t)
	d, _ := mockDocker(t)
	s := runnerServer{config: c, docker: d, slots: make(chan struct{}, 1)}
	s.gateway = func(ctx context.Context, dir, model string) (*providerSocket, error) {
		socket, err := mockProviderSocket(ctx, dir, model)
		if err == nil {
			socket.gateway.transport.RegisterProtocol("https", transport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader("synthetic-a"))}, nil
			}))
			sendInference(socket.gateway, "/v1/responses")
		}
		return socket, err
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := resourceClient(t, c, &s)
	dir := t.TempDir()
	for _, prompt := range []string{"fail", "leak"} {
		raw, err := client.runRemote(ctx, goModel, prompt, dir, dir)
		if len(raw) != 0 || err != providerRateLimit || inferenceMessage(err) != "Provider rate limit reached (429)" {
			t.Fatal("provider failure lost or treated as runner offline")
		}
	}
	raw, err := client.runRemote(ctx, goModel, "prompt", dir, dir)
	must(t, err)
	if len(raw) == 0 {
		t.Fatal("upstream diagnostic masked valid output")
	}
}

func TestRunnerRejectsUntrustedDiagnostic(t *testing.T) {
	c := runnerConfig(t)
	const secret = "private-prompt"
	for _, headers := range [][]string{{secret}, {"provider_auth", secret}} {
		client := resourceClient(t, c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Doov-Policy", c.runnerPolicy())
			w.Header()["Doov-Failure"] = headers
			http.Error(w, secret, 500)
		}))
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		raw, err := client.runnerRequest(ctx, "/run", goModel, strings.NewReader(secret))
		cancel()
		if len(raw) != 0 || err != runnerFailure || inferenceMessage(err) != "Inference unavailable" {
			t.Fatal("accepted untrusted runner diagnostic")
		}
	}
	if inferenceMessage(inferenceFailure(secret)) != "Inference unavailable" || inferenceMessage(errors.New(secret)) != "Inference unavailable" {
		t.Fatal("review exposed untrusted diagnostic")
	}
}
