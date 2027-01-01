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
		ID   int64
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
		if ev.Action != "created" || ev.Issue.PR == nil || ev.Sender.Type != "User" || ev.Sender.Login == "" || ev.Comment.User.Type != "User" || ev.Comment.User.Login != ev.Sender.Login {
			break
		}
		f := strings.Fields(ev.Comment.Body)
		if len(f) < 2 || f[0] != "/doov" {
			break
		}
		cmd = Command{Actor: ev.Sender.Login, Action: f[1]}
		args := f[2:]
		if len(args) > 0 && sha.MatchString(args[0]) {
			cmd.Head, args = args[0], args[1:]
		}
		switch cmd.Action {
		case "approve", "hotfix", "retry":
			if len(args) == 0 {
				return "command", ev.Issue.Number, cmd
			}
		case "break-glass":
			if len(args) >= 2 && (args[0] == "candidate" || args[0] == "prerequisites") {
				cmd.Skip = args[0]
				cmd.Reason = strings.Join(args[1:], " ")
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
	var lookupErr error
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
		if kind == "checks" {
			// Completion events carry no verdict. One exclusive wake covers
			// them all: the poll cannot read GitHub until this job commits.
			// Keep the key distinct from a poll already reading GitHub.
			return enqueue(ctx, tx, repo, 0, kind, "wake", Payload{})
		}
		if kind == "command" {
			if ev.Comment.ID > 0 {
				tag, e = tx.Exec(ctx, "insert into deliveries(id) values($1) on conflict do nothing", fmt.Sprintf("comment:%d", ev.Comment.ID))
				if e != nil || tag.RowsAffected() == 0 {
					return e
				}
			}
			t := task{Context: ctx, Tx: tx, Job: Job{Repo: repo, N: n}, Policy: p, s: s}
			a, e := t.load(n)
			if e != nil {
				return e
			}
			payload, err := t.bindCommand(cmd, a)
			if err != nil {
				// Consume this delivery on lookup failure: a redelivery
				// must not bind the command to a later revision.
				if !errors.Is(err, notFound) {
					lookupErr = err
				}
				return nil
			}
			if payload.Snapshot.Num == 0 {
				return nil
			}
			return enqueue(ctx, tx, repo, n, kind, id, payload)
		}
		return enqueue(ctx, tx, repo, n, kind, id, Payload{})
	})
	if e != nil {
		log.Print(e)
		w.WriteHeader(503)
		return
	}
	if lookupErr != nil {
		log.Printf("command snapshot %s#%d: %v", repo, n, lookupErr)
		w.WriteHeader(503)
		return
	}
	w.WriteHeader(202)
}

// Bind to the committed PR state in the same transaction as delivery dedupe.
// Only commands that can start tracking a PR may use the GitHub fallback.
func (t *task) bindCommand(c Command, a PR) (Payload, error) {
	var review *commandReview
	if a.Num != 0 {
		review = &commandReview{Generation: a.Generation, CheckID: a.Check}
	} else if c.Action == "retry" || c.Action == "hotfix" {
		ctx, cancel := context.WithTimeout(t.Context, 5*time.Second)
		defer cancel()
		g, err := t.s.login(ctx, t.Repo)
		if err != nil {
			return Payload{}, err
		}
		a.Snapshot, err = g.current(ctx, t.N, t.Policy)
		if err != nil {
			return Payload{}, err
		}
	}
	if !a.Ready || c.Head != "" && c.Head != a.Head || !t.commandAllowed(c, a) {
		return Payload{}, nil
	}
	c.Head = a.Head
	return Payload{Command: c, Snapshot: a.Snapshot, CommandReview: review}, nil
}

type commandReview struct {
	Generation int64
	CheckID    int64
}

type Payload struct {
	Command       Command
	Snapshot      Snapshot
	CommandReview *commandReview `json:",omitempty"`
	Answers       []Answer
	Write         *candidateWrite `json:",omitempty"`
	Push          *repairWrite    `json:",omitempty"`
	External      string          `json:",omitempty"`
	ModelEnd      *modelEnd       `json:",omitempty"`
}

type modelEnd struct {
	Stage, Reason       string
	Generation, CheckID int64
}

