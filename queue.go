package main

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

type Candidate struct {
	ID                int64
	Base, SHA, Branch string
	Members           []Snapshot
	Created           time.Time
}

// The exclusive job records authorization before a push. Its completion
// and the observed outcome in candidates commit in the same transaction.
type candidateWrite struct {
	ID     int64
	SHA    string
	Group  []PR
	Policy Policy
	App    string
}

func (t *task) plan(kind string, c Candidate, group []PR) error {
	p := Payload{Write: &candidateWrite{c.ID, c.SHA, group, t.Policy, t.s.app}}
	return t.exec(`insert into jobs(repo,num,kind,key,payload) values($1,0,$2,$3,$4)`,
		t.Repo, kind, fmt.Sprintf("%s:%d", kind, c.ID), p)
}

// Deletion uses the same advertised-tip guard as creation. Restrict it to
// the content-addressed temporary namespace even if job data is malformed.
func (t *task) cleanup() error {
	h := t.Snapshot.Head
	if !sha.MatchString(h) || h == absent {
		return errors.New("invalid temporary ref")
	}
	w, e := t.newWork()
	if e != nil {
		return e
	}
	defer w.close()
	branch := "doov/candidate-" + h
	if done, e := w.applied(branch, h, absent); e != nil || done {
		return e
	}
	if e = w.installHook(h, absent); e != nil {
		return e
	}
	_, e = w.git("push", "--porcelain", w.remote, ":refs/heads/"+branch)
	return w.confirm(branch, h, absent, e)
}

func (t *task) candidate(state string) (Candidate, error) {
	var c Candidate
	e := t.row(`select id,base,sha,branch,members,created from candidates where repo=$1 and target=$2 and state=$3 for update`,
		t.Repo, t.Target, state).Scan(&c.ID, &c.Base, &c.SHA, &c.Branch, &c.Members, &c.Created)
	if e == nil && (len(c.Members) < 1 || len(c.Members) > t.Batch || !sha.MatchString(c.SHA) ||
		!sha.MatchString(c.Base) || c.SHA == absent || c.Base == absent || c.Base == c.SHA || c.Branch != "doov/candidate-"+c.SHA) {
		e = errors.New("invalid candidate")
	}
	return c, e
}

