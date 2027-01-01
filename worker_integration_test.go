package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Only the GitHub transport and the endpoint behind the runner dial are
// scripted. The worker still authenticates, sends the filtered archive,
// parses events and makes real guarded pushes to its private bare repo.
type localWorker struct {
	*Service
	*localGit
	review, ci               checkRun
	source, branch           string
	posts                    int
	answer                   func(int, string) string
	heads                    map[string]int // additional local PRs in the burst
	label                    string
	closed                   bool
	polls, pulls, deliveries int
	requests                 atomic.Int32
	frozenBase               string
	readTarget               func(string) string
	failCompletion           bool
	completion               string
	inferenceError           inferenceFailure
}

func newLocalWorker(t *testing.T, f *localGit) *localWorker {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("sandbox refuses root workers")
	}
	c, err := config([]byte(`workers: 1
timeout_seconds: 30
sandbox: {runner_socket: /control/runner.sock}
repos:
  org/r:
    installation: 1
    target: main
    live: true
    merge: true
    prerequisites: [{name: unit, app: 9}]
    candidate: [{name: integration, app: 9}]
`))
	must(t, err)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	must(t, err)
	s := &Service{Config: c, key: key, app: "42", secret: []byte("fixture-webhook-key"), testRemote: f.remote}
	x := &localWorker{Service: s, localGit: f, source: "fork/r", branch: "feature"}
	old := client
	client = &http.Client{Transport: transport(x.github)}
	t.Cleanup(func() { client = old })
	server := httptest.NewServer(http.HandlerFunc(x.agent))
	t.Cleanup(server.Close)
	s.runnerClient = &runnerClient{c, func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}
	return x
}

func (x *localWorker) agent(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" && r.URL.Path == "/health" && r.Header.Get("Doov-Policy") == x.runnerPolicy() {
		w.Header().Set("Doov-Policy", x.runnerPolicy())
		io.WriteString(w, "ready")
		return
	}
	n := int(x.requests.Add(1))
	dir := x.t.TempDir()
	prompt, err := extractArchive(r.Context(), r.Body, dir)
	model, role := x.Review, reviewer
	if x.answer != nil && strings.HasPrefix(prompt, instructions+writer) {
		model, role = x.Coding, writer
	}
	before, rest, _ := strings.Cut(prompt, "). Head: ")
	head, _, _ := strings.Cut(rest, ".\n")
	base := gitOut(x.t, &x.bare, "rev-parse", "refs/heads/main")
	if err != nil || r.Method != "POST" || r.Host != "runner" || r.URL.Path != "/run" ||
		r.Header.Get("Doov-Policy") != x.runnerPolicy() || r.Header.Get("Doov-Model") != model ||
		!strings.HasPrefix(prompt, instructions+role) || head != x.head && x.heads[head] == 0 || !strings.HasSuffix(before, "/base ("+base) {
		x.t.Error("wrong runner request", err)
		w.WriteHeader(400)
		return
	}
	if x.inferenceError != "" {
		w.Header().Set("Doov-Policy", x.runnerPolicy())
		w.Header().Set("Doov-Failure", string(x.inferenceError))
		http.Error(w, "private runner details", 500)
		return
	}
	if x.answer != nil {
		encoded, _ := json.Marshal(x.answer(n, prompt))
		w.Header().Set("Doov-Policy", x.runnerPolicy())
		io.WriteString(w, toolStep+strings.Replace(cleanReview, `"{\"Verdict\":\"OK\",\"Findings\":[],\"Resolved\":[]}"`, string(encoded), 1))
		return
	}
	for tree, want := range map[string]string{"src": "Value = 2", "base": "Value = 1"} {
		files, err := os.ReadDir(dir + "/" + tree)
		if err != nil || len(files) != 1 {
			x.t.Error("unexpected sandbox files", files, err)
			return
		}
		b, err := os.ReadFile(dir + "/" + tree + "/" + files[0].Name())
		if err != nil || !bytes.Contains(b, []byte(want)) {
			x.t.Error("wrong snapshot", tree, err)
			return
		}
	}
	w.Header().Set("Doov-Policy", x.runnerPolicy())
	io.WriteString(w, toolStep+cleanReview)
}

