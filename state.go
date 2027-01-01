package main

import (
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"slices"
	"strings"
)

type PR struct {
	Snapshot
	Status     string
	Cycles     int
	Check      int64
	Expected   string
	Hot, Solo  bool
	Skip       string
	Generation int64
}

const columns = `snapshot,status,cycles,check_id,expected,hot,solo,skip_gate,generation`

func (a *PR) scan(row pgx.Row) error {
	return row.Scan(&a.Snapshot, &a.Status, &a.Cycles, &a.Check, &a.Expected, &a.Hot, &a.Solo, &a.Skip, &a.Generation)
}
func (t *task) load(n int) (PR, error) {
	var a PR
	e := a.scan(t.row("select "+columns+" from prs where repo=$1 and num=$2", t.Repo, n))
	if errors.Is(e, pgx.ErrNoRows) {
		e = nil
	}
	return a, e
}

var stale = errors.New("PR or target changed")

func (t *task) fresh(s Snapshot) error {
	now, e := t.gh.current(t.Context, s.Num, t.Policy)
	if e != nil {
		return e
	}
	if !s.Ready || s != now {
		return stale
	}
	return t.noPendingInvalidation(s.Num)
}

func (t *task) noPendingInvalidation(n int) error {
	if t.Tx != nil && t.Kind != "invalidate" {
		var pending bool
		if e := t.row(`select exists(select from jobs where repo=$1 and num=$2 and kind='invalidate' and state!='done' and id>coalesce((select generation from prs where repo=$1 and num=$2),0))`, t.Repo, n).Scan(&pending); e != nil {
			return e
		}
		if pending {
			return stale
		}
	}
	return nil
}
func (t *task) invalidate(n int) error {
	return t.exec(`with old as (update candidates set state='stale' where repo=$1 and state in ('building','testing') and ($2::int=0 or members @> jsonb_build_array(jsonb_build_object('Num',$2::int))) returning repo,id,sha)
	insert into jobs(repo,num,kind,key,payload) select repo,0,'cleanup','cleanup:'||id,jsonb_build_object('Snapshot',jsonb_build_object('Head',sha)) from old on conflict do nothing`, t.Repo, n)
}
func (t *task) reset(old PR, s Snapshot) error {
	if e := t.invalidate(s.Num); e != nil {
		return e
	}
	status := "inactive"
	cycles := 0
	if old.Expected == s.Head || old.Head == s.Head {
		cycles = old.Cycles
	}
	if t.Live && old.Check > 0 && old.Status != "merged" && (!s.Ready || old.Head != s.Head || old.Status == "review") {
		if e := t.complete(old.Head, old.Check, "STALE", "PR closed, draft, retargeted or superseded"); e != nil && !errors.Is(e, notFound) {
			return e
		}
	}
	if s.Ready {
		status = "review"
		if old.Status == "investigate" && old.Head == s.Head {
			status = "investigate"
		}
		if t.Live {
			if e := t.fresh(s); e != nil {
				return e
			}
		}
	}
	if e := t.exec(`insert into prs(repo,num,snapshot,status,cycles,check_id,generation) values($1,$2,$3,$4,$5,$6,$8)
 on conflict(repo,num) do update set snapshot=$3,status=$4,cycles=$5,check_id=$6,generation=greatest(prs.generation,$8),expected='',skip_gate='',hot=$7 and prs.hot,solo=$7 and prs.solo,
 ticket=case when $7 then prs.ticket else excluded.ticket end`, t.Repo, s.Num, s, status, cycles, 0, old.Ready && old.Head == s.Head && s.Ready, t.ID); e != nil {
		return e
	}
	if t.Live {
		if e := t.add("labels", s, nil); e != nil {
			return e
		}
		if s.Ready {
			return t.add("pending", s, nil)
		}
	}
	if status == "review" {
		return t.add("review", s, nil)
	}
	return nil
}

