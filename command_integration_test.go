package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestCommandWebhookWorker(t *testing.T) {
	for _, tc := range []struct {
		name, comment, before, after, skip, reason string
		change                                     string
		untracked, rejected, replay                bool
		response                                   int
	}{
		{name: "approve", comment: "/doov approve", before: "HUMAN_NEEDED", after: "OK"},
		{name: "explicit", comment: "/doov approve " + head, before: "HUMAN_NEEDED", after: "OK"},
		{name: "retry", comment: "/doov retry", before: "investigate", after: "review"},
		{name: "hotfix", comment: "/doov hotfix", before: "OK", after: "OK"},
		{name: "candidate", comment: "/doov break-glass candidate incident 123", before: "OK", after: "OK", skip: "candidate", reason: "incident 123", replay: true},
		{name: "prerequisites", comment: "/doov break-glass prerequisites incident 321", before: "OK", after: "OK", skip: "prerequisites", reason: "incident 321"},
		{name: "new_pr", comment: "/doov retry", untracked: true, after: "review"},
		{name: "new_pr_target_moves", comment: "/doov retry", untracked: true, change: "base"},
		{name: "new_pr_head", comment: "/doov retry", untracked: true, change: "head"},
		{name: "new_pr_lookup_failure", comment: "/doov retry", untracked: true, change: "lookup", rejected: true, replay: true, response: 503},
		{name: "new_pr_tracked_later", comment: "/doov retry", untracked: true, change: "track", after: "investigate"},
		{name: "head", comment: "/doov hotfix", before: "OK", change: "head", after: "OK"},
		{name: "base", comment: "/doov approve " + head, before: "HUMAN_NEEDED", change: "base", after: "HUMAN_NEEDED"},
		{name: "retry_after_base_move", comment: "/doov retry", before: "investigate", change: "retry", after: "investigate"},
		{name: "generation", comment: "/doov break-glass candidate incident", before: "OK", change: "generation", after: "OK"},
		{name: "check", comment: "/doov approve", before: "HUMAN_NEEDED", change: "check", after: "HUMAN_NEEDED"},
		{name: "remote_check", comment: "/doov break-glass candidate incident", before: "OK", change: "remote_check", after: "OK"},
		{name: "write_permission", comment: "/doov approve", before: "HUMAN_NEEDED", change: "permission", after: "HUMAN_NEEDED"},
		{name: "bot", comment: "/doov hotfix", before: "OK", change: "bot", rejected: true, after: "OK", response: 204},
		{name: "short_sha", comment: "/doov retry " + head[:7], before: "investigate", rejected: true, after: "investigate", response: 204},
		{name: "bad_sha", comment: "/doov break-glass " + head[:39] + "g candidate incident", before: "OK", rejected: true, after: "OK", response: 204},
		{name: "wrong_sha", comment: "/doov approve " + base, before: "HUMAN_NEEDED", rejected: true, after: "HUMAN_NEEDED"},
		{name: "empty_reason", comment: "/doov break-glass candidate", before: "OK", rejected: true, after: "OK", response: 204},
		{name: "disabled_gate", comment: "/doov break-glass prerequisites incident", before: "OK", change: "disable", rejected: true, after: "OK"},
		{name: "unreviewed", comment: "/doov approve", untracked: true, rejected: true},
		{name: "no_approval_yet", comment: "/doov break-glass candidate incident", before: "review", rejected: true, after: "review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := postgres(t)
			ctx := t.Context()
			_, err := db.Exec(ctx, schema)
			must(t, err)
			const repo = "org/project"
			const n = 7
			key, err := rsa.GenerateKey(rand.Reader, 2048)
			must(t, err)
			s := &Service{db: db, app: "42", key: key, secret: []byte("command-fixture"),
				Config: Config{Workers: 1, ReviewWorkers: 1, RepairWorkers: 1, Timeout: 30,
					Repos: map[string]Policy{repo: {Installation: 1, Target: "main", Live: true, AllowSkip: []string{"candidate", "prerequisites"}}}}}
			if tc.change == "disable" {
				p := s.Repos[repo]
				p.AllowSkip = []string{"candidate"}
				s.Repos[repo] = p
			}
			snap := Snapshot{n, head, base, "feature", "main", repo, true}
			remote := snap
			reportedBase := base
			if tc.name == "new_pr" {
				reportedBase = head // Binding must use the target ref even on the first lookup.
			}
			currentCheck := int64(42)
			seed := func(status string) {
				_, err := db.Exec(ctx, "insert into repos values($1) on conflict do nothing", repo)
				must(t, err)
				_, err = db.Exec(ctx, `insert into prs(repo,num,snapshot,status,generation,check_id,cycles)
					values($1,$2,$3,$4,1,42,3)`, repo, n, snap, status)
				must(t, err)
			}
			if !tc.untracked {
				seed(tc.before)
				_, err = db.Exec(ctx, "select setval('jobs_id_seq',1)")
				must(t, err)
			}
			calls, pulls, patches := 0, 0, 0
			failLookup := tc.change == "lookup"
			old := client
			t.Cleanup(func() { client = old })
			client = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
				calls++
				conclusion := "success"
				if tc.before == "HUMAN_NEEDED" {
					conclusion = "failure"
				}
				review := func(id int64, conclusion string) object {
					return object{"id": id, "name": "doov/review", "status": "completed",
						"conclusion": conclusion, "app": object{"id": 42}, "head_sha": head}
				}
				reply := func(value any) (*http.Response, error) {
					body, err := json.Marshal(value)
					must(t, err)
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
				}
				switch r.Method + " " + r.URL.Path {
				case "POST /app/installations/1/access_tokens":
					return reply(object{"token": "fixture"})
				case "GET /repos/" + repo + "/pulls/7":
					pulls++
					if failLookup {
						return nil, errors.New("fixture PR lookup failed")
					}
					return reply(object{"number": n, "state": "open", "draft": false,
						"head": object{"sha": remote.Head, "ref": remote.Branch, "repo": object{"full_name": remote.Source}},
						"base": object{"sha": reportedBase, "ref": remote.Target, "repo": object{"full_name": repo}}})
				case "GET /repos/" + repo + "/git/ref/heads/main":
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(targetRef("main", remote.Base)))}, nil
				case "GET /repos/" + repo + "/collaborators/alice/permission":
					permission := "maintain"
					if tc.change == "permission" {
						permission = "write"
					}
					return reply(object{"permission": permission})
				case "GET /repos/" + repo + "/commits/" + head + "/check-runs":
					return reply(object{"total_count": 1, "check_runs": []object{review(currentCheck, conclusion)}})
				case "PATCH /repos/" + repo + "/check-runs/42":
					patches++
					var update checkRun
					must(t, json.NewDecoder(r.Body).Decode(&update))
					if update.Conclusion != "success" {
						t.Fatal(update)
					}
					return reply(review(42, update.Conclusion))
				default:
					t.Fatalf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
					return nil, nil
				}
			})}

			sender := "User"
			if tc.change == "bot" {
				sender = "Bot"
			}
			body := fmt.Sprintf(`{"action":"created","repository":{"full_name":%q},"installation":{"id":1},
				"issue":{"number":7,"pull_request":{}},"sender":{"login":"alice","type":%q},
				"comment":{"id":123,"user":{"login":"alice","type":%q},"body":%q}}`, repo, sender, sender, tc.comment)
			deliver := func(id, body string, status int) {
				r := httptest.NewRequest("POST", "/webhook", strings.NewReader(body))
				mac := hmac.New(sha256.New, s.secret)
				mac.Write([]byte(body))
				r.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
				r.Header.Set("X-GitHub-Event", "issue_comment")
				r.Header.Set("X-GitHub-Delivery", id)
				w := httptest.NewRecorder()
				s.webhook(w, r)
				if w.Code != status {
					t.Fatalf("webhook status %d, want %d", w.Code, status)
				}
			}
			status := tc.response
			if status == 0 {
				status = 202
			}
			deliver("original", body, status)
			if !tc.untracked && calls != 0 || tc.untracked && strings.HasPrefix(tc.comment, "/doov retry") && pulls != 1 {
				t.Fatalf("ingestion made %d API calls and %d PR reads", calls, pulls)
			}

			if tc.rejected {
				_, err := s.take(ctx)
				if !errors.Is(err, pgx.ErrNoRows) {
					t.Fatalf("unexpected queued command: %v", err)
				}
			} else {
				j, err := s.take(ctx)
				must(t, err)
				var pinned Payload
				must(t, db.QueryRow(ctx, "select payload from jobs where id=$1", j.ID).Scan(&pinned))
				if j.Kind != "command" || pinned.Snapshot != snap || pinned.Command.Head != head ||
					tc.untracked && pinned.CommandReview != nil ||
					!tc.untracked && (pinned.CommandReview == nil || *pinned.CommandReview != (commandReview{1, 42})) {
					t.Fatal("unexpected command binding", j, pinned)
				}
				switch tc.change {
				case "head":
					remote.Head = base
				case "base":
					remote.Base = head
				case "check", "generation":
					query := "update prs set check_id=43"
					if tc.change == "generation" {
						// Deliberately lower than the job ID: the old
						// job-ID ordering guard alone would let it act.
						query = "update prs set generation=0"
					}
					_, err := db.Exec(ctx, query)
					must(t, err)
				case "remote_check":
					currentCheck = 43
				case "track":
					seed(tc.after)
				case "retry":
					failLookup = true
					err := s.execute(ctx, j)
					if err == nil {
						t.Fatal("expected a transient failure")
					}
					must(t, s.retry(ctx, j, err))
					_, err = db.Exec(ctx, "update jobs set due=now() where id=$1", j.ID)
					must(t, err)
					remote.Base, failLookup = head, false
					j, err = s.take(ctx)
					must(t, err)
				}
				must(t, s.execute(ctx, j))
			}

			applied := !tc.rejected && tc.change == ""
			var count int
			must(t, db.QueryRow(ctx, "select count(*) from runs where role='maintainer'").Scan(&count))
			if applied {
				action := strings.Fields(tc.comment)[1]
				var audit struct {
					Command
					commandReview
				}
				var auditHead, auditBase string
				must(t, db.QueryRow(ctx, "select head,base,result from runs where role='maintainer'").Scan(&auditHead, &auditBase, &audit))
				review := commandReview{1, 42}
				if tc.untracked {
					review = commandReview{}
				}
				if count != 1 || auditHead != head || auditBase != base ||
					audit.Command != (Command{"alice", action, head, tc.skip, tc.reason}) || audit.commandReview != review ||
					(action == "approve") != (patches == 1) {
					t.Fatal("unexpected audit", count, auditHead, auditBase, audit, patches)
				}
			} else if count != 0 || patches != 0 {
				t.Fatal("rejected command acted", count, patches)
			}
			if tc.after != "" {
				var status, skip string
				var hot bool
				var saved Snapshot
				var cycles int
				must(t, db.QueryRow(ctx, "select snapshot,status,hot,skip_gate,cycles from prs").Scan(&saved, &status, &hot, &skip, &cycles))
				wantHot := applied && (strings.HasPrefix(tc.comment, "/doov hotfix") || tc.skip != "")
				if saved != snap || status != tc.after || hot != wantHot || skip != tc.skip || tc.after == "review" && applied && cycles != 0 {
					t.Fatal("unexpected PR state", saved, status, hot, skip, cycles)
				}
			} else {
				must(t, db.QueryRow(ctx, "select count(*) from prs").Scan(&count))
				if count != 0 {
					t.Fatal("rejected command started tracking the PR")
				}
			}

			if tc.replay {
				_, err := db.Exec(ctx, "update prs set generation=generation+1, hot=false, skip_gate=''")
				must(t, err)
				failLookup, remote.Head = false, base
				callsBefore := calls
				deliver("original", body, 202)
				deliver("different-header", body, 202)
				deliver("different-body-and-header", body+"\n", 202)
				var waiting int
				must(t, db.QueryRow(ctx, "select count(*) from jobs where kind='command' and state<>'done'").Scan(&waiting))
				if waiting != 0 || calls != callsBefore {
					t.Fatal("replay rebound the command", waiting, calls-callsBefore)
				}
			}
		})
	}
}
