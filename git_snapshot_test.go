package main

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// The seed is a throwaway working tree. Only the separate bare repository
// is visible to the worker, including for candidate creation and cleanup.
type localGit struct {
	t          *testing.T
	seed, bare work
	base, head string
}

func gitOut(t *testing.T, w *work, args ...string) string {
	t.Helper()
	out, err := w.git(args...)
	must(t, err)
	return out
}

func newLocalGit(t *testing.T) *localGit {
	t.Helper()
	f := &localGit{t: t, seed: work{ctx: t.Context(), dir: t.TempDir()}, bare: work{ctx: t.Context(), dir: t.TempDir()}}
	gitOut(t, &f.seed, "init", "-q", "-b", "main")
	gitOut(t, &f.bare, "init", "-q", "--bare", "-b", "main")
	f.base = f.edit("ordinary.go", "package example\n\nconst Value = 1\n")
	f.ref("refs/heads/main", f.base)
	f.head = f.edit("ordinary.go", "package example\n\nconst Value = 2\n")
	f.ref("refs/pull/1/head", f.head)
	return f
}

func (f *localGit) edit(path, text string) string {
	f.t.Helper()
	must(f.t, os.WriteFile(f.seed.dir+"/"+path, []byte(text), 0600))
	gitOut(f.t, &f.seed, "add", path)
	gitOut(f.t, &f.seed, "commit", "-qm", "edit "+path)
	return gitOut(f.t, &f.seed, "rev-parse", "HEAD")
}

func (f *localGit) rename() string {
	gitOut(f.t, &f.seed, "checkout", "-q", "--detach", f.base)
	gitOut(f.t, &f.seed, "mv", "ordinary.go", "auth.go")
	gitOut(f.t, &f.seed, "commit", "-qm", "rename on another branch")
	return gitOut(f.t, &f.seed, "rev-parse", "HEAD")
}

func (f *localGit) ref(name, oid string) {
	f.t.Helper()
	gitOut(f.t, &f.seed, "push", "-q", f.bare.dir, oid+":"+name)
}

func (f *localGit) remote(repo string) string {
	if repo != "org/r" {
		return "" // fail closed, including any attempt to use the fork
	}
	return f.bare.dir
}

func (f *localGit) job() task {
	return task{Context: f.t.Context(), s: &Service{testRemote: f.remote}, gh: github{token: "fixture"},
		Job: Job{Repo: "org/r", Payload: Payload{Snapshot: Snapshot{1, f.head, f.base, "feature", "main", "fork/r", true}}}}
}

func TestFetchSnapshot(t *testing.T) {
	f := newLocalGit(t)
	j := f.job()
	f.ref("refs/heads/feature", f.base) // same branch name in the target repo
	w, err := j.checkout(j.Snapshot)
	must(t, err)
	defer w.close()
	if w.token != "" || gitOut(t, w, "rev-parse", "HEAD") != f.head ||
		gitOut(t, w, "rev-parse", "refs/doov/1/base") != f.base ||
		gitOut(t, w, "rev-parse", "refs/doov/1/head") != f.head {
		t.Fatal("wrong fork checkout or credentials")
	}
	if _, err := w.git("symbolic-ref", "-q", "HEAD"); err == nil {
		t.Fatal("attached HEAD")
	}
	b, err := os.ReadFile(w.dir + "/ordinary.go")
	must(t, err)
	if !strings.Contains(string(b), "Value = 2") {
		t.Fatal("wrong working tree")
	}
	reject := func(s Snapshot, want error) {
		t.Helper()
		got, err := j.checkout(s)
		if got != nil || !errors.Is(err, want) {
			t.Fatalf("checkout: got %v, want %v", err, want)
		}
	}
	// Both old SHAs remain reachable, so checkout by object ID would succeed.
	f.ref("refs/pull/1/head", f.edit("later", "newer PR"))
	reject(j.Snapshot, stale)
	gitOut(t, &f.bare, "update-ref", "refs/pull/1/head", f.head)
	f.ref("refs/heads/main", f.rename())
	reject(j.Snapshot, stale)
	gitOut(t, &f.bare, "update-ref", "refs/heads/main", f.base)
	other := gitOut(t, &f.seed, "commit-tree", "HEAD^{tree}", "-m", "unrelated root")
	f.ref("refs/pull/2/head", other)
	s := j.Snapshot
	s.Num, s.Head = 2, other
	reject(s, unrelatedHistory)
	gitOut(t, &f.bare, "update-ref", "-d", "refs/pull/1/head")
	reject(j.Snapshot, missingRef)
	gitOut(t, &f.bare, "update-ref", "-d", "refs/heads/main")
	reject(s, missingRef)
	j.s.testRemote = func(string) string { return f.bare.dir + "/missing" }
	if got, err := j.checkout(s); got != nil || err == nil || errors.Is(err, stale) || errors.Is(err, unrelatedHistory) {
		t.Fatalf("transport failure misclassified: %v", err)
	}
}

