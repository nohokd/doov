//go:build dockersmoke

package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Run only inside the disposable broker via scripts/smoke-coolify.sh.
func TestDockerAgent(t *testing.T) {
	host, err := os.Hostname()
	must(t, err)
	d, err := inspectRunner(host, "/control", os.Getenv("DOOV_RUNNER_IMAGE"))
	must(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	checkResources := func(workers int) {
		m := d.resources(ctx)
		if m.AppBytes == nil || *m.AppBytes == 0 || m.BrokerBytes == nil || *m.BrokerBytes == 0 ||
			m.RunningWorkers == nil || *m.RunningWorkers != workers || m.WorkerBytes == nil || (*m.WorkerBytes == 0) != (workers == 0) {
			t.Errorf("expected app, broker and %d running worker(s) with Docker memory stats", workers)
		}
	}
	checkResources(0)
	dir, err := os.MkdirTemp(d.root, "run-")
	must(t, err)
	defer os.RemoveAll(dir)
	for _, sub := range []string{"src", "base"} {
		must(t, os.Mkdir(filepath.Join(dir, sub), 0755))
		must(t, os.WriteFile(filepath.Join(dir, sub, "marker"), []byte(sub), 0644))
	}
	const model = "openai/gpt-6.3-astra#low"
	var seen, failed atomic.Bool
	g := fixtureGateway(t, model, func(w http.ResponseWriter, r *http.Request) {
		// Inspect the live agent while its only provider request is pending.
		id, err := dockerAdmin("ps", "-q", "--no-trunc", "--filter", "label="+instanceLabel+d.volume)
		if err != nil || !containerID.MatchString(id) {
			t.Error("expected exactly one agent")
			return
		}
		checkResources(1)
		info, err := dockerAdmin("container", "inspect", "--format", "{{.Image}} {{.HostConfig.NetworkMode}} {{.HostConfig.ReadonlyRootfs}} {{len .HostConfig.Mounts}}", id)
		if err != nil || info != d.image+" none true 3" {
			t.Error("wrong agent isolation")
		}
		_, err = dockerAdmin("exec", id, "sh", "-ec", `
			test "$(id -u)" = 10001
			test "$(cat /src/marker)" = src
			test "$(cat /base/marker)" = base
			test -S /run/doov/provider.sock
			for path in /jobs /control /var/run/docker.sock /run/app.pem /run/doov.yaml; do test ! -e "$path"; done
			test -z "${OPENAI_API_KEY+x}${OPENCODE_API_KEY+x}${DATABASE_URL+x}${WEBHOOK_SECRET+x}"
			if grep -aqF synthetic- /proc/1/environ; then exit 1; fi
			test "$(ls /sys/class/net)" = lo
			for path in /src /base /run/doov; do if touch "$path/write"; then exit 1; fi; done`)
		if err != nil {
			t.Error("agent filesystem, environment or network probe failed")
		}
		if r.Header.Get("Authorization") == "Bearer synthetic-openai" && r.URL.Path == "/v1/responses" {
			seen.Store(true)
		}
		fixtureStream(w, r)
	})
	job, err := serveProviderGateway(ctx, dir, g)
	must(t, err)
	defer job.Close()
	out, err := d.launch(ctx, dir, job.Path, model, "Synthetic task only.", &failed)
	must(t, err)
	checkResources(0)
	text, _, err := events(out)
	if err != nil || !seen.Load() || failed.Load() || text != "fixture-ok" || strings.Contains(string(out), "synthetic-") {
		t.Fatal("agent did not complete isolated inference")
	}
}
