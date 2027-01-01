package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"
)

var runnerFailure = errors.New("private runner unavailable or job failed")
var runnerOffline = errors.New("private runner disconnected or busy")

func (c Config) inferenceTimeout() time.Duration {
	return time.Duration(c.Timeout*8/10) * time.Second
}

func (c Config) runnerPolicy() string {
	data, _ := json.Marshal(c)
	return fmt.Sprintf("v1-%x", sha256.Sum256(data))
}

type runnerClient struct {
	Config
	dial func(context.Context, string, string) (net.Conn, error)
}

func (c Config) runner() runnerClient {
	return runnerClient{c, func(ctx context.Context, _, _ string) (net.Conn, error) {
		path := c.Sandbox.RunnerSocket
		for name, mode := range map[string]os.FileMode{path: os.ModeSocket | 0660, filepath.Dir(path): os.ModeDir | 0750} {
			info, err := os.Lstat(name)
			if err != nil || info.Mode() != mode {
				return nil, runnerFailure
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || stat.Uid != 0 || stat.Gid != agentID {
				return nil, runnerFailure
			}
		}
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
}

// No proxy, TCP fallback, redirects or reused connections. The policy check
// applies to every request, including after either process has restarted.
func (c runnerClient) runnerRequest(ctx context.Context, path, model string, body io.Reader) ([]byte, error) {
	if c.dial == nil {
		return nil, runnerFailure
	}
	tr := http.Transport{
		DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 4096,
		DialContext: c.dial,
	}
	method := http.MethodGet
	if body != nil && path == "/run" {
		method = http.MethodPost
	} else if body != nil || path != "/health" && path != "/resources" {
		return nil, runnerFailure
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://runner"+path, body)
	if err != nil {
		return nil, runnerFailure
	}
	req.Header.Set("Doov-Policy", c.runnerPolicy())
	if body != nil {
		deadline, ok := ctx.Deadline()
		if !ok {
			return nil, runnerFailure
		}
		req.Header.Set("Content-Type", "application/x-tar")
		req.Header.Set("Doov-Model", model)
		req.Header.Set("Doov-Deadline", strconv.FormatInt(deadline.UnixNano(), 10))
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		if ctx.Err() == nil {
			return nil, runnerOffline
		}
		return nil, runnerFailure
	}
	defer resp.Body.Close()
	if resp.StatusCode == 503 || resp.StatusCode == 429 {
		return nil, runnerOffline
	}
	if path == "/run" && resp.StatusCode == 500 && resp.Header.Get("Doov-Policy") == c.runnerPolicy() &&
		len(resp.Header.Values("Doov-Policy")) == 1 && len(resp.Header.Values("Doov-Failure")) == 1 {
		code := inferenceFailure(resp.Header.Get("Doov-Failure"))
		if inferenceMessages[code] != "" {
			return nil, code
		}
	}
	if resp.StatusCode != 200 || resp.Header.Get("Doov-Policy") != c.runnerPolicy() {
		return nil, runnerFailure
	}
	if path == "/resources" && (resp.ContentLength <= 0 || resp.ContentLength > 1024 || resp.Header.Get("Content-Type") != "application/json") {
		return nil, runnerFailure
	}
	var out bounded
	if _, err = io.Copy(&out, resp.Body); errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, runnerOffline
	}
	if err != nil || ctx.Err() != nil {
		return nil, runnerFailure
	}
	return out.buf.Bytes(), nil
}

func (c runnerClient) runnerHealth(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	data, err := c.runnerRequest(ctx, "/health", "", nil)
	if err != nil || string(data) != "ready" {
		return runnerFailure
	}
	return nil
}

func (c runnerClient) runRemote(ctx context.Context, model, prompt, src, base string) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := writeArchive(ctx, w, prompt, src, base)
		w.CloseWithError(err)
		done <- err
	}()
	data, err := c.runnerRequest(ctx, "/run", model, r)
	cancel()
	r.Close()
	e := <-done
	if err == runnerOffline && (e == nil || errors.Is(e, io.ErrClosedPipe) || errors.Is(e, context.Canceled)) {
		return nil, err
	}
	if e != nil {
		return nil, runnerFailure
	}
	return data, err
}

type runnerServer struct {
	config  Config
	slots   chan struct{}
	failed  atomic.Bool
	probe   resourceProbe
	docker  *jobDocker
	gateway func(context.Context, string, string) (*providerSocket, error)
}

func (s *runnerServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	policy := s.config.runnerPolicy()
	if s.failed.Load() || r.Host != "runner" || len(r.Header.Values("Doov-Policy")) != 1 || r.Header.Get("Doov-Policy") != policy {
		w.WriteHeader(503)
		return
	}
	if r.Method == "GET" && r.RequestURI == "/health" && r.ContentLength == 0 {
		w.Header().Set("Doov-Policy", policy)
		io.WriteString(w, "ready")
		return
	}
	if r.Method == "GET" && r.RequestURI == "/resources" && r.ContentLength == 0 {
		s.serveResources(w, r, policy)
		return
	}
	for _, name := range []string{"Doov-Model", "Doov-Deadline", "Content-Type"} {
		if len(r.Header.Values(name)) != 1 {
			w.WriteHeader(400)
			return
		}
	}
	model := r.Header.Get("Doov-Model")
	ns, err := strconv.ParseInt(r.Header.Get("Doov-Deadline"), 10, 64)
	deadline := time.Unix(0, ns)
	if err != nil || time.Until(deadline) <= 0 || time.Until(deadline) > s.config.inferenceTimeout() ||
		model != s.config.Review && model != s.config.Coding || r.Method != "POST" || r.RequestURI != "/run" ||
		r.ContentLength > maxArchive || r.Header.Get("Content-Type") != "application/x-tar" || r.Header.Get("Content-Encoding") != "" {
		w.WriteHeader(400)
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		w.WriteHeader(429)
		return
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	if err = http.NewResponseController(w).SetReadDeadline(deadline); err != nil {
		w.WriteHeader(500)
		return
	}
	data, err := s.job(ctx, model, r.Body)
	if s.failed.Load() || r.Context().Err() != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if err != nil || ctx.Err() != nil {
		if code, ok := err.(inferenceFailure); ok && inferenceMessages[code] != "" {
			w.Header().Set("Doov-Policy", policy)
			w.Header().Set("Doov-Failure", string(code))
		}
		w.WriteHeader(500)
		return
	}
	w.Header().Set("Doov-Policy", policy)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

func (s *runnerServer) job(ctx context.Context, model string, body io.Reader) ([]byte, error) {
	dir, err := os.MkdirTemp(s.docker.root, "run-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if os.RemoveAll(dir) != nil {
			s.failed.Store(true)
		}
	}()
	prompt, err := extractArchive(ctx, body, dir)
	if err != nil {
		return nil, err
	}
	socket, err := s.gateway(ctx, dir, model)
	if err != nil {
		return nil, err
	}
	defer socket.Close()
	data, err := s.docker.launch(ctx, dir, socket.Path, model, prompt, &s.failed)
	if err == nil {
		return data, nil
	}
	if socket.gateway != nil {
		if code, _ := socket.gateway.failure.Load().(inferenceFailure); code != "" {
			return nil, code
		}
	}
	if err == workerOutput {
		return nil, workerOutput
	}
	return nil, workerLaunch
}
