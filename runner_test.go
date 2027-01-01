package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func runnerConfig(t *testing.T) Config {
	t.Helper()
	c, err := config([]byte(`workers: 1
coding_model: opencode-go/deepseek-v4.1-flash
sandbox: {runner_socket: /control/runner.sock}
repos: {org/r: {installation: 1, target: main, live: true}}`))
	must(t, err)
	return c
}

func TestRunnerConfig(t *testing.T) {
	c := runnerConfig(t)
	for _, f := range []string{"runner_socket: relative.sock", "runner_socket: /a/../b.sock", "runner_socket: /a/b.sock, providers: {}", "runner_socket: /a/b.sock, network: doov-model-a", "runner_socket: /a/b.sock, key_file: /etc/doov/model/a.key"} {
		if _, e := config([]byte("sandbox: {" + f + "}\nrepos: {org/r: {installation: 1, target: main}}")); e == nil {
			t.Fatal(f)
		}
	}
	if _, err := modelConfig(openModel, goModel, "runner_socket: /a/b.sock", true); err == nil {
		t.Fatal("accepted direct image")
	}
	t.Setenv("OPENAI_API_KEY", "synthetic-a")
	t.Setenv("OPENCODE_API_KEY", "synthetic-b")
	must(t, os.Unsetenv("DEEPSEEK_API_KEY"))
	must(t, c.checkLocalKeys())
	if c.checkModelKeys() == nil {
		t.Fatal("accepted provider credentials in web service")
	}
	t.Setenv("OPENCODE_API_KEY", "")
	if c.checkLocalKeys() == nil {
		t.Fatal("missing broker credential")
	}
}

func TestRunnerArgs(t *testing.T) {
	d := jobDocker{volume: "project_jobs", image: "sha256:" + strings.Repeat("a", 64)}
	got := d.createArgs("doov-id", "run-42", "job-75", openModel)
	want := strings.Fields(`create --name doov-id --pull=never --rm -i --network=none
--log-driver=none --ulimit=core=0 --read-only --cap-drop=ALL --security-opt=no-new-privileges
--pids-limit=128 --cpus=2 --memory=2g --user 10001:10001 --tmpfs /tmp:rw,nosuid,nodev,size=512m,mode=1777 --workdir=/tmp
--label io.doov.runner=project_jobs --label io.doov.job=doov-id
--mount type=volume,src=project_jobs,volume-subpath=run-42/src,dst=/src,volume-nocopy,readonly
--mount type=volume,src=project_jobs,volume-subpath=run-42/base,dst=/base,volume-nocopy,readonly
--mount type=volume,src=project_jobs,volume-subpath=run-42/job-75,dst=/run/doov,volume-nocopy,readonly`)
	if !slices.Equal(got, append(want, d.image, "--unified", openModel)) {
		t.Fatal(got)
	}
}

