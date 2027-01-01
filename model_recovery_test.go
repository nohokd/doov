package main

import (
	"errors"
	"strings"
	"testing"
)

func TestPostgresModelResync(t *testing.T) {
	for _, move := range []string{"checkout", "disagreement", "target during inference", "head during inference"} {
		t.Run(move, func(t *testing.T) {
			ctx := t.Context()
			f := newLocalGit(t)
			x := prWorker(t, f)
			x.frozenBase = f.base
			gitOut(t, &f.seed, "checkout", "-q", "--detach", f.base)
			b := f.edit("another-pr", "target B")
			c := f.edit("another-pr", "target C")
			gitOut(t, &f.seed, "checkout", "-q", "--detach", f.head)
			newHead := f.edit("head-update", "new head")
			x.answer = func(_ int, prompt string) string {
				if !strings.Contains(prompt, "/base ("+b+")") {
					t.Error("runner did not review target B")
				}
				if move == "target during inference" {
					f.ref("refs/heads/main", c)
				}
				if move == "head during inference" {
					f.ref("refs/pull/1/head", newHead)
				}
				return `{"Verdict":"OK","Findings":[],"Resolved":[]}`
			}
			if strings.HasSuffix(move, "during inference") {
				// The first sync already needs to ignore the stale pulls.base.
				f.ref("refs/heads/main", b)
			}
			j := x.until("review")
			if move == "checkout" || move == "disagreement" {
				x.readTarget = func(string) string {
					f.ref("refs/heads/main", b) // fetch sees B after the resolver returned A
					if move == "checkout" {
						x.readTarget = nil
					}
					return f.base
				}
			}
			err := x.execute(ctx, j)
			if move == "disagreement" {
				if !errors.Is(err, stale) {
					t.Fatal("unconfirmed drift should keep a retry", err)
				}
				must(t, x.retry(ctx, j, err))
				x.sql(`update jobs set due=now() where id=$1`, j.ID)
				x.readTarget = nil
				j = x.until("review")
				err = x.execute(ctx, j)
			}
			must(t, err)
			var runs int
			must(t, x.db.QueryRow(ctx, `select count(*) from runs`).Scan(&runs))
			if runs != 0 || x.review.Status != "in_progress" {
				t.Fatal("stale attempt published a result", runs, x.review)
			}
			end := x.until("model-end")
			must(t, x.execute(ctx, end))
			if move == "checkout" || move == "disagreement" {
				must(t, x.execute(ctx, x.until("review")))
				must(t, x.db.QueryRow(ctx, `select count(*) from runs where role='review' and base=$1`, b).Scan(&runs))
				if runs != 1 || x.review.Conclusion != "success" || x.requests.Load() != 1 {
					t.Fatal("did not review B", runs, x.review, x.requests.Load())
				}
			} else {
				head, base := f.head, c
				if move == "head during inference" {
					head, base = newHead, b
				}
				var ready bool
				must(t, x.db.QueryRow(ctx, `select status='review' and snapshot->>'Head'=$1 and snapshot->>'Base'=$2
					and exists(select from jobs where kind='pending' and state='waiting') from prs`, head, base).Scan(&ready))
				if !ready || x.review.Conclusion != "failure" || x.requests.Load() != 1 {
					t.Fatal("did not resync changed snapshot", ready, x.review)
				}
			}
		})
	}
}

func TestPostgresModelExhaustion(t *testing.T) {
	for _, mode := range []string{"inference", "expired", "new generation", "successful check"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			x := prWorker(t, newLocalGit(t))
			j := x.until("review")
			check := x.review.ID
			if mode == "inference" {
				x.inferenceError = providerRateLimit
				for attempt := 1; attempt <= 3; attempt++ {
					err := x.execute(ctx, j)
					if err != providerRateLimit || j.Tries != attempt {
						t.Fatal("wrong inference retry", err, j.Tries)
					}
					must(t, x.retry(ctx, j, err))
					if attempt < 3 {
						x.sql(`update jobs set due=now() where id=$1`, j.ID)
						j = x.until("review")
					}
				}
				must(t, x.retry(ctx, j, providerRateLimit)) // duplicate bookkeeping
			} else {
				if mode == "new generation" {
					x.deliver("issue_comment", "/doov retry")
				}
				x.sql(`update jobs set tries=3,lease=now()-interval '1 second' where id=$1`, j.ID)
			}
			if mode == "new generation" {
				// The pending-check hold still protects the replacement.
				pending := x.until("pending")
				must(t, x.execute(ctx, pending))
			}
			if mode == "successful check" {
				// GitHub accepted success before the model's DB commit.
				x.review.Status, x.review.Conclusion = "completed", "success"
			}
			end := x.until("model-end")
			if mode == "inference" {
				x.failCompletion = true
				err := x.execute(ctx, end)
				if err == nil || x.review.Conclusion != "failure" {
					t.Fatal("expected GitHub to lose completion acknowledgement", err)
				}
				must(t, x.retry(ctx, end, err))
				// Even a finalizer past the ordinary job budget must remain runnable.
				x.sql(`update jobs set tries=3,due=now() where id=$1`, end.ID)
				end = x.until("model-end")
				err = x.execute(ctx, end)
				if err == nil {
					t.Fatal("expected another transient completion failure")
				}
				must(t, x.retry(ctx, end, err))
				x.sql(`update jobs set due=now() where id=$1`, end.ID)
				end = x.until("model-end")
				x.failCompletion = false
			}
			must(t, x.execute(ctx, end))
			var status string
			var escalations, dead int
			must(t, x.db.QueryRow(ctx, `select status,(select count(*) from runs where role='escalation'),
				(select count(*) from jobs where state='dead' and kind='review') from prs`).Scan(&status, &escalations, &dead))
			if mode == "new generation" {
				if status != "review" || escalations != 0 || x.review.ID == check || x.review.Status != "in_progress" {
					t.Fatal("old finalizer affected new generation", status, escalations, x.review)
				}
				return
			}
			if status != "HUMAN_NEEDED" || escalations != 1 || dead != 1 || x.review.ID != check || x.posts != 1 {
				t.Fatal("wrong terminal state", status, escalations, dead, x.review, x.posts)
			}
			if mode == "successful check" {
				if x.review.Conclusion != "success" || x.completion != "" {
					t.Fatal("successful check was rewritten", x.review)
				}
				return
			}
			want, requests := "lease expired", int32(0)
			if mode == "inference" {
				want, requests = providerRateLimit.Error(), 3
			}
			if x.review.Conclusion != "failure" || x.requests.Load() != requests ||
				!strings.Contains(x.completion, want) || !strings.Contains(x.completion, "/doov retry") ||
				strings.Contains(x.completion, "private runner details") {
				t.Fatal("wrong completion", x.review, x.completion, x.requests.Load())
			}
		})
	}
}
