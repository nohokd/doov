package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPAuthentication(t *testing.T) {
	key := strings.Repeat("m", 32)
	if _, e := newMCPHandler(&Service{}, "short"); e == nil {
		t.Fatal("weak key")
	}
	if _, e := newMCPHandler(&Service{}, key+"\n"); e == nil {
		t.Fatal("invalid key")
	}
	h, e := newMCPHandler(&Service{}, key)
	must(t, e)
	for _, auth := range []string{"", "Bearer " + strings.Repeat("d", 32), "Basic " + key} {
		for _, method := range []string{"GET", "POST", "DELETE"} {
			r := httptest.NewRequest(method, "https://doov.example/mcp?access_key="+key, nil)
			if auth != "" {
				r.Header.Set("Authorization", auth)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 401 || strings.Contains(w.Body.String(), key) {
				t.Fatal(method, w.Code)
			}
		}
	}
	r := httptest.NewRequest("POST", "https://doov.example/mcp", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal(w.Code)
	}
	r.Header.Del("Origin")
	r.Header.Add("Authorization", "Bearer "+key)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatal("duplicate authorization", w.Code)
	}
}

func TestMCPRequestLimit(t *testing.T) {
	key := strings.Repeat("m", 32)
	h, e := newMCPHandler(&Service{}, key)
	must(t, e)
	for _, chunked := range []bool{false, true} {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + strings.Repeat(" ", 64<<10)
		r := httptest.NewRequest("POST", "https://doov.example/mcp", strings.NewReader(body))
		if chunked {
			r.ContentLength = -1
		}
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized request (chunked=%t): %d", chunked, w.Code)
		}
	}
}

