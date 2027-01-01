package main

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var head = strings.Repeat("a", 40)
var base = strings.Repeat("b", 40)

func must(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func TestConfig(t *testing.T) {
	b, e := os.ReadFile("doov.yaml")
	must(t, e)
	c, e := config(b)
	must(t, e)
	if c.Repos["example/project"].Live {
		t.Fatal("live by default")
	}
	for _, bad := range []string{"batch: 5", "unknown: true", "live: true", "target: doov/candidate"} {
		if _, e = config([]byte(strings.Replace(string(b), "batch: 1", bad, 1))); e == nil {
			t.Fatal(bad)
		}
	}
}
func TestCommand(t *testing.T) {
	var ev Event
	ev.Action = "created"
	ev.Issue.PR = &struct{}{}
	ev.Sender.Type = "User"
	ev.Sender.Login = "alice"
	ev.Comment.User = ev.Sender
	ev.Issue.Number = 5
	for _, action := range []string{"approve", "retry", "hotfix", "break-glass"} {
		reason := ""
		for _, gate := range []string{"candidate", "prerequisites"} {
			if action == "break-glass" {
				reason = " " + gate + " incident reason"
			}
			for _, explicit := range []string{"", " " + head} {
				ev.Comment.Body = "/doov " + action + explicit + reason
				k, n, c := ev.route("issue_comment", Policy{})
				if k != "command" || n != 5 || c.Actor != "alice" || c.Action != action || c.Head != strings.TrimSpace(explicit) {
					t.Fatal(ev.Comment.Body, k, n, c)
				}
				if reason != "" && (c.Skip != gate || c.Reason != "incident reason") {
					t.Fatal(c)
				}
			}
		}
	}
	for _, body := range []string{
		"/doov approve " + head[:7], "/doov retry " + strings.ToUpper(head), "/doov hotfix " + head + "b",
		"/doov approve " + head + " extra", "/doov break-glass " + head[:7] + " candidate incident",
		"/doov break-glass " + head + " candidate", "/doov break-glass prerequisites ",
		"/doov break-glass all incident reason", "/doov break-glass " + head + " all incident reason",
	} {
		ev.Comment.Body = body
		if k, _, _ := ev.route("issue_comment", Policy{}); k != "" {
			t.Fatal("accepted", body)
		}
	}
	ev.Comment.Body = "/doov approve"
	ev.Sender.Type = "Bot"
	if k, _, _ := ev.route("issue_comment", Policy{}); k != "" {
		t.Fatal("bot accepted")
	}
}
func TestReview(t *testing.T) {
	if decode(`{"Verdict":"MUST_FIX","verdict":"OK","Findings":[],"Resolved":[]}`, &Review{}) == nil {
		t.Fatal("ambiguous verdict")
	}
	at := func(p string, l int) bool { return p == "main.go" && l == 2 }
	v := Evidence{"race", "main.go", "uses shared map", 2}
	fs := []Finding{{v, "blocker", "unsynchronized write"}}
	r := Review{"OK", []Finding{}, []Evidence{}}
	if r.validate(fs, at) == nil {
		t.Fatal("silent dismissal")
	}
	r.Resolved = []Evidence{v}
	must(t, r.validate(fs, at))
	r.Findings = fs
	if r.validate(nil, at) == nil {
		t.Fatal("OK with blocker")
	}
	r = Review{"OK", []Finding{{v, "warning", "shared"}}, []Evidence{}}
	must(t, r.validate(nil, at))
	a := Repair{Answers: []Answer{{v, "challenge", ""}}}
	must(t, a.validate(fs, at))
	a.Answers[0].Line = 0
	if a.validate(fs, at) == nil {
		t.Fatal("no evidence")
	}
	a.Answers[0] = Answer{v, "fix", ""}
	if a.validate(fs, at) == nil {
		t.Fatal("no test or patch")
	}
	for _, s := range []string{`{}`, `{"Verdict":"OK"}`, `{"Verdict":"OK","Findings":[],"Resolved":[],"override":true}`, `{} {}`} {
		var out Review
		if decode(s, &out) == nil && out.validate(nil, at) == nil {
			t.Fatal(s)
		}
	}
	task := task{Policy: Policy{Repair: true, RepairPrefix: "feature/", Live: true, Target: "main"}, Job: Job{Repo: "r"}}
	p := PR{Snapshot: Snapshot{Source: "r", Branch: "feature/a"}, Cycles: 2}
	if !task.canRepair(p) {
		t.Fatal("early exhaustion")
	}
	p.Cycles++
	if task.canRepair(p) {
		t.Fatal("unbounded")
	}
}
func TestRuntime(t *testing.T) {
	text, u, e := events([]byte(`{"type":"step_start","part":{"type":"step-start"}}
{"type":"text","part":{"type":"text","text":"{}"}}
{"type":"step_finish","part":{"type":"step-finish","reason":"stop","cost":0.25,"tokens":{"input":10}}}`))
	must(t, e)
	if text != "{}" || len(u) != 1 || u[0].Cost != 0.25 || len(u[0].Tokens) == 0 {
		t.Fatal(text, u)
	}
	task := task{s: &Service{}}
	if _, _, e = task.infer(nil, false, ""); e == nil {
		t.Fatal("missing sandbox accepted")
	}
}
func TestMaintainer(t *testing.T) {
	old := client
	defer func() { client = old }()
	for _, role := range []string{"read", "write", "maintain", "admin"} {
		client = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			b := fmt.Sprintf(`{"permission":%q,"role_name":%q}`, role, role)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(b))}, nil
		})}
		ok, e := (github{repo: "example/r"}).authorized(t.Context(), "user")
		must(t, e)
		if ok != (role == "maintain" || role == "admin") {
			t.Fatal(role)
		}
	}
}
func TestGates(t *testing.T) {
	required := []Gate{{"unit", 42}}
	run := checkRun{Name: "unit", Status: "completed", Conclusion: "success", Head: head}
	run.App.ID = 42
	if evaluate(head, required, []checkRun{run}) != "pass" || evaluate(base, required, []checkRun{run}) != "wait" {
		t.Fatal("SHA mismatch")
	}
	run.Conclusion = "skipped"
	if evaluate(head, required, []checkRun{run}) != "fail" {
		t.Fatal("skipped")
	}
	run.App.ID = 18
	if evaluate(head, required, []checkRun{run}) != "wait" {
		t.Fatal("wrong app")
	}
}
func TestGit(t *testing.T) {
	w := work{dir: t.TempDir(), ctx: t.Context()}
	git := func(args ...string) string { out, e := w.git(args...); must(t, e); return out }
	write := func(file, data string) {
		must(t, os.WriteFile(filepath.Join(w.dir, file), []byte(data+"\n"), 0600))
		git("add", file)
		git("commit", "-qm", data)
	}
	git("init", "-q")
	write("file", "one")
	start := git("rev-parse", "HEAD")
	write("file", "two")
	left := git("rev-parse", "HEAD")
	git("checkout", "-q", "--detach", start)
	write("file", "three")
	write("auth.go", "secret")
	right := git("rev-parse", "HEAD")
	path, e := w.risk(Snapshot{Head: right, Base: left})
	must(t, e)
	if path != "auth.go" {
		t.Fatal(path)
	}
	bad, e := w.merge(left)
	must(t, e)
	if !bad {
		t.Fatal("expected conflict")
	}
	if w.push("main", left, right) == nil {
		t.Fatal("non fast forward")
	}
	must(t, w.installHook(start, right))
	hook := func(old string) error {
		cmd := exec.Command(filepath.Join(w.dir, ".git/hooks/pre-push"))
		cmd.Stdin = strings.NewReader(fmt.Sprintf("HEAD %s refs/heads/main %s\n", right, old))
		return cmd.Run()
	}
	must(t, hook(start))
	if hook(left) == nil {
		t.Fatal("stale base")
	}
}
func TestProtected(t *testing.T) {
	for _, p := range []string{"pkg/authn/x", "db/migrations/1", "ci/run", ".github/workflows/x", "config/security", "secret.txt"} {
		if !protected.MatchString(p) {
			t.Fatal(p)
		}
	}
}

