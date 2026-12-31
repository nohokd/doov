package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestWorkerLimits(t *testing.T) {
	const repos = "repos:\n  org/r: {installation: 1, target: main}\n"
	for _, tc := range []struct {
		yaml                    string
		total, reviews, repairs workerCount
	}{
		{"", 2, 2, 2},
		{"workers: 1\n", 1, 1, 1},
		{"workers: 32\nreview_workers: 19\n", 32, 19, 32},
		{"workers: 4\nreview_workers: 3\nrepair_workers: 2\n", 4, 3, 2},
	} {
		c, e := config([]byte(tc.yaml + repos))
		must(t, e)
		if c.Workers != tc.total || c.ReviewWorkers != tc.reviews || c.RepairWorkers != tc.repairs {
			t.Fatal(tc, c)
		}
	}
	for _, k := range []string{"workers", "review_workers", "repair_workers"} {
		for _, v := range []string{"0", "-1", "1.5", "33", "true"} {
			if _, e := config([]byte(k + ": " + v + "\n" + repos)); e == nil {
				t.Fatal(k, v)
			}
		}
	}
	for _, k := range []string{"review_workers", "repair_workers"} {
		if _, e := config([]byte(k + ": 3\n" + repos)); e == nil {
			t.Fatal("accepted limit above total", k)
		}
	}
	s := Service{Config: Config{Workers: 3}}
	if e := s.openDB(t.Context(), "pool_max_conns=3"); e == nil || !strings.Contains(e.Error(), "at least 7") {
		t.Fatal("undersized pool", e)
	}
}

