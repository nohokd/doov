package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const maxInferenceBody = 8 << 20
const maxProviderRequests = 128

type providerGateway struct {
	host, prefix, key string
	model             string
	session           string
	failure           atomic.Value // inferenceFailure from the last completed upstream request
	requests          atomic.Int64
	transport         *http.Transport
	slots             chan struct{}
}

func newProviderGateway(model string) (*providerGateway, error) {
	if _, err := (Sandbox{}).route(model); err != nil {
		return nil, err
	}
	provider, id, _ := strings.Cut(model, "/")
	name, _, _ := strings.Cut(id, "#")
	g := &providerGateway{model: name, slots: make(chan struct{}, 4)}
	switch provider {
	case "openai":
		g.host, g.prefix = "api.openai.com", "/v1"
	case "opencode-go":
		g.host, g.prefix = "opencode.ai", "/inference/go/openai/v1"
		g.session = rand.Text()
	default:
		return nil, errors.New("unsupported inference provider")
	}
	key, err := (modelRoute{keyEnv: providerKeys[provider]}).key()
	if err != nil {
		return nil, err
	}
	g.key = key
	// No environment proxy, shared connection pool or redirect-following client.
	g.transport = &http.Transport{
		DialContext:            providerDial(g.host),
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  2 * time.Minute,
		MaxResponseHeaderBytes: 64 << 10,
		IdleConnTimeout:        30 * time.Second,
	}
	return g, nil
}

// Inspect the top-level object without re-encoding provider-specific payloads.
// Unmarshalling into a struct or map would silently accept duplicate models.
func matchesModel(body []byte, model string) bool {
	if !utf8.Valid(body) || !json.Valid(body) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(body))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	found := false
	var value json.RawMessage
	for d.More() {
		key, err := d.Token()
		if err != nil || d.Decode(&value) != nil {
			return false
		}
		if strings.EqualFold(key.(string), "model") {
			var id string
			if found || key != "model" || json.Unmarshal(value, &id) != nil || id != model {
				return false
			}
			found = true
		}
	}
	return found
}

func providerStatus(status int) inferenceFailure {
	switch status {
	case 400:
		return providerRejected
	case 401:
		return providerAuth
	case 403:
		return providerForbidden
	case 404:
		return providerModel
	case 429:
		return providerRateLimit
	case 408, 504:
		return providerTimeout
	default:
		return providerService
	}
}

func (g *providerGateway) transportFailure(err error) {
	var e net.Error
	if errors.Is(err, context.Canceled) {
		return
	}
	if errors.As(err, &e) && e.Timeout() {
		g.failure.Store(providerTimeout)
	} else {
		g.failure.Store(providerService)
	}
}

func (g *providerGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Host != "127.0.0.1:18765" || r.Header.Get("Content-Type") != "application/json" ||
		r.Header.Get("Upgrade") != "" || r.Header.Get("Content-Encoding") != "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// Match the raw target, including any query, escape or absolute-form URL.
	var endpoint string
	switch r.RequestURI {
	case "/v1/responses":
		endpoint = "/responses"
	case "/v1/chat/completions":
		if g.host == "opencode.ai" {
			endpoint = "/chat/completions"
		}
	}
	if endpoint == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	default:
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	if g.requests.Add(1) > maxProviderRequests {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxInferenceBody))
	if err != nil {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	if !matchesModel(body, g.model) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", "https://"+g.host+g.prefix+endpoint, bytes.NewReader(body))
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	req.Header.Set("Authorization", "Bearer "+g.key)
	req.Header.Set("Content-Type", "application/json")
	if g.session != "" {
		req.Header.Set("User-Agent", "Doov/1.0")
		req.Header.Set("x-opencode-session", g.session)
	}
	resp, err := g.transport.RoundTrip(req)
	if err != nil {
		g.transportFailure(err)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	// Provider diagnostics can quote credentials. Never relay errors or redirects.
	if resp.StatusCode != http.StatusOK {
		g.failure.Store(providerStatus(resp.StatusCode))
		if resp.StatusCode >= 400 {
			w.WriteHeader(resp.StatusCode)
		} else {
			w.WriteHeader(http.StatusBadGateway)
		}
		return
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, e := w.Write(buf[:n]); e != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
		if err == io.EOF {
			g.failure.Store(inferenceFailure("")) // a retry may have recovered
			return
		}
		if err != nil {
			g.transportFailure(err)
			panic(http.ErrAbortHandler)
		}
	}
}
