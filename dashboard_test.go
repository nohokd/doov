package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDashboardDockerBuildContext(t *testing.T) {
	data, err := os.ReadFile(".dockerignore")
	must(t, err)
	var rules []string
	for line := range strings.Lines(string(data)) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			rules = append(rules, line)
		}
	}
	if len(rules) == 0 || rules[0] != "*" {
		t.Fatal(".dockerignore must deny all files by default")
	}
	// Require exact exceptions so secrets and unrelated files stay excluded.
	want := []string{
		"!*.go", "!go.mod", "!go.sum", "!doov.yaml", "!schema.sql", "!agent.sh",
		"!dashboard.html", "!dashboard.js", "!dashboard.css", "!docs/mascot.png", "!cmd/relay/main.go",
	}
	got := rules[1:]
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf(".dockerignore exceptions = %v, want %v", got, want)
	}
	dockerfile, err := os.ReadFile("Dockerfile")
	must(t, err)
	build, _, ok := strings.Cut(string(dockerfile), "RUN CGO_ENABLED=0 go build")
	if !ok || !strings.Contains(build, "\nCOPY docs/mascot.png ./docs/\n") {
		t.Error("Docker build stage must preserve docs/mascot.png for go:embed")
	}
}

func TestDashboardMascot(t *testing.T) {
	d, err := newDashboard(&Service{}, strings.Repeat("k", 32))
	must(t, err)
	mux := http.NewServeMux()
	d.register(mux)
	const path = "/dashboard/mascot.png"
	image, err := os.ReadFile("docs/mascot.png")
	must(t, err)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" ||
		http.DetectContentType(w.Body.Bytes()) != "image/png" || !bytes.Equal(w.Body.Bytes(), image) {
		t.Fatal("public image must serve the original README PNG")
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Cache-Control") != "no-store" {
		t.Error("missing dashboard image headers")
	}
	for _, other := range []string{"/docs/mascot.png", "/dashboard/docs/mascot.png", "/dashboard/README.md"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", other, nil))
		if w.Code != 404 {
			t.Errorf("unexpected asset route %s: %d", other, w.Code)
		}
	}
}

func checkDashboardPage(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if !strings.Contains(w.Body.String(), `<img src="/dashboard/mascot.png"`) {
		t.Error("missing same-origin mascot")
	}
	const csp = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self' ws: wss:; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"
	if got := w.Header().Get("Content-Security-Policy"); got != csp {
		t.Errorf("unexpected dashboard CSP: %q", got)
	}
	if got := w.Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Errorf("Referrer-Policy = %q, want same-origin", got)
	}
}

func TestDashboardAuth(t *testing.T) {
	key := strings.Repeat("k", 32)
	d, e := newDashboard(&Service{}, key)
	must(t, e)
	if _, e = newDashboard(&Service{}, "short"); e == nil {
		t.Fatal("short key")
	}
	mux := http.NewServeMux()
	d.register(mux)
	req := func(method, path, body, origin string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "https://doov.example"+path, strings.NewReader(body))
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	for _, path := range []string{"/dashboard/data", "/dashboard/ws"} {
		if w := req("GET", path, "", "https://doov.example", nil); w.Code != 401 {
			t.Fatal(path, w.Code)
		}
	}
	w := req("GET", "/dashboard", "", "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Dashboard access key") {
		t.Fatal("login page")
	}
	checkDashboardPage(t, w)
	badOrigins := []string{"null", "", "https://evil.example"}
	for _, origin := range badOrigins {
		if w := req("POST", "/dashboard/login", "key="+key, origin, nil); w.Code != 403 || len(w.Result().Cookies()) != 0 {
			t.Errorf("login with Origin %q: want 403 without cookies, got %d", origin, w.Code)
		}
	}
	if w := req("POST", "/dashboard/login", "key=wrong", "https://doov.example", nil); w.Code != 401 {
		t.Fatal("wrong key", w.Code)
	}
	w = req("POST", "/dashboard/login", "key="+key, "https://doov.example", nil)
	if w.Code != 303 || len(w.Result().Cookies()) != 1 || strings.Contains(w.Header().Get("Set-Cookie"), key) {
		t.Fatal("login failure")
	}
	c := w.Result().Cookies()[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/dashboard" {
		t.Fatal("unsafe cookie")
	}
	if w = req("GET", "/dashboard", "", "", c); w.Code != 200 || !strings.Contains(w.Body.String(), "Pull request control room") {
		t.Fatal("authorized page")
	}
	checkDashboardPage(t, w)
	if w = req("GET", "/dashboard/ws", "", "https://evil.example", c); w.Code != 403 {
		t.Fatal("cross-origin websocket", w.Code)
	}
	expired, e := d.token(time.Now().Add(-time.Second))
	must(t, e)
	for _, v := range []string{expired, c.Value + "x"} {
		bad := *c
		bad.Value = v
		if w = req("GET", "/dashboard/data", "", "", &bad); w.Code != 401 {
			t.Fatal("invalid session accepted")
		}
	}
	rotated, e := newDashboard(&Service{}, strings.Repeat("r", 32))
	must(t, e)
	r := httptest.NewRequest("GET", "https://doov.example/dashboard", nil)
	r.AddCookie(c)
	if _, ok := rotated.session(r); ok {
		t.Fatal("rotation did not invalidate")
	}
	for _, origin := range badOrigins {
		if w := req("POST", "/dashboard/logout", "", origin, c); w.Code != 403 || len(w.Result().Cookies()) != 0 {
			t.Errorf("logout with Origin %q: want 403 without cookies, got %d", origin, w.Code)
		}
	}
	if w = req("POST", "/dashboard/logout", "", "https://doov.example", c); w.Code != 303 || len(w.Result().Cookies()) != 1 || w.Result().Cookies()[0].MaxAge >= 0 {
		t.Fatal("logout")
	}
	for i := 0; i < 8; i++ {
		req("POST", "/dashboard/login", "key=bad", "https://doov.example", nil)
	}
	if w = req("POST", "/dashboard/login", "key=bad", "https://doov.example", nil); w.Code != 429 {
		t.Fatal("rate limit", w.Code)
	}
}