func enqueue(ctx context.Context, tx pgx.Tx, repo string, n int, kind, key string, p Payload) error {
	_, e := tx.Exec(ctx, `insert into jobs(repo,num,kind,key,payload) values($1,$2,$3,$4,$5) on conflict do nothing`, repo, n, kind, kind+":"+key, p)
	return e
}

type Job struct {
	ID         int64
	Repo, Kind string
	N, Tries   int
	Started    time.Time
	Payload
}

// Only these four kinds may share a repository. Unrecognized kinds are
// exclusive. Give controls a bounded head start to drain bursts of sync/labels
// before starting long jobs. Never let newer models bypass a waiting control.
const modelKinds = `('review','verify','repair','conflict')`
const claim = `with active as materialized (
 select repo,num,kind,started_at,payload #>> '{Snapshot,Branch}' as branch
 from jobs where state='running'
), pr_writes as materialized (
 select repo,num,id,kind,payload #>> '{Snapshot,Branch}' as branch
 from jobs where kind in ('push','pending') and state<>'done'
), first_control as (
 select distinct on (repo) repo,due,id from jobs j
 where state='waiting' and due<=statement_timestamp() and kind not in ` + modelKinds + `
 and not exists (select from pr_writes w where w.repo=j.repo and w.num=j.num and w.id<>j.id)
 order by repo,due,id
), available as (
 select j.id from jobs j left join first_control c on c.repo=j.repo
 where j.state='waiting' and j.due<=statement_timestamp() and j.repo is not null
 -- Reconcile a possible push before even a sync can invalidate its evidence.
 -- An exhausted write holds this repository for operator inspection.
 and not exists (select from jobs w where w.repo=j.repo and w.id<>j.id
                 and w.kind in ('create','advance') and w.state<>'done')
 -- A delayed PR write must settle before another reset or branch writer.
 and not exists (select from pr_writes w where w.repo=j.repo and w.id<>j.id
                 and (w.num=j.num or (w.kind='push' and j.kind in ('repair','conflict')
                      and w.branch=j.payload #>> '{Snapshot,Branch}')))
 and (select count(*) from active) < $2
 and case
   when j.kind in ('review','verify') then (select count(*) from active where kind in ('review','verify')) < $3
   when j.kind in ('repair','conflict') then (select count(*) from active where kind in ('repair','conflict')) < $4
   else true end
 and (j.kind not in ` + modelKinds + ` or c.id is null or (j.due,j.id)<(c.due,c.id))
 and not exists (
   select from active a where a.repo=j.repo and (
     a.started_at is null or a.num=j.num or a.kind not in ` + modelKinds + ` or j.kind not in ` + modelKinds + `
     or (a.kind in ('repair','conflict') and j.kind in ('repair','conflict')
         and a.branch=j.payload #>> '{Snapshot,Branch}')
   )
 )
 order by j.due + case when j.kind in ` + modelKinds + ` then interval '30 seconds' else interval '0' end,j.id
 limit 1 for update of j skip locked
) update jobs set state='running',tries=tries+1,started_at=clock_timestamp(),
 lease=clock_timestamp()+$1*interval '1 second'
 where id=(select id from available) returning id,repo,num,kind,tries,started_at`

// Retire exhausted models and bind their exclusive successor in one statement.
// The old job ID must belong to the current generation even if the snapshot
// returned to the same head and base.
const finishModels = `
 insert into jobs(repo,num,kind,key,payload)
 select j.repo,j.num,'model-end','model-end:'||j.id,
   jsonb_build_object('Snapshot',p.snapshot,'ModelEnd',jsonb_build_object(
     'Stage',j.kind,'Reason',j.error,'Generation',p.generation,'CheckID',p.check_id))
 from retired j join prs p on p.repo=j.repo and p.num=j.num
 where j.state='dead' and j.kind in ` + modelKinds + ` and p.status=j.kind
   and j.id>=p.generation and j.payload->'Snapshot'=p.snapshot
 on conflict do nothing`

const recoverJobs = `with retired as (
 update jobs set state=case when tries>=3 and kind<>'model-end' then 'dead' else 'waiting' end,error='expired lease'
 where id in (select id from jobs where state='running' and (lease is null or lease<=statement_timestamp()) for update skip locked)
 returning id,repo,num,kind,state,payload,'Review worker lease expired on the final attempt.' as error
)` + finishModels

