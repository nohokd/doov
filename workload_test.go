package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// PR #1 uses the full localWorker transport and owns the candidate. The
// additional PRs start at the model stage with an existing check per head.
// Their checks can't authorize advancement of the first PR.
func burstTransport(x *localWorker, prs map[int]Snapshot, tokens *atomic.Int32) transport {
	return func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/app/installations/1/access_tokens" {
			tokens.Add(1)
			return x.github(r)
		}
		path, ok := strings.CutPrefix(r.URL.Path, "/repos/org/r/")
		if !ok || r.URL.Host != "api.github.com" || r.Header.Get("Authorization") != "Bearer local-installation" {
			return nil, errors.New("unexpected burst request")
		}
		reply := func(v any) (*http.Response, error) {
			b, err := json.Marshal(v)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b))}, err
		}
		var n int
		if _, e := fmt.Sscanf(path, "pulls/%d", &n); e == nil && n > 1 && r.Method == "GET" {
			p := prs[n]
			return reply(object{"number": n, "state": "open", "draft": false,
				"head": object{"ref": p.Branch, "sha": p.Head, "repo": object{"full_name": p.Source}},
				"base": object{"ref": p.Target, "sha": p.Base, "repo": object{"full_name": p.Source}}})
		}
		check := func(n int) checkRun {
			c := checkRun{ID: int64(1000 + n), Name: "doov/review", Head: prs[n].Head, Status: "in_progress"}
			c.App.ID = 42
			return c
		}
		h := strings.TrimSuffix(strings.TrimPrefix(path, "commits/"), "/check-runs")
		if n := x.heads[h]; n != 0 && r.Method == "GET" {
			return reply(object{"total_count": 1, "check_runs": []checkRun{check(n)}})
		}
		if _, e := fmt.Sscanf(path, "check-runs/%d", &n); e == nil && n > 1000 && r.Method == "PATCH" {
			c := check(n - 1000)
			defer r.Body.Close()
			if json.NewDecoder(r.Body).Decode(&c) != nil || c.Conclusion != "success" {
				return nil, fmt.Errorf("unexpected review completion %d", n)
			}
			return reply(c)
		}
		if _, e := fmt.Sscanf(path, "issues/%d/labels", &n); e == nil && n > 1 {
			return reply(object{})
		}
		return x.github(r)
	}
}