// Requires Python Playwright and Chromium: DASHBOARD_CHROMIUM=1 go test -run TestDashboardChromium -count=1
func TestDashboardChromium(t *testing.T) {
	if os.Getenv("DASHBOARD_CHROMIUM") != "1" {
		t.Skip("set DASHBOARD_CHROMIUM=1 to exercise native browser forms")
	}
	key := strings.Repeat("k", 32)
	d, err := newDashboard(&Service{}, key)
	must(t, err)
	mux := http.NewServeMux()
	d.register(mux)
	server := httptest.NewTLSServer(mux)
	defer server.Close()

	cmd := exec.CommandContext(t.Context(), "python3", "-c", `
import os, sys
from playwright.sync_api import sync_playwright

origin, key = sys.argv[1:]
with sync_playwright() as p:
    browser = p.chromium.launch(executable_path=os.getenv("CHROMIUM_BIN"))
    # Native forms work without the dashboard's background data requests.
    page = browser.new_page(ignore_https_errors=True, java_script_enabled=False)
    page.set_default_timeout(5000)
    page.goto(origin + "/dashboard")
    page.fill("#key", key)
    for action in ("login", "logout"):
        page.wait_for_selector(f'form[action="/dashboard/{action}"] button')
        page.wait_for_load_state()
        image = page.locator('img[src="/dashboard/mascot.png"]')
        assert image.evaluate("img => img.naturalWidth > 0")
        for width in (1440, 360):
            page.set_viewport_size({"width": width, "height": 800})
            assert image.is_visible()
            assert page.evaluate("document.documentElement.scrollWidth <= innerWidth")
        with page.expect_response(origin + "/dashboard/" + action) as post:
            page.click(f'form[action="/dashboard/{action}"] button')
        response = post.value
        sent = response.request.header_value("origin")
        assert (sent, response.status) == (origin, 303), (action, sent, response.status)
    page.wait_for_selector("#key")
    browser.close()
`, server.URL, key)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Chromium: %v\n%s", err, out)
	}
}

func TestDashboardInventory(t *testing.T) {
	old := client
	defer func() { client = old }()
	now := time.Now().UTC()
	calls := 0
	makePR := func(n int, state string, updated time.Time) inventoryPR {
		p := inventoryPR{Number: n, State: state, Title: "PR", UpdatedAt: updated}
		p.Head.SHA = head
		p.Base.Ref = "master"
		return p
	}
	client = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "GET" || r.URL.Path != "/repos/org/r/pulls" {
			t.Fatal(r.Method, r.URL.Path)
		}
		q := r.URL.Query()
		var rows []inventoryPR
		switch q.Get("state") {
		case "open":
			if q.Get("page") == "1" {
				for i := 1; i <= 100; i++ {
					rows = append(rows, makePR(i, "open", now.Add(-30*24*time.Hour)))
				}
			} else {
				rows = append(rows, makePR(101, "open", now))
			}
		case "closed":
			p := makePR(102, "closed", now)
			p.MergedAt = &now
			rows = []inventoryPR{p, makePR(103, "closed", now.Add(-8*24*time.Hour))}
		}
		b, e := json.Marshal(rows)
		must(t, e)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
	})}
	all, e := (github{repo: "org/r"}).inventory(t.Context(), now, false)
	must(t, e)
	if len(all) != 102 || all[102].MergedAt == nil || calls != 3 {
		t.Fatal(len(all), calls)
	}
	all, e = (github{repo: "org/r"}).inventory(t.Context(), now, true)
	must(t, e)
	if len(all) != 103 || all[103].State != "closed" {
		t.Fatal("old unmerged PR missing")
	}
}

