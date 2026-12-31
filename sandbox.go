package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Only a disposable copy crosses the sandbox boundary. No Git metadata,
// symlinks, host environment or writable path back into the checkout.
func excluded(name string) bool {
	switch strings.ToLower(name) {
	case ".git", ".opencode", "opencode.json", "opencode.jsonc", "agents.md", "claude.md", "review.md", ".claude", ".agents", ".mcp.json", "mcp.json", ".husky":
		return true
	}
	return false
}

func copyTree(from, to string) error {
	return filepath.WalkDir(from, func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if excluded(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, e := filepath.Rel(from, path)
		if e != nil {
			return e
		}
		dest := filepath.Join(to, rel)
		if d.IsDir() {
			return os.MkdirAll(dest, 0755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		in, e := os.Open(path)
		if e != nil {
			return e
		}
		defer in.Close()
		out, e := os.OpenFile(dest, os.O_WRONLY|os.O_EXCL|os.O_CREATE, 0644)
		if e != nil {
			return e
		}
		_, e = io.Copy(out, in)
		if err := out.Close(); e == nil {
			e = err
		}
		return e
	})
}
func userID() string { return strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()) }

type bounded struct{ buf bytes.Buffer }

func (b *bounded) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 4<<20 {
		return 0, errors.New("agent output limit")
	}
	return b.buf.Write(p)
}

type Usage struct {
	Cost   float64
	Tokens json.RawMessage
}

func events(data []byte) (string, []Usage, error) {
	const (
		initial = iota
		wantStart
		inStep
		done
	)
	state := initial
	var session, message, text string
	var tool, multiple bool
	var usage []Usage
	scan := bufio.NewScanner(bytes.NewReader(data))
	scan.Buffer(nil, 4<<20)
	for scan.Scan() {
		var ev struct {
			Type, SessionID string
			Error           json.RawMessage
			Part            struct {
				Type, SessionID, MessageID, Text, Reason string
				State                                    struct{ Status string }
				Usage
			}
		}
		// Reject duplicate fields (including aliases), invalid UTF-8 and
		// malformed lines without returning any CLI diagnostics.
		if state == done || jsonv2.Unmarshal(scan.Bytes(), &ev, jsonv2.MatchCaseInsensitiveNames(true)) != nil || ev.Error != nil {
			return "", usage, invalid
		}
		p := ev.Part
		if ev.SessionID != "" && p.SessionID != "" && ev.SessionID != p.SessionID {
			return "", usage, invalid
		}
		id := ev.SessionID
		if id == "" {
			id = p.SessionID
		}
		if state == initial || state == wantStart {
			if ev.Type != "step_start" || p.Type != "step-start" || state == wantStart && id != session {
				return "", usage, invalid
			}
			session, message = id, p.MessageID
			state, text, tool, multiple = inStep, "", false, false
			continue
		}
		if id != session || p.MessageID != message {
			return "", usage, invalid
		}
		switch ev.Type {
		case "reasoning":
			if p.Type != "reasoning" {
				return "", usage, invalid
			}
		case "tool_use":
			if p.Type != "tool" || p.State.Status != "completed" {
				return "", usage, invalid
			}
			tool = true
		case "text":
			if p.Type != "text" || strings.TrimSpace(p.Text) == "" {
				return "", usage, invalid
			}
			multiple = text != ""
			text = p.Text
		case "step_finish":
			if p.Type != "step-finish" {
				return "", usage, invalid
			}
			usage = append(usage, p.Usage)
			switch {
			case p.Reason == "tool-calls" && tool:
				state = wantStart // discard this step's commentary
			case p.Reason == "stop" && !tool && text != "" && !multiple:
				state = done
			default:
				return "", usage, invalid
			}
		default: // includes error and session.error
			return "", usage, invalid
		}
	}
	if state != done || scan.Err() != nil {
		return "", usage, invalid
	}
	return text, usage, nil
}
func restrictedArgs(name, network, uid string) []string {
	return []string{"--name", name, "--pull=never", "--rm", "-i", "--network=" + network,
		"--log-driver=none", "--ulimit=core=0",
		"--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=128", "--cpus=2", "--memory=2g",
		"--user", uid, "--tmpfs", "/tmp:rw,nosuid,nodev,size=512m,mode=1777", "--workdir=/tmp"}
}
func (s Sandbox) args(name, dir, base, model, network string) []string {
	args := append([]string{"--config", "/nonexistent", "run"}, restrictedArgs(name, network, userID())...)
	return append(args,
		"--mount", "type=bind,src="+dir+",dst=/src,readonly",
		"--mount", "type=bind,src="+base+",dst=/base,readonly", s.Image, model)
}
func (t *task) infer(w *work, writer bool, prompt string) (string, []Usage, error) {
	s := t.s.Sandbox
	model := t.s.Review
	if writer {
		model = t.s.Coding
	}
	route, e := s.route(model)
	if e != nil || !s.enabled() || os.Getuid() == 0 {
		return "", nil, errors.New("sandbox unavailable")
	}
	var key string
	if s.RunnerSocket == "" {
		if key, e = route.key(); e != nil {
			return "", nil, e
		}
	} else if t.s.runnerClient == nil {
		return "", nil, runnerFailure
	}
	dir, e := os.MkdirTemp("", "doov-src-")
	if e != nil {
		return "", nil, e
	}
	defer os.RemoveAll(dir)
	if e = copyTree(w.dir, dir); e != nil {
		return "", nil, e
	}
	base, e := os.MkdirTemp("", "doov-base-")
	if e != nil {
		return "", nil, e
	}
	defer os.RemoveAll(base)
	raw := filepath.Join(base, "checkout")
	if _, e = w.git("worktree", "add", "-q", "--detach", raw, t.Snapshot.Base); e != nil {
		return "", nil, e
	}
	base = filepath.Join(base, "clean")
	if e = copyTree(raw, base); e != nil {
		return "", nil, e
	}
	ctx, cancel := context.WithTimeout(t.Context, t.s.inferenceTimeout())
	defer cancel()
	if s.RunnerSocket != "" {
		data, err := t.s.runnerClient.runRemote(ctx, model, prompt, dir, base)
		if err != nil {
			return "", nil, err
		}
		return events(data)
	}
	var id [12]byte
	if _, e = rand.Read(id[:]); e != nil {
		return "", nil, e
	}
	name := "doov-" + hex.EncodeToString(id[:])
	args := s.args(name, dir, base, model, route.network)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/local/bin"}
	// The first line is consumed by agent.sh before it creates task.txt.
	cmd.Stdin = io.MultiReader(strings.NewReader(key), strings.NewReader("\n"), strings.NewReader(prompt))
	var out bounded
	cmd.Stdout = &out
	if e = cmd.Run(); e != nil {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		rm := exec.CommandContext(cleanup, "docker", "rm", "-f", name)
		rm.Env = cmd.Env
		_ = rm.Run()
		return "", nil, errors.New("sandbox failed")
	}
	// Never publish echoed credentials or surface raw CLI diagnostics.
	if bytes.Contains(out.buf.Bytes(), []byte(key)) {
		return "", nil, errors.New("unsafe agent output")
	}
	text, usage, e := events(out.buf.Bytes())
	if e != nil || strings.Contains(text, key) {
		return "", nil, errors.New("invalid agent output")
	}
	return text, usage, nil
}