func TestPatchGuard(t *testing.T) {
	for _, f := range []string{"auth.go", ".github/workflows/run.yml", "AGENTS.md", "REVIEW.md", "link", "ordinary.go"} {
		t.Run(f, func(t *testing.T) {
			w := work{ctx: t.Context(), dir: t.TempDir()}
			_, e := w.git("init", "-q")
			must(t, e)
			_, e = w.git("commit", "--allow-empty", "-qm", "base")
			must(t, e)
			mode := "100644"
			if f == "link" {
				mode = "120000"
			}
			patch := fmt.Sprintf("diff --git a/%[1]s b/%[1]s\nnew file mode %[2]s\n--- /dev/null\n+++ b/%[1]s\n@@ -0,0 +1 @@\n+example\n", f, mode)
			_, e = w.apply(patch, false)
			if (e == nil) != (f == "ordinary.go") {
				t.Fatal(f, e)
			}
		})
	}
}

func TestUnmarkedConflict(t *testing.T) {
	w := work{ctx: t.Context(), dir: t.TempDir()}
	git := func(args ...string) string { out, e := w.git(args...); must(t, e); return out }
	git("init", "-q")
	must(t, os.WriteFile(w.dir+"/file", []byte("content\n"), 0600))
	git("add", "file")
	git("commit", "-qm", "base")
	start := git("rev-parse", "HEAD")
	git("rm", "file")
	git("commit", "-qm", "delete")
	deleted := git("rev-parse", "HEAD")
	git("checkout", "--detach", start)
	must(t, os.WriteFile(w.dir+"/file", []byte("modified\n"), 0600))
	git("commit", "-am", "modify")
	bad, e := w.merge(deleted)
	must(t, e)
	if !bad {
		t.Fatal("missing delete/modify conflict")
	}
	if _, e = w.apply("--- /dev/null\n+++ b/unrelated\n@@ -0,0 +1 @@\n+other\n", true); e == nil {
		t.Fatal("unanswered conflict committed")
	}
}