// Substitute only the CLI and privileged chown. Real streaming HTTP, Unix
// sockets, extraction, subprocess cancellation, and output validation.
func mockDocker(t *testing.T) (*jobDocker, string) {
	t.Helper()
	bin := t.TempDir()
	root := t.TempDir()
	id := strings.Repeat("a", 64)
	const script = `#!/bin/sh
set -eu
dir=${0%/*}
test "$DOCKER_API_VERSION" = 1.45
test -z "${OPENAI_API_KEY+x}${OPENCODE_API_KEY+x}${DATABASE_URL+x}"
test "$1 $2" = "--config /nonexistent"
shift 2
echo "$*" >> "$dir/log"
case "$*" in
 version*) echo '1.47 1.47';;
 'container inspect --format {{.ID}} '*) echo '123456789abc0000000000000000000000000000000000000000000000000000 project';;
 'container inspect --format {{.Image}} MOCK') echo sha256:MOCK;;
 'container inspect --format {{.Image}} {{.HostConfig.NetworkMode}} {{json .HostConfig.Mounts}} MOCK')
   printf 'sha256:MOCK none '
   if test -f "$dir/no-subpath"; then echo '[]'; else cat "$dir/mounts"; fi;;
 'container inspect'*) echo '[{"Type":"volume","Driver":"local","Name":"project_jobs","RW":true,"Destination":"/jobs"},{"Type":"volume","Driver":"local","Name":"project_control","RW":true,"Destination":"/control"}]';;
 'volume inspect'*) echo null;;
 'image inspect'*) cat "$dir/image";;
 'ps -aq --no-trunc --filter label=com.docker.compose.project=project '*) echo MOCK;;
 create*)
   test ! -f "$dir/broken"
   case "$*" in *synthetic*|*prompt*|*bind*|*control*|*--env*) exit 1;; esac
   sep=
   {
     printf '['
     for arg do
       case "$arg" in
         type=volume,*)
           sub=${arg#*volume-subpath=}
           dst=${arg#*dst=}
           printf '%s{"Type":"volume","Source":"project_jobs","Target":"%s","ReadOnly":true,"VolumeOptions":{"Subpath":"%s","NoCopy":true}}' "$sep" "${dst%%,*}" "${sub%%,*}"
           sep=,;;
       esac
     done
     printf ']'
   } > "$dir/mounts"
   echo MOCK > "$dir/container"
   echo MOCK;;
 'start -ai MOCK')
   result=ok
   case "$(cat)" in
     prompt) ;;
     blocked) echo MOCK > "$dir/container"; echo x > "$dir/sync"; exec sleep 60;;
     leak) result=synthetic-a;;
     fail) echo synthetic-a >&2; exit 1;;
     *) exit 1;;
   esac
   printf '{"type":"step_start","part":{"type":"step-start"}}\n{"type":"text","part":{"type":"text","text":"%s"}}\n{"type":"step_finish","part":{"type":"step-finish","reason":"stop"}}\n' "$result";;
 'ps -aq --no-trunc --filter label=io.doov.runner=project_jobs'*)
   if test -f "$dir/container"; then cat "$dir/container"; fi;;
 'rm -f MOCK') rm -f "$dir/container";;
 *) exit 1;;
esac
`
	const image = `{"Id":"sha256:ID","Os":"linux","Architecture":"amd64","Config":{"User":"10001:10001","Labels":{"com.docker.compose.project":"project","com.docker.compose.service":"agent","io.doov.instance":"test","io.doov.agent.protocol":"unified-v1"},"Entrypoint":["/usr/bin/env","-i","PATH=/usr/local/bin:/usr/bin:/bin","/usr/local/bin/doov-agent"]}}`
	must(t, os.WriteFile(bin+"/image", []byte(strings.ReplaceAll(image, "ID", id)), 0600))
	cli := strings.ReplaceAll(script, "MOCK", id)
	must(t, os.WriteFile(bin+"/docker", []byte(cli), 0700))
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("OPENAI_API_KEY", "synthetic-a")
	t.Setenv("OPENCODE_API_KEY", "synthetic-b")
	t.Setenv("DATABASE_URL", "synthetic-db")
	d, err := inspectRunner("123456789abc", "/control", "doov-agent-test:unified")
	must(t, err)
	d.root = root
	d.chown = func(path string, uid, gid int) error {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if uid != 10001 || gid != 10001 || !strings.HasPrefix(path, root+"/run-") ||
			!(info.IsDir() && info.Mode().Perm() == 0700 || filepath.Base(path) == "provider.sock" && info.Mode().Perm() == 0600) {
			t.Error("wrong socket ownership or mode")
			return runnerFailure
		}
		return nil
	}
	return d, bin
}

func TestRunnerRejectsWrongImage(t *testing.T) {
	d, bin := mockDocker(t)
	data, err := os.ReadFile(bin + "/image")
	must(t, err)
	for _, change := range [][2]string{
		{"project\"", "other\""}, {"\"agent\"", "\"app\""}, {"unified-v1", "unknown"},
		{"\"test\"", "\"other\""}, {"10001:10001", "0"}, {"doov-agent", "other"},
		{d.image, "sha256:" + strings.Repeat("b", 64)}, {`"User":`, `"Env":["TOKEN=synthetic"],"User":`},
	} {
		must(t, os.WriteFile(bin+"/image", []byte(strings.ReplaceAll(string(data), change[0], change[1])), 0600))
		if _, err := resolveAgent("project", "doov-agent-test:unified"); err == nil {
			t.Fatalf("accepted change %v", change)
		}
	}
}

func TestRunnerCreatedAgentIdentity(t *testing.T) {
	d, _ := mockDocker(t)
	id, err := dockerAdmin(d.createArgs("doov-test", "run-1", "job-1", openModel)...)
	must(t, err)
	must(t, d.verifyMounts(id, "run-1", "job-1"))
	d.image = "sha256:" + strings.Repeat("b", 64)
	if d.verifyMounts(id, "run-1", "job-1") == nil {
		t.Fatal("accepted container created from different image")
	}
}

