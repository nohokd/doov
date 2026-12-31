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
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

type work struct {
	ctx                context.Context
	dir, remote, token string
	mergeDate          time.Time
}

func (t *task) newWork() (*work, error) {
	remote, token := "https://github.com/"+t.Repo+".git", t.gh.token
	if t.s != nil && t.s.testRemote != nil {
		remote, token = t.s.testRemote(t.Repo), ""
		if !filepath.IsAbs(remote) {
			return nil, errors.New("expected local test remote")
		}
	}
	dir, e := os.MkdirTemp("", "doov-")
	if e != nil {
		return nil, e
	}
	w := &work{ctx: t.Context, dir: dir, remote: remote, token: token}
	if _, e = w.git("init", "-q"); e != nil {
		w.close()
		return nil, e
	}
	return w, nil
}

var missingRef = fmt.Errorf("%w: missing Git ref", stale)
var unrelatedHistory = errors.New("unrelated target and PR histories")

// Each job has its own repository. Fetch the pair together, even for later
// batch members. An old SHA can still be reachable from either updated tip.
func (w *work) fetchSnapshot(s Snapshot) error {
	if s.Num <= 0 || !validRef(s.Target) || !sha.MatchString(s.Base) || !sha.MatchString(s.Head) {
		return errors.New("invalid Git snapshot")
	}
	base, head := "refs/heads/"+s.Target, fmt.Sprintf("refs/pull/%d/head", s.Num)
	local := fmt.Sprintf("refs/doov/%d/", s.Num)
	if _, e := w.git("fetch", "--atomic", "--no-tags", "--no-write-fetch-head", w.remote,
		"+"+base+":"+local+"base", "+"+head+":"+local+"head"); e != nil {
		// A failed fetch alone doesn't distinguish disappearance from a
		// transport error. Never interpret localized Git diagnostics.
		refs, err := w.git("ls-remote", "--refs", w.remote, base, head)
		if err == nil {
			found := map[string]string{}
			for line := range strings.SplitSeq(refs, "\n") {
				oid, ref, _ := strings.Cut(line, "\t")
				found[ref] = oid
			}
			if found[base] == "" || found[head] == "" {
				return missingRef
			}
			if found[base] != s.Base || found[head] != s.Head {
				return stale
			}
		}
		return e
	}
	for ref, want := range map[string]string{"base": s.Base, "head": s.Head} {
		// A tag that peels to the right commit still isn't the expected ref.
		got, e := w.git("rev-parse", local+ref, local+ref+"^{commit}")
		if e != nil {
			return e
		}
		if got != want+"\n"+want {
			return fmt.Errorf("%w: fetched %s differs", stale, ref)
		}
	}
	_, e := w.git("merge-base", s.Base, s.Head)
	var exit *exec.ExitError
	if errors.As(e, &exit) && exit.ExitCode() == 1 {
		return unrelatedHistory
	}
	return e
}

