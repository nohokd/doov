package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRelay(t *testing.T) {
	for _, tc := range []struct {
		method, host, path string
		status             int
	}{
		{"GET", address, "/v1/responses", 405},
		{"POST", "wrong.example", "/v1/responses", 400},
		{"POST", address, "/v1/responses?", 400},
		{"POST", address, "/v1/models", 400},
		{"POST", address, "/v1/responses", 502},
		{"POST", address, "/v1/chat/completions", 502},
	} {
		h := relay(roundTrip(func(r *http.Request) (*http.Response, error) {
			if tc.status != 502 || r.Host != address || r.URL.Host != address ||
				r.URL.Path != tc.path || r.Header.Get("Authorization") != "" {
				t.Error("unexpected forwarding")
			}
			return nil, errors.New("private failure")
		}))
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
		r.Host = tc.host
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer dummy")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status || strings.Contains(w.Body.String(), "private") {
			t.Errorf("%s %s: %d", tc.method, tc.path, w.Code)
		}
	}
}
