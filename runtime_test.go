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
	const model = "openai/gpt-6.3-astra#low"
	dir := t.TempDir()
	must(t, os.WriteFile(dir+"/key", []byte("fixture\n"), 0600))
	// Exercise the actual image script. The stand-in checks stdin, file,
	// working directory and arguments, and emits CLI-shaped JSON events.
	const cli = `#!/bin/sh
set -eu
test "$#" = 10
test "$*" = "--standalone run --model openai/gpt-6.3-astra#low --archived --format json --file task.txt Read task.txt and return only the requested JSON."
test "$PWD" = "$HOME"
test "$OPENAI_API_KEY" = fixture
test "$OPENCODE_DISABLE_PROJECT_CONFIG" = 1
test "$(stat -c %a task.txt)" = 600
test "$(cat task.txt)" = 'untrusted $(exit 1)
--variant'
test -z "$(cat)"
echo "$PWD" >"$TRACE"
cat <<'EOF'
{"type":"step_start","part":{"type":"step-start"}}
{"type":"text","part":{"type":"text","text":"{\"Verdict\":\"OK\",\"Findings\":[],\"Resolved\":[]}"}}
{"type":"step_finish","part":{"type":"step-finish","reason":"stop","cost":0.25,"tokens":{"input":10,"output":8}}}
EOF
`
	must(t, os.WriteFile(dir+"/opencode", []byte(cli), 0700))
	cmd := exec.Command("/bin/sh", "agent.sh", model)
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "TRACE=" + dir + "/trace", "DOOV_KEY_FILE=" + dir + "/key"}
	cmd.Stdin = strings.NewReader("untrusted $(exit 1)\n--variant")
	data, e := cmd.Output()
	must(t, e)
	trace, e := os.ReadFile(dir + "/trace")
	must(t, e)
	if _, e = os.Stat(strings.TrimSpace(string(trace))); !os.IsNotExist(e) {
		t.Fatal("workspace left behind")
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
	s := Sandbox{"doov@sha256:" + strings.Repeat("f", 64), "doov-model-private", "/etc/doov/model/openai.key"}
	args := s.args("test", "/a", "/b", model)
	if !s.configured() || !slices.Equal(args[len(args)-2:], []string{s.Image, model}) || !slices.Contains(args, "--network=doov-model-private") || strings.Count(strings.Join(args, " "), ",readonly") != 3 {
		t.Fatal(args)
	}
	for _, network := range []string{"", "host", "bridge", "default", "container:app"} {
		s.Network = network
		if s.configured() {
			t.Fatal(network)
		}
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
