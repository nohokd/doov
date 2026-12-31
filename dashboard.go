package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
)

//go:embed dashboard.html
var dashboardHTML string

//go:embed dashboard.js
var dashboardJS string

//go:embed dashboard.css
var dashboardCSS string

//go:embed docs/mascot.png
var dashboardMascot []byte

const dashboardPageSize = 25
const dashboardSession = 12 * time.Hour
const dashboardCookie = "doov_dashboard"

type dashboard struct {
	s         *Service
	key       [32]byte
	slots     chan struct{}
	mu        sync.Mutex
	attempts  map[string]loginAttempts
	resources resourceCache
}
type loginAttempts struct {
	count int
	until time.Time
}

func newDashboard(s *Service, key string) (*dashboard, error) {
	if len(key) < 32 {
		return nil, errors.New("DASHBOARD_ACCESS_KEY must contain at least 32 bytes")
	}
	return &dashboard{s: s, key: sha256.Sum256([]byte(key)), slots: make(chan struct{}, 32), attempts: map[string]loginAttempts{}}, nil
}

func (d *dashboard) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /dashboard", d.page)
	mux.HandleFunc("POST /dashboard/login", d.login)
	mux.HandleFunc("POST /dashboard/logout", d.logout)
	mux.HandleFunc("GET /dashboard/data", d.data)
	mux.HandleFunc("GET /dashboard/ws", d.ws)
	mux.HandleFunc("GET /dashboard/ui.css", func(w http.ResponseWriter, r *http.Request) {
		dashboardHeaders(w)
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		fmt.Fprint(w, dashboardCSS)
	})
	mux.HandleFunc("GET /dashboard/ui.js", func(w http.ResponseWriter, r *http.Request) {
		dashboardHeaders(w)
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		fmt.Fprint(w, dashboardJS)
	})
	mux.HandleFunc("GET /dashboard/mascot.png", func(w http.ResponseWriter, r *http.Request) {
		dashboardHeaders(w)
		w.Header().Set("Content-Type", "image/png")
		w.Write(dashboardMascot)
	})
}
func dashboardHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self' ws: wss:; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
}
func sameOrigin(r *http.Request) bool {
	u, e := url.Parse(r.Header.Get("Origin"))
	return e == nil && u != nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host == r.Host && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}
func (d *dashboard) sign(value string) string {
	m := hmac.New(sha256.New, d.key[:])
	m.Write([]byte("doov-dashboard-v1:" + value))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}
func (d *dashboard) token(expires time.Time) (string, error) {
	b := make([]byte, 24)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	value := strconv.FormatInt(expires.Unix(), 10) + "." + base64.RawURLEncoding.EncodeToString(b)
	return value + "." + d.sign(value), nil
}
func (d *dashboard) session(r *http.Request) (time.Time, bool) {
	c, e := r.Cookie(dashboardCookie)
	if e != nil || len(c.Value) > 256 {
		return time.Time{}, false
	}
	p := strings.Split(c.Value, ".")
	if len(p) != 3 {
		return time.Time{}, false
	}
	if !hmac.Equal([]byte(p[2]), []byte(d.sign(p[0]+"."+p[1]))) {
		return time.Time{}, false
	}
	n, e := strconv.ParseInt(p[0], 10, 64)
	expiry := time.Unix(n, 0)
	return expiry, e == nil && expiry.After(time.Now()) && expiry.Before(time.Now().Add(dashboardSession+time.Minute))
}
func dashboardSecure(r *http.Request) bool {
	// HTTPS is required except directly on loopback for local development.
	host, _, e := net.SplitHostPort(r.Host)
	if e != nil {
		host = r.Host
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	return !(r.TLS == nil && (host == "localhost" || host == "127.0.0.1" || host == "[::1]" || host == "::1") && net.ParseIP(ip).IsLoopback())
}
func dashboardSetCookie(w http.ResponseWriter, r *http.Request, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: dashboardCookie, Value: value, Path: "/dashboard", HttpOnly: true, Secure: dashboardSecure(r), SameSite: http.SameSiteStrictMode, MaxAge: age})
}
func (d *dashboard) allowAttempt(r *http.Request) bool {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	for k, v := range d.attempts {
		if !v.until.After(now) {
			delete(d.attempts, k)
		}
	}
	a, ok := d.attempts[ip]
	if !ok {
		if len(d.attempts) >= 4096 {
			return false
		}
		a.until = now.Add(time.Minute)
	}
	if a.count >= 10 {
		return false
	}
	a.count++
	d.attempts[ip] = a
	return true
}

