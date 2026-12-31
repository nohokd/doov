package main

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func prepared(t *testing.T) (*localWorker, Job, string) {
	t.Helper()
	db := postgres(t)
	x := newLocalWorker(t, newLocalGit(t))
	x.db = db
	must(t, x.bootstrap(t.Context()))
	x.deliver("pull_request", "opened")
	j := x.until("create")
	var h string
	must(t, db.QueryRow(t.Context(), `select sha from candidates where state='building' and base=$1`, x.base).Scan(&h))
	if gitOut(t, &x.bare, "for-each-ref", "refs/heads/doov") != "" {
		t.Fatal("candidate published before the write job")
	}
	return x, j, h
}

func readyToAdvance(t *testing.T) (*localWorker, Job) {
	t.Helper()
	x, create, h := prepared(t)
	must(t, x.execute(t.Context(), create))
	x.startCI(h)
	return x, x.advance()
}

func (x *localWorker) sql(q string, args ...any) {
	x.t.Helper()
	_, err := x.db.Exec(x.t.Context(), q, args...)
	must(x.t, err)
}

func (x *localWorker) checkState(pr, candidate, target string) {
	t := x.t
	t.Helper()
	var ok bool
	must(t, x.db.QueryRow(t.Context(), `select (select status from prs)=$1 and (select state from candidates)=$2`,
		pr, candidate).Scan(&ok))
	if !ok || gitOut(t, &x.bare, "rev-parse", "main") != target {
		t.Fatalf("expected PR %s, candidate %s, target %s", pr, candidate, target)
	}
}

// Discard process state. Only policy/credentials, the external fixtures and
// the isolated schema survive. Advance the lease clock instead of sleeping.
func (x *localWorker) restart(j Job) Job {
	t := x.t
	t.Helper()
	ctx := t.Context()
	db, err := pgxpool.NewWithConfig(ctx, x.db.Config())
	must(t, err)
	t.Cleanup(db.Close)
	x.Service = &Service{Config: x.Config, key: x.key, app: x.app, secret: x.secret, db: db, testRemote: x.remote}
	must(t, x.bootstrap(ctx))
	x.sql(`update jobs set lease=now()-interval '1 second' where id=$1 and state='running'`, j.ID)
	next, err := x.take(ctx)
	must(t, err)
	if next.ID != j.ID || next.Tries != j.Tries+1 || !errors.Is(x.execute(ctx, j), pgx.ErrNoRows) {
		t.Fatal("lost write or accepted old claim", j, next)
	}
	return next
}

func TestPostgresMergeRecovery(t *testing.T) {
	x, create, h := prepared(t)
	ctx := t.Context()
	// work.input gives the child a fixed PATH, so the shim calls real Git.
	// Reject the first create, then lose every successful push response and
	// the first read-back. Log even attempts that would be Git no-ops.
	dir := t.TempDir()
	must(t, os.WriteFile(dir+"/git", []byte(`#!/bin/sh
d=${0%/*}
if [ "$1" = push ]; then
  echo "$4" >> "$d/pushes"
  if [ ! -e "$d/rejected" ]; then touch "$d/rejected"; exit 1; fi
  git "$@" >/dev/null || exit 2
  if [ ! -e "$d/lost" ]; then touch "$d/lost" "$d/offline"; fi
  exit 1
fi
if [ "$1" = ls-remote ] && [ -e "$d/offline" ]; then rm "$d/offline"; exit 1; fi
exec git "$@"
`), 0700))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	err := x.execute(ctx, create)
	if err == nil || gitOut(t, &x.bare, "for-each-ref", "refs/heads/doov") != "" {
		t.Fatal("rejected push recorded as success")
	}
	must(t, x.retry(ctx, create, err))
	x.deliver("pull_request", "synchronize")
	if _, err = x.take(ctx); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("sync passed delayed create", err)
	}
	x.sql(`update jobs set due=now() where id=$1`, create.ID)
	create = x.until("create")
	if err = x.execute(ctx, create); err == nil || !strings.Contains(err.Error(), "ls-remote") {
		t.Fatal("lost response and read-back should leave an uncertain create", err)
	}
	x.checkState("OK", "building", x.base)
	x.startCI(h) // the original SHA was rebuilt and accepted
	create = x.restart(create)
	must(t, x.execute(ctx, create))
	x.checkState("OK", "testing", x.base)

	// Fail at COMMIT, after push, successful read-back and all final SQL.
	x.sql(`create function lose_commit() returns trigger language plpgsql as $$
		begin raise exception 'injected commit failure'; end $$;
		create constraint trigger lose_commit after update on jobs deferrable initially deferred
		for each row when (new.state='done' and new.tries=1 and new.kind in ('advance','cleanup'))
		execute function lose_commit()`)
	loseCommit := func(j Job) {
		t.Helper()
		err := x.execute(ctx, j)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Message != "injected commit failure" {
			t.Fatalf("%s did not reach COMMIT: %v", j.Kind, err)
		}
	}
	advance := x.advance()
	loseCommit(advance)
	x.checkState("OK", "testing", h)
	x.closed = true
	x.deliver("pull_request", "closed")
	pulls, polls := x.pulls, x.polls
	advance = x.restart(advance)
	must(t, x.execute(ctx, advance))
	// Conversely, a lost acknowledgement of a committed transaction must
	// not let the retry handler resurrect the completed claim.
	must(t, x.retry(ctx, advance, errors.New("lost commit acknowledgement")))
	x.checkState("merged", "merged", h)
	if x.pulls != pulls || x.polls != polls {
		t.Fatal("replayed preconditions after target already advanced")
	}
	cleanup := x.until("cleanup")
	loseCommit(cleanup)
	if gitOut(t, &x.bare, "for-each-ref", "refs/heads/doov") != "" {
		t.Fatal("cleanup did not delete candidate")
	}
	cleanup = x.restart(cleanup)
	must(t, x.execute(ctx, cleanup))
	x.drain()
	x.checkState("merged", "merged", h)
	var complete bool
	must(t, x.db.QueryRow(ctx, `select count(*)=3 and bool_and(state='done')
		from jobs where kind in ('create','advance','cleanup')`).Scan(&complete))
	if !complete {
		t.Fatal("missing, duplicate or unfinished writes")
	}
	ref := "refs/heads/doov/candidate-" + h
	pushes, err := os.ReadFile(dir + "/pushes")
	must(t, err)
	want := strings.Join([]string{h + ":" + ref, h + ":" + ref, h + ":refs/heads/main", ":" + ref, ""}, "\n")
	if string(pushes) != want || x.requests.Load() != 1 {
		t.Fatal("unexpected replay", string(pushes), x.requests.Load())
	}
}