func (t *task) checkout(s Snapshot) (*work, error) {
	w, e := t.newWork()
	if e != nil {
		return nil, e
	}
	if e = w.fetchSnapshot(s); e == nil {
		_, e = w.git("checkout", "-q", "--detach", s.Head)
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
	// A fetch or push can leave a transport helper holding the pipes open
	// (or still writing remotely) if cancellation kills only its parent.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = w.dir
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/local/bin", "HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=Doov", "GIT_AUTHOR_EMAIL=doov@users.noreply.github.com", "GIT_COMMITTER_NAME=Doov", "GIT_COMMITTER_EMAIL=doov@users.noreply.github.com"}
	if args[0] == "commit" && !w.mergeDate.IsZero() {
		date := w.mergeDate.UTC().Format(time.RFC3339)
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	}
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

const maxReviewBytes = 16 << 10

var invalidGuidance = fmt.Errorf("Base REVIEW.md must be a regular UTF-8 text file of at most %d bytes", maxReviewBytes)

// Only an empty, successful tree lookup means the optional file is absent.
// Inspect mode and size before requesting any blob contents from Git.
func (w *work) reviewGuidance(base string) (string, error) {
	if !sha.MatchString(base) {
		return "", errors.New("invalid review base SHA")
	}
	kind, e := w.git("cat-file", "-t", base)
	if e != nil {
		return "", e
	}
	if kind != "commit" {
		return "", errors.New("review base is not a commit")
	}
	entry, e := w.git("ls-tree", "--full-tree", "-lz", base, "--", "REVIEW.md")
	if e != nil || entry == "" {
		return "", e
	}
	meta, path, _ := strings.Cut(entry, "\t")
	fields := strings.Fields(meta)
	if path != "REVIEW.md\x00" || len(fields) != 4 || !sha.MatchString(fields[2]) {
		return "", errors.New("invalid Git tree entry for REVIEW.md")
	}
	if (fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" {
		return "", invalidGuidance
	}
	size, e := strconv.ParseUint(fields[3], 10, 64)
	if e != nil {
		return "", errors.New("could not determine Git blob size for REVIEW.md")
	}
	if size > maxReviewBytes {
		return "", invalidGuidance
	}
	// --batch appends its own newline (removed by input), preserving the
	// exact blob bytes, and reports the object's actual type and size.
	out, e := w.input(fields[2]+"\n", "cat-file", "--batch")
	if e != nil {
		return "", e
	}
	header, text, ok := strings.Cut(out, "\n")
	if !ok || header != fields[2]+" blob "+fields[3] || uint64(len(text)) != size {
		return "", errors.New("unexpected Git blob response for REVIEW.md")
	}
	if !utf8.ValidString(text) || strings.ContainsRune(text, '\x00') {
		return "", invalidGuidance
	}
	return text, nil
}

const absent = "0000000000000000000000000000000000000000"

var unexpectedRef = errors.New("unexpected remote ref")

// Only a successful, empty listing proves absence. A third value is neither
// a receipt nor permission to write, even if it descends from the new tip.
func (w *work) applied(branch, old, next string) (bool, error) {
	ref := "refs/heads/" + branch
	line, e := w.git("ls-remote", "--refs", w.remote, ref)
	if e != nil {
		return false, e
	}
	got := absent
	if line != "" {
		oid, name, ok := strings.Cut(line, "\t")
		if !ok || name != ref || !sha.MatchString(oid) || oid == absent {
			return false, fmt.Errorf("%w: invalid listing for %s", unexpectedRef, ref)
		}
		got = oid
	}
	switch got {
	case next:
		return true, nil
	case old:
		return false, nil
	default:
		return false, fmt.Errorf("%w: %s is %s, expected %s or %s", unexpectedRef, ref, got, old, next)
	}
}

// Read back even a failed push: the server can commit before the connection
// drops. If observation fails the durable job will observe again on retry.
func (w *work) confirm(branch, old, next string, pushErr error) error {
	done, e := w.applied(branch, old, next)
	if e != nil {
		return errors.Join(pushErr, e)
	}
	if done {
		return nil
	}
	if pushErr != nil {
		return pushErr
	}
	return fmt.Errorf("remote %s still at %s after push", branch, old)
}

// Git supplies the advertised old tip to pre-push and uses the same oid in
// receive-pack's atomic update. Never use a force refspec, even for repairs.
func (w *work) push(branch, old, next string) error {
	if !sha.MatchString(old) || !sha.MatchString(next) || !refName.MatchString(branch) {
		return errors.New("invalid ref")
	}
	if old != absent {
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

var protected = regexp.MustCompile(`(?i)(^review\.md(/|$)|auth|permission|secur|secret|credential|password|token|migrat|\.github(/|$)|\.gitlab|\.circleci|jenkinsfile|config|(^|/)(ci|policy|iam|infra|deploy|agents\.md|claude\.md|\.husky|\.mcp|\.agents|\.claude)([./_-]|$)|\.env|\.pem$|\.key$|dockerfile|\.gitattributes|\.gitmodules|opencode|doov\.ya?ml)`)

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

// Disabling rename detection exposes both the deleted and added paths.
func (w *work) protectedPaths(revs ...string) ([]string, error) {
	args := []string{"diff", "--no-ext-diff", "--no-renames", "--ignore-submodules=none", "--name-only", "-z"}
	args = append(args, revs...)
	names, e := w.git(append(args, "--")...)
	if e != nil {
		return nil, e
	}
	var paths []string
	for name := range strings.SplitSeq(names, "\x00") {
		if protected.MatchString(name) {
			paths = append(paths, name)
		}
	}
	return paths, nil
}

func (w *work) risk(s Snapshot) (string, error) {
	paths, e := w.protectedPaths(s.Base + "..." + s.Head)
	if e != nil || len(paths) == 0 {
		return "", e
	}
	return paths[0], nil
}

// A head approval can cover only the protected paths visible on that PR,
// with exactly the approved tree entries (including modes and deletions).
// A previous member or the target can redirect an edit via rename.
func (w *work) integrationRisk(s Snapshot, tip string) (path string, composed bool, err error) {
	changed, err := w.protectedPaths(tip+"^1", tip)
	if err != nil || len(changed) == 0 {
		return "", false, err
	}
	direct, err := w.protectedPaths(s.Base + "..." + s.Head)
	if err != nil {
		return "", false, err
	}
	different, err := w.protectedPaths(s.Head, tip)
	if err != nil {
		return "", false, err
	}
	covered := make(map[string]bool, len(direct))
	for _, name := range direct {
		covered[name] = true
	}
	for _, name := range different {
		delete(covered, name)
	}
	for _, name := range changed {
		if !covered[name] {
			return name, true, nil
		}
	}
	return changed[0], false, nil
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