func TestFetchAdditionalMember(t *testing.T) {
	f := newLocalGit(t)
	j := f.job()
	gitOut(t, &f.seed, "checkout", "-q", "--detach", f.base)
	second := j.Snapshot
	second.Num, second.Head = 2, f.edit("second", "independent")
	f.ref("refs/pull/2/head", second.Head)
	w, err := j.checkout(j.Snapshot)
	must(t, err)
	defer w.close()
	must(t, w.fetchSnapshot(second))
	if gitOut(t, w, "rev-parse", "refs/doov/2/head") != second.Head ||
		gitOut(t, w, "rev-parse", "refs/doov/1/head") != f.head || gitOut(t, w, "rev-parse", "HEAD") != f.head {
		t.Fatal("fetch replaced earlier member")
	}
	f.ref("refs/pull/2/head", f.edit("second", "advanced"))
	if err = j.build([]PR{{Snapshot: j.Snapshot}, {Snapshot: second}}); !errors.Is(err, stale) {
		t.Fatal("build accepted stale second member", err)
	}
	if refs := gitOut(t, &f.bare, "for-each-ref", "refs/heads/doov"); refs != "" {
		t.Fatal(refs)
	}
}

func TestProtectedMergeDeltas(t *testing.T) {
	for _, scenario := range []string{"target rename", "also edits config", "earlier member rename", "rename away from protected"} {
		t.Run(scenario, func(t *testing.T) {
			f := newLocalGit(t)
			j := f.job()
			s := j.Snapshot
			if scenario == "also edits config" {
				// Approval for a different protected path cannot cover auth.go.
				s.Head = f.edit("config.go", "package example\n")
				f.ref("refs/pull/1/head", s.Head)
			}
			rename := f.rename()
			switch scenario {
			case "target rename", "also edits config":
				s.Base = rename
				f.ref("refs/heads/main", rename)
			case "earlier member rename":
				f.ref("refs/pull/2/head", rename)
			case "rename away from protected":
				s.Base, s.Num = rename, 2
				f.ref("refs/heads/main", rename)
				gitOut(t, &f.seed, "mv", "auth.go", "ordinary.go")
				gitOut(t, &f.seed, "commit", "-qm", "rename away")
				s.Head = gitOut(t, &f.seed, "rev-parse", "HEAD")
				f.ref("refs/pull/2/head", s.Head)
			}
			w, err := j.checkout(s)
			must(t, err)
			defer w.close()
			gitOut(t, w, "checkout", "-q", "--detach", s.Base)
			c := Candidate{Base: s.Base}
			merge := func(m Snapshot, composed bool) {
				t.Helper()
				conflict, err := w.merge(m.Head)
				must(t, err)
				if conflict {
					t.Fatal("expected clean automatic merge")
				}
				c.SHA, err = w.commit("merge fixture")
				must(t, err)
				c.Members = append(c.Members, m)
				path, hidden, err := w.integrationRisk(m, c.SHA)
				must(t, err)
				if path != "auth.go" || hidden != composed {
					t.Fatalf("path=%q composed=%v", path, hidden)
				}
			}
			if scenario == "earlier member rename" {
				first := s
				first.Num, first.Head = 2, rename
				must(t, w.fetchSnapshot(first))
				merge(first, false)
			}
			hidden := scenario != "rename away from protected"
			want := map[string]string{"also edits config": "config.go", "rename away from protected": "auth.go"}
			if path, err := w.risk(s); err != nil || path != want[scenario] {
				t.Fatal("wrong direct PR risk", path, err)
			}
			merge(s, hidden)
			// Even the unsafe integrations have exactly the expected parents.
			must(t, w.verifyBatch(c))
			path, composed, err := w.integrationRisk(s, c.SHA+"~0")
			if err != nil || path != "auth.go" || composed != hidden {
				t.Fatal("candidate recheck", path, composed, err)
			}
			if hidden && !strings.Contains(gitOut(t, w, "show", "HEAD:auth.go"), "Value = 2") {
				t.Fatal("Git did not redirect the edit")
			}
		})
	}
}
