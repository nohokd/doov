package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGatewayReject(t *testing.T) {
	g := fixtureGateway(t, openModel, func(http.ResponseWriter, *http.Request) {
		t.Error("rejected request reached provider")
	})
	const host = "127.0.0.1:18765"
	const path = "/v1/responses"
	for _, tc := range []struct {
		method, host, target, body string
		status                     int
	}{
		{"GET", host, path, "", 405},
		{"CONNECT", host, path, "", 405},
		{"POST", "other.example", path, "", 400},
		{"POST", host, "/v1/chat/completions", "", 404},
		{"POST", host, "/v1/models", "", 404},
		{"POST", host, path + "?url=x", "", 404},
		{"POST", host, "/v1/%72esponses", "", 404},
		{"POST", host, "https://other.example" + path, "", 404},
		{"POST", host, path, strings.Repeat("x", maxInferenceBody+1), 413},
		{"POST", host, path, `{}`, 400},
		{"POST", host, path, `{"model":"other"}`, 400},
		{"POST", host, path, `{"model":"gpt-6.3-astra","m\u006fdel":"gpt-6.3-astra"}`, 400},
		{"POST", host, path, `{"model":"gpt-6.3-astra"}{}`, 400},
	} {
		r := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
		r.Host = tc.host
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%s %s: %d", tc.method, tc.target, w.Code)
		}
		if g.failure.Load() != nil {
			t.Fatal("local rejection attributed to provider")
		}
	}
}

func TestGatewayRejectsWrongCertificate(t *testing.T) {
	g := fixtureGateway(t, openModel, func(http.ResponseWriter, *http.Request) {
		t.Error("request reached unverified provider")
	})
	g.transport.TLSClientConfig.ServerName = g.host
	r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra"}`))
	r.Host = "127.0.0.1:18765"
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusBadGateway || w.Body.Len() != 0 {
		t.Fatal("expected opaque TLS failure")
	}
}

func TestGatewayRequestLimit(t *testing.T) {
	g := fixtureGateway(t, goModel, func(http.ResponseWriter, *http.Request) {
		t.Error("over-budget request reached provider")
	})
	g.requests.Store(maxProviderRequests)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4.1-flash"}`))
	r.Host = "127.0.0.1:18765"
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusTooManyRequests {
		t.Fatal(w.Code)
	}
}

func TestGatewayFailure(t *testing.T) {
	for _, status := range []int{307, 401, 429, 500} {
		g := fixtureGateway(t, openModel, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/responses" {
				t.Error("redirect followed")
			}
			w.Header().Set("Location", "/elsewhere")
			http.Error(w, r.Header.Get("Authorization"), status)
		})
		r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra"}`))
		r.Host = "127.0.0.1:18765"
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		want := status
		if status == 307 {
			want = 502
		}
		if w.Code != want || w.Body.Len() != 0 || w.Header().Get("Location") != "" {
			t.Errorf("unsafe failure response for %d", status)
		}
	}
}