func (t *task) queue() error {
	if !t.Live || !t.Merge {
		return nil
	}
	c, e := t.candidate("testing")
	if e == nil {
		t.again = true
		w, e := t.newWork()
		if e != nil {
			return e
		}
		defer w.close()
		return t.test(w, c)
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return e
	}
	rows, e := t.Query(t.Context, `select `+columns+` from prs where repo=$1 and status='OK' order by hot desc,ticket`, t.Repo)
	if e != nil {
		return e
	}
	var all []PR
	for rows.Next() {
		var a PR
		if e = a.scan(rows); e != nil {
			rows.Close()
			return e
		}
		all = append(all, a)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	t.again = len(all) > 0
	var group []PR
	for _, a := range all {
		if len(group) > 0 && !compatible(group[0], a) {
			break
		}
		pass, e := t.eligible(a)
		if e != nil {
			return e
		}
		if !pass {
			continue
		}
		group = append(group, a)
		if len(group) >= t.Batch || a.Hot || a.Solo {
			break
		}
	}
	if len(group) == 0 {
		return nil
	}
	return t.build(group)
}
func compatible(first, next PR) bool {
	return !first.Hot && !next.Hot && !first.Solo && !next.Solo && first.Base == next.Base && first.Target == next.Target
}
func (t *task) eligible(a PR) (bool, error) {
	if !a.Ready || a.Status != "OK" || a.Check <= 0 || a.Target != t.Target || (a.Skip != "" && (!a.Hot || !slices.Contains(t.AllowSkip, a.Skip))) {
		return false, nil
	}
	cur, e := t.gh.current(t.Context, a.Num, t.Policy)
	if e != nil {
		return false, e
	}
	if cur != a.Snapshot {
		// A reset may need to wait for a pending invalidation. A write
		// blocks that job until it retires, so leave reset to a sync.
		if t.Kind == "create" || t.Kind == "advance" {
			return false, t.add("sync", cur, nil)
		}
		return false, t.reset(a, cur)
	}
	// A previous successful ID can still be fetched after a new pending
	// run supersedes it, including after a transaction rollback.
	runs, e := t.gh.latest(t.Context, a.Head)
	if e != nil {
		return false, e
	}
	found := false
	for _, run := range runs {
		if run.Name != "doov/review" || fmt.Sprint(run.App.ID) != t.s.app {
			continue
		}
		if found || run.ID != a.Check || run.Head != a.Head || run.Conclusion != "success" || run.Status != "completed" {
			return false, nil
		}
		found = true
	}
	if !found {
		return false, nil
	}
	var active bool
	if e = t.row(`select exists(select from findings where repo=$1 and num=$2 and active)`, t.Repo, a.Num).Scan(&active); e != nil || active {
		return false, e
	}
	if a.Skip == "prerequisites" {
		return true, nil
	}
	return evaluate(a.Head, t.Prerequisites, runs) == "pass", nil
}

// Check each first-parent delta as it is built and again on the fetched
// candidate. Neither a successful model review nor a gate skip is consent.
func (t *task) integrationOK(w *work, a PR, tip string) (bool, error) {
	path, composed, e := w.integrationRisk(a.Snapshot, tip)
	if e != nil || path == "" {
		return e == nil, e
	}
	if composed {
		reason := fmt.Sprintf("Merge changes protected path %q beyond the reviewed head; update the PR against the target for human review", path)
		return false, t.failed([]PR{a}, reason, false)
	}
	var approved bool
	e = t.row(`select exists(select from runs where repo=$1 and num=$2 and head=$3 and base=$4
		and role='maintainer' and result->>'Action'='approve' and result->>'CheckID'=$5)`,
		t.Repo, a.Num, a.Head, a.Base, fmt.Sprint(a.Check)).Scan(&approved)
	if e != nil {
		return false, e
	}
	if !approved || a.Check <= 0 {
		return false, t.human(a, fmt.Sprintf("Protected path requires human review: %q", path))
	}
	return true, nil
}

func (t *task) build(group []PR) error {
	w, e := t.newWork()
	if e != nil {
		return e
	}
	defer w.close()
	c, e := t.compose(w, group, t.Started)
	if e != nil || c.SHA == "" {
		return e
	}
	if e = t.row(`insert into candidates(repo,target,base,sha,branch,members,created)
		values($1,$2,$3,$4,$5,$6,$7) returning id`, t.Repo, t.Target, c.Base, c.SHA, c.Branch, c.Members, c.Created).Scan(&c.ID); e != nil {
		return e
	}
	return t.plan("create", c, group)
}

// Rebuild in a disposable checkout from exact refs. Both Git dates and the
// build identifier are fixed by the original claim, including across retries.
func (t *task) compose(w *work, group []PR, created time.Time) (Candidate, error) {
	w.mergeDate = created
	c := Candidate{Base: group[0].Base, Created: created}
	for i, a := range group {
		if e := w.fetchSnapshot(a.Snapshot); e != nil {
			return Candidate{}, e
		}
		if i == 0 {
			if _, e := w.git("checkout", "-q", "--detach", c.Base); e != nil {
				return Candidate{}, e
			}
		}
		// Stacked PRs may already be contained in an earlier member. Git
		// would skip that merge and leave nothing for commit to record.
		if _, err := w.git("merge-base", "--is-ancestor", a.Head, "HEAD"); err == nil {
			if i > 0 {
				return Candidate{}, t.failed(group, "overlapping heads", true)
			}
			return Candidate{}, t.failed([]PR{a}, "Head already contained in target", false)
		}
		conflict, e := w.merge(a.Head)
		if e != nil {
			return Candidate{}, e
		}
		if conflict {
			if i > 0 {
				return Candidate{}, t.failed(group, "combined conflict", true)
			}
			if e = t.fresh(a.Snapshot); e != nil {
				return Candidate{}, e
			}
			if !t.canRepair(a) {
				return Candidate{}, t.failed([]PR{a}, "merge conflict: manual resolution required", false)
			}
			if e = t.publish(a, "MUST_FIX", "Merge conflict; attempting repair"); e != nil {
				return Candidate{}, e
			}
			if e = t.status(a.Snapshot, "conflict"); e != nil {
				return Candidate{}, e
			}
			return Candidate{}, t.add("conflict", a.Snapshot, nil)
		}
		tip, e := w.commit(fmt.Sprintf("Merge #%d via Doov\n\nBuild: %d", a.Num, created.UnixMicro()))
		if e != nil {
			return Candidate{}, e
		}
		if ok, e := t.integrationOK(w, a, tip); !ok {
			return Candidate{}, e
		}
		c.SHA, c.Branch = tip, "doov/candidate-"+tip
		c.Members = append(c.Members, a.Snapshot)
	}
	if e := w.verifyBatch(c); e != nil {
		return Candidate{}, e
	}
	for _, a := range group {
		if e := t.fresh(a.Snapshot); e != nil {
			return Candidate{}, e
		}
	}
	return c, nil
}
func (t *task) failed(group []PR, reason string, split bool) error {
	for _, a := range group {
		if _, e := t.record(a.Snapshot, "queue", object{"failure": reason, "individual_retest": split}); e != nil {
			return e
		}
		if split {
			if e := t.exec(`update prs set solo=true where repo=$1 and num=$2`, t.Repo, a.Num); e != nil {
				return e
			}
		} else if t.Live {
			if e := t.publish(a, "investigate", reason); e != nil {
				return e
			}
		} else if e := t.status(a.Snapshot, "investigate"); e != nil {
			return e
		}
	}
	return nil
}
func (t *task) finish(c Candidate, status string) error {
	if status == "merged" {
		for _, m := range c.Members {
			if e := t.status(m, status); e != nil {
				return e
			}
		}
	}
	if e := t.exec("update candidates set state=$2 where id=$1", c.ID, status); e != nil {
		return e
	}
	if status == "testing" {
		return nil
	}
	return enqueue(t.Context, t.Tx, t.Repo, 0, "cleanup", fmt.Sprint(c.ID), Payload{Snapshot: Snapshot{Head: c.SHA}})
}

// Only a committed write job can interpret an exact new tip as success.
// Observe it before asking GitHub about a PR that the push may have closed.
func (t *task) writeCandidate() error {
	p := t.Write
	if !t.Live || !t.Merge || p == nil || p.App != t.s.app || !reflect.DeepEqual(p.Policy, t.Policy) {
		return errors.New("missing or changed candidate authorization")
	}
	state := "testing"
	if t.Kind == "create" {
		state = "building"
	}
	c, e := t.candidate(state)
	if e != nil {
		return e
	}
	if c.ID != p.ID || c.SHA != p.SHA || len(c.Members) != len(p.Group) {
		return errors.New("candidate write mismatch")
	}
	for i, m := range c.Members {
		a, e := t.load(m.Num)
		if e != nil {
			return e
		}
		if a != p.Group[i] || a.Snapshot != m || a.Base != c.Base || a.Target != t.Target || a.Status != "OK" || a.Check <= 0 {
			return errors.New("candidate approval changed")
		}
	}
	w, e := t.newWork()
	if e != nil {
		return e
	}
	defer w.close()
	if t.Kind == "advance" {
		if done, e := w.applied(t.Target, c.Base, c.SHA); e != nil {
			return e
		} else if done {
			return t.finish(c, "merged")
		}
		return t.test(w, c)
	}
	done, e := w.applied(c.Branch, absent, c.SHA)
	if e != nil {
		return e
	}
	if !done {
		for _, a := range p.Group {
			ok, e := t.eligible(a)
			if e != nil {
				return e
			}
			if !ok {
				return t.finish(c, "stale")
			}
		}
		rebuilt, e := t.compose(w, p.Group, c.Created)
		if errors.Is(e, stale) {
			return t.finish(c, "stale")
		}
		if e != nil {
			return e
		}
		if rebuilt.SHA == "" {
			return t.finish(c, "failed")
		}
		if rebuilt.SHA != c.SHA {
			return errors.New("candidate rebuild differs from authorized commit")
		}
		if e = w.confirm(c.Branch, absent, c.SHA, w.push(c.Branch, absent, c.SHA)); e != nil {
			return e
		}
	}
	return t.finish(c, "testing")
}

func (t *task) test(w *work, c Candidate) error {
	finish := func(status string) error {
		return t.finish(c, status)
	}
	var group []PR
	for _, m := range c.Members {
		a, e := t.load(m.Num)
		if e != nil {
			return e
		}
		if a.Snapshot != m || m.Base != c.Base || len(group) > 0 && !compatible(group[0], a) {
			return finish("stale")
		}
		pass, e := t.eligible(a)
		if e != nil {
			return e
		}
		if !pass {
			return finish("stale")
		}
		group = append(group, a)
	}
	skip := len(group) == 1 && group[0].Skip == "candidate"
	if !skip && t.Kind == "queue" {
		state, e := t.gh.gates(t.Context, c.SHA, t.Candidate)
		if e != nil {
			return e
		}
		if state == "wait" && time.Since(c.Created) < 2*time.Hour {
			return nil
		}
		if state != "pass" {
			if e = finish("failed"); e != nil {
				return e
			}
			return t.failed(group, fmt.Sprintf("candidate %s: %s (check suite: https://github.com/%s/commit/%s/checks)", c.SHA, state, t.Repo, c.SHA), len(group) > 1)
		}
	}
	for _, a := range group {
		if e := w.fetchSnapshot(a.Snapshot); errors.Is(e, stale) {
			return finish("stale")
		} else if e != nil {
			return e
		}
	}
	ref := "refs/heads/" + c.Branch
	if _, e := w.applied(c.Branch, c.SHA, c.SHA); e != nil {
		return e
	}
	if _, e := w.git("fetch", "--no-tags", "--no-write-fetch-head", w.remote, ref+":refs/doov/candidate"); e != nil {
		return e
	}
	tip, e := w.git("rev-parse", "--verify", "refs/doov/candidate")
	if e != nil {
		return e
	}
	if tip != c.SHA {
		return fmt.Errorf("%w: fetched %s is %s", unexpectedRef, ref, tip)
	}
	if e = w.verifyBatch(c); e != nil {
		return e
	}
	for i, a := range group {
		tip := fmt.Sprintf("%s~%d", c.SHA, len(group)-1-i)
		ok, e := t.integrationOK(w, a, tip)
		if e != nil {
			return e
		}
		if !ok {
			return finish("failed")
		}
		pass, e := t.eligible(a)
		if e != nil {
			return e
		}
		if !pass {
			return finish("stale")
		}
	}
	if !skip && t.Kind == "advance" {
		state, e := t.gh.gates(t.Context, c.SHA, t.Candidate)
		if e != nil {
			return e
		}
		if state != "pass" {
			return nil
		}
	}
	for _, a := range group {
		if e = t.fresh(a.Snapshot); errors.Is(e, stale) {
			return finish("stale")
		} else if e != nil {
			return e
		}
	}
	if t.Kind == "queue" {
		return t.plan("advance", c, group)
	}
	if t.Kind != "advance" || t.Write == nil {
		return errors.New("missing target authorization")
	}
	if e = w.confirm(t.Target, c.Base, c.SHA, w.push(t.Target, c.Base, c.SHA)); e != nil {
		return e
	}
	return finish("merged")
}