// All replicas sharing the jobs table serialize admission, never execution.
// READ COMMITTED takes a snapshot per statement: the lock MUST be acquired in
// a separate statement so a waiter sees the previous claimant's commit.
const admissionLock = `select pg_advisory_xact_lock(1685024630, 'jobs'::regclass::int)`

func (s *Service) take(ctx context.Context) (Job, error) {
	var j Job
	e := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, admissionLock); e != nil {
			return e
		}
		if _, e := tx.Exec(ctx, recoverJobs); e != nil {
			return e
		}
		e := tx.QueryRow(ctx, claim, s.Timeout+30, s.Workers, s.ReviewWorkers, s.RepairWorkers).
			Scan(&j.ID, &j.Repo, &j.N, &j.Kind, &j.Tries, &j.Started)
		if errors.Is(e, pgx.ErrNoRows) {
			return nil // commit lease recovery even when nothing can run
		}
		return e
	})
	if e == nil && j.ID == 0 {
		e = pgx.ErrNoRows
	}
	return j, e
}

type task struct {
	context.Context
	pgx.Tx
	Job
	Policy
	s     *Service
	gh    github
	again bool
	post  bool
}

func (s *Service) worker(admit, work context.Context) {
	for admit.Err() == nil {
		var j Job
		var e error
		if s.runnerClient != nil {
			e = s.runnerClient.runnerHealth(admit)
		}
		if e == nil {
			j, e = s.take(admit)
		}
		if e != nil {
			if !errors.Is(e, pgx.ErrNoRows) && e != runnerFailure && admit.Err() == nil {
				log.Print(e)
			}
			select {
			case <-admit.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		e = s.execute(work, j)
		if e != nil {
			log.Printf("job %d attempt %d: %v", j.ID, j.Tries, e)
			// The transaction has ended. Give bookkeeping its own deadline;
			// if Postgres is unreachable the original lease still applies.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if work.Err() != nil && !errors.Is(e, unexpectedRef) {
				e = s.interrupted(ctx, j, "shutdown", 0)
			} else if errors.Is(e, runnerOffline) {
				e = s.interrupted(ctx, j, "broker unavailable", 10)
			} else {
				e = s.retry(ctx, j, e)
			}
			cancel()
			if e != nil {
				log.Print(e)
			}
		}
	}
}

// Refund only this claim, preserving durable dispatch markers and write holds.
func (s *Service) interrupted(ctx context.Context, j Job, reason string, delay int) error {
	_, err := s.db.Exec(ctx, `update jobs set state='waiting',tries=tries-1,lease=null,
	 due=now()+$5*interval '1 second',error=$4 where id=$1 and tries=$2 and started_at=$3 and state='running'`,
		j.ID, j.Tries, j.Started, reason, delay)
	return err
}
func (s *Service) retry(ctx context.Context, j Job, cause error) error {
	// A successful queue poll resets tries, so also fence by claim time.
	reason := "Review work exhausted its technical retries."
	var inference inferenceFailure
	if errors.As(cause, &inference) {
		reason = inferenceMessage(inference)
	}
	_, e := s.db.Exec(ctx, `with retired as (
	 update jobs set state=case when kind<>'model-end' and (tries>=3 or $5) then 'dead' else 'waiting' end,
	 due=now()+least(tries,3)*interval '10 seconds',error=$3
	 where id=$1 and tries=$2 and started_at=$4 and state='running'
	 returning id,repo,num,kind,state,payload,$6::text as error
	)`+finishModels, j.ID, j.Tries, cause.Error(), j.Started, errors.Is(cause, unexpectedRef), reason)
	return e
}
func (s *Service) execute(parent context.Context, j Job) error {
	ctx, cancel := context.WithTimeout(parent, time.Duration(s.Timeout)*time.Second)
	defer cancel()
	t := task{Context: ctx, Job: j, Policy: s.Repos[j.Repo], s: s}
	execute := func(tx pgx.Tx) error {
		// Execute only the locked payload, with a full job timeout left on
		// the lease. The branch used for admission must match Go's decoding.
		var p Payload
		var branch string
		if e := tx.QueryRow(ctx, `select payload,coalesce(payload #>> '{Snapshot,Branch}','') from jobs
		 where id=$1 and tries=$2 and repo=$3 and num=$4 and kind=$5 and state='running'
		 and lease>clock_timestamp()+$6*interval '1 second' and started_at=$7 for update`,
			j.ID, j.Tries, j.Repo, j.N, j.Kind, s.Timeout, j.Started).Scan(&p, &branch); e != nil {
			return e
		}
		if branch != p.Snapshot.Branch {
			return errors.New("job branch mismatch")
		}
		t.Tx, t.Payload = tx, p
		if t.Installation == 0 {
			return errors.New("repository disabled")
		}
		// These controls only enqueue DB work. Their successors authenticate
		// independently when they read GitHub.
		if !t.post && j.Kind != "checks" && j.Kind != "refresh" {
			g, e := s.login(ctx, j.Repo)
			if e != nil {
				return e
			}
			t.gh = g
		}
		if e := t.run(); e != nil {
			return e
		}
		if t.post && p.External == "" {
			return nil // commit the external ID before sending the POST
		}
		if t.again {
			return t.exec(`update jobs set state='waiting',due=clock_timestamp()+interval '45 seconds',tries=0 where id=$1`, j.ID)
		}
		return t.exec(`update jobs set state='done' where id=$1`, j.ID)
	}
	opts := pgx.TxOptions{IsoLevel: pgx.ReadCommitted}
	if e := pgx.BeginTxFunc(ctx, s.db, opts, execute); e != nil || !t.post {
		return e
	}
	// Re-lock and fence the same claim. Another execution can only look up
	// the committed ID, even if the job's retry count is later reset.
	return pgx.BeginTxFunc(ctx, s.db, opts, execute)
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
		return t.exec(`insert into jobs(repo,num,kind,key,payload) select repo,num,'sync',concat('push:',num,':',$2::bigint),'{}' from prs where repo=$1 and status not in ('inactive','merged') and ($3::text=$4::text or (snapshot->>'Source'=$1 and snapshot->>'Branch'=$3)) on conflict do nothing`, t.Repo, t.ID, t.Snapshot.Branch, t.Target)
	case "queue":
		return t.queue()
	case "create", "advance":
		return t.writeCandidate()
	case "push":
		return t.writeRepair()
	case "pending":
		return t.pendingReview()
	case "model-end":
		return t.finishModel()
	case "command":
		return t.command()
	case "review", "verify", "repair", "conflict", "sync", "invalidate":
	default:
		return fmt.Errorf("unknown job kind %q", t.Kind)
	}
	s, e := t.gh.current(t.Context, t.N, t.Policy)
	if e != nil {
		return e
	}
	a, e := t.load(t.N)
	if e != nil {
		return e
	}
	// Our push can enqueue both a close and a target refresh before its
	// receipt commits. Neither should reset or re-review the merged head.
	if a.Status == "merged" && a.Head == s.Head {
		return nil
	}
	// A base change or a draft event can arrive while the PR API still
	// reports the pre-push head. Don't reset away the expected successor.
	if a.Status == "pushed" && a.Expected != "" && a.Head == s.Head {
		return errors.New("waiting for repair head to become visible")
	}
	switch t.Kind {
	case "review", "verify", "repair", "conflict":
		bound := a.Ready && a.Snapshot == t.Snapshot && t.ID >= a.Generation && a.Status == t.Kind
		if a.Snapshot != s {
			// Reset can invalidate a shared candidate. Defer it to an
			// exclusive job even if this worker noticed the change first.
			if bound {
				return t.resyncModel(a)
			}
			return t.add("sync", s, nil)
		}
		if !bound {
			return nil
		}
		// A late freshness failure can come after writes to findings or
		// runs. Roll those back before committing the exclusive resync.
		e := pgx.BeginFunc(t.Context, t.Tx, func(tx pgx.Tx) error {
			model := *t
			model.Tx = tx
			return model.model(a)
		})
		if !errors.Is(e, stale) {
			return e
		}
		now, err := t.gh.current(t.Context, t.N, t.Policy)
		if err != nil {
			return err
		}
		if now == a.Snapshot {
			return e // Git and GitHub still disagree; keep a runnable attempt.
		}
		return t.resyncModel(a)
	}
	if t.Kind == "invalidate" {
		// Even a short draft/close followed by reopening the same SHA
		// revokes the previous approval and emergency overrides.
		a.Ready = false
		return t.reset(a, s)
	}
	if a.Snapshot != s || t.Kind == "sync" && (a.Status == "stale" || t.Live && a.Status == "review" && a.Check == 0) {
		return t.reset(a, s)
	}
	return nil
}
