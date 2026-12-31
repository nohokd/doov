package main

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestEntrypoint(t *testing.T) {
	dir := t.TempDir()
	// Exercise the actual image script. The stand-in checks stdin, file,
	// working directory and arguments, and emits CLI-shaped JSON events.
	const cli = `#!/bin/sh
set -eu
echo "$PWD" >"$TRACE"
test "$#" = 10
test "$*" = "--standalone run --model $MODEL --archived --format json --file task.txt Read task.txt and return only the requested JSON."
test "$PWD" = "$HOME"
test -z "${DEEPSEEK_API_KEY+x}${key+x}"
case "$MODEL" in
  openai/*) test "$OPENAI_API_KEY" = 'fixture\one$' && test -z "${OPENCODE_API_KEY+x}" || exit 1 ;;
  opencode-go/*) test "$OPENCODE_API_KEY" = 'fixture\one$' && test -z "${OPENAI_API_KEY+x}" || exit 1 ;;
  *) exit 1 ;;
esac
test "$OPENCODE_DISABLE_PROJECT_CONFIG" = 1
test "$(stat -c %a task.txt)" = 600
test "$(cat task.txt)" = 'untrusted $(exit 1)
--variant'
test -z "$(cat)"
echo "${OPENAI_API_KEY-}${OPENCODE_API_KEY-}" >&2
cat <<'EOF'
{"type":"step_start","part":{"type":"step-start"}}
{"type":"text","part":{"type":"text","text":"{\"Verdict\":\"OK\",\"Findings\":[],\"Resolved\":[]}"}}
{"type":"step_finish","part":{"type":"step-finish","reason":"stop","cost":0.25,"tokens":{"input":10,"output":8}}}
EOF
`
	must(t, os.WriteFile(dir+"/opencode", []byte(cli), 0700))
	run := func(model, input string, ok bool) []byte {
		t.Helper()
		cmd := exec.Command("/bin/sh", "agent.sh", model)
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "TRACE=" + dir + "/trace", "MODEL=" + model,
			"OPENAI_API_KEY=stale", "OPENCODE_API_KEY=stale", "DEEPSEEK_API_KEY=stale", "key=stale"}
		cmd.Stdin = strings.NewReader(input)
		data, e := cmd.CombinedOutput()
		if (e == nil) != ok || strings.Contains(string(data), "fixture") || strings.Contains(string(data), "stale") {
			t.Fatalf("unexpected entrypoint result for %q: %v", model, e)
		}
		trace, e := os.ReadFile(dir + "/trace")
		if !ok {
			if !os.IsNotExist(e) {
				t.Fatal("invalid request reached OpenCode")
			}
			return nil
		}
		must(t, e)
		must(t, os.Remove(dir+"/trace"))
		if _, e = os.Stat(strings.TrimSpace(string(trace))); !os.IsNotExist(e) {
			t.Fatal("workspace left behind")
		}
		return data
	}
	const prompt = "untrusted $(exit 1)\n--variant"
	const input = "fixture\\one$\n" + prompt
	var data []byte
	for _, model := range []string{"openai/gpt-6.3-astra#low", "opencode-go/deepseek-v4.1-flash", "opencode-go/deepseek-v4-pro#high"} {
		data = run(model, input, true)
	}
	for _, model := range invalidModels {
		run(model, input, false)
	}
	for _, input := range []string{"", "fixture", "fixture\n", "\n" + prompt, "fixture x\n" + prompt, "fixture\r\n" + prompt, "fixture\t\n" + prompt} {
		run("opencode-go/deepseek-v4-pro", input, false)
	}
	text, usage, e := events(data)
	must(t, e)
	var r Review
	must(t, decode(text, &r))
	must(t, r.validate(nil, nil))
	if len(usage) != 1 || usage[0].Cost != 0.25 {
		t.Fatal(usage)
	}
	for _, bad := range []string{`{"type":"text","part":{"text":"{}"}}`, string(data) + `{"type":"error"}`, strings.Replace(string(data), `"stop"`, `"length"`, 1)} {
		if _, _, e = events([]byte(bad)); e == nil {
			t.Fatal("incomplete or failed run accepted")
		}
	}
}

func TestSandboxArgs(t *testing.T) {
	c, err := modelConfig(openModel, openModel, legacy, true)
	must(t, err)
	s := c.Sandbox
	args := s.args("test", "/a", "/b", openModel, s.Network)
	for _, required := range []string{
		"--pull=never", "--rm", "-i", "--network=doov-model-private", "--read-only", "--cap-drop=ALL",
		"--security-opt=no-new-privileges", "--log-driver=none", "--ulimit=core=0", "--pids-limit=128",
		"--cpus=2", "--memory=2g", "--user", userID(), "--tmpfs", "/tmp:rw,nosuid,nodev,size=512m,mode=1777",
		"type=bind,src=/a,dst=/src,readonly", "type=bind,src=/b,dst=/base,readonly",
	} {
		if !slices.Contains(args, required) {
			t.Fatalf("missing sandbox argument %s", required)
		}
	}
	if !slices.Equal(args[len(args)-2:], []string{s.Image, openModel}) || strings.Contains(strings.Join(args, " "), "key") {
		t.Fatal("incorrect image/model or unexpected key mount")
	}
}