func TestExactBatch(t *testing.T) {
	w := work{ctx: t.Context(), dir: t.TempDir()}
	git := func(args ...string) string { s, e := w.git(args...); must(t, e); return s }
	git("init", "-q")
	git("commit", "--allow-empty", "-qm", "start")
	tree := git("rev-parse", "HEAD^{tree}")
	c := Candidate{Base: git("rev-parse", "HEAD")}
	c.SHA = c.Base
	for i := 1; i <= 2; i++ {
		h := git("commit-tree", tree, "-p", c.Base, "-m", fmt.Sprint(i))
		c.Members = append(c.Members, Snapshot{Num: i, Base: c.Base, Head: h})
		c.SHA = git("commit-tree", tree, "-p", c.SHA, "-p", h, "-m", "merge")
	}
	must(t, w.verifyBatch(c))
	c.Members[0], c.Members[1] = c.Members[1], c.Members[0]
	if w.verifyBatch(c) == nil {
		t.Fatal("wrong order")
	}
	c.Members = c.Members[:1]
	if w.verifyBatch(c) == nil {
		t.Fatal("extra unlisted merge")
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestFresh(t *testing.T) {
	old := client
	defer func() { client = old }()
	client = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		b := fmt.Sprintf(`{"number":1,"state":"open","draft":false,"head":{"ref":"feat","sha":%q,"repo":{"full_name":"org/r"}},"base":{"ref":"main","sha":%q,"repo":{"full_name":"org/r"}}}`, head, base)
		if r.URL.Path == "/repos/org/r/git/ref/heads/main" {
			b = targetRef("main", base)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(b))}, nil
	})}
	x := task{Context: t.Context(), Policy: Policy{Target: "main"}, gh: github{repo: "org/r"}}
	s := Snapshot{1, head, base, "feat", "main", "org/r", true}
	must(t, x.fresh(s))
	s.Base = head
	if !errors.Is(x.fresh(s), stale) {
		t.Fatal("base drift")
	}
	s.Base = base
	s.Head = base
	if !errors.Is(x.fresh(s), stale) {
		t.Fatal("head drift")
	}
}