func TestPostgresWorkers(t *testing.T) {
	db := postgres(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const repo = "org/r"
	s := Service{db: db, Config: Config{Workers: 4, ReviewWorkers: 2, RepairWorkers: 2, Timeout: 30}}
	exec := func(q string, args ...any) {
		t.Helper()
		_, e := db.Exec(ctx, q, args...)
		must(t, e)
	}
	add := func(r string, n int, k, branch string) {
		t.Helper()
		exec(`insert into jobs(repo,num,kind,key,payload) values($1,$2,$3,$4,$5)`,
			r, n, k, fmt.Sprintf("%s:%d", k, n), Payload{Snapshot: Snapshot{Num: n, Source: r, Branch: branch}})
	}
	want := func(k string, n int) Job {
		t.Helper()
		j, e := s.take(ctx)
		must(t, e)
		if j.Kind != k || j.N != n {
			t.Fatalf("want %s #%d, got %+v", k, n, j)
		}
		return j
	}
	blocked := func() {
		t.Helper()
		if j, e := s.take(ctx); !errors.Is(e, pgx.ErrNoRows) {
			t.Fatalf("unexpected claim %+v: %v", j, e)
		}
	}

	// Reproduce the old schema, including a still-leased pre-upgrade job.
	exec(schema)
	exec(`create table doov_migrations(version int primary key);
	      insert into doov_migrations values(1);
	      drop index one_pr_worker, one_branch_writer, pending_candidate_write, pending_pr_write;
	      alter table jobs drop column started_at;
	      create unique index one_worker on jobs(repo) where state='running';
	      insert into repos values('org/r'),('org/other')`)
	add(repo, 1, "review", "a")
	exec(`update jobs set state='running',lease=now()+interval '1 hour',tries=1`)
	add(repo, 2, "verify", "b")
	must(t, s.bootstrap(ctx))
	blocked()
	exec(`update jobs set lease=now()-interval '1 second' where num=1`)
	if j := want("review", 1); j.Tries != 2 {
		t.Fatal(j)
	}
	want("verify", 2)
	add("org/other", 3, "review", "c")
	blocked() // review + verify share a database-wide limit
	add(repo, 1, "repair", "a")
	add(repo, 4, "repair", "d")
	add(repo, 5, "conflict", "d")
	add(repo, 6, "conflict", "f")
	want("repair", 4)
	want("conflict", 6)
	exec(`update jobs set state='done' where num=1 and state='running'`)
	want("review", 3)
	exec(`update jobs set state='done' where num=2`)
	blocked() // repair + conflict share a limit even with total capacity left
	exec(`update jobs set state='done' where num=4`)
	want("repair", 1)

	// Verify the indexes independently of the query's exclusion predicates.
	for _, n := range []int{1, 7} {
		branch, index := "a", "one_branch_writer"
		if n == 1 {
			branch, index = "other", "one_pr_worker"
		}
		add(repo, n, "conflict", branch)
		_, e := db.Exec(ctx, `update jobs set state='running' where num=$1 and kind='conflict'`, n)
		var pgErr *pgconn.PgError
		if !errors.As(e, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != index {
			t.Fatal("missing database exclusion", n, e)
		}
	}

	for _, k := range []string{"sync", "invalidate", "command", "refresh", "labels", "queue", "create", "advance", "push", "pending", "cleanup", "checks", "future"} {
		exec("truncate jobs")
		add(repo, 1, "review", "a")
		first := want("review", 1)
		add(repo, 0, k, "")
		add(repo, 2, "repair", "b")
		blocked() // a newer model cannot keep a due control waiting
		add("org/other", 2, "verify", "b")
		want("verify", 2)
		exec("update jobs set state='done' where id=$1", first.ID)
		want(k, 0)
		add(repo, 3, "sync", "")
		blocked()
	}

	// Even after exhaustion an unresolved write holds just its repository.
	exec("truncate jobs")
	add(repo, 0, "advance", "")
	exec(`update jobs set state='dead'`)
	add(repo, 1, "review", "a")
	add("org/other", 1, "review", "b")
	if j := want("review", 1); j.Repo != "org/other" {
		t.Fatal(j)
	}
	blocked()
	_, err := db.Exec(ctx, `insert into jobs(repo,num,kind,key,payload) values('org/r',0,'create','create:1','{}')`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "pending_candidate_write" {
		t.Fatal("missing write exclusion after upgrade", err)
	}

	// Delayed PR writes hold the PR and its repair branch. A blocked sync
	// mustn't starve models on unrelated PRs in the same repository.
	exec("truncate jobs")
	add(repo, 1, "push", "a")
	exec(`update jobs set state='dead'`)
	add(repo, 1, "sync", "")
	add(repo, 2, "conflict", "a")
	add(repo, 3, "review", "b")
	want("review", 3)
	blocked()
	_, err = db.Exec(ctx, `insert into jobs(repo,num,kind,key,payload) values('org/r',1,'pending','pending:1','{}')`)
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "pending_pr_write" {
		t.Fatal("missing PR write exclusion after upgrade", err)
	}

	// Live sync interleaves labels and models. Drain the short jobs first.
	exec("truncate jobs")
	for n := 1; n <= 2; n++ {
		add(repo, n, "labels", "")
		add(repo, n, "review", fmt.Sprint(n))
	}
	for n := 1; n <= 2; n++ {
		j := want("labels", n)
		exec("update jobs set state='done' where id=$1", j.ID)
	}
	want("review", 1)
	want("review", 2)
	exec("truncate jobs")
	add(repo, 3, "repair", "f")
	exec("update jobs set due=now()-interval '1 minute'")
	add(repo, 0, "checks", "")
	want("repair", 3) // fresh controls cannot perpetually outrank an older model

	// Expiry never steals a locked execution. A missed start must not
	// authenticate, and a previous attempt cannot release the new lease.
	exec("truncate jobs")
	add(repo, 1, "repair", "a")
	first := want("repair", 1)
	exec(`update jobs set lease=now()+interval '1 second'`)
	if !errors.Is(s.execute(ctx, first), pgx.ErrNoRows) {
		t.Fatal("started too late")
	}
	exec(`update jobs set lease=now()-interval '1 second'`)
	tx, e := db.Begin(ctx)
	must(t, e)
	defer tx.Rollback(ctx)
	_, e = tx.Exec(ctx, `select id from jobs for update`)
	must(t, e)
	must(t, s.bootstrap(ctx)) // restarting a replica must not need a jobs DDL lock
	blocked()
	must(t, tx.Rollback(ctx))
	second := want("repair", 1)
	must(t, s.retry(ctx, first, stale))
	var state string
	must(t, db.QueryRow(ctx, `select state from jobs`).Scan(&state))
	if state != "running" {
		t.Fatal("old retry released the current claim")
	}
	must(t, s.retry(ctx, second, stale))
	blocked()
	exec(`update jobs set due=now() where state='waiting' and tries=2 and error=$1`, stale.Error())
	if j := want("repair", 1); j.Tries != 3 {
		t.Fatal(j)
	}
	exec(`update jobs set lease=null`)
	blocked()
	must(t, db.QueryRow(ctx, `select state from jobs`).Scan(&state))
	if state != "dead" {
		t.Fatal("lost recovery on empty claim", state)
	}
}

func TestPostgresCheckBurst(t *testing.T) {
	db := postgres(t)
	x := newLocalWorker(t, newLocalGit(t))
	x.db = db
	ctx := t.Context()
	must(t, x.bootstrap(ctx))
	x.deliver("check_run", "completed")
	x.deliver("workflow_run", "completed")
	first := x.until("checks")
	x.deliver("check_run", "completed")
	// The running wake still precedes the next poll. Both the wake and a
	// branch refresh must be executable with the token endpoint offline.
	offline := transport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("unexpected authentication")
	})
	client.Transport = offline
	must(t, x.execute(ctx, first))
	poll, err := x.take(ctx)
	must(t, err)
	if poll.Kind != "queue" {
		t.Fatal("redundant wake", poll)
	}
	// A notification during a poll needs another wake. Make the poll see
	// no eligible PRs so it exits, then verify a new poll is admitted.
	x.deliver("workflow_run", "completed")
	client.Transport = transport(x.github)
	must(t, x.execute(ctx, poll))
	x.drain()
	var ok bool
	must(t, db.QueryRow(ctx, `select (select count(*) from deliveries)=4
		and (select count(*) from jobs where kind='checks' and state='done')=2
		and (select count(*) from jobs where kind='queue' and state='done')=2`).Scan(&ok))
	if !ok {
		t.Fatal("lost delivery or wake")
	}
	x.sql(`insert into prs(repo,num,snapshot,status) values('org/r',1,$1,'review')`, x.job().Snapshot)
	must(t, pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		return enqueue(ctx, tx, "org/r", 0, "refresh", "push", Payload{Snapshot: Snapshot{Branch: "main"}})
	}))
	client.Transport = offline
	j := x.until("sync")
	if j.N != 1 || x.execute(ctx, j) == nil {
		t.Fatal("refresh did not enqueue an authenticated sync")
	}
}

