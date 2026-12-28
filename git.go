package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

type work struct {
	ctx                context.Context
	dir, remote, token string
}

func (t *task) checkout(s Snapshot) (*work, error) {
	dir, e := os.MkdirTemp("", "doov-")
	if e != nil {
		return nil, e
	}
	w := &work{t.Context, dir, "https://github.com/" + t.Repo + ".git", t.gh.token}
	if _, e = w.git("init", "-q"); e == nil {
		_, e = w.git("fetch", "--no-tags", w.remote, "refs/heads/"+s.Target, fmt.Sprintf("refs/pull/%d/head", s.Num))
	}
	if e == nil {
		_, e = w.git("checkout", "-q", "--detach", s.Head)
	}
	if e == nil {
		_, e = w.git("merge-base", s.Base, s.Head)
	}
	if e != nil {
		w.close()
		return nil, e
	}
	return w, nil
}
func (w *work) close()                             { os.RemoveAll(w.dir) }
func (w *work) git(args ...string) (string, error) { return w.input("", args...) }
func (w *work) input(in string, args ...string) (string, error) {
	cmd := exec.CommandContext(w.ctx, "git", args...)
	cmd.Dir = w.dir
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/local/bin", "HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=Doov", "GIT_AUTHOR_EMAIL=doov@users.noreply.github.com", "GIT_COMMITTER_NAME=Doov", "GIT_COMMITTER_EMAIL=doov@users.noreply.github.com"}
	if (args[0] == "fetch" || args[0] == "push" || args[0] == "ls-remote") && w.token != "" {
		auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + w.token))
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.https://github.com/.extraheader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+auth)
	}
	cmd.Stdin = strings.NewReader(in)
	out, e := cmd.Output()
	if e != nil {
		return "", fmt.Errorf("git %s: %w", args[0], e)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// Git supplies the advertised old tip to pre-push and uses the same oid in
// receive-pack's atomic update. Never use a force refspec, even for repairs.
func (w *work) push(branch, old, next string) error {
	if !sha.MatchString(old) || !sha.MatchString(next) || !refName.MatchString(branch) {
		return errors.New("invalid ref")
	}
	if old != strings.Repeat("0", 40) {
		if _, e := w.git("merge-base", "--is-ancestor", old, next); e != nil {
			return e
		}
	}
	if e := w.installHook(old, next); e != nil {
		return e
	}
	_, e := w.git("push", "--porcelain", w.remote, next+":refs/heads/"+branch)
	return e
}
func (w *work) installHook(old, next string) error {
	hook := `#!/bin/sh
read local_ref local_oid remote_ref remote_oid || exit 1
test "$remote_oid" = "` + old + `" && test "$local_oid" = "` + next + `"
`
	return os.WriteFile(filepath.Join(w.dir, ".git/hooks/pre-push"), []byte(hook), 0700)
}

var protected = regexp.MustCompile(`(?i)(auth|permission|secur|secret|credential|password|token|migrat|\.github(/|$)|\.gitlab|\.circleci|jenkinsfile|config|(^|/)(ci|policy|iam|infra|deploy|agents\.md|claude\.md|\.husky|\.mcp|\.agents|\.claude)([./_-]|$)|\.env|\.pem$|\.key$|dockerfile|\.gitattributes|\.gitmodules|opencode|doov\.ya?ml)`)

// Every first-parent step must be exactly the merge built for that member.
func (w *work) verifyBatch(c Candidate) error {
	tip := c.SHA
	seen := map[int]bool{}
	for i := len(c.Members) - 1; i >= 0; i-- {
		m := c.Members[i]
		line, e := w.git("show", "-s", "--format=%P", tip)
		if e != nil {
			return e
		}
		parents := strings.Fields(line)
		if len(parents) != 2 || parents[1] != m.Head || seen[m.Num] {
			return errors.New("wrong batch parents")
		}
		seen[m.Num] = true
		tip = parents[0]
	}
	if tip != c.Base {
		return stale
	}
	return nil
}

func (w *work) risk(s Snapshot) (string, error) {
	names, e := w.git("diff", "--no-renames", "--name-only", "-z", s.Base+"..."+s.Head)
	if e != nil {
		return "", e
	}
	for _, name := range strings.Split(names, "\x00") {
		if protected.MatchString(name) {
			return name, nil
		}
	}
	return "", nil
}
func (w *work) merge(other string) (bool, error) {
	if _, e := w.git("merge", "--no-commit", "--no-ff", other); e != nil {
		files, err := w.git("diff", "--name-only", "--diff-filter=U")
		if err == nil && files != "" {
			return true, nil
		}
		return false, e
	}
	return false, nil
}
func (w *work) commit(msg string) (string, error) {
	if _, e := w.git("commit", "-q", "-m", msg); e != nil {
		return "", e
	}
	return w.git("rev-parse", "HEAD")
}
func (w *work) apply(patch string, conflict bool) (string, error) {
	if conflict {
		// git add -A would silently accept the checkout's version of
		// binary, rename and delete conflicts with no textual markers.
		unmerged, e := w.git("diff", "--name-only", "--diff-filter=U", "-z")
		if e != nil || unmerged == "" {
			return "", errors.New("missing conflicts")
		}
		for _, p := range strings.Split(strings.TrimSuffix(unmerged, "\x00"), "\x00") {
			path := filepath.Join(w.dir, p)
			info, e := os.Lstat(path)
			if e != nil || !info.Mode().IsRegular() || protected.MatchString(p) {
				return "", errors.New("unsafe conflict")
			}
			b, e := os.ReadFile(path)
			if e != nil || !bytes.Contains(b, []byte("<<<<<<< ")) || !bytes.Contains(b, []byte(">>>>>>> ")) {
				return "", errors.New("non-text conflict")
			}
		}
	}
	if _, e := w.input(patch, "apply", "--whitespace=nowarn", "-"); e != nil {
		return "", e
	}
	if _, e := w.git("add", "-A"); e != nil {
		return "", e
	}
	if _, e := w.git("diff", "--cached", "--check"); e != nil {
		return "", e
	}
	files, e := w.git("diff", "--cached", "--no-renames", "--name-only", "-z")
	if e != nil {
		return "", e
	}
	if files == "" {
		return "", errors.New("empty or protected patch")
	}
	modes, e := w.git("diff", "--cached", "--raw", "--no-renames")
	if e != nil {
		return "", e
	}
	for _, line := range strings.Split(modes, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[1] != "100644" && fields[1] != "100755" && fields[1] != "000000" {
			return "", errors.New("non-regular patch")
		}
	}
	for _, f := range strings.Split(files, "\x00") {
		if protected.MatchString(f) {
			return "", errors.New("protected patch")
		}
	}
	if conflict {
		var exit *exec.ExitError
		if _, e = w.git("grep", "-a", "-E", "^(<<<<<<< |=======|>>>>>>> )"); !errors.As(e, &exit) || exit.ExitCode() != 1 {
			return "", errors.New("unresolved conflict")
		}
	}
	return w.commit("Doov: address review findings")
}
func (w *work) line(rev, path string, line int) bool {
	if !filepath.IsLocal(path) || filepath.Clean(path) != path || line < 1 || strings.ContainsAny(path, "\x00:\n") {
		return false
	}
	data, e := w.git("show", rev+":"+path)
	return e == nil && data != "" && line <= bytes.Count([]byte(data), []byte{'\n'})+1
}