func serveMock(t *testing.T) (runnerClient, *jobDocker, string) {
	c, d, bin, _ := startMockBroker(t, drainTime)
	return c, d, bin
}

func mockProviderSocket(_ context.Context, dir, model string) (*providerSocket, error) {
	g, err := newProviderGateway(model)
	if err != nil {
		return nil, err
	}
	sub, err := os.MkdirTemp(dir, "job-")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(sub, "provider.sock")
	return &providerSocket{gateway: g, Path: path, Close: func() { os.RemoveAll(sub) }}, os.WriteFile(path, nil, 0600)
}

func startMockBroker(t *testing.T, grace time.Duration) (runnerClient, *jobDocker, string, context.CancelFunc) {
	t.Helper()
	d, bin := mockDocker(t)
	c := runnerConfig(t)
	c.Sandbox.RunnerSocket = filepath.Join(bin, "runner.sock")
	client := c.runner()
	s := runnerServer{config: c, docker: d, slots: make(chan struct{}, c.Workers), gateway: startProviderGateway}
	ln, err := net.Listen("unix", c.Sandbox.RunnerSocket)
	client.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", c.Sandbox.RunnerSocket)
	}
	if errors.Is(err, syscall.EPERM) && os.Getenv("DOOV_REQUIRE_UNIX") == "" {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		client.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
		}
		s.gateway = mockProviderSocket
	}
	must(t, err)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.serve(ctx, ln, grace) }()
	t.Cleanup(func() {
		stop()
		must(t, <-done)
		entries, err := os.ReadDir(d.root)
		must(t, err)
		if len(entries) != 0 {
			t.Error("staging left behind")
		}
	})
	must(t, client.runnerHealth(ctx))
	return client, d, bin, stop
}

func TestRunnerRequests(t *testing.T) {
	c, _, bin := serveMock(t)
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	mismatch := c
	mismatch.Coding = openModel
	if mismatch.runnerHealth(ctx) == nil {
		t.Fatal("accepted different policy")
	}
	dir := t.TempDir()
	must(t, os.WriteFile(dir+"/file", []byte("data"), 0600))
	for _, model := range []string{openModel, goModel} {
		raw, err := c.runRemote(ctx, model, "prompt", dir, dir)
		must(t, err)
		text, _, err := events(raw)
		must(t, err)
		if text != "ok" {
			t.Fatal("bad output")
		}
	}
	for _, tc := range []struct {
		model, prompt string
		want          error
	}{
		{"openai/gpt-6.3-astra#high", "prompt", runnerFailure},
		{"opencode-go/other", "prompt", runnerFailure},
		{goModel, "fail", workerLaunch},
		{openModel, "leak", workerOutput},
	} {
		raw, err := c.runRemote(ctx, tc.model, tc.prompt, dir, dir)
		if err != tc.want || len(raw) != 0 {
			t.Fatal("unsafe result", tc)
		}
	}
	long, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	if _, err := c.runRemote(long, openModel, "prompt", dir, dir); err == nil {
		t.Fatal("accepted excessive deadline")
	}
	log, err := os.ReadFile(bin + "/log")
	must(t, err)
	if strings.Count(string(log), "image inspect") != 1 || strings.Count(string(log), "create --") != 4 {
		t.Fatal(string(log))
	}
	must(t, os.WriteFile(bin+"/broken", nil, 0600))
	if _, err := c.runRemote(ctx, openModel, "prompt", dir, dir); !errors.Is(err, runnerOffline) || c.runnerHealth(ctx) == nil {
		t.Fatal("creation failure did not disable runner")
	}
}

func TestRunnerMissingSubpath(t *testing.T) {
	c, _, bin := serveMock(t)
	must(t, os.WriteFile(bin+"/no-subpath", nil, 0600))
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	dir := t.TempDir()
	if _, err := c.runRemote(ctx, openModel, "prompt", dir, dir); err == nil || c.runnerHealth(ctx) == nil {
		t.Fatal("unverified mounts allowed")
	}
	log, err := os.ReadFile(bin + "/log")
	must(t, err)
	if strings.Contains(string(log), "start -ai") || !strings.Contains(string(log), "rm -f") {
		t.Fatal(string(log))
	}
}

