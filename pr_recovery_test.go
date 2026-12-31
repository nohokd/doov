package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func prWorker(t *testing.T, f *localGit) *localWorker {
	t.Helper()
	x := newLocalWorker(t, f)
	x.db = postgres(t)
	must(t, x.bootstrap(t.Context()))
	x.deliver("pull_request", "opened")
	return x
}

func (x *localWorker) losePRCommit(j Job) {
	t := x.t
	t.Helper()
	x.sql(fmt.Sprintf(`create function lose_commit() returns trigger language plpgsql as $$
		begin raise exception 'injected commit failure'; end $$;
		create constraint trigger lose_commit after update on jobs deferrable initially deferred
		for each row when (new.state='done' and new.id=%d and new.tries=%d)
		execute function lose_commit()`, j.ID, j.Tries))
	if err := x.execute(t.Context(), j); err == nil || !strings.Contains(err.Error(), "injected commit failure") {
		t.Fatal("didn't reach commit", err)
	}
}

func (x *localWorker) loseCheckResponse(j Job) {
	t := x.t
	t.Helper()
	client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		res, err := x.github(r)
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/check-runs") {
			res.Body.Close()
			return nil, io.ErrUnexpectedEOF
		}
		return res, err
	})
	err := x.execute(t.Context(), j)
	if !errors.Is(err, io.ErrUnexpectedEOF) || x.posts != 1 {
		t.Fatal("expected a lost check response", err)
	}
	client.Transport = transport(x.github)
}

func TestPostgresPendingRecovery(t *testing.T) {
	for _, window := range []string{"response", "commit", "draft"} {
		t.Run(window, func(t *testing.T) {
			x := prWorker(t, newLocalGit(t))
			ctx := t.Context()
			j := x.until("pending")
			if window == "commit" {
				x.losePRCommit(j)
			} else {
				x.loseCheckResponse(j)
			}
			if window == "draft" {
				x.closed = true
				x.deliver("pull_request", "closed")
			} else {
				x.deliver("pull_request", "synchronize")
			}
			var clean bool
			must(t, x.db.QueryRow(ctx, `select status='review' and check_id=0 and
				not exists(select from jobs where kind='review') from prs`).Scan(&clean))
			if !clean || x.review.External == "" {
				t.Fatal("unconfirmed check authorized review")
			}
			runner := x.runnerClient
			j = x.restart(j)
			x.runnerClient = runner
			must(t, x.execute(ctx, j))
			must(t, x.retry(ctx, j, errors.New("lost acknowledgement")))
			if window == "draft" {
				x.drain()
				if x.review.Conclusion != "failure" || x.posts != 1 || x.requests.Load() != 0 {
					t.Fatal("stale pending check was not retired")
				}
				return
			}
			review := x.until("review")
			must(t, x.execute(ctx, review))
			var ok bool
			must(t, x.db.QueryRow(ctx, `select check_id=$1 and status='OK' and
				(select count(*) from jobs where kind='review')=1 from prs`, x.review.ID).Scan(&ok))
			if !ok || x.posts != 1 || x.requests.Load() != 1 || x.review.Conclusion != "success" {
				t.Fatal("did not complete exactly the recovered check", x.review)
			}
		})
	}
}

func TestPostgresPendingMismatch(t *testing.T) {
	x := prWorker(t, newLocalGit(t))
	j := x.until("pending")
	x.loseCheckResponse(j)
	runner := x.runnerClient
	j = x.restart(j)
	x.runnerClient = runner
	r := x.review
	for _, problem := range []string{"missing", "partial", "duplicate", "app", "head", "external", "name", "completed", "failed", "id"} {
		run := r
		count := 1
		switch problem {
		case "app":
			run.App.ID++
		case "head":
			run.Head = x.base
		case "external":
			run.External += "-old"
		case "name":
			run.Name = "other"
		case "completed":
			run.Status, run.Conclusion = "completed", "success"
		case "failed":
			run.Status, run.Conclusion = "completed", "failure"
		case "id":
			run.ID = 0
		case "partial", "duplicate":
			count = 2
		case "missing":
			count = 0
		}
		runs := []checkRun{run}
		if problem == "duplicate" {
			run.ID++
			runs = append(runs, run)
		} else if problem == "missing" {
			runs = nil
		}
		client.Transport = transport(func(req *http.Request) (*http.Response, error) {
			if req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/check-runs") {
				if req.URL.Query().Get("filter") != "latest" {
					t.Fatal("not latest")
				}
				data, _ := json.Marshal(object{"total_count": count, "check_runs": runs})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
			}
			return x.github(req)
		})
		if err := x.execute(t.Context(), j); err == nil || x.posts != 1 {
			t.Fatal("accepted or duplicated", problem)
		}
	}
	client.Transport = transport(x.github)
	must(t, x.execute(t.Context(), j))
	review := x.until("review")
	x.review.ID++ // a newer check supersedes the recovered one during review
	if err := x.execute(t.Context(), review); err == nil || !strings.Contains(err.Error(), "superseded") || x.review.Conclusion != "" {
		t.Fatal("approved superseded review")
	}
}