func TestMCPPostgres(t *testing.T) {
	dsn := os.Getenv("DOOV_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set DOOV_TEST_DATABASE_URL")
	}
	ctx := t.Context()
	cfg, e := pgxpool.ParseConfig(dsn)
	must(t, e)
	cfg.MaxConns = max(cfg.MaxConns, 2) // concurrent inventory refresh and MCP read
	name := fmt.Sprintf("test_mcp_%d", os.Getpid())
	cfg.ConnConfig.RuntimeParams["search_path"] = name
	db, e := pgxpool.NewWithConfig(ctx, cfg)
	must(t, e)
	defer db.Close()
	_, e = db.Exec(ctx, "create schema "+name)
	must(t, e)
	defer db.Exec(context.Background(), "drop schema "+name+" cascade")
	_, e = db.Exec(ctx, schema)
	must(t, e)
	repo := "example/project"
	s := Service{db: db, Config: Config{Repos: map[string]Policy{repo: {Target: "master", Live: true, Merge: true, Batch: 2}, "example/other": {Target: "develop"}}}}
	_, e = db.Exec(ctx, `insert into repos values($1),('removed/private')`, repo)
	must(t, e)
	_, e = db.Exec(ctx, `insert into dashboard_sync(repo,synced) values($1,now())`, repo)
	must(t, e)
	for i := 1; i <= 27; i++ {
		_, e = db.Exec(ctx, `insert into dashboard_prs values($1,$2,'title','open',$3,$4,$5,'master','feature/x',now()-$2::int*interval '1 second',null)`, repo, i, i == 2, head, base)
		must(t, e)
		_, e = db.Exec(ctx, `insert into runs(repo,num,head,base,role,result) values($1,$2,$3,$4,'review','{"finding":"synthetic evidence"}')`, repo, i, head, base)
		must(t, e)
		_, e = db.Exec(ctx, `insert into jobs(repo,num,kind,key,payload,state) values($1,$2::int,'review',$2::int::text,'{"secret":"SYNTHETIC_PRIVATE_PAYLOAD"}','dead')`, repo, i)
		must(t, e)
	}
	snapshot := Snapshot{Num: 1, Head: head, Base: base, Branch: "feature/x", Target: "master", Source: repo, Ready: true}
	_, e = db.Exec(ctx, `insert into prs(repo,num,snapshot,status) values($1,1,$2,'OK')`, repo, snapshot)
	must(t, e)
	_, e = db.Exec(ctx, `insert into candidates(repo,target,base,sha,branch,members,state) values($1,'master',$2,$3,'doov/candidate-abc',$4,'testing')`, repo, base, head, []Snapshot{snapshot})
	must(t, e)
	_, e = db.Exec(ctx, `insert into findings(repo,num,id,evidence) values($1,1,'risk','{"reason":"synthetic issue"}')`, repo)
	must(t, e)
	_, e = db.Exec(ctx, `insert into dashboard_prs values($1,30,'recent merge','closed',false,$2,$3,'master','feature/m',now(),now()-interval '1 day'),($1,31,'old merge','closed',false,$2,$3,'master','feature/m',now(),now()-interval '8 days'),('removed/private',1,'hidden PR','open',false,$2,$3,'master','private',now(),null)`, repo, head, base)
	must(t, e)
	_, e = db.Exec(ctx, `insert into runs(repo,num,role,result) values('removed/private',1,'review','{"private":"do not expose"}')`)
	must(t, e)
	key := strings.Repeat("m", 32)
	handler, e := newMCPHandler(&s, key)
	must(t, e)
	mux := http.NewServeMux()
	mux.Handle("/mcp", handler)
	server := httptest.NewServer(mux)
	defer server.Close()
	hc := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		q := r.Clone(r.Context())
		q.Header.Set("Authorization", "Bearer "+key)
		return http.DefaultTransport.RoundTrip(q)
	})}
	client := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	session, e := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/mcp", HTTPClient: hc, DisableStandaloneSSE: true}, nil)
	must(t, e)
	defer session.Close()
	tools, e := session.ListTools(ctx, nil)
	must(t, e)
	if len(tools.Tools) != 5 {
		t.Fatal("expected five tools", len(tools.Tools))
	}
	for _, tool := range tools.Tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Fatal("missing read-only annotation", tool.Name)
		}
	}
	call := func(name string, args object) map[string]any {
		t.Helper()
		r, e := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		must(t, e)
		if r.IsError {
			t.Fatalf("%s failed: %+v", name, r.Content)
		}
		b, e := json.Marshal(r.StructuredContent)
		must(t, e)
		if strings.Contains(string(b), "removed/private") || strings.Contains(string(b), "hidden PR") || strings.Contains(string(b), "SYNTHETIC_PRIVATE_PAYLOAD") || strings.Contains(string(b), "do not expose") {
			t.Fatal("private scope or payload leaked")
		}
		var v map[string]any
		must(t, json.Unmarshal(b, &v))
		return v
	}
	overview := call("get_overview", object{})
	if len(overview["repositories"].([]any)) != 2 {
		t.Fatal(overview)
	}
	listed := call("list_pull_requests", object{"repo": repo, "status": "open"})
	page := listed["page"].(map[string]any)
	items := page["items"].([]any)
	if page["total"] != float64(27) || len(items) != 25 || page["next_page"] != float64(2) || items[0].(map[string]any)["status"] != "candidate CI" {
		t.Fatal(page)
	}
	second := call("list_pull_requests", object{"repo": repo, "status": "open", "page": 2})["page"].(map[string]any)
	if len(second["items"].([]any)) != 2 || second["next_page"] != nil {
		t.Fatal(second)
	}
	recent := call("list_pull_requests", object{"status": "merged"})["page"].(map[string]any)
	if recent["total"] != float64(1) {
		t.Fatal("merged cutoff", recent)
	}
	detail := call("get_pull_request", object{"repo": repo, "number": 1})["status"].(map[string]any)
	if detail["active_candidate"] == nil || detail["findings_total"] != float64(1) {
		t.Fatal(detail)
	}
	queue := call("get_merge_queue", object{})["queue"].(map[string]any)
	if queue["active_total"] != float64(1) || queue["approved_total"] != float64(1) {
		t.Fatal(queue)
	}
	first := call("list_activity", object{"repo": repo, "source": "runs"})["page"].(map[string]any)
	if len(first["items"].([]any)) != 25 || first["next_before_id"] == nil {
		t.Fatal(first)
	}
	next := call("list_activity", object{"repo": repo, "source": "runs", "before_id": first["next_before_id"]})["page"].(map[string]any)
	if len(next["items"].([]any)) != 2 || next["next_before_id"] != nil {
		t.Fatal(next)
	}
	jobs := call("list_activity", object{"repo": repo, "source": "jobs", "state": "dead", "number": 1})["page"].(map[string]any)
	if len(jobs["items"].([]any)) != 1 {
		t.Fatal(jobs)
	}
	refresh, e := db.Begin(ctx)
	must(t, e)
	defer refresh.Rollback(context.Background())
	_, e = refresh.Exec(ctx, `update dashboard_prs set head=$2 where repo=$1 and num=1`, repo, strings.Repeat("c", 40))
	must(t, e)
	detail = call("get_pull_request", object{"repo": repo, "number": 1})["status"].(map[string]any)
	if detail["inventory"].(map[string]any)["status"] != "candidate CI" || detail["active_candidate"] == nil {
		t.Fatal("uncommitted inventory refresh affected MCP")
	}
	must(t, refresh.Commit(ctx))
	detail = call("get_pull_request", object{"repo": repo, "number": 1})["status"].(map[string]any)
	if detail["inventory"].(map[string]any)["status"] != "not reviewed" || detail["active_candidate"] != nil {
		t.Error("stale approval or candidate displayed after head change")
	}
	// A draft/close invalidation revokes an approval even if the PR reopens
	// with the same head before the exclusive worker processes the event.
	_, e = db.Exec(ctx, `update dashboard_prs set head=$2 where repo=$1 and num=1`, repo, head)
	must(t, e)
	_, e = db.Exec(ctx, `insert into jobs(repo,num,kind,key,payload) values($1,1,'invalidate','draft','{}')`, repo)
	must(t, e)
	detail = call("get_pull_request", object{"repo": repo, "number": 1})["status"].(map[string]any)
	if detail["inventory"].(map[string]any)["status"] != "not reviewed" || detail["active_candidate"] != nil {
		t.Error("approval or candidate displayed during pending invalidation")
	}
	queue = call("get_merge_queue", object{"repo": repo})["queue"].(map[string]any)
	approved := queue["approved_prs"].([]any)
	if len(approved) != 1 || approved[0].(map[string]any)["inventory_status"] != "not reviewed" {
		t.Error("recorded queue approval missing current invalidation status")
	}
	_, e = db.Exec(ctx, `update prs set generation=(select max(id) from jobs where repo=$1) where repo=$1 and num=1`, repo)
	must(t, e)
	detail = call("get_pull_request", object{"repo": repo, "number": 1})["status"].(map[string]any)
	if detail["active_candidate"] == nil {
		t.Error("old invalidation suppressed a newer review")
	}
	bad, e := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_pull_requests", Arguments: object{"repo": "removed/private"}})
	must(t, e)
	if !bad.IsError {
		t.Fatal("unconfigured repo allowed")
	}
	bad, e = session.CallTool(ctx, &mcp.CallToolParams{Name: "list_activity", Arguments: object{"number": 1}})
	must(t, e)
	if !bad.IsError {
		t.Fatal("ambiguous PR allowed")
	}
	var count int
	must(t, db.QueryRow(ctx, "select count(*) from jobs where repo=$1", repo).Scan(&count))
	if count != 28 {
		t.Fatal("MCP mutated jobs")
	}
	// A legacy client must also be able to initialize using the same bearer key.
	request := httptest.NewRequest("POST", "https://doov.example/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"legacy","version":"1"}}}`))
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, request)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "2025-11-25") {
		t.Fatal("legacy init", w.Code, w.Body.String())
	}
}