func (x *localWorker) github(r *http.Request) (*http.Response, error) {
	t := x.t
	reply := func(v any) (*http.Response, error) {
		b, err := json.Marshal(v)
		must(t, err)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b))}, nil
	}
	if r.URL.Host != "api.github.com" {
		t.Fatal("unexpected host")
	}
	if r.Method == "POST" && r.URL.Path == "/app/installations/1/access_tokens" {
		return reply(object{"token": "local-installation"})
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/repos/org/r")
	if !ok || r.Header.Get("Authorization") != "Bearer local-installation" {
		t.Fatal("wrong repository or authentication")
	}
	var body struct {
		checkRun
		Labels []string
		Output struct{ Summary string }
	}
	if r.Body != nil {
		defer r.Body.Close()
		must(t, json.NewDecoder(r.Body).Decode(&body))
	}
	switch {
	case r.Method == "GET" && path == "/collaborators/alice/permission":
		return reply(object{"permission": "maintain"})
	case r.Method == "GET" && path == "/pulls/1":
		x.pulls++
		state := "open"
		if x.closed {
			state = "closed"
		}
		side := func(repo, ref, gitRef string) object {
			return object{"repo": object{"full_name": repo}, "ref": ref, "sha": gitOut(t, &x.bare, "rev-parse", gitRef)}
		}
		base := side("org/r", "main", "refs/heads/main")
		if x.frozenBase != "" {
			base["sha"] = x.frozenBase
		}
		return reply(object{"number": 1, "state": state, "draft": false,
			"head": side(x.source, x.branch, "refs/pull/1/head"), "base": base})
	case r.Method == "GET" && path == "/git/ref/heads/main":
		tip := gitOut(t, &x.bare, "rev-parse", "refs/heads/main")
		if x.readTarget != nil {
			tip = x.readTarget(tip)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(targetRef("main", tip)))}, nil
	case r.Method == "POST" && path == "/check-runs":
		if body.Head != x.head || body.Status != "in_progress" || body.Name != "doov/review" || body.External == "" {
			t.Fatal("unexpected pending review", body)
		}
		x.posts++
		x.review = body.checkRun
		x.review.ID, x.review.App.ID = 100+int64(x.posts), 42
		return reply(x.review)
	case r.Method == "GET" && path == fmt.Sprintf("/check-runs/%d", x.review.ID):
		return reply(x.review)
	case r.Method == "PATCH" && path == fmt.Sprintf("/check-runs/%d", x.review.ID):
		if x.review.ID == 0 || body.Name != x.review.Name || body.Status != "completed" {
			t.Fatal("wrong review completion", body)
		}
		x.review.Status, x.review.Conclusion = body.Status, body.Conclusion
		x.completion = body.Output.Summary
		if x.failCompletion {
			return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return reply(x.review)
	case r.Method == "DELETE" && strings.HasPrefix(path, "/issues/1/labels/doov:"):
		if path == "/issues/1/labels/"+x.label {
			x.label = ""
		}
	case r.Method == "POST" && path == "/issues/1/labels":
		if len(body.Labels) != 1 || x.label != "" && x.label != body.Labels[0] {
			t.Fatal("incorrect label reconciliation", body.Labels, x.label)
		}
		x.label = body.Labels[0]
	case r.Method == "GET" && path == "/commits/"+x.head+"/check-runs":
		unit := checkRun{ID: 102, Head: x.head, Name: "unit", Status: "completed", Conclusion: "success"}
		unit.App.ID = 9
		return reply(object{"total_count": 2, "check_runs": []checkRun{x.review, unit}})
	case r.Method == "GET" && x.ci.Head != "" && path == "/commits/"+x.ci.Head+"/check-runs":
		x.polls++
		return reply(object{"total_count": 1, "check_runs": []checkRun{x.ci}})
	default:
		t.Fatalf("unexpected API call %s %s", r.Method, path)
	}
	return reply(object{})
}