func TestPostgresPendingDispatch(t *testing.T) {
	x := prWorker(t, newLocalGit(t))
	ctx := t.Context()
	j := x.until("pending")
	// An expired claim before dispatch can still create the check.
	j = x.restart(j)
	x.loseCheckResponse(j)
	// Even re-entry on the same claim cannot POST again. Simulate a
	// temporarily invisible write, then requeue with the retry count reset.
	accepted := x.review
	x.review = checkRun{}
	if err := x.execute(ctx, j); err == nil || x.posts != 1 {
		t.Fatal("reposted after empty listing", err)
	}
	x.sql(`update jobs set state='waiting',tries=0,due=now() where id=$1`, j.ID)
	x.review = accepted
	j = x.until("pending")
	must(t, x.execute(ctx, j))
	if x.posts != 1 || j.Tries != 1 {
		t.Fatal("lost dispatch identity across requeue")
	}
}

func preparedRepair(t *testing.T, conflict bool) (*localWorker, Job, string) {
	t.Helper()
	f := newLocalGit(t)
	if conflict {
		gitOut(t, &f.seed, "checkout", "-q", "--detach", f.base)
		f.base = f.edit("ordinary.go", "package example\n\nconst Value = 9\n")
		f.ref("refs/heads/main", f.base)
	}
	x := prWorker(t, f)
	x.source, x.branch = "org/r", "feature/test"
	x.ref("refs/heads/"+x.branch, x.head)
	p := x.Repos[x.source]
	p.Repair, p.RepairPrefix = true, "feature/"
	x.Repos[x.source] = p
	x.answer = func(n int, prompt string) string {
		if strings.HasPrefix(prompt, instructions+reviewer) {
			if conflict {
				return `{"Verdict":"OK","Findings":[],"Resolved":[]}`
			}
			return `{"Verdict":"MUST_FIX","Findings":[{"ID":"value","Path":"ordinary.go","Line":3,"Severity":"blocker","Reason":"wrong value","EvidenceText":"incorrect constant"}],"Resolved":[]}`
		}
		id, v := "value", 1+n/2
		patch := "--- a/ordinary.go\n+++ b/ordinary.go\n@@ -1,3 +1,3 @@\n package example\n \n" +
			fmt.Sprintf("-const Value = %d\n+const Value = %d\n", v, v+1)
		if conflict {
			id = "conflict"
			patch = "--- a/ordinary.go\n+++ b/ordinary.go\n@@ -1,7 +1,3 @@\n package example\n \n" +
				"-<<<<<<< HEAD\n-const Value = 2\n-=======\n-const Value = 9\n->>>>>>> " + x.base + "\n+const Value = 3\n"
		}
		b, _ := json.Marshal(Repair{Answers: []Answer{{Evidence{ID: id, Path: "ordinary.go", Line: 3, Reason: "correct constant"}, "fix", "assert new value"}}, Patch: patch})
		return string(b)
	}
	j := x.until("push")
	var next string
	must(t, x.db.QueryRow(t.Context(), `select expected from prs where cycles=1 and snapshot->>'Head'=$1
		and expected=(select commit_sha from responses) and expected=(select result->>'commit' from runs where role in ('repair','conflict'))`, x.head).Scan(&next))
	if !sha.MatchString(next) || gitOut(t, &x.bare, "rev-parse", x.branch) != x.head {
		t.Fatal("repair not prepared before push")
	}
	return x, j, next
}