const loginPage = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>Doov · Sign in</title>
  <link rel="stylesheet" href="/dashboard/ui.css">
</head>
<body class="sign-in">
  <main class="login">
    <div class="crest">
      <img src="/dashboard/mascot.png" alt="Doov, the knight crocodile" width="1254" height="1254">
    </div>
    <div class="login-content">
      <div class="brand">
        <svg viewBox="0 0 32 32" aria-hidden="true"><path d="M2 2h6v5h5V2h6v5h5V2h6v16l-4 7-10 6-10-6-4-7zm8 11v5l2 3 4 2.5 4-2.5 2-3v-5z" fill-rule="evenodd"/></svg>
        DOOV
      </div>
      <h1>Control room</h1>
      <p>Sign in to monitor pull requests, reviews and merges.</p>
      <form method="post" action="/dashboard/login">
        <label for="key">Dashboard access key</label>
        <div class="field">
          <svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="8" cy="15" r="5"/><path d="m12 11 9-9m-4 4 3 3m-6 0 2 2"/></svg>
          <input id="key" name="key" type="password" autocomplete="current-password" placeholder="Enter your access key" required autofocus>
        </div>
        <button>Sign in <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M4 12h16m-7-7 7 7-7 7"/></svg></button>
      </form>
    </div>
  </main>
