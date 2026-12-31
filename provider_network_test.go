package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Opt in with DOOV_TEST_OPENCODE pointing to the pinned CLI. Linux only;
// requires unprivileged user, mount and network namespaces and Python 3.
func TestNetworklessAgent(t *testing.T) {
	cli := os.Getenv("DOOV_TEST_OPENCODE")
	if cli == "" {
		t.Skip("set DOOV_TEST_OPENCODE to run the isolated CLI probe")
	}
	bin := t.TempDir()
	must(t, os.Symlink(cli, filepath.Join(bin, "opencode")))
	cmd := exec.Command("go", "build", "-o", bin+"/doov-relay", "./cmd/relay")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	const run = `
mount -t tmpfs tmpfs /run
mkdir /run/doov
touch /run/doov/provider.sock
mount --bind "$1" /run/doov/provider.sock
mount -o remount,bind,ro /run/doov/provider.sock
python3 -c 'import socket,fcntl,struct
s=socket.socket()
fcntl.ioctl(s,0x8914,struct.pack("16sH22x",b"lo",1))
assert [l.split(":")[0].strip() for l in open("/proc/net/dev") if ":" in l]==["lo"]'
exec sh agent.sh --unified "$2"
`
	for _, tc := range []struct{ model, path string }{
		{"openai/gpt-6.3-astra#low", "/v1/responses"},
		{"opencode-go/deepseek-v4-pro", "/inference/go/openai/v1/chat/completions"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			var seen atomic.Bool
			g := fixtureGateway(t, tc.model, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" && r.URL.Path == tc.path {
					seen.Store(true)
				}
				fixtureStream(w, r)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			job, err := serveProviderGateway(ctx, t.TempDir(), g)
			must(t, err)
			defer job.Close()
			cmd := exec.CommandContext(ctx, "unshare", "-Urnm", "sh", "-ec", run, "probe", job.Path, tc.model)
			cmd.Env = []string{"PATH=" + bin + ":/usr/sbin:/usr/bin:/bin"}
			cmd.Stdin = strings.NewReader("Synthetic task only.")
			out, err := cmd.CombinedOutput()
			text, _, parseErr := events(out)
			if !seen.Load() || err != nil || parseErr != nil || text != "fixture-ok" || strings.Contains(string(out), "synthetic-") {
				t.Fatalf("expected local inference, seen=%v err=%v parse=%v: %.300s", seen.Load(), err, parseErr, out)
			}
		})
	}
}

func fixtureStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(event string) {
		fmt.Fprintf(w, "data: %s\n\n", event)
		w.(http.Flusher).Flush()
	}
	if strings.HasSuffix(r.URL.Path, "/chat/completions") {
		const chunk = `{"id":"chatcmpl-123","object":"chat.completion.chunk","created":12345678,"model":"deepseek-v4-pro",`
		send(chunk + `"choices":[{"index":0,"delta":{"role":"assistant","content":"fixture-ok"},"finish_reason":null}]}`)
		send(chunk + `"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	} else {
		const response = `{"id":"resp_123","object":"response","created_at":12345678,"model":"gpt-6.3-astra",`
		const message = `{"id":"msg_123","type":"message","role":"assistant",`
		const item = message + `"status":"completed","content":[{"type":"output_text","text":"fixture-ok","annotations":[]}]}`
		send(`{"type":"response.created","response":` + response + `"status":"in_progress","output":[]}}`)
		send(`{"type":"response.output_item.added","output_index":0,"item":` + message + `"status":"in_progress","content":[]}}`)
		send(`{"type":"response.output_text.delta","item_id":"msg_123","output_index":0,"content_index":0,"delta":"fixture-ok"}`)
		send(`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`)
		send(`{"type":"response.completed","response":` + response + `"status":"completed","output":[` + item + `],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	}
	send("[DONE]")
}