func TestPostgresWorkload(t *testing.T) {
	db := postgres(t)
	x := newLocalWorker(t, newLocalGit(t))
	x.db = db
	x.Workers, x.ReviewWorkers, x.RepairWorkers = 4, 3, 2
	const repo = "org/r"
	p := x.Repos[repo]
	p.Repair, p.RepairPrefix = true, "feature/"
	x.Repos[repo] = p
	x.runnerClient.Config = x.Config
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	must(t, x.bootstrap(ctx))
	x.deliver("pull_request", "opened")
	x.drain()
	var candidate string
	must(t, db.QueryRow(ctx, `select sha from candidates where state='testing'`).Scan(&candidate))
	x.startCI(candidate)

	// Distinct refs and commits, same tiny diff. Every fourth PR starts with
	// a blocker; its repair challenges the finding and must go through verify.
	const count = 200
	prs := map[int]Snapshot{}
	x.heads = map[string]int{}
	var refs strings.Builder
	for n := 2; n <= count+1; n++ {
		h := gitOut(t, &x.bare, "commit-tree", x.head+"^{tree}", "-p", x.base, "-m", fmt.Sprint(n))
		fmt.Fprintf(&refs, "create refs/pull/%d/head %s\n", n, h)
		prs[n] = Snapshot{n, h, x.base, fmt.Sprintf("feature/%d", n), "main", repo, true}
		x.heads[h] = n
	}
	_, err := x.bare.input(refs.String(), "update-ref", "--stdin")
	must(t, err)
	x.answer = func(_ int, prompt string) string {
		if strings.HasPrefix(prompt, instructions+writer) {
			return `{"Answers":[{"ID":"value","Action":"challenge","Path":"ordinary.go","Line":3,"Reason":"two is correct"}],"Patch":""}`
		}
		if strings.Contains(prompt, "\nActive: [{") {
			return `{"Verdict":"OK","Findings":[],"Resolved":[{"ID":"value","Path":"ordinary.go","Line":3,"Reason":"confirmed two"}]}`
		}
		return `{"Verdict":"OK","Findings":[],"Resolved":[]}`
	}
	var tokens atomic.Int32
	client.Transport = burstTransport(x, prs, &tokens)
	start := time.Now()
	must(t, pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		for n := 2; n <= count+1; n++ {
			kind := "review"
			if n%4 == 0 {
				kind = "repair"
				_, e := tx.Exec(ctx, `insert into findings(repo,num,id,evidence) values($1,$2,'value',
					'{"ID":"value","Path":"ordinary.go","Line":3,"Severity":"blocker","Reason":"wrong value","EvidenceText":"two"}')`, repo, n)
				if e != nil {
					return e
				}
			}
			if _, e := tx.Exec(ctx, `insert into prs(repo,num,snapshot,status,check_id) values($1,$2,$3,$4,$5)`,
				repo, n, prs[n], kind, 1000+n); e != nil {
				return e
			}
			if e := enqueue(ctx, tx, repo, n, kind, fmt.Sprint(n), Payload{Snapshot: prs[n]}); e != nil {
				return e
			}
		}
		return nil
	}))
	for range count {
		x.deliver("check_run", "completed")
	}
	admission := time.Since(start)

	// Fill claims before releasing each wave. This makes overlap observable
	// without sleeps or timing races. Use the real locked execution path.
	jobs, peak, peakReviews, peakRepairs := 0, 0, 0, 0
	kinds := map[string]int{}
	for {
		var wave []Job
		reviews, repairs := 0, 0
		for {
			j, e := x.take(ctx)
			if errors.Is(e, pgx.ErrNoRows) {
				break
			}
			must(t, e)
			wave = append(wave, j)
			switch j.Kind {
			case "review", "verify":
				reviews++
			case "repair":
				repairs++
			}
			jobs++
			kinds[j.Kind]++
			if j.Tries != 1 || len(wave) > int(x.Workers) || reviews > int(x.ReviewWorkers) || repairs > int(x.RepairWorkers) ||
				len(wave) > 1 && reviews+repairs != len(wave) {
				t.Fatalf("retry, excess slots or non-exclusive control: %+v", wave)
			}
		}
		if len(wave) == 0 {
			break
		}
		peak, peakReviews, peakRepairs = max(peak, len(wave)), max(peakReviews, reviews), max(peakRepairs, repairs)
		var wg sync.WaitGroup
		for _, j := range wave {
			wg.Go(func() {
				if e := x.execute(ctx, j); e != nil {
					t.Errorf("%s #%d: %v", j.Kind, j.N, e)
				}
			})
		}
		wg.Wait()
		if t.Failed() {
			t.FailNow()
		}
	}
	elapsed := time.Since(start)
	var p50, p95, longest float64
	must(t, db.QueryRow(ctx, `select percentile_disc(.5) within group(order by ms),
		percentile_disc(.95) within group(order by ms),max(ms)
		from (select extract(epoch from started_at-due)*1000 ms from jobs where num>1 or kind='checks') waits`).
		Scan(&p50, &p95, &longest))
	t.Logf("burst PRs=%d claims=%d %v elapsed=%v (admission=%v) %.1f jobs/s %.1f PRs to OK/s wait_ms p50=%.1f p95=%.1f max=%.1f peak/limits total=%d/%d review=%d/%d repair=%d/%d installation_token_requests=%d",
		count, jobs, kinds, elapsed, admission, float64(jobs)/elapsed.Seconds(), count/elapsed.Seconds(), p50, p95, longest,
		peak, x.Workers, peakReviews, x.ReviewWorkers, peakRepairs, x.RepairWorkers, tokens.Load())
	var complete bool
	must(t, db.QueryRow(ctx, `select
		(select count(*) from prs where num>1 and status='OK')=$1
		and (select count(*) from deliveries)=$1+1
		and not exists(select from findings where active)
		and not exists(select from jobs where state<>'done' and kind<>'queue')
		and (select count(*) from jobs where kind='queue' and state='waiting' and due>now())=1
		and not exists(select from jobs where num>1 group by num,kind having count(*)<>1)
		and not exists(select from runs where num>1 group by num,role having count(*)<>1)
		and (select count(*) from runs where num>1 and role in ('review','verify'))=$1
		and (select count(*) from runs where role='repair')=$2`, count, count/4).Scan(&complete))
	if !complete || peak != int(x.Workers) || kinds["checks"] != 1 || int(tokens.Load()) != jobs-1 ||
		kinds["review"] != count*3/4 || kinds["repair"] != count/4 || kinds["verify"] != count/4 ||
		kinds["labels"] != count || x.requests.Load() != 1+count+count/4 || x.polls == 0 || gitOut(t, &x.bare, "rev-parse", "main") != x.base {
		t.Fatal("lost, duplicated or starved work, or candidate advanced during CI")
	}
	must(t, x.execute(ctx, x.advance()))
	x.drain()
	must(t, db.QueryRow(ctx, `select (select state from candidates where sha=$1)='merged'
		and (select status from prs where num=1)='merged'
		and (select count(*) from jobs where kind='advance' and state='done')=1
		and (select count(*) from jobs where kind='cleanup' and state='done')=1`, candidate).Scan(&complete))
	if !complete || gitOut(t, &x.bare, "rev-parse", "main") != candidate || gitOut(t, &x.bare, "for-each-ref", "refs/heads/doov") != "" {
		t.Fatal("candidate didn't advance and clean up after burst")
	}
}
