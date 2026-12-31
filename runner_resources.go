package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Only aggregates cross the runner socket. A nil field means unknown, including
// when a listed worker disappears before its memory can be read.
type resourceSample struct {
	AppBytes, BrokerBytes, WorkerBytes *uint64
	RunningWorkers                     *int
}

func localEngine() http.RoundTripper {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", "/var/run/docker.sock")
		},
		DisableCompression: true, MaxResponseHeaderBytes: 8192, IdleConnTimeout: 2 * time.Second,
	}
}

// The broker only issues local, non-redirecting GETs. Use the same API
// version as the runner CLI and one-shot stats, without a CPU sample interval.
func (d *jobDocker) dockerRead(ctx context.Context, path string, dst any) bool {
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://docker/v1.45/containers/"+path, nil)
	if err != nil {
		return false
	}
	res, err := d.engine.RoundTrip(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false
	}
	const limit = 1 << 20
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	return err == nil && len(b) <= limit && json.Unmarshal(b, dst) == nil
}

// Recheck the daemon filters before using any ID as a stats selector.
func (d *jobDocker) running(ctx context.Context, labels ...string) []string {
	filter := map[string]bool{}
	for _, label := range labels {
		filter[label] = true
	}
	f, _ := json.Marshal(map[string]map[string]bool{"status": {"running": true}, "label": filter})
	var rows []struct {
		ID, State string
		Labels    map[string]string
	}
	if !d.dockerRead(ctx, "json?filters="+url.QueryEscape(string(f)), &rows) || rows == nil {
		return nil
	}
	ids := []string{}
	seen := map[string]bool{}
	compose := filter["com.docker.compose.project="+d.project]
next:
	for _, row := range rows {
		if row.State == "" || row.Labels == nil {
			return nil
		}
		if row.State != "running" {
			continue
		}
		for _, label := range labels {
			k, v, _ := strings.Cut(label, "=")
			if row.Labels[k] != v {
				continue next
			}
		}
		if compose && strings.EqualFold(row.Labels["com.docker.compose.oneoff"], "true") {
			continue
		}
		if !containerID.MatchString(row.ID) || seen[row.ID] {
			return nil
		}
		seen[row.ID] = true
		ids = append(ids, row.ID)
	}
	return ids
}

func (d *jobDocker) memory(ctx context.Context, ids []string) *uint64 {
	var sum uint64
	for _, id := range ids {
		var s struct {
			ID     string
			Memory struct {
				Usage uint64
				Stats map[string]uint64
			} `json:"memory_stats"`
		}
		if !d.dockerRead(ctx, id+"/stats?stream=false&one-shot=true", &s) ||
			s.ID != "" && s.ID != id || s.Memory.Usage == 0 {
			return nil
		}
		// Match docker stats on Linux: subtract inactive file cache on
		// cgroup v1 (total_inactive_file) or v2 (inactive_file).
		used := s.Memory.Usage
		inactive, ok := s.Memory.Stats["total_inactive_file"]
		if !ok {
			inactive = s.Memory.Stats["inactive_file"]
		}
		if inactive < used {
			used -= inactive
		}
		if sum+used < sum {
			return nil
		}
		sum += used
	}
	return &sum
}

func (d *jobDocker) resources(parent context.Context) resourceSample {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	var result resourceSample
	if !volumeName.MatchString(d.project) || !volumeName.MatchString(d.volume) || !containerID.MatchString(d.brokerID) {
		return result
	}
	workers := d.running(ctx, instanceLabel+d.volume)
	project := "com.docker.compose.project=" + d.project
	app := d.running(ctx, project, "com.docker.compose.service=app")
	broker := d.running(ctx, project, "com.docker.compose.service=broker")
	if len(app) == 1 && app[0] != d.brokerID {
		result.AppBytes = d.memory(ctx, app)
	}
	if len(broker) == 1 && broker[0] == d.brokerID {
		result.BrokerBytes = d.memory(ctx, broker)
	}
	if workers != nil {
		result.RunningWorkers = new(len(workers))
		// Bound the work even on a daemon with unexpected leftover jobs.
		if len(workers) <= 32 {
			result.WorkerBytes = d.memory(ctx, workers)
		}
	}
	return result
}

// Even repeated policy-valid requests can start at most one probe per 10s.
// Never take a worker slot or hold a lock needed by /run or /health.
type resourceProbe struct {
	mu    sync.Mutex
	until time.Time
	last  resourceSample
}

func (s *runnerServer) serveResources(w http.ResponseWriter, r *http.Request, policy string) {
	p := &s.probe
	if !p.mu.TryLock() {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	defer p.mu.Unlock()
	if time.Now().After(p.until) {
		p.until = time.Now().Add(10 * time.Second)
		p.last = s.docker.resources(r.Context())
	}
	if s.failed.Load() || p.last == (resourceSample{}) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	b, _ := json.Marshal(p.last)
	w.Header().Set("Doov-Policy", policy)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.Write(b)
}

func (c runnerClient) resources(ctx context.Context) resourceSample {
	b, err := c.runnerRequest(ctx, "/resources", "", nil)
	var sample resourceSample
	if err != nil || json.Unmarshal(b, &sample) != nil {
		return resourceSample{}
	}
	return sample
}