func TestMixedInference(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("sandbox refuses root workers")
	}
	// Substitute only the Docker executable. Exercise real Git snapshots and
	// inspect the handoff in memory, without recording argv, env or stdin.
	const docker = `#!/bin/sh
set -eu
test "$PATH" = /usr/bin:/bin:/usr/local/bin
test -z "${OPENAI_API_KEY+x}${OPENCODE_API_KEY+x}${DATABASE_URL+x}"
case "$*" in *fixture*|*prompt*|*key*|*--env*|*' -e '*) exit 1 ;; esac
network= mounts=0
for arg do
  case "$arg" in
    --network=*) test -z "$network"; network=$arg ;;
    type=bind,src=*,dst=/src,readonly|type=bind,src=*,dst=/base,readonly)
      src=${arg#type=bind,src=}
      test -f "${src%%,*}/file"
      mounts=$((mounts+1)) ;;
    type=bind,*) exit 1 ;;
  esac
  model=$arg
done
test "$mounts" = 2
IFS= read -r key
case "$network:$model:$key" in
  --network=doov-model-openai:openai/gpt-6.3-astra#low:fixture-a) result=openai ;;
  --network=doov-model-go:opencode-go/deepseek-v4.1-flash:fixture-b) result=go ;;
  *) exit 1 ;;
esac
case "$(cat)" in
  'prompt
second line') ;;
  echo) result=$key ;;
  fail) echo "$key" >&2; exit 1 ;;
  *) exit 1 ;;
esac
printf '{"type":"step_start","part":{"type":"step-start"}}\n{"type":"text","part":{"type":"text","text":"%s"}}\n{"type":"step_finish","part":{"type":"step-finish","reason":"stop"}}\n' "$result"
`
	dir := t.TempDir()
	must(t, os.WriteFile(dir+"/docker", []byte(docker), 0700))
	t.Setenv("PATH", dir+":/usr/bin:/bin:/usr/local/bin")
	t.Setenv("OPENAI_API_KEY", "fixture-a")
	t.Setenv("OPENCODE_API_KEY", "fixture-b")
	t.Setenv("DATABASE_URL", "fixture-db")
	w := work{dir: t.TempDir(), ctx: t.Context()}
	git := func(args ...string) string {
		t.Helper()
		out, err := w.git(args...)
		must(t, err)
		return out
	}
	git("init", "-q")
	must(t, os.WriteFile(w.dir+"/file", []byte("base"), 0600))
	git("add", "file")
	git("commit", "-qm", "base")
	c, err := modelConfig(openModel, goModel, both, true)
	must(t, err)
	job := task{Context: t.Context(), s: &Service{Config: c}}
	job.Snapshot.Base = git("rev-parse", "HEAD")
	for _, tc := range []struct {
		review, coding string
		writer         bool
		want           string
	}{
		{openModel, goModel, false, "openai"},
		{openModel, goModel, true, "go"},
		{goModel, openModel, false, "go"},
		{goModel, openModel, true, "openai"},
	} {
		job.s.Review, job.s.Coding = tc.review, tc.coding
		got, _, err := job.infer(&w, tc.writer, "prompt\nsecond line")
		if err != nil || got != tc.want {
			t.Fatalf("wrong route for writer=%t: %v", tc.writer, err)
		}
	}
	for _, input := range []string{"fail", "echo"} {
		got, usage, err := job.infer(&w, false, input)
		if got != "" || usage != nil || err == nil || strings.Contains(err.Error(), "fixture") {
			t.Fatal("unsafe agent response or diagnostic")
		}
	}
	t.Setenv("OPENCODE_API_KEY", "fixture\ninjection")
	if _, _, err := job.infer(nil, false, "prompt"); err != badKey {
		t.Fatal("invalid selected credential must fail before checkout")
	}
}

func TestAgentTree(t *testing.T) {
	from, to := t.TempDir(), t.TempDir()
	for _, name := range []string{".git/hooks/pre-push", ".opencode/plugins/malicious.js", "nested/AGENTS.md", "REVIEW.md", "nested/review.md", "opencode.jsonc", ".mcp.json", "file"} {
		must(t, os.MkdirAll(filepath.Dir(from+"/"+name), 0700))
		must(t, os.WriteFile(from+"/"+name, []byte("data"), 0700))
	}
	must(t, os.Symlink("/run/doov-model.key", from+"/link"))
	must(t, copyTree(from, to))
	must(t, filepath.WalkDir(to, func(p string, d os.DirEntry, e error) error {
		if !d.IsDir() && d.Name() != "file" {
			t.Fatal(p)
		}
		return e
	}))
	_, e := os.Stat(to + "/file")
	must(t, e)
}

func TestVerdictLabels(t *testing.T) {
	old := client
	defer func() { client = old }()
	var calls []string
	client = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		code := 404
		call := r.Method + " " + r.URL.Path
		if r.Method == "POST" {
			data, e := io.ReadAll(r.Body)
			must(t, e)
			call += " " + string(data)
			code = 200
		}
		calls = append(calls, call)
		return &http.Response{StatusCode: code, Body: http.NoBody}, nil
	})}
	g := github{repo: "org/r"}
	must(t, g.labels(t.Context(), 1, "OK"))
	if !slices.Equal(calls, []string{"DELETE /repos/org/r/issues/1/labels/doov:must-fix", "DELETE /repos/org/r/issues/1/labels/doov:human-needed", `POST /repos/org/r/issues/1/labels {"labels":["doov:ok"]}`}) {
		t.Fatal(calls)
	}
	calls = nil
	must(t, g.labels(t.Context(), 1, "inactive"))
	if len(calls) != 3 || strings.Contains(strings.Join(calls, " "), "POST") {
		t.Fatal(calls)
	}
}