func TestPostgresStaleCreate(t *testing.T) {
	x, j, _ := prepared(t)
	x.deliver("pull_request", "converted_to_draft")
	j = x.restart(j)
	must(t, x.execute(t.Context(), j))
	x.checkState("OK", "stale", x.base)
	if gitOut(t, &x.bare, "for-each-ref", "refs/heads/doov") != "" {
		t.Fatal("published candidate despite pending invalidation")
	}
}

func TestPostgresUnexpectedRef(t *testing.T) {
	for _, phase := range []string{"create", "candidate", "target", "cleanup"} {
		t.Run(phase, func(t *testing.T) {
			x, j, h := prepared(t)
			ctx := t.Context()
			ref, other := "refs/heads/doov/candidate-"+h, x.base
			pr, state, target := "OK", "building", x.base
			if phase != "create" {
				must(t, x.execute(ctx, j))
				x.startCI(h)
				j, state = x.advance(), "testing"
			}
			switch phase {
			case "target":
				// Even a descendant of the tested SHA isn't an exact receipt.
				ref = "refs/heads/main"
				other = gitOut(t, &x.bare, "commit-tree", h+"^{tree}", "-p", h, "-m", "another writer")
				target = other
			case "cleanup":
				must(t, x.execute(ctx, j))
				j = x.until("cleanup")
				pr, state, target = "merged", "merged", h
			}
			gitOut(t, &x.bare, "update-ref", ref, other)
			err := x.execute(ctx, j)
			if !errors.Is(err, unexpectedRef) || gitOut(t, &x.bare, "rev-parse", ref) != other {
				t.Fatal("unexpected tip overwritten or accepted", err)
			}
			must(t, x.retry(ctx, j, err))
			var dead bool
			must(t, x.db.QueryRow(ctx, `select state='dead' from jobs where id=$1`, j.ID).Scan(&dead))
			if !dead {
				t.Fatal("unexpected tip scheduled for retry")
			}
			x.checkState(pr, state, target)
			x.deliver("pull_request", "synchronize")
			_, err = x.take(ctx)
			if phase == "cleanup" {
				must(t, err)
			} else if !errors.Is(err, pgx.ErrNoRows) {
				t.Fatal("unresolved write failed to hold repository", err)
			}
		})
	}
}

func TestPostgresAdvanceGuards(t *testing.T) {
	for _, change := range []string{"draft", "head", "check", "gate", "generation", "policy"} {
		t.Run(change, func(t *testing.T) {
			x, j := readyToAdvance(t)
			ctx := t.Context()
			switch change {
			case "head":
				x.ref("refs/pull/1/head", x.edit("later", "updated head"))
				fallthrough
			case "draft":
				// Already ready again by the time the worker asks GitHub.
				x.deliver("pull_request", "converted_to_draft")
			case "check":
				x.review.ID++
			case "gate":
				x.ci.Status, x.ci.Conclusion = "in_progress", ""
			case "generation":
				x.sql(`update prs set generation=generation+1`)
			case "policy":
				x.Repos[j.Repo].Candidate[0].App++
			}
			err := x.execute(ctx, j)
			switch change {
			case "generation", "policy":
				if err == nil {
					t.Fatal("accepted changed authorization")
				}
				x.checkState("OK", "testing", x.base)
			case "gate":
				must(t, err)
				x.checkState("OK", "testing", x.base)
				must(t, x.execute(ctx, x.advance()))
				x.checkState("merged", "merged", x.ci.Head)
			default:
				must(t, err)
				x.checkState("OK", "stale", x.base)
			}
		})
	}
}