</body>
</html>`

func (d *dashboard) login(w http.ResponseWriter, r *http.Request) {
	dashboardHeaders(w)
	if !sameOrigin(r) {
		http.Error(w, "Forbidden", 403)
		return
	}
	if !d.allowAttempt(r) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Too many attempts. Wait one minute.", 429)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid request", 400)
		return
	}
	sum := sha256.Sum256([]byte(r.PostForm.Get("key")))
	if subtle.ConstantTimeCompare(sum[:], d.key[:]) != 1 {
		http.Error(w, "Invalid access key. Return to /dashboard and try again.", 401)
		return
	}
	token, e := d.token(time.Now().Add(dashboardSession))
	if e != nil {
		http.Error(w, "Session unavailable", 503)
		return
	}
	dashboardSetCookie(w, r, token, int(dashboardSession.Seconds()))
	http.Redirect(w, r, "/dashboard", 303)
}
func (d *dashboard) logout(w http.ResponseWriter, r *http.Request) {
	dashboardHeaders(w)
	if !sameOrigin(r) {
		http.Error(w, "Forbidden", 403)
		return
	}
	dashboardSetCookie(w, r, "", -1)
	http.Redirect(w, r, "/dashboard", 303)
}
func (d *dashboard) page(w http.ResponseWriter, r *http.Request) {
	dashboardHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, ok := d.session(r); !ok {
		fmt.Fprint(w, loginPage)
		return
	}
	fmt.Fprint(w, dashboardHTML)
}

// Inventory is independent of engine admission. It never enqueues or modifies
// PRs, candidates, checks, labels or GitHub refs.
type inventoryPR struct {
	Number       int
	Title, State string
	Draft        bool
	Head, Base   side
	UpdatedAt    time.Time  `json:"updated_at"`
	MergedAt     *time.Time `json:"merged_at"`
}

func (g github) inventory(ctx context.Context, now time.Time, full bool) (map[int]inventoryPR, error) {
	list := map[int]inventoryPR{}
	cutoff := now.Add(-7 * 24 * time.Hour)
	for _, state := range []string{"open", "closed"} {
		for page := 1; ; page++ {
			var prs []inventoryPR
			err := g.call(ctx, "GET", fmt.Sprintf("/pulls?state=%s&sort=updated&direction=desc&per_page=100&page=%d", state, page), nil, &prs)
			if err != nil {
				return nil, err
			}
			stop := false
			for _, p := range prs {
				if p.Number <= 0 || p.State != state || p.UpdatedAt.IsZero() || !sha.MatchString(p.Head.SHA) || p.Base.Ref == "" {
					return nil, errors.New("invalid inventory response")
				}
				if state == "closed" && !full && p.UpdatedAt.Before(cutoff) {
					stop = true
					break
				}
				if p.MergedAt != nil && p.MergedAt.Before(cutoff) {
					continue
				}
				list[p.Number] = p
			}
			if stop || len(prs) < 100 {
				break
			}
			if page == 1000 {
				return nil, errors.New("inventory exceeds safe page limit")
			}
		}
	}
	return list, nil
}
func (s *Service) syncRepo(ctx context.Context, repo string) error {
	// Scope this token to the configured repo and read-only PR metadata.
	g, e := s.loginPermissions(ctx, repo, object{"pull_requests": "read"})
	if e != nil {
		return e
	}
	var initialized bool
	if e := s.db.QueryRow(ctx, "select exists(select from dashboard_sync where repo=$1 and synced>=now()-interval '6 days')", repo).Scan(&initialized); e != nil {
		return e
	}
	prs, e := g.inventory(ctx, time.Now(), !initialized)
	if e != nil {
		return e
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, "delete from dashboard_prs where repo=$1 and ($2::boolean or github_state='open' or merged_at is not null)", repo, !initialized); e != nil {
			return e
		}
		for _, p := range prs {
			if _, e := tx.Exec(ctx, `insert into dashboard_prs(repo,num,title,github_state,draft,head,base,target,branch,updated,merged_at) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) on conflict(repo,num) do update set title=excluded.title,github_state=excluded.github_state,draft=excluded.draft,head=excluded.head,base=excluded.base,target=excluded.target,branch=excluded.branch,updated=excluded.updated,merged_at=excluded.merged_at`, repo, p.Number, p.Title, p.State, p.Draft, p.Head.SHA, p.Base.SHA, p.Base.Ref, p.Head.Ref, p.UpdatedAt, p.MergedAt); e != nil {
				return e
			}
		}
		_, e := tx.Exec(ctx, `insert into dashboard_sync(repo,synced,error) values($1,now(),'') on conflict(repo) do update set synced=excluded.synced,error=''`, repo)
		return e
	})
}
func (s *Service) inventoryLoop(ctx context.Context) {
	for {
		for repo := range s.Repos {
			if ctx.Err() != nil {
				return
			}
			refresh, cancel := context.WithTimeout(ctx, 90*time.Second)
			e := s.syncRepo(refresh, repo)
			cancel()
			if e != nil {
				log.Printf("PR inventory %s: %v", repo, e)
				save, cancel := context.WithTimeout(ctx, 5*time.Second)
				_, _ = s.db.Exec(save, `insert into dashboard_sync(repo,error) values($1,'Inventory refresh failed') on conflict(repo) do update set error=excluded.error`, repo)
				cancel()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

type dashboardQuery struct {
	Repo                     string
	PRPage, RunPage, JobPage int
}

func pageNumber(v string) int {
	n, e := strconv.Atoi(v)
	if e != nil || n < 1 {
		return 1
	}
	if n > 100000 {
		return 100000
	}
	return n
}
func (d *dashboard) query(r *http.Request) (dashboardQuery, bool) {
	v := r.URL.Query()
	q := dashboardQuery{v.Get("repo"), pageNumber(v.Get("prs")), pageNumber(v.Get("runs")), pageNumber(v.Get("jobs"))}
	_, ok := d.s.Repos[q.Repo]
	return q, q.Repo == "" || ok
}

type dashboardPR struct {
	Repo                                       string
	Num                                        int
	Title, State, Status, Target, Branch, Head string
	Cycles                                     int
	Hot                                        bool
	Updated                                    time.Time
	MergedAt                                   *time.Time
}
type dashboardRun struct {
	ID                 int64
	Repo               string
	Num                int
	Role, Head, Result string
	Created            time.Time
}
type dashboardJob struct {
	ID          int64
	Repo        string
	Num         int
	Kind, State string
	Tries       int
	Due         time.Time
	Error       string
}
type dashboardRepo struct {
	Name, Target string
	Synced       *time.Time
	Error        string
}
type dashboardData struct {
	Repos                       []dashboardRepo
	PRs, Merged                 []dashboardPR
	Runs                        []dashboardRun
	Jobs                        []dashboardJob
	PRCount, RunCount, JobCount int
	Merged24h                   int
	Queue                       dashboardQueue
	Resources                   dashboardResources
}
type dashboardQueue struct {
	Due, Delayed, Active, Reviews, Repairs int
	OldestDue                              *time.Time
	Workers, ReviewWorkers, RepairWorkers  workerCount
}

type dashboardResources struct {
	resourceSample
	SampledAt      *time.Time
	Pending, Stale bool
}

type resourceCache struct {
	mu       sync.Mutex
	next     time.Time
	fetching bool
	view     dashboardResources
}

// Only authenticated dashboard reads drive sampling. Return immediately, even
// on a cold cache; the next WebSocket snapshot will include the result.
func (c *resourceCache) snapshot(fetch func(context.Context) resourceSample) dashboardResources {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if at := c.view.SampledAt; at != nil {
		if now.Sub(*at) >= time.Minute {
			c.view = dashboardResources{}
		} else if now.Sub(*at) >= 18*time.Second {
			c.view.Stale = true
		}
	}
	if !c.fetching && !now.Before(c.next) {
		c.fetching = true
		c.view.Pending = c.next.IsZero()
		c.next = now.Add(12 * time.Second)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			sample := fetch(ctx)
			c.mu.Lock()
			defer c.mu.Unlock()
			c.fetching = false
			if sample == (resourceSample{}) || ctx.Err() != nil {
				c.view.Pending = false
				c.view.Stale = c.view.SampledAt != nil
				return
			}
			c.view = dashboardResources{resourceSample: sample, SampledAt: &now}
		}()
	}
	return c.view
}

func (d *dashboard) load(ctx context.Context, q dashboardQuery) (dashboardData, error) {
	a := dashboardData{Repos: []dashboardRepo{}, PRs: []dashboardPR{}, Merged: []dashboardPR{}, Runs: []dashboardRun{}, Jobs: []dashboardJob{}}
	names := []string{}
	for name := range d.s.Repos {
		names = append(names, name)
	}
	sort.Strings(names)
	// Exclude repositories removed from the trusted configuration, even if
	// historical rows remain in this database.
	scoped := names
	if q.Repo != "" {
		scoped = []string{q.Repo}
	}
	err := pgx.BeginTxFunc(ctx, d.s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		for _, name := range names {
			r := dashboardRepo{Name: name, Target: d.s.Repos[name].Target}
			err := tx.QueryRow(ctx, "select synced,error from dashboard_sync where repo=$1", name).Scan(&r.Synced, &r.Error)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			a.Repos = append(a.Repos, r)
		}
		// The dashboard reflects actual GitHub PR lifecycle and exact-head Doov
		// review state, rather than calling an old approval valid after a push.
		const fields = `p.repo,p.num,p.title,p.github_state,case
  when p.merged_at is not null then 'merged'
  when p.github_state='closed' then 'closed'
  when p.draft then 'draft'
  when p.target<>($2::jsonb->>p.repo) then 'other target'
  when r.status is null or r.snapshot->>'Head'<>p.head or r.snapshot->>'Base'<>p.base or r.snapshot->>'Target'<>p.target then 'not reviewed'
  when r.status='OK' and exists(select from candidates c where c.repo=p.repo and c.target=p.target and c.state='testing' and c.members @> jsonb_build_array(jsonb_build_object('Num',p.num,'Head',p.head))) then 'candidate CI'
  when r.status='merged' then 'merge submitted'
  else r.status end,p.target,p.branch,p.head,coalesce(r.cycles,0),coalesce(r.hot,false),p.updated,p.merged_at`
		const join = ` from dashboard_prs p left join prs r on r.repo=p.repo and r.num=p.num where p.repo=any($1)`
		targets := map[string]string{}
		for name, p := range d.s.Repos {
			targets[name] = p.Target
		}
		scan := func(rows pgx.Rows, out *[]dashboardPR) error {
			defer rows.Close()
			for rows.Next() {
				var p dashboardPR
				if e := rows.Scan(&p.Repo, &p.Num, &p.Title, &p.State, &p.Status, &p.Target, &p.Branch, &p.Head, &p.Cycles, &p.Hot, &p.Updated, &p.MergedAt); e != nil {
					return e
				}
				*out = append(*out, p)
			}
			return rows.Err()
		}
		if e := tx.QueryRow(ctx, `select count(*) filter(where merged_at is null),
			count(*) filter(where merged_at between now()-interval '24 hours' and now())
			from dashboard_prs where repo=any($1)`, scoped).Scan(&a.PRCount, &a.Merged24h); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, "select "+fields+join+` and p.merged_at is null order by (p.github_state='open') desc,p.updated desc,p.repo,p.num desc limit $3 offset $4`, scoped, targets, dashboardPageSize, (q.PRPage-1)*dashboardPageSize)
		if e != nil {
			return e
		}
		if e = scan(rows, &a.PRs); e != nil {
			return e
		}
		rows, e = tx.Query(ctx, "select "+fields+join+` and p.merged_at>=now()-interval '7 days' order by p.merged_at desc,p.repo,p.num desc limit 10`, scoped, targets)
		if e != nil {
			return e
		}
		if e = scan(rows, &a.Merged); e != nil {
			return e
		}
		if e = tx.QueryRow(ctx, "select count(*) from runs where repo=any($1)", scoped).Scan(&a.RunCount); e != nil {
			return e
		}
		rows, e = tx.Query(ctx, `select id,repo,num,role,head,left(coalesce(result::text,''),8000),created from runs where repo=any($1) order by id desc limit $2 offset $3`, scoped, dashboardPageSize, (q.RunPage-1)*dashboardPageSize)
		if e != nil {
			return e
		}
		for rows.Next() {
			var r dashboardRun
			if e = rows.Scan(&r.ID, &r.Repo, &r.Num, &r.Role, &r.Head, &r.Result, &r.Created); e != nil {
				rows.Close()
				return e
			}
			a.Runs = append(a.Runs, r)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		// Counts follow the repository selection. Limits are shared by all repos.
		m := &a.Queue
		m.Workers, m.ReviewWorkers, m.RepairWorkers = d.s.Workers, d.s.ReviewWorkers, d.s.RepairWorkers
		if e = tx.QueryRow(ctx, `select count(*),
			count(*) filter(where state='waiting' and due<=now()),
			count(*) filter(where state='waiting' and due>now()),
			min(due) filter(where state='waiting' and due<=now()),
			count(*) filter(where state='running'),
			count(*) filter(where state='running' and kind in ('review','verify')),
			count(*) filter(where state='running' and kind in ('repair','conflict'))
			from jobs where repo=any($1)`, scoped).Scan(&a.JobCount, &m.Due, &m.Delayed, &m.OldestDue,
			&m.Active, &m.Reviews, &m.Repairs); e != nil {
			return e
		}
		rows, e = tx.Query(ctx, `select id,repo,num,kind,state,tries,due,left(coalesce(error,''),2000) from jobs where repo=any($1) order by id desc limit $2 offset $3`, scoped, dashboardPageSize, (q.JobPage-1)*dashboardPageSize)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var j dashboardJob
			if e = rows.Scan(&j.ID, &j.Repo, &j.Num, &j.Kind, &j.State, &j.Tries, &j.Due, &j.Error); e != nil {
				return e
			}
			a.Jobs = append(a.Jobs, j)
		}
		return rows.Err()
	})
	if err == nil && d.s.runnerClient != nil {
		a.Resources = d.resources.snapshot(d.s.runnerClient.resources)
	}
	return a, err
}
func (d *dashboard) data(w http.ResponseWriter, r *http.Request) {
	dashboardHeaders(w)
	if _, ok := d.session(r); !ok {
		http.Error(w, "Unauthorized", 401)
		return
	}
	q, ok := d.query(r)
	if !ok {
		http.Error(w, "Unknown repository", 400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	a, e := d.load(ctx, q)
	if e != nil {
		log.Printf("dashboard query: %v", e)
		http.Error(w, "Dashboard data unavailable", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(a)
}
func (d *dashboard) ws(w http.ResponseWriter, r *http.Request) {
	dashboardHeaders(w)
	expiry, ok := d.session(r)
	if !ok {
		http.Error(w, "Unauthorized", 401)
		return
	}
	q, ok := d.query(r)
	if !ok || !sameOrigin(r) {
		http.Error(w, "Invalid request", 403)
		return
	}
	select {
	case d.slots <- struct{}{}:
		defer func() { <-d.slots }()
	default:
		http.Error(w, "Too many connections", 503)
		return
	}
	up := websocket.Upgrader{CheckOrigin: sameOrigin, HandshakeTimeout: 5 * time.Second}
	c, e := up.Upgrade(w, r, nil)
	if e != nil {
		return
	}
	defer c.Close()
	ctx, cancel := context.WithDeadline(r.Context(), expiry)
	defer cancel()
	c.SetReadLimit(1024)
	_ = c.SetReadDeadline(time.Now().Add(60 * time.Second))
	c.SetPongHandler(func(string) error { return c.SetReadDeadline(time.Now().Add(60 * time.Second)) })
	go func() {
		defer cancel()
		for {
			if _, _, e := c.ReadMessage(); e != nil {
				return
			}
		}
	}()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	var prior [32]byte
	send := func() error {
		sub, done := context.WithTimeout(ctx, 5*time.Second)
		defer done()
		a, e := d.load(sub, q)
		var b []byte
		if e != nil {
			b = []byte(`{"Error":"Dashboard data unavailable; retrying"}`)
		} else {
			b, e = json.Marshal(a)
			if e != nil {
				return e
			}
		}
		hash := sha256.Sum256(b)
		if prior == hash {
			return nil
		}
		prior = hash
		_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return c.WriteMessage(websocket.TextMessage, b)
	}
	if send() != nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			_ = c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "Session expired or closed"), time.Now().Add(time.Second))
			return
		case <-ticker.C:
			if send() != nil {
				return
			}
		case <-ping.C:
			if c.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
				return
			}
		}
	}
}