// A check's external_id is a correlation key, not a GitHub uniqueness
// constraint. Only the execution that saved it may POST. An empty list after a
// timeout could mean the accepted write isn't visible yet.
func (t *task) pendingReview() error {
	a, e := t.load(t.N)
	if e != nil {
		return e
	}
	if !t.Live || a.Num != t.N || a.Snapshot != t.Snapshot || !a.Ready || t.ID < a.Generation ||
		a.Check != 0 || (a.Status != "review" && a.Status != "investigate") {
		return errors.New("pending review state changed")
	}
	external := fmt.Sprintf("doov:review:%s:%d:%d:%d:%s:%s", t.s.app, a.Num, a.Generation, t.ID, a.Head, a.Base)
	if t.External == "" {
		if t.post {
			return errors.New("missing review dispatch")
		}
		if e = t.fresh(a.Snapshot); errors.Is(e, stale) {
			return t.add("sync", a.Snapshot, nil)
		} else if e != nil {
			return e
		}
		t.post = true
		return t.exec(`update jobs set payload=jsonb_set(payload,'{External}',to_jsonb($2::text)) where id=$1`, t.ID, external)
	}
	if t.External != external {
		return errors.New("review dispatch mismatch")
	}
	var runs []checkRun
	if t.post {
		run, err := t.gh.createReview(t.Context, a.Head, external)
		if err != nil {
			return err
		}
		runs = []checkRun{run}
	} else {
		runs, e = t.gh.latest(t.Context, a.Head)
		if e != nil {
			return e
		}
	}
	run, ok := latestReview(runs, t.s.app, a.Head)
	failed := !t.post && run.Status == "completed" && run.Conclusion == "failure"
	if !ok || run.External != external || !failed && (run.Status != "in_progress" || run.Conclusion != "") {
		return errors.New("cannot confirm exact pending review")
	}
	if e = t.fresh(a.Snapshot); errors.Is(e, stale) {
		if !failed {
			if e = t.complete(a.Head, run.ID, "STALE", "PR changed before review"); e != nil {
				return e
			}
		}
		return t.add("sync", a.Snapshot, nil)
	} else if e != nil {
		return e
	}
	if e = t.exec(`update prs set check_id=$3 where repo=$1 and num=$2`, t.Repo, a.Num, run.ID); e != nil {
		return e
	}
	if a.Status == "investigate" {
		if failed {
			return nil
		}
		return t.complete(a.Head, run.ID, a.Status, "Investigation required; retry after resolution")
	}
	if failed {
		return errors.New("pending review already failed")
	}
	return t.add("review", a.Snapshot, nil)
}
func (t *task) record(s Snapshot, role string, result any) (int64, error) {
	var id int64
	e := t.row(`insert into runs(repo,num,head,base,role,result) values($1,$2,$3,$4,$5,$6) returning id`, t.Repo, s.Num, s.Head, s.Base, role, result).Scan(&id)
	return id, e
}
func (t *task) status(s Snapshot, status string) error {
	return t.exec(`update prs set status=$3 where repo=$1 and num=$2`, t.Repo, s.Num, status)
}
func (t *task) publish(a PR, status, text string) error {
	if t.Live && status == "OK" {
		runs, e := t.gh.latest(t.Context, a.Head)
		if e != nil {
			return e
		}
		run, ok := latestReview(runs, t.s.app, a.Head)
		pending := run.Status == "in_progress" && run.Conclusion == ""
		completed := run.Status == "completed" && (run.Conclusion == "success" || run.Conclusion == "failure")
		if !ok || run.ID != a.Check || !pending && !completed {
			return errors.New("review check superseded")
		}
	}
	if e := t.fresh(a.Snapshot); e != nil {
		return e
	}
	if e := t.status(a.Snapshot, status); e != nil {
		return e
	}
	if t.Live {
		if e := t.complete(a.Head, a.Check, status, text); e != nil {
			return e
		}
		if e := t.add("labels", a.Snapshot, nil); e != nil {
			return e
		}
	}
	if status == "OK" && t.Merge && t.Live {
		return t.wake()
	}
	return nil
}
func (t *task) wake() error {
	if e := enqueue(t.Context, t.Tx, t.Repo, 0, "queue", "poll", Payload{}); e != nil {
		return e
	}
	return t.exec(`update jobs set due=clock_timestamp() where repo=$1 and kind='queue' and state='waiting' and due>clock_timestamp()`, t.Repo)
}
func (t *task) human(a PR, why string) error {
	if _, e := t.record(a.Snapshot, "escalation", object{"reason": why}); e != nil {
		return e
	}
	return t.publish(a, "HUMAN_NEEDED", why)
}
func (t *task) commandAllowed(c Command, a PR) bool {
	switch c.Action {
	case "approve":
		return a.Status == "HUMAN_NEEDED" && (!t.Live || a.Check > 0)
	case "break-glass":
		return a.Status == "OK" && (!t.Live || a.Check > 0) &&
			(c.Skip == "candidate" || c.Skip == "prerequisites") &&
			slices.Contains(t.AllowSkip, c.Skip) && strings.TrimSpace(c.Reason) != ""
	case "retry", "hotfix":
		return a.Status != "merged" && a.Status != "pushed"
	}
	return false
}

