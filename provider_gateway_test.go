package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPublicProviderIP(t *testing.T) {
	for _, s := range strings.Fields("0.1.2.3 10.0.0.1 100.64.1.2 127.0.0.1 169.254.169.254 172.16.0.1 192.168.0.1 192.0.2.1 198.18.0.1 224.0.0.1 240.0.0.1 ::1 ::ffff:10.0.0.1 64:ff9b::1 fc00::1 fe80::1 2001:db8::1 2002::1") {
		if publicProviderIP(netip.MustParseAddr(s)) {
			t.Error(s)
		}
	}
	for _, s := range []string{"1.1.1.1", "2606:4700:4700::1111"} {
		if !publicProviderIP(netip.MustParseAddr(s)) {
			t.Error(s)
		}
	}
}

// Use a local TLS fixture with its test CA. No external DNS or credentials.
func fixtureGateway(t *testing.T, model string, h http.HandlerFunc) *providerGateway {
	t.Helper()
	t.Setenv("OPENAI_API_KEY", "synthetic-openai")
	t.Setenv("OPENCODE_API_KEY", "synthetic-go")
	g, err := newProviderGateway(model)
	must(t, err)
	s := httptest.NewTLSServer(h)
	t.Cleanup(s.Close)
	g.transport.TLSClientConfig = s.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	g.transport.TLSClientConfig.ServerName = "example.com"
	g.transport.DialContext = func(ctx context.Context, network, dst string) (net.Conn, error) {
		if dst != g.host+":443" {
			t.Error(dst)
		}
		return (&net.Dialer{}).DialContext(ctx, network, s.Listener.Addr().String())
	}
	return g
}

func TestGatewayStream(t *testing.T) {
	for _, tc := range []struct{ provider, path, upstream, auth string }{
		{"openai", "/v1/responses", "api.openai.com/v1/responses", "Bearer synthetic-openai"},
		{"opencode-go", "/v1/chat/completions", "opencode.ai/inference/go/openai/v1/chat/completions", "Bearer synthetic-go"},
		{"opencode-go", "/v1/responses", "opencode.ai/inference/go/openai/v1/responses", "Bearer synthetic-go"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			next := make(chan struct{})
			g := fixtureGateway(t, tc.provider+"/test#low", func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if r.Method != "POST" || r.Host+r.RequestURI != tc.upstream || r.Header.Get("Authorization") != tc.auth || r.Header.Get("X-Test") != "" || string(b) != `{"model":"test"}` {
					t.Error("incorrect inference request")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Set-Cookie", "hidden")
				io.WriteString(w, "data: first\n")
				w.(http.Flusher).Flush()
				select {
				case <-next:
				case <-r.Context().Done():
					return
				}
				io.WriteString(w, "data: second\n")
			})
			server := httptest.NewServer(g)
			defer server.Close()
			client := http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
			}}}
			defer client.CloseIdleConnections()
			req, err := http.NewRequest("POST", "http://127.0.0.1:18765"+tc.path, strings.NewReader(`{"model":"test"}`))
			must(t, err)
			req.Header.Set("Authorization", "Bearer dummy")
			req.Header.Set("X-Test", "hidden")
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			must(t, err)
			defer resp.Body.Close()
			reader := bufio.NewReader(resp.Body)
			line, err := reader.ReadString('\n')
			must(t, err)
			close(next)
			rest, err := io.ReadAll(reader)
			must(t, err)
			if line != "data: first\n" || string(rest) != "data: second\n" || resp.Header.Get("Set-Cookie") != "" {
				t.Fatal("bad stream")
			}
		})
	}
}

func TestProviderSocket(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "dummy")
	dir := t.TempDir()
	job, err := startProviderGateway(t.Context(), dir, "openai/test#low")
	if errors.Is(err, syscall.EPERM) && os.Getenv("DOOV_REQUIRE_UNIX") == "" {
		t.Skip("Unix socket creation denied by sandbox")
	}
	must(t, err)
	defer job.Close()
	for path, mode := range map[string]os.FileMode{job.Path: 0600, filepath.Dir(job.Path): 0700} {
		info, err := os.Stat(path)
		must(t, err)
		if info.Mode().Perm() != mode {
			t.Fatal(info.Mode())
		}
	}
	job.Close()
	if _, err := os.Stat(filepath.Dir(job.Path)); !os.IsNotExist(err) {
		t.Fatal("socket directory remains")
	}
}