func (x *localWorker) deliver(kind, action string) {
	t := x.t
	body := fmt.Sprintf(`{"action":%q,"number":1,"repository":{"full_name":"org/r"},"installation":{"id":1},"check_run":{"name":"integration"}}`, action)
	if kind == "issue_comment" {
		comment := action
		if action == "created" {
			comment = "/doov approve " + x.head
		}
		body = fmt.Sprintf(`{"action":"created","repository":{"full_name":"org/r"},"installation":{"id":1},
			"issue":{"number":1,"pull_request":{}},"sender":{"login":"alice","type":"User"},
			"comment":{"user":{"login":"alice","type":"User"},"body":%q}}`, comment)
	}
	req := httptest.NewRequest("POST", "/webhook", strings.NewReader(body))
	mac := hmac.New(sha256.New, x.secret)
	io.WriteString(mac, body)
	req.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
	x.deliveries++
	req.Header.Set("X-GitHub-Delivery", fmt.Sprintf("%s-%d", kind, x.deliveries))
	req.Header.Set("X-GitHub-Event", kind)
	w := httptest.NewRecorder()
	x.webhook(w, req)
	if w.Code != 202 {
		t.Fatal("webhook rejected", w.Code)
	}
}

// Drive the real claim and execution transactions until only delayed polls
// remain. No sleeps, lease edits, forged payloads or direct status changes.
func (x *localWorker) drain() {
	x.until("")
}

// Stop with a real claim just before the requested phase executes.
func (x *localWorker) until(kind string) Job {
	t := x.t
	t.Helper()
	for range 20 {
		j, err := x.take(t.Context())
		if errors.Is(err, pgx.ErrNoRows) && kind == "" {
			return Job{}
		}
		must(t, err)
		if j.Kind == kind {
			return j
		}
		if err := x.execute(t.Context(), j); err != nil {
			t.Fatalf("%s: %v", j.Kind, err)
		}
	}
	t.Fatal("queue did not settle")
	return Job{}
}

func (x *localWorker) startCI(h string) {
	if gitOut(x.t, &x.bare, "rev-parse", "refs/heads/doov/candidate-"+h) != h {
		x.t.Fatal("candidate ref mismatch")
	}
	x.ci = checkRun{ID: 103, Head: h, Name: "integration", Status: "in_progress"}
	x.ci.App.ID = 9
}

func (x *localWorker) advance() Job {
	x.ci.Status, x.ci.Conclusion = "completed", "success"
	x.deliver("check_run", "completed")
	return x.until("advance")
}

