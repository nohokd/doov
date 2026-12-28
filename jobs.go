package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var sha = regexp.MustCompile(`^[a-f0-9]{40}$`)

type Command struct{ Actor, Action, Head, Skip, Reason string }
type Event struct {
	Action, Ref  string
	Installation struct{ ID int64 }
	Repository   struct {
		Name string `json:"full_name"`
	}
	Number int
	PR     struct{ Head side } `json:"pull_request"`
	Sender struct{ Login, Type string }
	Label  struct{ Name string }
	Issue  struct {
		Number int
		PR     *struct{} `json:"pull_request"`
	}
	Comment struct {
		Body string
		User struct{ Login, Type string }
	}
	Check struct{ Name string } `json:"check_run"`
}

func (ev Event) route(kind string, p Policy) (string, int, Command) {
	var cmd Command
	switch kind {
	case "pull_request":
		if strings.HasPrefix(ev.PR.Head.Ref, "doov/") {
			break
		}
		switch ev.Action {
		case "converted_to_draft", "closed":
			return "invalidate", ev.Number, cmd
		case "opened", "reopened", "synchronize", "ready_for_review", "edited":
			return "sync", ev.Number, cmd
		case "labeled":
			if ev.Sender.Type == "User" && ev.Label.Name == "doov:hotfix" && sha.MatchString(ev.PR.Head.SHA) {
				return "command", ev.Number, Command{Actor: ev.Sender.Login, Action: "hotfix", Head: ev.PR.Head.SHA}
			}
		}
	case "push":
		if strings.HasPrefix(ev.Ref, "refs/heads/") && !strings.HasPrefix(ev.Ref, "refs/heads/doov/") {
			return "refresh", 0, cmd
		}
	case "check_run", "workflow_run":
		if ev.Action == "completed" && ev.Check.Name != "doov/review" {
			return "checks", 0, cmd
		}
	case "issue_comment":
		if ev.Action != "created" || ev.Issue.PR == nil || ev.Sender.Type != "User" || ev.Comment.User.Type != "User" || ev.Comment.User.Login != ev.Sender.Login {
			break
		}
		f := strings.Fields(ev.Comment.Body)
		if len(f) < 3 || f[0] != "/doov" || !sha.MatchString(f[2]) {
			break
		}
		cmd = Command{Actor: ev.Sender.Login, Action: f[1], Head: f[2]}
		switch f[1] {
		case "approve", "hotfix", "retry":
			if len(f) != 3 {
				break
			}
			return "command", ev.Issue.Number, cmd
		case "break-glass":
			if len(f) >= 5 {
				cmd.Skip = f[3]
				cmd.Reason = strings.Join(f[4:], " ")
				return "command", ev.Issue.Number, cmd
			}
		}
	}
	return "", 0, cmd
}
func validMAC(secret, data []byte, sig string) bool {
	mac := hmac.New(sha256.New, secret)
	mac.Write(data)
	return hmac.Equal([]byte("sha256="+hex.EncodeToString(mac.Sum(nil))), []byte(sig))
}
func (s *Service) webhook(w http.ResponseWriter, r *http.Request) {
	b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 25<<20))
	id := r.Header.Get("X-GitHub-Delivery")
	if e != nil || id == "" || strings.Contains(id, ":") || len(id) > 128 || !validMAC(s.secret, b, r.Header.Get("X-Hub-Signature-256")) {
		w.WriteHeader(401)
		return
	}
	var ev Event
	if json.Unmarshal(b, &ev) != nil {
		w.WriteHeader(400)
		return
	}
	repo := ev.Repository.Name
	p, ok := s.Repos[repo]
	kind, n, cmd := ev.route(r.Header.Get("X-GitHub-Event"), p)
	if !ok || p.Installation != ev.Installation.ID || kind == "" || (kind == "command" || kind == "invalidate" || kind == "sync") && n <= 0 {
		w.WriteHeader(204)
		return
	}
	ctx := r.Context()
	e = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, e := tx.Exec(ctx, "insert into deliveries(id) values($1) on conflict do nothing", id)
		if e != nil || tag.RowsAffected() == 0 {
			return e
		}
		// The delivery header isn't covered by GitHub's signature.
		if kind == "command" || kind == "invalidate" {
			tag, e = tx.Exec(ctx, "insert into deliveries(id) values($1) on conflict do nothing", fmt.Sprintf("%s:%x", kind, sha256.Sum256(b)))
			if e != nil || tag.RowsAffected() == 0 {
				return e
			}
		}
		if _, e = tx.Exec(ctx, "insert into repos values($1) on conflict do nothing", repo); e != nil {
			return e
		}
		if kind == "refresh" {
			branch := strings.TrimPrefix(ev.Ref, "refs/heads/")
			return enqueue(ctx, tx, repo, n, kind, id, Payload{Snapshot: Snapshot{Branch: branch}})
		}
		return enqueue(ctx, tx, repo, n, kind, id, Payload{Command: cmd})
	})
	if e != nil {
		log.Print(e)
		w.WriteHeader(503)
		return
	}
	w.WriteHeader(202)
}

type Payload struct {
	Command  Command
	Snapshot Snapshot
	Answers  []Answer
}

func enqueue(ctx context.Context, tx pgx.Tx, repo string, n int, kind, key string, p Payload) error {
	_, e := tx.Exec(ctx, `insert into jobs(repo,num,kind,key,payload) values($1,$2,$3,$4,$5) on conflict do nothing`, repo, n, kind, kind+":"+key, p)
	return e
}