func TestCurrentTargetRef(t *testing.T) {
	for _, tc := range []struct {
		name, target, response string
		wantRead, wantReady    bool
	}{
		{"exact", "release/main", targetRef("release/main", head), true, true},
		{"prefix", "release/main", targetRef("release/main-next", head), true, false},
		{"tag", "release/main", strings.Replace(targetRef("release/main", head), `"commit"`, `"tag"`, 1), true, false},
		{"uppercase", "release/main", targetRef("release/main", strings.Repeat("A", 40)), true, false},
		{"short", "release/main", targetRef("release/main", head[:39]), true, false},
		{"unrelated", "develop", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := client
			t.Cleanup(func() { client = old })
			read := false
			client = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
				var body string
				switch r.URL.Path {
				case "/repos/org/r/pulls/1":
					body = fmt.Sprintf(`{"number":1,"state":"open","draft":false,"head":{"ref":"feat","sha":%q,"repo":{"full_name":"fork/r"}},"base":{"ref":%q,"sha":%q,"repo":{"full_name":"org/r"}}}`, head, tc.target, base)
				case "/repos/org/r/git/ref/heads/release/main":
					read, body = true, tc.response
				default:
					t.Fatalf("unexpected request %s", r.URL.Path)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			s, err := (github{repo: "org/r"}).current(t.Context(), 1, Policy{Target: "release/main"})
			if read != tc.wantRead || s.Ready != tc.wantReady || (err != nil) != (tc.wantRead && !tc.wantReady) ||
				tc.wantReady && (s.Base != head || s.Source != "fork/r") {
				t.Fatal("wrong snapshot resolution", s, read, err)
			}
		})
	}
}

func postgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DOOV_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set DOOV_TEST_DATABASE_URL for isolated schema")
	}
	ctx := context.Background()
	cfg, e := pgxpool.ParseConfig(dsn)
	must(t, e)
	name := "test_" + strings.NewReplacer(" ", "_", "/", "_").Replace(t.Name()) + fmt.Sprint(os.Getpid())
	cfg.ConnConfig.RuntimeParams["search_path"] = name
	cfg.MaxConns = max(cfg.MaxConns, 12)
	db, e := pgxpool.NewWithConfig(ctx, cfg)
	must(t, e)
	t.Cleanup(db.Close)
	_, e = db.Exec(ctx, "create schema "+name)
	must(t, e)
	t.Cleanup(func() { _, e := db.Exec(ctx, "drop schema "+name+" cascade"); must(t, e) })
	return db
}

