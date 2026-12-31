// The agent has only loopback and one job's read-only socket mount.
package main

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"time"
)

const address = "127.0.0.1:18765"
const socket = "/run/doov/provider.sock"

func relay(transport http.RoundTripper) http.Handler {
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme, p.Out.URL.Host = "http", address
			p.Out.Header = http.Header{"Content-Type": {"application/json"}}
			p.Out.Trailer = nil
		},
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Host != address || r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Upgrade") != "" || r.Header.Get("Content-Encoding") != "" ||
			(r.RequestURI != "/v1/responses" && r.RequestURI != "/v1/chat/completions") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

func main() {
	info, err := os.Stat(socket)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		os.Exit(1)
	}
	serve(&http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socket)
		},
		IdleConnTimeout: 30 * time.Second,
	})
}

func serve(transport http.RoundTripper) {
	ln, err := net.Listen("tcp4", address)
	if err != nil {
		os.Exit(1)
	}
	s := http.Server{
		DisableGeneralOptionsHandler: true,
		Handler:                      relay(transport), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second,
		IdleTimeout: 30 * time.Second, WriteTimeout: 16 * time.Minute, MaxHeaderBytes: 16 << 10,
	}
	if err := os.WriteFile("relay.ready", nil, 0600); err != nil {
		os.Exit(1)
	}
	_ = s.Serve(ln)
	os.Exit(1)
}