// Keep the transports and local Git guard executable on Go-only builders.
// The PostgreSQL test below owns the actual queue and authorization flow.
func TestLocalWorkerTransports(t *testing.T) {
	x := newLocalWorker(t, newLocalGit(t))
	ctx := t.Context()
	j := x.job()
	j.s, j.Policy = x.Service, x.Repos[j.Repo]
	var err error
	j.gh, err = x.login(ctx, j.Repo)
	must(t, err)
	must(t, j.fresh(j.Snapshot))
	w, err := j.checkout(j.Snapshot)
	must(t, err)
	defer w.close()
	diff := gitOut(t, w, "diff", x.base+"..."+x.head)
	prompt, err := w.prompt("review", j.Snapshot, nil, "[]", diff)
	must(t, err)
	text, usage, err := j.infer(w, false, prompt)
	must(t, err)
	var r Review
	must(t, decode(text, &r))
	must(t, r.validate(nil, nil))
	if r.Verdict != "OK" || len(usage) != 2 || x.requests.Load() != 1 {
		t.Fatal("incorrect review", r, usage)
	}
	run, err := j.gh.createReview(ctx, x.head, "fixture")
	must(t, err)
	must(t, j.complete(x.head, run.ID, "OK", text))
	must(t, j.gh.labels(ctx, 1, "OK"))
	if x.review.Conclusion != "success" || x.label != "doov:ok" {
		t.Fatal(x.review, x.label)
	}
	gitOut(t, w, "checkout", "-q", "--detach", x.base)
	gitOut(t, w, "merge", "-q", "--no-ff", "-m", "local fixture", x.head)
	h := gitOut(t, w, "rev-parse", "HEAD")
	must(t, w.push("doov/candidate-"+h, strings.Repeat("0", 40), h))
	x.startCI(h)
	for _, want := range []string{"wait", "pass"} {
		got, err := j.gh.gates(ctx, h, j.Candidate)
		must(t, err)
		if got != want {
			t.Fatal("candidate state", got)
		}
		x.ci.Status, x.ci.Conclusion = "completed", "success"
	}
	// An unexpected advertised old tip must veto even a fast-forward.
	if w.push("main", x.head, h) == nil || gitOut(t, &x.bare, "rev-parse", "main") != x.base {
		t.Fatal("pre-push accepted mismatched old tip")
	}
	must(t, w.push("main", x.base, h))
	j.Snapshot.Head = h
	must(t, j.cleanup())
	if gitOut(t, &x.bare, "rev-parse", "main") != h || gitOut(t, &x.bare, "for-each-ref", "refs/heads/doov") != "" {
		t.Fatal("local ref update or cleanup failed")
	}
}

func TestPostgresWorkerMerge(t *testing.T) {
	db := postgres(t)
	x := newLocalWorker(t, newLocalGit(t))
	x.db = db
	ctx := t.Context()
	must(t, x.bootstrap(ctx))
	start := time.Now()
	x.deliver("pull_request", "opened")
	x.drain()
	var h string
	must(t, db.QueryRow(ctx, `select sha from candidates where state='testing' and base=$1`, x.base).Scan(&h))
	var n int
	must(t, db.QueryRow(ctx, `select count(*) from runs where head=$1 and base=$2 and role='review'
		and result->'review'->>'Verdict'='OK' and jsonb_array_length(result->'usage')=2`, x.head, x.base).Scan(&n))
	if n != 1 || x.requests.Load() != 1 || x.review.Conclusion != "success" || x.label != "doov:ok" {
		t.Fatal("missing review or publication", n, x.review, x.label)
	}
	x.startCI(h)
	x.deliver("check_run", "completed")
	x.drain()
	if x.polls != 1 || gitOut(t, &x.bare, "rev-parse", "main") != x.base {
		t.Fatal("pending CI did not hold target")
	}
	x.ci.Status, x.ci.Conclusion = "completed", "success"
	x.deliver("check_run", "completed")
	x.drain()
	must(t, db.QueryRow(ctx, `select count(*) from prs,candidates where prs.status='merged' and candidates.state='merged' and sha=$1`, h).Scan(&n))
	if n != 1 || x.polls != 3 || gitOut(t, &x.bare, "rev-parse", "main") != h ||
		gitOut(t, &x.bare, "show", "-s", "--format=%P", h) != x.base+" "+x.head ||
		gitOut(t, &x.bare, "for-each-ref", "refs/heads/doov") != "" {
		t.Fatal("wrong advancement, gate recheck or cleanup", n, x.polls)
	}
	elapsed := time.Since(start)
	t.Logf("local Git: 1 PR merged, scripted CI, workers=%d batch=%d elapsed=%v %.2f merges/s",
		x.Workers, x.Repos["org/r"].Batch, elapsed, 1/elapsed.Seconds())
}

func TestPostgresProtectedBuild(t *testing.T)   { protectedWorker(t, false) }
func TestPostgresProtectedAdvance(t *testing.T) { protectedWorker(t, true) }