func TestPostgresRepairRecovery(t *testing.T) {
	x, j, next := preparedRepair(t, false)
	ctx := t.Context()
	runner := x.runnerClient
	dir := t.TempDir()
	must(t, os.WriteFile(dir+"/git", []byte(`#!/bin/sh
d=${0%/*}
if [ "$1" = push ]; then
  echo "$4" >> "$d/pushes"
  git "$@" >/dev/null || exit 2
  touch "$d/offline"
  exit 1
fi
if [ "$1" = ls-remote ] && [ -e "$d/offline" ]; then rm "$d/offline"; exit 1; fi
exec git "$@"
`), 0700))
	path := os.Getenv("PATH")
	t.Setenv("PATH", dir+":"+path)
	err := x.execute(ctx, j)
	if err == nil || !strings.Contains(err.Error(), "ls-remote") || gitOut(t, &x.bare, "rev-parse", x.branch) != next {
		t.Fatal("expected accepted push and lost read-back", err)
	}
	must(t, x.retry(ctx, j, err))
	x.deliver("pull_request", "synchronize")
	if _, err = x.take(ctx); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("sync passed delayed push", err)
	}
	x.sql(`update jobs set due=now() where id=$1`, j.ID)
	j = x.until("push")
	x.losePRCommit(j)
	j = x.restart(j)
	x.runnerClient = runner
	must(t, x.execute(ctx, j))
	must(t, x.retry(ctx, j, errors.New("lost acknowledgement")))
	pushes, err := os.ReadFile(dir + "/pushes")
	must(t, err)
	if string(pushes) != next+":refs/heads/"+x.branch+"\n" || x.requests.Load() != 2 {
		t.Fatal("repair replayed", string(pushes))
	}
	t.Setenv("PATH", path)
	// The PR API is still behind the branch. Even the queued webhook must wait.
	sync := x.until("sync")
	if err = x.execute(ctx, sync); err == nil {
		t.Fatal("accepted lagging PR")
	}
	must(t, x.retry(ctx, sync, err))
	for cycle := 1; cycle <= 3; cycle++ {
		if cycle > 1 {
			j = x.until("push")
			must(t, x.execute(ctx, j))
			next = gitOut(t, &x.bare, "rev-parse", x.branch)
		}
		if gitOut(t, &x.bare, "show", "-s", "--format=%P", next) != x.head {
			t.Fatal("wrong repair parent")
		}
		x.head = next
		gitOut(t, &x.bare, "update-ref", "refs/pull/1/head", next)
	}
	x.drain()
	var ok bool
	must(t, x.db.QueryRow(ctx, `select status='HUMAN_NEEDED' and cycles=3 and expected='' and
		(select count(*) from responses)=3 and (select count(*) from runs where role='repair')=3 and
		(select attempts=3 and active from findings where id='value') from prs`).Scan(&ok))
	if !ok || x.requests.Load() != 7 || x.review.Conclusion != "failure" {
		t.Fatal("lost evidence, duplicate inference or incorrect repair budget")
	}
}

func TestPostgresConflictRecovery(t *testing.T) {
	x, j, next := preparedRepair(t, true)
	x.losePRCommit(j)
	gitOut(t, &x.bare, "update-ref", "refs/pull/1/head", next)
	j = x.restart(j)
	must(t, x.execute(t.Context(), j))
	if gitOut(t, &x.bare, "show", "-s", "--format=%P", x.branch) != x.head+" "+x.base || x.requests.Load() != 2 {
		t.Fatal("wrong conflict ancestry or replayed inference")
	}
}

func TestPostgresRepairGuards(t *testing.T) {
	for _, change := range []string{"fork", "base", "invalidate", "policy", "generation", "patch", "protected", "third"} {
		t.Run(change, func(t *testing.T) {
			x, j, _ := preparedRepair(t, false)
			want := x.head
			switch change {
			case "fork":
				x.source = "fork/r"
			case "base":
				x.ref("refs/heads/main", x.rename())
			case "invalidate":
				x.deliver("pull_request", "converted_to_draft")
			case "policy":
				p := x.Repos[x.source]
				p.Repair = false
				x.Repos[x.source] = p
			case "generation":
				x.sql(`update prs set generation=generation+1`)
			case "patch":
				x.sql(`update jobs set payload=jsonb_set(payload,'{Push,Patch}',to_jsonb(replace(payload #>> '{Push,Patch}','Value = 3','Value = 4'))) where id=$1`, j.ID)
			case "protected":
				x.sql(`update jobs set payload=jsonb_set(payload,'{Push,Patch}',to_jsonb($2::text)) where id=$1`,
					j.ID, "--- /dev/null\n+++ b/auth.go\n@@ -0,0 +1 @@\n+forbidden\n")
			case "third":
				want = x.base // still an ancestor; an unguarded fast-forward would work
				gitOut(t, &x.bare, "update-ref", "refs/heads/"+x.branch, want)
			}
			err := x.execute(t.Context(), j)
			switch change {
			case "fork", "base", "invalidate":
				must(t, err)
			case "third":
				if !errors.Is(err, unexpectedRef) {
					t.Fatal(err)
				}
			case "protected":
				if err == nil || !strings.Contains(err.Error(), "protected patch") {
					t.Fatal("didn't revalidate protected paths", err)
				}
			default:
				if err == nil {
					t.Fatal("accepted changed repair authorization")
				}
			}
			if gitOut(t, &x.bare, "rev-parse", x.branch) != want {
				t.Fatal("unsafe repair push")
			}
		})
	}
}