func TestRunnerInference(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("web workers refuse root")
	}
	client, d, bin := serveMock(t)
	w := work{dir: t.TempDir(), ctx: t.Context()}
	git := func(args ...string) string {
		t.Helper()
		out, err := w.git(args...)
		must(t, err)
		return out
	}
	git("init", "-q")
	must(t, os.WriteFile(w.dir+"/file", []byte("old"), 0600))
	must(t, os.WriteFile(w.dir+"/AGENTS.md", []byte("excluded"), 0600))
	must(t, os.Symlink("file", w.dir+"/sym"))
	git("add", ".")
	git("commit", "-qm", "base")
	must(t, os.WriteFile(w.dir+"/file", []byte("new"), 0600))
	check := d.chown
	d.chown = func(path string, uid, gid int) error {
		if filepath.Base(path) == "provider.sock" {
			job := filepath.Dir(filepath.Dir(path))
			for prefix, want := range map[string]string{"src": "new", "base": "old"} {
				dir := filepath.Join(job, prefix)
				entries, err := os.ReadDir(dir)
				got, e := os.ReadFile(filepath.Join(dir, "file"))
				if err != nil || e != nil || len(entries) != 1 || string(got) != want {
					t.Error("unexpected staged tree", prefix)
				}
			}
		}
		return check(path, uid, gid)
	}
	job := task{Context: t.Context(), s: &Service{Config: client.Config}}
	job.Snapshot.Base = git("rev-parse", "HEAD")
	if _, _, err := job.infer(nil, false, "prompt"); err != runnerFailure {
		t.Fatal("unverified runner enabled")
	}
	job.s.runnerClient = &client
	for _, writer := range []bool{false, true} {
		got, _, err := job.infer(&w, writer, "prompt")
		must(t, err)
		if got != "ok" {
			t.Fatal(got)
		}
	}
	log, err := os.ReadFile(bin + "/log")
	must(t, err)
	for _, model := range []string{openModel, goModel} {
		if !strings.Contains(string(log), " --unified "+model+"\n") {
			t.Fatal("missing model", model)
		}
	}
}

func TestRunnerCancel(t *testing.T) {
	t.Run("client", func(t *testing.T) { cancelRunner(t, false) })
	t.Run("broker", func(t *testing.T) { cancelRunner(t, true) })
}

func cancelRunner(t *testing.T, broker bool) {
	c, _, bin, stop := startMockBroker(t, 250*time.Millisecond)
	must(t, syscall.Mkfifo(bin+"/sync", 0600))
	syncFile, err := os.OpenFile(bin+"/sync", os.O_RDWR|syscall.O_NONBLOCK, 0)
	must(t, err)
	defer syncFile.Close()
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, e := c.runRemote(ctx, openModel, "blocked", dir, dir); done <- e }()
	must(t, syncFile.SetReadDeadline(time.Now().Add(4*time.Second)))
	_, err = syncFile.Read(make([]byte, 1))
	must(t, err)
	if _, err = c.runRemote(ctx, goModel, "prompt", dir, dir); err == nil {
		t.Fatal("exceeded global slots")
	}
	if broker {
		start := time.Now()
		stop()
		if err := <-done; !errors.Is(err, runnerOffline) || time.Since(start) < 250*time.Millisecond {
			t.Fatal("broker did not drain before disconnecting", err)
		}
		if c.runnerHealth(ctx) == nil {
			t.Fatal("broker still serving")
		}
	} else {
		cancel()
		if <-done == nil {
			t.Fatal("cancelled request succeeded")
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err = os.Stat(bin + "/container"); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("container not removed on disconnect")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRunnerReconcile(t *testing.T) {
	d, bin := mockDocker(t)
	lock, err := lockVolume(d.root)
	must(t, err)
	defer lock.Close()
	if other, err := lockVolume(d.root); err == nil {
		other.Close()
		t.Fatal("second owner")
	}
	must(t, os.Mkdir(d.root+"/run-42", 0700))
	must(t, os.WriteFile(bin+"/container", []byte(strings.Repeat("a", 64)), 0600))
	must(t, d.reconcile())
	for _, path := range []string{d.root + "/run-42", bin + "/container"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal(path)
		}
	}
	for _, img := range []string{"--help", "other/agent", "agent,src=x", ""} {
		if _, err := inspectRunner("123456789abc", "/control", img); err == nil {
			t.Fatal(img)
		}
	}
}