func protectedWorker(t *testing.T, existing bool) {
	db := postgres(t)
	f := newLocalGit(t)
	f.base = f.rename()
	f.ref("refs/heads/main", f.base)
	x := newLocalWorker(t, f)
	x.db = db
	ctx := t.Context()
	must(t, x.bootstrap(ctx))
	x.deliver("pull_request", "opened")
	if existing {
		// Simulate a candidate created before the guard was installed.
		j, err := x.take(ctx)
		must(t, err)
		if j.Kind != "sync" {
			t.Fatal(j.Kind)
		}
		must(t, x.execute(ctx, j))
		gitOut(t, &f.seed, "merge", "-q", "--no-ff", "-m", "old candidate", f.head)
		h := gitOut(t, &f.seed, "rev-parse", "HEAD")
		f.ref("refs/heads/doov/candidate-"+h, h)
		x.startCI(h)
		x.ci.Status, x.ci.Conclusion = "completed", "success"
		_, err = db.Exec(ctx, `insert into candidates(repo,target,base,sha,branch,members,state)
			values('org/r','main',$1,$2,$3,$4,'testing')`, f.base, h, "doov/candidate-"+h, []Snapshot{f.job().Snapshot})
		must(t, err)
	}
	x.drain()
	// Even a maintainer's head-only approval cannot accept a different tree.
	x.deliver("issue_comment", "created")
	x.drain()
	var status string
	must(t, db.QueryRow(ctx, `select status from prs where num=1`).Scan(&status))
	var total, failed int
	must(t, db.QueryRow(ctx, `select count(*), count(*) filter(where state='failed') from candidates`).Scan(&total, &failed))
	want := 0
	if existing {
		want = 1
	}
	if status != "investigate" || x.review.Conclusion != "failure" || x.label != "doov:human-needed" ||
		x.requests.Load() != 1 || total != want || failed != want || x.polls != want ||
		gitOut(t, &f.bare, "rev-parse", "main") != f.base || gitOut(t, &f.bare, "for-each-ref", "refs/heads/doov") != "" {
		t.Fatal("protected integration was not held", status, x.review, x.label, total, failed, x.polls)
	}
}

func TestPostgresDirectProtectedApproval(t *testing.T) {
	x := protectedApproval(t)
	must(t, x.execute(t.Context(), x.advance()))
	x.drain()
	if gitOut(t, &x.bare, "rev-parse", "main") != x.ci.Head || x.requests.Load() != 0 {
		t.Fatal("direct approval did not survive candidate revalidation")
	}
}

func TestPostgresProtectedRecheck(t *testing.T) {
	x := protectedApproval(t)
	j := x.advance()
	// An approval tied to another check cannot authorize the actual push.
	_, err := x.db.Exec(t.Context(), `update runs set result=result || '{"CheckID":99}' where role='maintainer'`)
	must(t, err)
	must(t, x.execute(t.Context(), j))
	x.drain()
	if x.review.Conclusion != "failure" || x.label != "doov:human-needed" ||
		gitOut(t, &x.bare, "rev-parse", "main") != x.base || gitOut(t, &x.bare, "for-each-ref", "refs/heads/doov") != "" {
		t.Fatal("advance failed to recheck the protected approval")
	}
}

func protectedApproval(t *testing.T) *localWorker {
	db := postgres(t)
	f := newLocalGit(t)
	f.head = f.rename()
	gitOut(t, &f.bare, "update-ref", "-d", "refs/pull/1/head")
	f.ref("refs/pull/1/head", f.head)
	x := newLocalWorker(t, f)
	x.db = db
	ctx := t.Context()
	must(t, x.bootstrap(ctx))
	x.deliver("pull_request", "opened")
	x.drain()
	if x.review.Conclusion != "failure" || x.label != "doov:human-needed" {
		t.Fatal("protected rename should require a maintainer")
	}
	x.deliver("issue_comment", "created")
	x.drain()
	var h string
	must(t, db.QueryRow(ctx, `select sha from candidates where state='testing'`).Scan(&h))
	x.startCI(h)
	if x.requests.Load() != 0 || x.review.Conclusion != "success" || gitOut(t, &f.bare, "rev-parse", "main") != f.base {
		t.Fatal("expected explicitly approved rename awaiting CI")
	}
	return x
}
