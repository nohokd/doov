package main

import (
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"slices"
	"strings"
	"time"
)

type Candidate struct {
	ID                int64
	Base, SHA, Branch string
	Members           []Snapshot
	Created           time.Time
}

// Deletion uses the same advertised-tip guard as creation. Restrict it to
// the content-addressed temporary namespace even if job data is malformed.
func (t *task) cleanup() error {
	h := t.Snapshot.Head
	if !sha.MatchString(h) {
		return errors.New("invalid temporary ref")
	}
	w, e := t.newWork()
	if e != nil {
		return e
	}
	defer w.close()
	ref := "refs/heads/doov/candidate-" + h
	current, e := w.git("ls-remote", w.remote, ref)
	if e != nil || current != h+"\t"+ref {
		return e
	}
	if e = w.installHook(h, strings.Repeat("0", 40)); e != nil {
		return e
	}
	_, e = w.git("push", "--porcelain", w.remote, ":"+ref)
	return e
}

func (t *task) queue() error {
	if !t.Live || !t.Merge {
		return nil
	}
	var c Candidate
	e := t.row(`select id,base,sha,branch,members,created from candidates where repo=$1 and target=$2 and state='testing'`, t.Repo, t.Target).Scan(&c.ID, &c.Base, &c.SHA, &c.Branch, &c.Members, &c.Created)
	if e == nil {
		t.again = true
		return t.test(c)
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
	first := group[0]
	w, e := t.checkout(first.Snapshot)
	if e != nil {
		return e
	}
	defer w.close()
	if _, e = w.git("checkout", "-q", "--detach", first.Base); e != nil {
		return e
	}
	var members []Snapshot
	for i, a := range group {
		if i > 0 {
			if e = w.fetchSnapshot(a.Snapshot); e != nil {
				return e
			}
		}
		// Stacked PRs may already be contained in an earlier member. Git
		// would skip that merge and leave nothing for commit to record.
		if _, err := w.git("merge-base", "--is-ancestor", a.Head, "HEAD"); err == nil {
			if i > 0 {
				return t.failed(group, "overlapping heads", true)
			}
			return t.failed([]PR{a}, "Head already contained in target", false)
		}
		conflict, e := w.merge(a.Head)
		if e != nil {
			return e
		}
		if conflict {
			if i > 0 {
				return t.failed(group, "combined conflict", true)
			}
			if e = t.fresh(a.Snapshot); e != nil {
				return e
			}
			if !t.canRepair(a) {
				return t.failed([]PR{a}, "merge conflict: manual resolution required", false)
			}
			if e = t.publish(a, "MUST_FIX", "Merge conflict; attempting repair"); e != nil {
				return e
			}
			if e = t.status(a.Snapshot, "conflict"); e != nil {
				return e
			}
			return t.add("conflict", a.Snapshot, nil)
		}
		tip, e := w.commit(fmt.Sprintf("Merge #%d via Doov", a.Num))
		if e != nil {
			return e
		}
		if ok, e := t.integrationOK(w, a, tip); !ok {
			return e
		}
		members = append(members, a.Snapshot)
	}
	h, e := w.git("rev-parse", "HEAD")
	if e != nil {
		return e
	}
	branch := "doov/candidate-" + h
	if e = w.verifyBatch(Candidate{Base: first.Base, SHA: h, Members: members}); e != nil {
		return e
	}
	for _, a := range group {
		if e = t.fresh(a.Snapshot); e != nil {
			return e
		}
	}
	if e = t.exec(`insert into candidates(repo,target,base,sha,branch,members,state) values($1,$2,$3,$4,$5,$6,'testing')`, t.Repo, t.Target, first.Base, h, branch, members); e != nil {
		return e
	}
	return w.push(branch, strings.Repeat("0", 40), h)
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
func (t *task) test(c Candidate) error {
	if len(c.Members) < 1 || len(c.Members) > t.Batch || !sha.MatchString(c.SHA) || !sha.MatchString(c.Base) || c.Branch != "doov/candidate-"+c.SHA {
		return errors.New("invalid candidate")
	}
	finish := func(status string) error {
		if e := t.exec("update candidates set state=$2 where id=$1", c.ID, status); e != nil {
			return e
		}
		return enqueue(t.Context, t.Tx, t.Repo, 0, "cleanup", fmt.Sprint(c.ID), Payload{Snapshot: Snapshot{Head: c.SHA}})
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
	if !skip {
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
	w, e := t.checkout(group[0].Snapshot)
	if errors.Is(e, stale) {
		return finish("stale")
	}
	if e != nil {
		return e
	}
	defer w.close()
	for _, a := range group[1:] {
		if e = w.fetchSnapshot(a.Snapshot); errors.Is(e, stale) {
			return finish("stale")
		} else if e != nil {
			return e
		}
	}
	ref := "refs/heads/" + c.Branch
	current, e := w.git("ls-remote", w.remote, ref)
	if e != nil {
		return e
	}
	if current != c.SHA+"\t"+ref {
		return finish("stale")
	}
	if _, e = w.git("fetch", "--no-tags", "--no-write-fetch-head", w.remote, ref+":refs/doov/candidate"); e != nil {
		return e
	}
	tip, e := w.git("rev-parse", "--verify", "refs/doov/candidate")
	if e != nil {
		return e
	}
	if tip != c.SHA {
		return finish("stale")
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
	if !skip {
		state, e := t.gh.gates(t.Context, c.SHA, t.Candidate)
		if e != nil {
			return e
		}
		if state != "pass" {
			return nil
		}
	}
	for _, a := range group {
		if e = t.fresh(a.Snapshot); e != nil {
			return e
		}
	}
	if e = w.push(t.Target, c.Base, c.SHA); e != nil {
		return e
	}
	for _, a := range group {
		if e = t.status(a.Snapshot, "merged"); e != nil {
			return e
		}
	}
	return finish("merged")
}