func TestPostgres(t *testing.T) {
	db := postgres(t)
	ctx := t.Context()
	_, e := db.Exec(ctx, schema)
	must(t, e)
	repo := "example/project"
	s := Service{db: db, secret: []byte("secret"), Config: Config{Workers: 3, ReviewWorkers: 2, RepairWorkers: 2, Timeout: 30, Repos: map[string]Policy{repo: {Installation: 123}}}}
	for i := range 3 {
		body := `{"action":"opened","number":1,"installation":{"id":123},"repository":{"full_name":"example/project"}}`
		r := httptest.NewRequest("POST", "/webhook", strings.NewReader(body))
		r.Header.Set("X-GitHub-Delivery", "unique")
		r.Header.Set("X-GitHub-Event", "pull_request")
		if i > 0 {
			mac := hmac.New(sha256.New, s.secret)
			mac.Write([]byte(body))
			r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		}
		w := httptest.NewRecorder()
		s.webhook(w, r)
		if i == 0 && w.Code != 401 || i > 0 && w.Code != 202 {
			t.Fatal(w.Code)
		}
	}
	var n int
	must(t, db.QueryRow(ctx, "select count(*) from jobs").Scan(&n))
	if n != 1 {
		t.Fatal(n)
	}
	_, e = db.Exec(ctx, `insert into jobs(repo,num,kind,payload,key) values('example/project',2,'sync','{}','2')`)
	must(t, e)
	var j Job
	take := func() error {
		next, e := s.take(ctx)
		if e == nil {
			j = next
		}
		return e
	}
	for i := 1; i <= 3; i++ {
		must(t, take())
		if j.N != 1 || j.Tries != i {
			t.Fatal(j)
		}
		if !errors.Is(take(), pgx.ErrNoRows) {
			t.Fatal("concurrent lease")
		}
		_, e = db.Exec(ctx, "update jobs set lease=now()-interval '1 second'")
		must(t, e)
		_, e = db.Exec(ctx, recoverJobs)
		must(t, e)
	}
	must(t, take())
	if j.N != 2 {
		t.Fatal("exhausted job reclaimed")
	}
	testAppJob(t, &s, j)
	testTransitions(t, &s, j)
	_, e = db.Exec(ctx, `insert into prs(repo,num,snapshot,status,check_id) values($1,8,$2,'HUMAN_NEEDED',42)`,
		repo, Snapshot{8, head, base, "feat", "main", repo, true})
	must(t, e)
	for i, installation := range []int{999, 123, 123} {
		body := fmt.Sprintf(`{"action":"created","installation":{"id":%d},"repository":{"full_name":"example/project"},"issue":{"number":8,"pull_request":{}},"sender":{"type":"User","login":"alice"},"comment":{"user":{"type":"User","login":"alice"},"body":"/doov approve %s"}}`, installation, head)
		mac := hmac.New(sha256.New, s.secret)
		mac.Write([]byte(body))
		r := httptest.NewRequest("POST", "/webhook", strings.NewReader(body))
		r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		r.Header.Set("X-GitHub-Event", "issue_comment")
		r.Header.Set("X-GitHub-Delivery", fmt.Sprintf("command-%d", i))
		w := httptest.NewRecorder()
		s.webhook(w, r)
		if i == 0 && w.Code != 204 || i > 0 && w.Code != 202 {
			t.Fatal(w.Code)
		}
	}
	must(t, db.QueryRow(ctx, "select count(*) from jobs where kind='command'").Scan(&n))
	if n != 1 {
		t.Fatal("wrong installation or replay accepted", n)
	}
	_, e = db.Exec(ctx, "delete from prs where repo=$1 and num=8", repo)
	must(t, e)
	tx, e := db.Begin(ctx)
	must(t, e)
	defer tx.Rollback(ctx)
	x := task{Context: ctx, Tx: tx, Job: j, s: &s}
	a := Snapshot{1, head, base, "feat", "main", repo, true}
	must(t, x.reset(PR{}, a))
	p, e := x.load(1)
	must(t, e)
	if p.Status != "review" {
		t.Fatal(p)
	}
	must(t, x.exec(`insert into candidates(repo,target,members,state) values($1,'main',$2,'testing')`, repo, []Snapshot{a}))
	a.Ready = false
	must(t, x.reset(p, a))
	p, e = x.load(1)
	must(t, e)
	var status string
	must(t, x.row("select state from candidates").Scan(&status))
	if p.Status != "inactive" || status != "stale" {
		t.Fatal(p, status)
	}
	a.Ready = true
	var group []PR
	for i := 1; i <= 3; i++ {
		a.Num = i
		must(t, x.reset(PR{}, a))
		must(t, x.status(a, "OK"))
		p, e = x.load(i)
		must(t, e)
		group = append(group, p)
	}
	must(t, x.exec("update prs set hot=true where num=3"))
	var order []int
	must(t, x.row("select array_agg(num order by hot desc,ticket) from prs").Scan(&order))
	if fmt.Sprint(order) != "[3 1 2]" {
		t.Fatal(order)
	}
	p, e = x.load(3)
	must(t, e)
	if compatible(p, group[0]) || !compatible(group[0], group[1]) {
		t.Fatal("wrong batch")
	}
	must(t, x.failed(group[:2], "integration", true))
	p, e = x.load(1)
	must(t, e)
	if compatible(p, group[1]) {
		t.Fatal("failed split")
	}
	must(t, x.failed(group[:1], "unit", false))
	p, e = x.load(1)
	must(t, e)
	if p.Status != "investigate" {
		t.Fatal(p)
	}
	// An answer does not clear its own finding. It schedules a new verifier.
	v := Evidence{"race", "main.go", "guarded by a mutex", 1}
	f := Finding{v, "blocker", "write"}
	must(t, x.exec(`insert into findings(repo,num,id,evidence) values($1,1,'race',$2)`, repo, f))
	active, _, e := x.history(p)
	must(t, e)
	if len(active) != 1 {
		t.Fatal(active)
	}
	w := work{dir: t.TempDir(), ctx: ctx}
	_, e = w.git("init", "-q")
	must(t, e)
	must(t, os.WriteFile(filepath.Join(w.dir, "main.go"), []byte("code\n"), 0600))
	_, e = w.git("add", "main.go")
	must(t, e)
	_, e = w.commit("fixture")
	must(t, e)
	x.Target, x.gh.repo = "main", repo
	old := client
	defer func() { client = old }()
	currentBase := head
	client = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		b := fmt.Sprintf(`{"number":1,"state":"open","draft":false,"head":{"ref":"feat","sha":%q,"repo":{"full_name":%q}},"base":{"ref":"main","sha":%q,"repo":{"full_name":%q}}}`, head, repo, currentBase, repo)
		if strings.HasSuffix(r.URL.Path, "/git/ref/heads/main") {
			b = targetRef("main", currentBase)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(b))}, nil
	})}
	const challenge = `{"Answers":[{"ID":"race","Path":"main.go","Line":1,"Reason":"mutex","Action":"challenge"}],"Patch":""}`
	e = pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
		y := x
		y.Tx = savepoint
		return y.respond(p, &w, active, challenge, nil, false)
	})
	if !errors.Is(e, stale) {
		t.Fatal("accepted a challenge after the target moved", e)
	}
	currentBase = base
	must(t, x.respond(p, &w, active, challenge, nil, false))
	p, e = x.load(1)
	must(t, e)
	if p.Status != "verify" || p.Cycles != 1 {
		t.Fatal(p)
	}
	must(t, x.row("select attempts from findings where active").Scan(&n))
	if n != 1 {
		t.Fatal(n)
	}
}