func TestPostgresConcurrentWake(t *testing.T) {
	db := postgres(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, e := db.Exec(ctx, schema)
	must(t, e)
	_, e = db.Exec(ctx, `insert into repos values('org/r')`)
	must(t, e)
	const count = 4
	for range 2 {
		// Concurrent OK reviews can all wake the same queue, both on
		// initial creation and while an existing poll is asleep.
		results := make(chan error, count)
		for range count {
			go func() {
				results <- pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
					x := task{Context: ctx, Tx: tx, Job: Job{Repo: "org/r"}}
					return x.wake()
				})
			}()
		}
		for range count {
			must(t, <-results)
		}
		var jobs, due int
		must(t, db.QueryRow(ctx, `select count(*),count(*) filter(where state='waiting' and due<=now())
		 from jobs where kind='queue'`).Scan(&jobs, &due))
		if jobs != 1 || due != 1 {
			t.Fatal("duplicate or lost wakeup", jobs, due)
		}
		_, e = db.Exec(ctx, `update jobs set due=now()+interval '45 seconds'`)
		must(t, e)
	}
}

func TestPostgresCompetingClaims(t *testing.T) {
	db := postgres(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, e := db.Exec(ctx, schema)
	must(t, e)
	_, e = db.Exec(ctx, `insert into repos values('org/r');
		insert into jobs(repo,num,kind,key,payload)
		select 'org/r',n,case when n<=4 then 'review' else 'repair' end,n::text,
		jsonb_build_object('Snapshot',jsonb_build_object('Branch',n::text)) from generate_series(1,8) n`)
	must(t, e)
	s := Service{db: db, Config: Config{Workers: 3, ReviewWorkers: 1, RepairWorkers: 3, Timeout: 30}}
	tx, e := db.Begin(ctx)
	must(t, e)
	defer tx.Rollback(ctx)
	_, e = tx.Exec(ctx, admissionLock)
	must(t, e)
	// The first admission is invisible to other sessions until commit.
	var id int64
	must(t, tx.QueryRow(ctx, `update jobs set state='running',started_at=now(),lease=now()+interval '1 minute'
		where num=1 returning id`).Scan(&id))
	results := make(chan error, 8)
	for range cap(results) {
		go func(replica Service) {
			_, e := replica.take(ctx)
			results <- e
		}(s)
	}
	// Wait for all sessions to take their statement snapshots and block,
	// without relying on sleeps or winning a timing race.
	for {
		var waiting int
		must(t, tx.QueryRow(ctx, `select count(*) from pg_locks where locktype='advisory'
		 and classid=1685024630 and objid='jobs'::regclass and not granted`).Scan(&waiting))
		if waiting == cap(results) {
			break
		}
	}
	must(t, tx.Commit(ctx))
	for range cap(results) {
		if e := <-results; e != nil && !errors.Is(e, pgx.ErrNoRows) {
			t.Fatal(e)
		}
	}
	var total, reviews int
	must(t, db.QueryRow(ctx, `select count(*),count(*) filter(where kind='review') from jobs where state='running'`).Scan(&total, &reviews))
	if total != 3 || reviews != 1 {
		t.Fatal("oversubscribed or failed to fill slots", total, reviews)
	}
}

func TestPostgresModelExecution(t *testing.T) {
	db := postgres(t)
	f := newLocalGit(t)
	f.ref("refs/pull/2/head", f.head)
	head, base := f.head, f.base
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, e := db.Exec(ctx, schema)
	must(t, e)
	const repo = "org/r"
	s := Service{db: db, app: "42", testRemote: f.remote, Config: Config{Workers: 3, ReviewWorkers: 2, RepairWorkers: 2, Timeout: 30,
		Repos: map[string]Policy{repo: {Installation: 1, Target: "main", Live: true, Repair: true, RepairPrefix: "feature/"}}}}
	s.key, e = rsa.GenerateKey(rand.Reader, 2048)
	must(t, e)
	_, e = db.Exec(ctx, `insert into repos values('org/r')`)
	must(t, e)
	for i, k := range []string{"review", "repair", "verify"} {
		n := i + 1
		p := Snapshot{n, head, base, fmt.Sprintf("feature/%d", n), "main", repo, true}
		_, e = db.Exec(ctx, `insert into prs(repo,num,snapshot,status) values('org/r',$1,$2,$3)`, n, p, k)
		must(t, e)
		if n == 3 {
			p.Base = head // obsolete job despite the matching PR status
		}
		_, e = db.Exec(ctx, `insert into jobs(repo,num,kind,key,payload) values('org/r',$1,$2,$2,$3)`, n, k, Payload{Snapshot: p})
		must(t, e)
	}
	// Disabled inference would normally escalate
	// via a live check; the last read must veto publication and roll back.
	old := client
	var executions sync.WaitGroup
	defer func() {
		cancel()
		executions.Wait()
		client = old
	}()
	arrived := make(chan int, 3)
	release := make(chan struct{})
	var calls [4]int // one execution per PR
	client = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		reply := func(body string) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		if r.URL.Path == "/app/installations/1/access_tokens" {
			return reply(`{"token":"fixture"}`)
		}
		var n int
		if _, err := fmt.Sscanf(r.URL.Path, "/repos/org/r/pulls/%d", &n); err != nil || n < 1 || n > 3 {
			return nil, fmt.Errorf("unexpected GitHub operation %s", r.URL.Path)
		}
		calls[n]++
		h, b := head, base
		if n != 3 && calls[n] == 1 {
			arrived <- n
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		} else if n == 1 {
			b = head
		} else if n == 2 {
			h = base
		}
		return reply(fmt.Sprintf(`{"number":%d,"state":"open","draft":false,"head":{"ref":"feature/%d","sha":%q,"repo":{"full_name":"org/r"}},"base":{"ref":"main","sha":%q,"repo":{"full_name":"org/r"}}}`, n, n, h, b))
	})}
	results := make(chan error, 2)
	for range 2 {
		j, err := s.take(ctx)
		must(t, err)
		executions.Go(func() { results <- s.execute(ctx, j) })
	}
	for range 2 {
		select {
		case <-arrived:
		case err := <-results:
			t.Fatal("execution ended before overlap", err)
		case <-ctx.Done():
			t.Fatal("executions did not overlap")
		}
	}
	j, e := s.take(ctx)
	must(t, e)
	j.Snapshot = Snapshot{3, head, base, "feature/3", "main", repo, true}
	must(t, s.execute(ctx, j)) // must use stored stale payload, not the argument
	close(release)
	for range 2 {
		if err := <-results; !errors.Is(err, stale) {
			t.Fatal("accepted changed head or base", err)
		}
	}
	var runs int
	must(t, db.QueryRow(ctx, "select count(*) from runs").Scan(&runs))
	if runs != 0 || calls != [4]int{0, 2, 2, 1} {
		t.Fatal("stale result persisted or stale job ran", runs, calls)
	}
	// On retry drift is already visible. Neither model may reset the PR
	// or mutate a shared candidate; only the exclusive sync can do so.
	_, e = db.Exec(ctx, `insert into candidates(repo,target,state,members) values('org/r','main','testing','[{"Num":1}]');
		update jobs set lease=now()-interval '1 minute' where state='running'`)
	must(t, e)
	j, e = s.take(ctx)
	must(t, e)
	must(t, s.execute(ctx, j))
	var candidates, syncs int
	must(t, db.QueryRow(ctx, `select (select count(*) from candidates where state='testing'),
	 (select count(*) from jobs where kind='sync' and state='waiting')`).Scan(&candidates, &syncs))
	if candidates != 1 || syncs != 1 {
		t.Fatal("unsafe model reconciliation", candidates, syncs)
	}
}
