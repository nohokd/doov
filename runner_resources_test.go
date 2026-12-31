package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func engineResponse(code int, data string) (*http.Response, error) {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(data))}, nil
}

func TestDockerResources(t *testing.T) {
	d, _ := mockDocker(t)
	app, w1, w2 := strings.Repeat("a", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)
	// Deliberately return other projects, services, volumes and states even
	// for a filtered request. None of their IDs may reach the stats API.
	rows := fmt.Sprintf(`[
		{"Id":%q,"State":"running","Labels":{"com.docker.compose.project":"project","com.docker.compose.service":"app"}},
		{"Id":%q,"State":"running","Labels":{"com.docker.compose.project":"project","com.docker.compose.service":"broker"}},
		{"Id":%q,"State":"running","Labels":{"io.doov.runner":"project_jobs"}},
		{"Id":%q,"State":"running","Labels":{"io.doov.runner":"project_jobs"}},
		{"Id":"other","State":"running","Labels":{"com.docker.compose.project":"project2","com.docker.compose.service":"app"}},
		{"Id":"db","State":"running","Labels":{"com.docker.compose.project":"project","com.docker.compose.service":"db"}},
		{"Id":"oneoff","State":"running","Labels":{"com.docker.compose.project":"project","com.docker.compose.service":"app","com.docker.compose.oneoff":"True"}},
		{"Id":"other","State":"running","Labels":{"io.doov.runner":"project_jobs2"}},
		{"Id":"paused","State":"paused","Labels":{"io.doov.runner":"project_jobs"}},
		{"Id":"old","State":"exited","Labels":{"io.doov.runner":"project_jobs"}}]`, app, d.brokerID, w1, w2)
	stats := map[string]string{
		app:        `{"usage":1000,"stats":{"total_inactive_file":240,"inactive_file":100}}`,
		d.brokerID: `{"usage":500,"stats":{"inactive_file":120}}`,
		w1:         `{"usage":2048}`,
		w2:         `{"usage":4096,"stats":{"inactive_file":1024}}`,
	}
	var lists, reads int
	d.engine = transport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.Host != "docker" || r.Body != nil || len(r.Header) != 0 {
			t.Fatal("unexpected Docker request")
		}
		path, ok := strings.CutPrefix(r.URL.Path, "/v1.45/containers/")
		if !ok {
			t.Fatal(r.URL)
		}
		if path == "json" {
			lists++
			var f map[string]map[string]bool
			must(t, json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f))
			labels := f["label"]
			if len(f) != 2 || len(f["status"]) != 1 || !f["status"]["running"] ||
				!(len(labels) == 1 && labels["io.doov.runner=project_jobs"] ||
					len(labels) == 2 && labels["com.docker.compose.project=project"] &&
						(labels["com.docker.compose.service=app"] || labels["com.docker.compose.service=broker"])) {
				t.Fatal("unscoped list", r.URL)
			}
			return engineResponse(200, rows)
		}
		reads++
		id, ok := strings.CutSuffix(path, "/stats")
		mem, found := stats[id]
		if !ok || !found || r.URL.RawQuery != "stream=false&one-shot=true" {
			t.Fatal("unexpected stats request", r.URL)
		}
		if mem == "" {
			return engineResponse(404, "synthetic-secret")
		}
		return engineResponse(200, fmt.Sprintf(`{"id":%q,"memory_stats":%s}`, id, mem))
	})
	m := d.resources(t.Context())
	if lists != 3 || reads != 4 || m.RunningWorkers == nil || *m.RunningWorkers != 2 ||
		m.AppBytes == nil || *m.AppBytes != 760 || m.BrokerBytes == nil || *m.BrokerBytes != 380 ||
		m.WorkerBytes == nil || *m.WorkerBytes != 5120 {
		t.Fatal("wrong scoped memory or count")
	}
	for _, bad := range []string{"", `{`, `{}`, `{"usage":0}`, `{"usage":-1}`, `{"usage":"1 GiB"}`, `{"usage":18446744073709551615}`} {
		stats[w2] = bad
		m := d.resources(t.Context())
		if m.WorkerBytes != nil || m.RunningWorkers == nil || *m.RunningWorkers != 2 || m.AppBytes == nil || m.BrokerBytes == nil {
			t.Errorf("worker failure lost other stats or returned incomplete sum: %s", bad)
		}
	}
	d.brokerID = strings.Repeat("e", 64)
	if d.resources(t.Context()).BrokerBytes != nil {
		t.Fatal("accepted another broker")
	}
	rows = `[]`
	m = d.resources(t.Context())
	if m.AppBytes != nil || m.BrokerBytes != nil || m.WorkerBytes == nil || *m.WorkerBytes != 0 || m.RunningWorkers == nil || *m.RunningWorkers != 0 {
		t.Fatal("empty worker list must be a real zero")
	}
	for _, rows = range []string{`null`, `[{}]`, `not JSON`, `[{"Id":"../","State":"running","Labels":{"io.doov.runner":"project_jobs"}}]`, `[]` + strings.Repeat(" ", 1<<20)} {
		if d.resources(t.Context()) != (resourceSample{}) {
			t.Fatal("invalid list reported as available")
		}
	}
}

func TestDockerResourceTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := jobDocker{project: "sample", volume: "sample_jobs", brokerID: strings.Repeat("a", 64)}
		d.engine = transport(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		start := time.Now()
		if d.resources(t.Context()) != (resourceSample{}) || time.Since(start) > 3*time.Second {
			t.Fatal("unresponsive daemon must fail within the probe budget")
		}
	})
}

func resourceClient(t *testing.T, c Config, h http.Handler) runnerClient {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return runnerClient{c, func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", s.Listener.Addr().String())
	}}
}

func TestResourceProtocol(t *testing.T) {
	c := runnerConfig(t)
	d, _ := mockDocker(t)
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	d.engine = transport(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return engineResponse(200, `[]`)
	})
	s := &runnerServer{config: c, docker: d, slots: make(chan struct{}, 1)}
	request := func(method, path, host, body string, policies ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = host
		for _, p := range policies {
			r.Header.Add("Doov-Policy", p)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	p := c.runnerPolicy()
	for _, w := range []*httptest.ResponseRecorder{
		request("GET", "/resources", "runner", ""),
		request("GET", "/resources", "runner", "", "wrong"),
		request("GET", "/resources", "runner", "", p, p),
		request("GET", "/resources", "other", "", p),
		request("POST", "/resources", "runner", "", p),
		request("GET", "/resources", "runner", "selector", p),
		request("GET", "/resources?project=other", "runner", "", p),
		request("GET", "/resources/other", "runner", "", p),
	} {
		if w.Code < 400 || calls.Load() != 0 {
			t.Fatal("accepted invalid resource request")
		}
	}
	s.slots <- struct{}{} // all inference capacity in use
	client := resourceClient(t, c, s)
	done := make(chan resourceSample, 1)
	go func() { done <- client.resources(t.Context()) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("probe blocked on worker slots")
	}
	must(t, client.runnerHealth(t.Context()))
	if request("GET", "/resources", "runner", "", p).Code != 429 {
		t.Fatal("concurrent probe admitted")
	}
	close(release)
	if m := <-done; m.RunningWorkers == nil || *m.RunningWorkers != 0 {
		t.Fatal("client missing count")
	}
	w := request("GET", "/resources", "runner", "", p)
	if calls.Load() != 3 || w.Code != 200 || w.Header().Get("Doov-Policy") != p ||
		w.Body.String() != `{"AppBytes":null,"BrokerBytes":null,"WorkerBytes":0,"RunningWorkers":0}` {
		t.Fatal("unexpected aggregate payload or uncached probe")
	}
	s.failed.Store(true)
	if client.resources(t.Context()) != (resourceSample{}) {
		t.Fatal("failed runner served cached result")
	}
	wrong := resourceClient(t, c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Doov-Policy", "wrong")
		io.WriteString(w, `{"RunningWorkers":99}`)
	}))
	if wrong.resources(t.Context()) != (resourceSample{}) {
		t.Fatal("client accepted mismatched policy")
	}
}

func TestDashboardResourceCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c resourceCache
		var calls atomic.Int32
		release := make(chan struct{})
		fetch := func(ctx context.Context) resourceSample {
			switch calls.Add(1) {
			case 1:
				<-release
				return resourceSample{RunningWorkers: new(2), WorkerBytes: new(uint64(100))}
			case 2:
				<-ctx.Done()
			case 4:
				return resourceSample{RunningWorkers: new(0)}
			}
			return resourceSample{}
		}
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				if v := c.snapshot(fetch); !v.Pending || v.RunningWorkers != nil {
					t.Error("cold cache")
				}
			})
		}
		wg.Wait()
		close(release)
		synctest.Wait()
		for range 6 {
			if v := c.snapshot(fetch); v.Stale || v.Pending || v.RunningWorkers == nil || *v.RunningWorkers != 2 || calls.Load() != 1 {
				t.Fatal("cache miss before expiration")
			}
			time.Sleep(2 * time.Second)
		}
		c.snapshot(fetch)
		time.Sleep(5 * time.Second)
		if v := c.snapshot(fetch); !v.Stale || v.RunningWorkers == nil || calls.Load() != 2 {
			t.Fatal("timeout must mark prior snapshot stale and back off")
		}
		time.Sleep(time.Minute)
		if calls.Load() != 2 {
			t.Fatal("idle cache refreshed")
		}
		c.snapshot(fetch)
		synctest.Wait()
		if v := c.snapshot(fetch); v != (dashboardResources{}) || calls.Load() != 3 {
			t.Fatal("expired result kept after failure")
		}
		time.Sleep(12 * time.Second)
		c.snapshot(fetch)
		synctest.Wait()
		if v := c.snapshot(fetch); v.Stale || v.RunningWorkers == nil || *v.RunningWorkers != 0 || v.WorkerBytes != nil {
			t.Fatal("recovery combined different samples")
		}
	})
}