func targetRef(branch, tip string) string {
	return fmt.Sprintf(`{"ref":%q,"object":{"type":"commit","sha":%q}}`, "refs/heads/"+branch, tip)
}

func testTransitions(t *testing.T, s *Service, j Job) {
	t.Helper()
	ctx := t.Context()
	old := client
	defer func() { client = old }()
	role := "write"
	latestID := 42
	var conclusions []string
	draft := false
	client = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/repos/example/project/commits/" + head + "/check-runs":
			body = fmt.Sprintf(`{"total_count":1,"check_runs":[{"id":%d,"name":"doov/review","status":"completed","conclusion":"success","app":{"id":42},"head_sha":%q}]}`, latestID, head)
		case "/repos/example/project/pulls/8":
			body = fmt.Sprintf(`{"number":8,"state":"open","draft":%t,"head":{"ref":"feat","sha":%q,"repo":{"full_name":"example/project"}},"base":{"ref":"main","sha":%q,"repo":{"full_name":"example/project"}}}`, draft, head, base)
		case "/repos/example/project/git/ref/heads/main":
			body = targetRef("main", base)
		case "/repos/example/project/collaborators/alice/permission":
			body = fmt.Sprintf(`{"permission":%q}`, role)
		case "/repos/example/project/check-runs/42":
			b, e := io.ReadAll(r.Body)
			must(t, e)
			if r.Method != "PATCH" || !strings.Contains(string(b), `"conclusion":"failure"`) {
				t.Fatal(string(b))
			}
			conclusions = append(conclusions, string(b))
			body = fmt.Sprintf(`{"id":42,"name":"doov/review","app":{"id":42},"head_sha":%q,"status":"completed","conclusion":"failure"}`, head)
		case "/repos/example/project/check-runs":
			var run checkRun
			must(t, json.NewDecoder(r.Body).Decode(&run))
			body = fmt.Sprintf(`{"id":42,"name":"doov/review","status":"in_progress","app":{"id":42},"head_sha":%q,"external_id":%q}`, head, run.External)
		default:
			t.Fatal(r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	tx, e := s.db.Begin(ctx)
	must(t, e)
	defer tx.Rollback(ctx)
	x := task{Context: ctx, Tx: tx, Job: j, Policy: Policy{Target: "main", Live: true}, gh: github{repo: j.Repo}, s: s}
	x.N = 8
	snap := Snapshot{8, head, base, "feat", "main", j.Repo, true}
	pending := func() {
		y := x
		y.Kind, y.Tries, y.Snapshot = "pending", 1, snap
		must(t, y.row(`select id from jobs where kind='pending' and num=8 and state='waiting'`).Scan(&y.ID))
		must(t, y.run())
		must(t, y.row(`select payload from jobs where id=$1`, y.ID).Scan(&y.Payload))
		must(t, y.run())
		must(t, y.exec(`update jobs set state='done' where id=$1`, y.ID))
	}
	must(t, x.reset(PR{}, snap))
	pending()
	must(t, x.status(snap, "OK"))
	x.Command = Command{"alice", "break-glass", head, "candidate", "incident"}
	x.Snapshot, x.CommandReview = snap, &commandReview{Generation: x.ID, CheckID: 42}
	x.Kind = "command"
	x.AllowSkip = []string{"candidate"}
	must(t, x.run()) // write is insufficient
	role = "admin"
	x.AllowSkip = nil
	must(t, x.run()) // disabled by policy
	a, e := x.load(8)
	must(t, e)
	if a.Hot || a.Skip != "" {
		t.Fatal(a)
	}
	for _, latestID = range []int{42, 43} {
		ok, e := x.eligible(a)
		must(t, e)
		if ok != (latestID == 42) {
			t.Fatal("superseded check", latestID, ok)
		}
	}
	x.AllowSkip = []string{"candidate"}
	latestID = 42
	must(t, x.run())
	a, e = x.load(8)
	must(t, e)
	if !a.Hot || a.Skip != "candidate" {
		t.Fatal(a)
	}
	must(t, x.exec(`insert into candidates(repo,target,members,state,sha) values($1,'main',$2,'testing',$3)`, j.Repo, []Snapshot{snap}, base))
	must(t, enqueue(ctx, tx, j.Repo, 8, "invalidate", "draft", Payload{}))
	if !errors.Is(x.fresh(snap), stale) {
		t.Fatal("pending conversion ignored")
	}
	x.Kind = "invalidate"
	must(t, x.row(`select id from jobs where kind='invalidate'`).Scan(&x.ID))
	must(t, x.run()) // already ready again
	must(t, x.exec(`update jobs set state='done' where id=$1`, x.ID))
	pending()
	a, e = x.load(8)
	must(t, e)
	if a.Status != "review" || a.Hot || a.Skip != "" {
		t.Fatal(a)
	}
	var state string
	must(t, x.row(`select state from candidates`).Scan(&state))
	if state != "stale" {
		t.Fatal(state)
	}
	must(t, x.status(snap, "OK"))
	x.Kind = "command"
	x.ID = j.ID
	must(t, x.run()) // delayed retry from before draft
	a, e = x.load(8)
	must(t, e)
	if a.Hot || a.Skip != "" {
		t.Fatal("old override reapplied")
	}
	must(t, x.failed([]PR{a}, "failed CI", false))
	if len(conclusions) != 1 || !strings.Contains(conclusions[0], "failed CI") {
		t.Fatal(conclusions)
	}
	draft = true
	x.Kind = "invalidate"
	must(t, x.run())
	a, e = x.load(8)
	must(t, e)
	if a.Status != "inactive" || a.Check != 0 || len(conclusions) != 2 || !strings.Contains(conclusions[1], "STALE") {
		t.Fatal(a, conclusions)
	}
}

func testAppJob(t *testing.T, s *Service, j Job) {
	t.Helper()
	ctx := t.Context()
	s.app = "42"
	s.Timeout = 30
	key, e := rsa.GenerateKey(rand.Reader, 2048)
	must(t, e)
	s.key = key
	s.Repos[j.Repo] = Policy{Installation: 123, Live: true, Target: "main"}
	old := client
	defer func() { client = old }()
	checks := 0
	client = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		auth := r.Header.Get("Authorization")
		body := ""
		if r.URL.Path == "/app/installations/123/access_tokens" {
			parts := strings.Split(strings.TrimPrefix(auth, "Bearer "), ".")
			if len(parts) != 3 || r.Method != "POST" {
				t.Fatal("bad app login")
			}
			hash := sha256.Sum256([]byte(strings.Join(parts[:2], ".")))
			sig, e := base64.RawURLEncoding.DecodeString(parts[2])
			must(t, e)
			must(t, rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, hash[:], sig))
			body = `{"token":"fixture"}`
		} else {
			if auth != "Bearer fixture" {
				t.Fatal("missing installation authentication")
			}
			switch r.URL.Path {
			case "/repos/example/project/pulls/2":
				body = fmt.Sprintf(`{"number":2,"state":"open","draft":false,"head":{"ref":"feature/test","sha":%q,"repo":{"full_name":"example/project"}},"base":{"ref":"main","sha":%q,"repo":{"full_name":"example/project"}}}`, head, base)
			case "/repos/example/project/git/ref/heads/main":
				body = targetRef("main", base)
			case "/repos/example/project/check-runs":
				b, e := io.ReadAll(r.Body)
				must(t, e)
				if r.Method != "POST" || !strings.Contains(string(b), head) || !strings.Contains(string(b), "in_progress") {
					t.Fatal(string(b))
				}
				var run checkRun
				must(t, json.Unmarshal(b, &run))
				body = fmt.Sprintf(`{"id":876,"name":"doov/review","status":"in_progress","app":{"id":42},"head_sha":%q,"external_id":%q}`, head, run.External)
				checks++
			default:
				t.Fatal(r.URL.Path)
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	must(t, s.execute(ctx, j))
	pending, e := s.take(ctx)
	must(t, e)
	if pending.Kind != "pending" || checks != 0 {
		t.Fatal("expected durable pending job before POST", pending)
	}
	must(t, s.execute(ctx, pending))
	var status string
	must(t, s.db.QueryRow(ctx, `select status from prs where num=2 and check_id=876`).Scan(&status))
	if checks != 1 || status != "review" {
		t.Fatal(checks, status)
	}
	if !errors.Is(s.execute(ctx, j), pgx.ErrNoRows) {
		t.Fatal("reused completed lease")
	}
	// Keep the remaining queue fixtures independent of this PR's ticket.
	_, e = s.db.Exec(ctx, "delete from prs where num=2")
	must(t, e)
}