func TestDashboardPostgres(t *testing.T) {
	dsn := os.Getenv("DOOV_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set DOOV_TEST_DATABASE_URL")
	}
	ctx := context.Background()
	cfg, e := pgxpool.ParseConfig(dsn)
	must(t, e)
	name := fmt.Sprintf("test_dashboard_%d", os.Getpid())
	cfg.ConnConfig.RuntimeParams["search_path"] = name
	db, e := pgxpool.NewWithConfig(ctx, cfg)
	must(t, e)
	defer db.Close()
	_, e = db.Exec(ctx, "create schema "+name)
	must(t, e)
	defer db.Exec(ctx, "drop schema "+name+" cascade")
	_, e = db.Exec(ctx, schema)
	must(t, e)
	repo := "example/project"
	s := Service{db: db, Config: Config{Workers: 4, ReviewWorkers: 3, RepairWorkers: 2,
		Repos: map[string]Policy{repo: {Target: "master"}, "example/other": {Target: "develop"}}}}
	d, e := newDashboard(&s, strings.Repeat("k", 32))
	must(t, e)
	_, e = db.Exec(ctx, `insert into repos values($1),('removed/private')`, repo)
	must(t, e)
	for i := 1; i <= 27; i++ {
		_, e = db.Exec(ctx, `insert into dashboard_prs values($1,$2,'title','open',$3,$4,$5,'master','feature/x',now()-$2::int*interval '1 second',null)`, repo, i, i == 2, head, base)
		must(t, e)
		_, e = db.Exec(ctx, `insert into runs(repo,num,head,base,role,result) values($1,$2,$3,$4,'review', '{"ok":true}')`, repo, i, head, base)
		must(t, e)
		_, e = db.Exec(ctx, `insert into jobs(repo,num,kind,key,payload) values($1,$2::int,'review',$2::int::text,'{}')`, repo, i)
		must(t, e)
	}
	snapshot := Snapshot{Num: 1, Head: head, Base: base, Branch: "feature/x", Target: "master", Source: repo, Ready: true}
	_, e = db.Exec(ctx, `insert into prs(repo,num,snapshot,status) values($1,1,$2,'OK')`, repo, snapshot)
	must(t, e)
	_, e = db.Exec(ctx, `insert into candidates(repo,target,members,state) values($1,'master',$2,'testing')`, repo, []Snapshot{snapshot})
	must(t, e)
	for i := 30; i < 44; i++ {
		_, e = db.Exec(ctx, `insert into dashboard_prs values($1,$2,'merge','closed',false,$3,$4,'master','feature/m',now(),now()-($2::int-30)*interval '1 hour')`, repo, i, head, base)
		must(t, e)
	}
	_, e = db.Exec(ctx, `insert into dashboard_prs values($1,50,'old merge','closed',false,$2,$3,'master','feature/m',now(),now()-interval '8 days'),('removed/private',1,'secret','open',false,$2,$3,'master','private',now(),null)`, repo, head, base)
	must(t, e)
	_, e = db.Exec(ctx, `update dashboard_prs set merged_at=now()-interval '25 hours' where num=43;
		insert into jobs(repo,num,kind,key,payload) values('removed/private',1,'sync','removed','{}');
		update jobs set state='running',kind=case num when 1 then 'verify' when 2 then 'conflict' else 'review' end where num<=3;
		update jobs set state='dead' where num=4;
		update jobs set state='done' where num=5;
		update jobs set due=now()+interval '1 hour' where num=6;
		update jobs set due=now()-interval '1 hour' where num=7`)
	must(t, e)
	var oldest time.Time
	must(t, db.QueryRow(ctx, `select due from jobs where num=7`).Scan(&oldest))
	a, e := d.load(ctx, dashboardQuery{PRPage: 1, RunPage: 1, JobPage: 1})
	must(t, e)
	if a.PRCount != 27 || len(a.PRs) != 25 || a.RunCount != 27 || len(a.Runs) != 25 || len(a.Jobs) != 25 || len(a.Merged) != 10 {
		t.Fatalf("wrong pagination: %d %d %d %d %d", a.PRCount, len(a.PRs), len(a.Runs), len(a.Jobs), len(a.Merged))
	}
	if a.PRs[0].Status != "candidate CI" || a.PRs[1].Status != "draft" || a.Merged[0].Num != 30 || a.Merged[9].Num != 39 {
		t.Fatalf("status or merge ordering: %+v %+v", a.PRs[:2], a.Merged)
	}
	m := a.Queue
	if a.Merged24h != 13 || m.Due != 21 || m.Delayed != 1 || m.OldestDue == nil || !m.OldestDue.Equal(oldest) ||
		m.Active != 3 || m.Reviews != 2 || m.Repairs != 1 || m.Workers != 4 || m.ReviewWorkers != 3 || m.RepairWorkers != 2 {
		t.Fatalf("incorrect scoped metrics: merges=%d queue=%+v", a.Merged24h, m)
	}
	b, e := d.load(ctx, dashboardQuery{Repo: repo, PRPage: 2, RunPage: 2, JobPage: 2})
	must(t, e)
	if len(b.PRs) != 2 || len(b.Runs) != 2 || len(b.Jobs) != 2 {
		t.Fatal("page two")
	}
	b, e = d.load(ctx, dashboardQuery{Repo: "example/other", PRPage: 1, RunPage: 1, JobPage: 1})
	must(t, e)
	if b.PRCount != 0 || len(b.Merged) != 0 || b.Merged24h != 0 || b.Queue.Active != 0 || b.Queue.Due != 0 || b.Queue.OldestDue != nil {
		t.Fatal("repo filter")
	}
	// Removing recent rows must not cause an older merge to fill the list.
	_, e = db.Exec(ctx, `delete from dashboard_prs where num between 31 and 43`)
	must(t, e)
	b, e = d.load(ctx, dashboardQuery{Repo: repo, PRPage: 1, RunPage: 1, JobPage: 1})
	must(t, e)
	if len(b.Merged) != 1 || b.Merged[0].Num != 30 {
		t.Fatal("seven-day cutoff")
	}
	if b.Resources != (dashboardResources{}) {
		t.Fatal("direct mode should have no resource metrics")
	}
	var probes atomic.Int32
	rc := resourceClient(t, s.Config, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI != "/resources" || r.Method != "GET" || r.Header.Get("Doov-Policy") != s.runnerPolicy() {
			t.Error("unexpected broker request")
			w.WriteHeader(400)
			return
		}
		probes.Add(1)
		w.Header().Set("Doov-Policy", s.runnerPolicy())
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"RunningWorkers":1,"AppBytes":500,"BrokerBytes":300,"WorkerBytes":700}`)
	}))
	s.runnerClient = &rc
	mux := http.NewServeMux()
	d.register(mux)
	server := httptest.NewServer(mux)
	defer server.Close()
	location, e := url.Parse(server.URL)
	must(t, e)
	token, e := d.token(time.Now().Add(time.Hour))
	must(t, e)
	dest := "ws://" + location.Host + "/dashboard/ws?repo=example%2Fproject"
	headers := http.Header{"Origin": []string{server.URL}, "Cookie": []string{dashboardCookie + "=" + token}}
	c, _, e := websocket.DefaultDialer.Dial(dest, headers)
	must(t, e)
	defer c.Close()
	must(t, c.SetReadDeadline(time.Now().Add(10*time.Second)))
	var initial dashboardData
	must(t, c.ReadJSON(&initial))
	if initial.PRs[0].Status != "candidate CI" || initial.Merged24h != 1 || initial.Queue.Due != 21 || !initial.Resources.Pending {
		t.Fatal("initial websocket")
	}
	var sampled dashboardData
	must(t, c.ReadJSON(&sampled))
	if sampled.Queue.Active != 3 || sampled.Resources.RunningWorkers == nil || *sampled.Resources.RunningWorkers != 1 {
		t.Fatal("resource-only update must distinguish containers from claims")
	}
	b, e = d.load(ctx, dashboardQuery{Repo: "example/other", PRPage: 1, RunPage: 1, JobPage: 1})
	must(t, e)
	if b.Queue.Active != 0 || b.Resources.RunningWorkers == nil || *b.Resources.RunningWorkers != 1 ||
		b.Resources.WorkerBytes == nil || *b.Resources.WorkerBytes != 700 || probes.Load() != 1 {
		t.Fatal("repository filter changed instance resources or triggered another probe")
	}
	_, e = db.Exec(ctx, `update prs set status='HUMAN_NEEDED' where repo=$1 and num=1`, repo)
	must(t, e)
	var changed dashboardData
	must(t, c.ReadJSON(&changed))
	if changed.PRs[0].Status != "HUMAN_NEEDED" {
		t.Fatal("live status not pushed")
	}
	_, e = db.Exec(ctx, `update dashboard_prs set head=$2 where repo=$1 and num=1`, repo, strings.Repeat("c", 40))
	must(t, e)
	must(t, c.ReadJSON(&changed))
	if changed.PRs[0].Status != "not reviewed" {
		t.Fatal("stale verdict displayed")
	}
}