type Job struct {
	ID         int64
	Repo, Kind string
	N, Tries   int
	Payload
}

const claim = `with available as (
 select j.id from jobs j join repos r on r.name=j.repo
 where j.state='waiting' and j.due<=now()
 and not exists(select from jobs a where a.repo=j.repo and a.state='running')
 order by j.due,j.id limit 1 for update of r,j skip locked
) update jobs set state='running',tries=tries+1,lease=now()+$1*interval '1 second'
 where id=(select id from available) returning id,repo,num,kind,tries,payload`
const recoverJobs = `update jobs set state=case when tries>=3 then 'dead' else 'waiting' end,error='expired lease'
 where id in (select id from jobs where state='running' and lease<now() for update skip locked)`

type task struct {
	context.Context
	pgx.Tx
	Job
	Policy
	s     *Service
	gh    github
	again bool
}

func (s *Service) worker(ctx context.Context) {
	for {
		var j Job
		_, e := s.db.Exec(ctx, recoverJobs)
		if e == nil {
			e = s.db.QueryRow(ctx, claim, s.Timeout+30).Scan(&j.ID, &j.Repo, &j.N, &j.Kind, &j.Tries, &j.Payload)
		}
		if e != nil {
			if !errors.Is(e, pgx.ErrNoRows) {
				log.Print(e)
			}
			time.Sleep(time.Second)
			continue
		}
		e = s.execute(ctx, j)
		if e != nil {
			log.Printf("job %d attempt %d: %v", j.ID, j.Tries, e)
			_, e = s.db.Exec(ctx, `update jobs set state=case when tries>=3 then 'dead' else 'waiting' end,due=now()+tries*interval '10 seconds',error=$3 where id=$1 and tries=$2 and state='running'`, j.ID, j.Tries, e.Error())
			if e != nil {
				log.Print(e)
			}
		}
	}
}
func (s *Service) execute(parent context.Context, j Job) error {
	ctx, cancel := context.WithTimeout(parent, time.Duration(s.Timeout)*time.Second)
	defer cancel()
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var id int64
		if e := tx.QueryRow(ctx, `select id from jobs where id=$1 and tries=$2 and state='running' and lease>now() for update`, j.ID, j.Tries).Scan(&id); e != nil {
			return e
		}
		t := task{Context: ctx, Tx: tx, Job: j, Policy: s.Repos[j.Repo], s: s}
		if t.Installation == 0 {
			return errors.New("repository disabled")
		}
		g, e := s.login(ctx, j.Repo)
		if e != nil {
			return e
		}
		t.gh = g
		if e = t.run(); e != nil {
			return e
		}
		if t.again {
			return t.exec(`update jobs set state='waiting',due=clock_timestamp()+interval '45 seconds',tries=0 where id=$1`, j.ID)
		}
		return t.exec(`update jobs set state='done' where id=$1`, j.ID)
	})
}
func (t *task) exec(q string, args ...any) error  { _, e := t.Exec(t.Context, q, args...); return e }
func (t *task) row(q string, args ...any) pgx.Row { return t.QueryRow(t.Context, q, args...) }
func (t *task) add(kind string, s Snapshot, answers []Answer) error {
	return enqueue(t.Context, t.Tx, t.Repo, s.Num, kind, fmt.Sprintf("%d:%d", s.Num, t.ID), Payload{Snapshot: s, Answers: answers})
}
func (t *task) run() error {
	switch t.Kind {
	case "labels":
		if !t.Live {
			return nil
		}
		a, e := t.load(t.N)
		if e != nil {
			return e
		}
		return t.gh.labels(t.Context, t.N, a.Status)
	case "cleanup":
		if !t.Live || !t.Merge {
			return nil
		}
		return t.cleanup()
	case "checks":
		if !t.Live || !t.Merge {
			return nil
		}
		return t.wake()
	case "refresh":
		return t.exec(`insert into jobs(repo,num,kind,key,payload) select repo,num,'sync',concat('push:',num,':',$2::bigint),'{}' from prs where repo=$1 and status!='inactive' and ($3::text=$4::text or (snapshot->>'Source'=$1 and snapshot->>'Branch'=$3)) on conflict do nothing`, t.Repo, t.ID, t.Snapshot.Branch, t.Target)
	case "queue":
		return t.queue()
	}
	s, e := t.gh.current(t.Context, t.N, t.Policy)
	if e != nil {
		return e
	}
	a, e := t.load(t.N)
	if e != nil {
		return e
	}
	if t.Kind == "invalidate" && a.Status != "merged" {
		// Even a short draft/close followed by reopening the same SHA
		// revokes the previous approval and emergency overrides.
		a.Ready = false
		return t.reset(a, s)
	}
	if a.Snapshot != s {
		if e = t.reset(a, s); e != nil {
			return e
		}
		if t.Kind != "command" {
			return nil
		}
		a, e = t.load(t.N)
		if e != nil {
			return e
		}
	}
	if !s.Ready || t.ID < a.Generation {
		return nil
	}
	if t.Kind == "command" {
		return t.command(a)
	}
	if t.Kind == "sync" && a.Status == "pushed" && a.Expected != "" && a.Head != a.Expected {
		return errors.New("waiting for repair head to become visible")
	}
	if t.Kind == "sync" || s != t.Snapshot || a.Status != t.Kind {
		return nil
	}
	return t.model(a)
}
