package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresBrokerInterruption(t *testing.T) {
	db := postgres(t)
	x := newLocalWorker(t, newLocalGit(t))
	x.db = db
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	must(t, x.bootstrap(ctx))
	x.deliver("pull_request", "opened")
	for _, kind := range []string{"sync", "pending", "labels"} {
		j, err := x.take(ctx)
		must(t, err)
		if j.Kind != kind {
			t.Fatal(j.Kind)
		}
		must(t, x.execute(ctx, j))
	}
	x.sql(`update jobs set tries=2 where kind='review'`)
	admit, stop := context.WithCancel(ctx)
	defer stop()
	dial := x.runnerClient.dial
	var calls atomic.Int32
	x.runnerClient.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch calls.Add(1) {
		case 1:
			return nil, net.ErrClosed // unavailable before admission
		case 2:
			return dial(ctx, network, addr)
		default:
			stop() // lost between the successful probe and inference
			return nil, net.ErrClosed
		}
	}
	x.worker(admit, ctx)
	must(t, ctx.Err())
	var ok bool
	must(t, db.QueryRow(ctx, `select state='waiting' and tries=2 and due>now() and error='broker unavailable'
		from jobs where kind='review'`).Scan(&ok))
	if !ok || calls.Load() != 3 || x.review.Status != "in_progress" {
		t.Fatal("broker interruption consumed review", calls.Load(), x.review)
	}
	x.runnerClient.dial = dial
	x.sql(`update jobs set due=now() where kind='review'`)
	x.drain()
	if x.review.Conclusion != "success" || x.posts != 1 || x.requests.Load() != 1 {
		t.Fatal("review did not recover")
	}
}

func TestPostgresDrain(t *testing.T) {
	t.Run("finish", func(t *testing.T) { drainPending(t, false) })
	t.Run("interrupt", func(t *testing.T) { drainPending(t, true) })
}

func drainPending(t *testing.T, interrupt bool) {
	db := postgres(t)
	x := newLocalWorker(t, newLocalGit(t))
	x.db = db
	ctx := t.Context()
	must(t, x.bootstrap(ctx))
	x.deliver("pull_request", "opened")
	syncJob := x.until("sync")
	must(t, x.execute(ctx, syncJob))
	// Block after GitHub accepts the POST, on the last allowed attempt.
	x.sql(`update jobs set tries=2 where kind='pending'`)
	accepted, release := make(chan struct{}), make(chan struct{})
	client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		resp, err := x.github(r)
		if r.Method == "POST" && r.URL.Path == "/repos/org/r/check-runs" {
			close(accepted)
			select {
			case <-release:
			case <-r.Context().Done():
				resp.Body.Close()
				return nil, r.Context().Err()
			}
		}
		return resp, err
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	grace := 5 * time.Second
	if interrupt {
		grace = 500 * time.Millisecond
	}
	app, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- x.serveApp(app, ln, http.NewServeMux(), false, grace); close(done) }()
	defer func() { stop(); <-done }()
	select {
	case <-accepted:
	case <-time.After(10 * time.Second):
		t.Fatal("POST never reached fixture")
	}
	probe := func(path string, want int) {
		t.Helper()
		c := http.Client{Timeout: 2 * time.Second}
		resp, err := c.Get("http://" + ln.Addr().String() + path)
		must(t, err)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s: %d, want %d", path, resp.StatusCode, want)
		}
	}
	probe("/health", 200)
	var old Job
	must(t, db.QueryRow(ctx, `select id,repo,num,kind,tries,started_at from jobs where state='running'`).Scan(
		&old.ID, &old.Repo, &old.N, &old.Kind, &old.Tries, &old.Started))
	if old.Kind != "pending" || old.Tries != 3 {
		t.Fatal(old)
	}
	stop()
	probe("/health", 503)
	probe("/webhook", 503)
	if !interrupt {
		close(release)
	}
	must(t, <-done)
	if conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		conn.Close()
		t.Fatal("listener still open")
	}
	var ok bool
	must(t, db.QueryRow(ctx, `select
		not exists(select from jobs where state in ('running','dead')) and
		exists(select from jobs where kind='labels' and state='waiting' and tries=0) and
		exists(select from jobs where kind='pending' and payload->>'External'=$1 and
		  case when $2 then state='waiting' and tries=2 else state='done' end)`,
		x.review.External, interrupt).Scan(&ok))
	if !ok {
		t.Fatal("claimed queued work, lost marker or consumed interrupted attempt")
	}
	fresh, err := pgxpool.NewWithConfig(ctx, db.Config())
	must(t, err)
	defer fresh.Close()
	x.Service = &Service{Config: x.Config, db: fresh, runnerClient: x.runnerClient, key: x.key, app: x.app, testRemote: x.remote}
	must(t, x.bootstrap(ctx))
	if interrupt {
		next := x.until("pending")
		must(t, x.interrupted(ctx, old, "shutdown", 0))
		if next.ID != old.ID || next.Tries != old.Tries || !errors.Is(x.execute(ctx, old), pgx.ErrNoRows) {
			t.Fatal("stale claim accepted")
		}
		must(t, x.execute(ctx, next))
	}
	x.drain()
	if x.posts != 1 || x.review.Conclusion != "success" || x.requests.Load() != 1 || x.label != "doov:ok" {
		t.Fatal("duplicate or incomplete review", x.posts, x.review, x.label)
	}
}