func (t *task) command() error {
	c := t.Command
	if !t.Snapshot.Ready || t.Snapshot.Num != t.N || c.Head != t.Snapshot.Head || c.Actor == "" {
		return nil
	}
	a, e := t.load(t.N)
	if e != nil {
		return e
	}
	bound := t.CommandReview
	if bound == nil {
		if a.Num != 0 {
			return nil // an untracked command cannot act on a later review
		}
		a.Snapshot = t.Snapshot
	} else if a.Snapshot != t.Snapshot || a.Generation != bound.Generation || a.Check != bound.CheckID || t.ID < a.Generation {
		return nil
	}
	if !t.commandAllowed(c, a) {
		return nil
	}
	ok, e := t.gh.authorized(t.Context, c.Actor)
	if e != nil || !ok {
		return e
	}
	if c.Action == "break-glass" && t.Live {
		runs, e := t.gh.latest(t.Context, a.Head)
		if e != nil {
			return e
		}
		run, found := latestReview(runs, t.s.app, a.Head)
		if !found || run.ID != a.Check || run.Status != "completed" || run.Conclusion != "success" {
			return nil
		}
	}
	if e = t.fresh(a.Snapshot); errors.Is(e, stale) {
		return nil
	} else if e != nil {
		return e
	}
	switch c.Action {
	case "approve":
		if e = t.clear(a.Num); e != nil {
			return e
		}
		if e = t.publish(a, "OK", "Approved by "+c.Actor+" at "+a.Head); e != nil {
			return e
		}
	case "retry":
		// Start a new budget, but retire any still-pending check.
		var old PR
		if a.Status == "review" {
			old = a
			old.Ready, old.Cycles = false, 0
		}
		if e = t.reset(old, a.Snapshot); e != nil {
			return e
		}
	case "break-glass", "hotfix":
		if bound == nil {
			if e = t.reset(PR{}, a.Snapshot); e != nil {
				return e
			}
		}
		if e = t.invalidate(0); e != nil {
			return e
		}
		if e = t.exec(`update prs set hot=true,skip_gate=$3 where repo=$1 and num=$2`, t.Repo, a.Num, c.Skip); e != nil {
			return e
		}
		if t.Live && t.Merge {
			if e = t.wake(); e != nil {
				return e
			}
		}
	}
	// A new review check (including after draft/retry) revokes acceptance.
	_, e = t.record(a.Snapshot, "maintainer", struct {
		Command
		commandReview
	}{c, commandReview{Generation: a.Generation, CheckID: a.Check}})
	return e
}
func (t *task) clear(n int) error {
	return t.exec(`update findings set active=false where repo=$1 and num=$2`, t.Repo, n)
}
