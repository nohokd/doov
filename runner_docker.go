package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	agentID       = 10001
	instanceLabel = "io.doov.runner="
	jobLabel      = "io.doov.job="
)

var (
	localImage  = regexp.MustCompile(`^doov-agent-([a-z0-9][a-z0-9-]{0,62}):unified$`)
	imageID     = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	containerID = regexp.MustCompile(`^[a-f0-9]{64}$`)
	volumeName  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{1,127}$`)
	stageName   = regexp.MustCompile(`^run-[0-9]+$`)
)

type jobDocker struct {
	root, volume, image string
	chown               func(string, int, int) error
	project, brokerID   string
	engine              http.RoundTripper
}

// All calls use the local socket and a clean environment, including cleanup.
func dockerCommand(ctx context.Context, input string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", append([]string{"--config", "/nonexistent"}, args...)...)
	// Engine API 1.45 introduced VolumeOptions.Subpath. Never inherit a
	// caller's remote context, API downgrade, credentials or proxy settings.
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/local/bin", "DOCKER_API_VERSION=1.45"}
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = strings.NewReader(input)
	var out bounded
	cmd.Stdout = &out
	if cmd.Run() != nil {
		return nil, runnerFailure
	}
	return out.buf.Bytes(), nil
}

func dockerAdmin(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	data, err := dockerCommand(ctx, "", args...)
	return strings.TrimSpace(string(data)), err
}

// Derive the volume name from our own mounts. A typo must never select a
// different volume for the agents than the directory being locked/staged.
func inspectRunner(host, control, image string) (*jobDocker, error) {
	if !regexp.MustCompile(`^[a-f0-9]{12}$`).MatchString(host) || !localImage.MatchString(image) {
		return nil, runnerFailure
	}
	versions, err := dockerAdmin("version", "--format", "{{.Client.APIVersion}} {{.Server.APIVersion}}")
	if err != nil || len(strings.Fields(versions)) != 2 {
		return nil, runnerFailure
	}
	for _, v := range strings.Fields(versions) {
		minor, e := strconv.Atoi(strings.TrimPrefix(v, "1."))
		if !strings.HasPrefix(v, "1.") || e != nil || minor < 45 {
			return nil, runnerFailure
		}
	}
	identity, err := dockerAdmin("container", "inspect", "--format", `{{.ID}} {{index .Config.Labels "com.docker.compose.project"}}`, host)
	id, project, ok := strings.Cut(identity, " ")
	if err != nil || !ok || !containerID.MatchString(id) || !strings.HasPrefix(id, host) || !volumeName.MatchString(project) {
		return nil, runnerFailure
	}
	raw, err := dockerAdmin("container", "inspect", "--format", "{{json .Mounts}}", id)
	var mounts []struct {
		Type, Name, Destination, Driver string
		RW                              bool
	}
	if err != nil || json.Unmarshal([]byte(raw), &mounts) != nil {
		return nil, runnerFailure
	}
	d := &jobDocker{root: "/jobs", chown: os.Chown, project: project, brokerID: id, engine: localEngine()}
	var shared string
	for _, m := range mounts {
		if m.Destination != control && m.Destination != d.root {
			if strings.HasPrefix(m.Destination, d.root+"/") || strings.HasPrefix(m.Destination, control+"/") {
				return nil, runnerFailure
			}
			continue
		}
		if !m.RW || m.Type != "volume" || m.Driver != "local" || !volumeName.MatchString(m.Name) {
			return nil, runnerFailure
		}
		opts, e := dockerAdmin("volume", "inspect", "--format", "{{json .Options}}", m.Name)
		if e != nil || (opts != "null" && opts != "{}") {
			return nil, runnerFailure
		}
		if m.Destination == control {
			shared = m.Name
		} else {
			d.volume = m.Name
		}
	}
	if shared == "" || d.volume == "" || shared == d.volume {
		return nil, runnerFailure
	}
	d.image, err = resolveAgent(project, image)
	if err != nil {
		return nil, runnerFailure
	}
	return d, nil
}

// Trust the local builder and daemon. Cross-check the tag against the actual
// completed Compose service, then use only the immutable ID for this lifetime.
func resolveAgent(project, image string) (string, error) {
	match := localImage.FindStringSubmatch(image)
	if match == nil {
		return "", runnerFailure
	}
	raw, err := dockerAdmin("image", "inspect", "--format", "{{json .}}", image)
	var img struct {
		ID, OS, Architecture string
		Config               struct {
			Labels          map[string]string
			User            string
			Entrypoint, Env []string
			Volumes         map[string]any
			Healthcheck     *struct{}
		}
	}
	if err != nil || json.Unmarshal([]byte(raw), &img) != nil || !imageID.MatchString(img.ID) || img.OS != "linux" || img.Architecture != "amd64" {
		return "", runnerFailure
	}
	c := img.Config
	if c.Labels["com.docker.compose.project"] != project || c.Labels["com.docker.compose.service"] != "agent" ||
		c.Labels["io.doov.instance"] != match[1] || c.Labels["io.doov.agent.protocol"] != "unified-v1" ||
		c.User != "10001:10001" || len(c.Volumes) != 0 || c.Healthcheck != nil ||
		!slices.Equal(c.Entrypoint, []string{"/usr/bin/env", "-i", "PATH=/usr/local/bin:/usr/bin:/bin", "/usr/local/bin/doov-agent"}) {
		return "", runnerFailure
	}
	for _, env := range c.Env {
		if env != "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" {
			return "", runnerFailure
		}
	}
	oneShot, err := dockerAdmin("ps", "-aq", "--no-trunc", "--filter", "label=com.docker.compose.project="+project,
		"--filter", "label=com.docker.compose.service=agent", "--filter", "status=exited", "--filter", "exited=0")
	if err != nil || !containerID.MatchString(oneShot) {
		return "", runnerFailure
	}
	used, err := dockerAdmin("container", "inspect", "--format", "{{.Image}}", oneShot)
	if err != nil || used != img.ID {
		return "", runnerFailure
	}
	return img.ID, nil
}

func (d *jobDocker) removeJobs(job string) error {
	args := []string{"ps", "-aq", "--no-trunc", "--filter", "label=" + instanceLabel + d.volume}
	if job != "" {
		args = append(args, "--filter", "label="+jobLabel+job)
	}
	ids, err := dockerAdmin(args...)
	if err != nil {
		return err
	}
	for _, id := range strings.Fields(ids) {
		if !containerID.MatchString(id) {
			return runnerFailure
		}
		if _, err = dockerAdmin("rm", "-f", id); err != nil {
			return err
		}
	}
	return nil
}

// Called only while holding both volume locks and before admitting requests.
func (d *jobDocker) reconcile() error {
	if err := d.removeJobs(""); err != nil {
		return err
	}
	entries, err := os.ReadDir(d.root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || !stageName.MatchString(e.Name()) {
			return runnerFailure
		}
		if err = os.RemoveAll(filepath.Join(d.root, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

type agentMount struct {
	Type, Source, Target string
	ReadOnly             bool
	VolumeOptions        struct {
		Subpath string
		NoCopy  bool
	}
}

// Before the first agent instruction, confirm the daemon selected the pinned
// image, disabled networking and retained each subpath. A client/daemon
// silently dropping a subpath would expose the whole volume.
func (d *jobDocker) verifyMounts(id, job, socketDir string) error {
	raw, err := dockerAdmin("container", "inspect", "--format", "{{.Image}} {{.HostConfig.NetworkMode}} {{json .HostConfig.Mounts}}", id)
	data, ok := strings.CutPrefix(raw, d.image+" none ")
	var mounts []agentMount
	want := map[string]string{"/src": job + "/src", "/base": job + "/base", "/run/doov": job + "/" + socketDir}
	if err != nil || !ok || json.Unmarshal([]byte(data), &mounts) != nil || len(mounts) != len(want) {
		return runnerFailure
	}
	for _, m := range mounts {
		sub, ok := want[m.Target]
		if !ok || m.Type != "volume" || m.Source != d.volume || !m.ReadOnly || !m.VolumeOptions.NoCopy || m.VolumeOptions.Subpath != sub {
			return runnerFailure
		}
		delete(want, m.Target)
	}
	return nil
}

func (d *jobDocker) createArgs(name, job, socketDir, model string) []string {
	args := append([]string{"create"}, restrictedArgs(name, "none", "10001:10001")...)
	args = append(args, "--label", instanceLabel+d.volume, "--label", jobLabel+name)
	for _, m := range [][2]string{{"src", "/src"}, {"base", "/base"}, {socketDir, "/run/doov"}} {
		args = append(args, "--mount", "type=volume,src="+d.volume+",volume-subpath="+job+"/"+m[0]+",dst="+m[1]+",volume-nocopy,readonly")
	}
	return append(args, d.image, "--unified", model)
}

func (d *jobDocker) launch(ctx context.Context, dir, socket, model, prompt string, failed *atomic.Bool) ([]byte, error) {
	socketDir := filepath.Dir(socket)
	if d.chown(socketDir, agentID, agentID) != nil || d.chown(socket, agentID, agentID) != nil || ctx.Err() != nil || failed.Load() {
		return nil, runnerFailure
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, err
	}
	name := "doov-" + hex.EncodeToString(token[:])
	// Finish bounded creation even on cancellation. Only start an identified
	// container so killing the attached CLI cannot race a late docker run.
	job, sock := filepath.Base(dir), filepath.Base(socketDir)
	id, err := dockerAdmin(d.createArgs(name, job, sock, model)...)
	if err != nil || !containerID.MatchString(id) {
		failed.Store(true) // uncertain creation; require startup reconciliation
		_ = d.removeJobs(name)
		return nil, runnerFailure
	}
	defer func() {
		// Auto-removal may race cleanup. Verify absence if rm fails.
		if _, err := dockerAdmin("rm", "-f", id); err != nil {
			remaining, e := dockerAdmin("ps", "-aq", "--no-trunc", "--filter", "id="+id)
			if e != nil || remaining != "" {
				failed.Store(true)
			}
		}
	}()
	if ctx.Err() != nil {
		return nil, runnerFailure
	}
	if d.verifyMounts(id, job, sock) != nil {
		failed.Store(true)
		return nil, runnerFailure
	}
	if ctx.Err() != nil || failed.Load() {
		return nil, runnerFailure
	}
	out, err := dockerCommand(ctx, prompt, "start", "-ai", id)
	if err != nil || ctx.Err() != nil {
		return nil, runnerFailure
	}
	text, _, err := events(out)
	if err != nil {
		return nil, runnerFailure
	}
	for _, env := range providerKeys {
		if key := os.Getenv(env); key != "" && (bytes.Contains(out, []byte(key)) || strings.Contains(text, key)) {
			return nil, runnerFailure
		}
	}
	return out, nil
}
