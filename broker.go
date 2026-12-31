package main

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Lock the mount itself; a stale socket or a recreated lock file must never
// allow a second broker to unlink an active listener or reap live agents.
func lockVolume(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func listenRunner(path string) (*net.UnixListener, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 || os.Remove(path) != nil {
			return nil, runnerFailure
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if os.Chown(path, 0, agentID) != nil || os.Chmod(path, 0660) != nil {
		ln.Close()
		return nil, runnerFailure
	}
	return ln, nil
}

func runBroker(c Config, validate bool) error {
	path := c.Sandbox.RunnerSocket
	if path == "" || os.Geteuid() != 0 {
		return runnerFailure
	}
	if err := c.checkLocalKeys(); err != nil {
		return err
	}
	control := filepath.Dir(path)
	host, err := os.Hostname()
	if err != nil {
		return err
	}
	d, err := inspectRunner(host, control, os.Getenv("DOOV_RUNNER_IMAGE"))
	if err != nil || validate {
		return err
	}
	jobs, err := lockVolume(d.root)
	if err != nil {
		return err
	}
	defer jobs.Close()
	shared, err := lockVolume(control)
	if err != nil {
		return err
	}
	defer shared.Close()
	if jobs.Chown(0, 0) != nil || jobs.Chmod(0700) != nil || shared.Chown(0, agentID) != nil || shared.Chmod(0750) != nil {
		return runnerFailure
	}
	if err = d.reconcile(); err != nil {
		return err
	}
	ln, err := listenRunner(path)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	s := &runnerServer{config: c, docker: d, slots: make(chan struct{}, c.Workers), gateway: startProviderGateway}
	return s.serve(ctx, ln, drainTime)
}

func (s *runnerServer) serve(parent context.Context, ln net.Listener, grace time.Duration) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var active sync.WaitGroup
	var conns atomic.Int32
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if parent.Err() != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			s.ServeHTTP(w, r)
		}),
		BaseContext:    func(net.Listener) context.Context { return ctx },
		MaxHeaderBytes: 8192, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: s.config.inferenceTimeout(), WriteTimeout: s.config.inferenceTimeout() + 30*time.Second,
		ErrorLog: log.New(io.Discard, "", 0), DisableGeneralOptionsHandler: true,
		ConnState: func(c net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				active.Add(1)
				if conns.Add(1) > int32(cap(s.slots)+8) {
					c.Close()
				}
			case http.StateClosed:
				conns.Add(-1)
				active.Done()
			}
		},
	}
	server.SetKeepAlivesEnabled(false)
	served := make(chan error, 1)
	go func() { served <- server.Serve(ln) }()
	var err error
	select {
	case err = <-served:
	case <-parent.Done():
		log.Print("broker draining")
		drain, finish := context.WithTimeout(context.Background(), grace)
		_ = server.Shutdown(drain)
		finish()
		err = <-served
	}
	cancel()
	server.Close()
	active.Wait() // keep ownership until all forced removals have completed
	if err == http.ErrServerClosed && parent.Err() != nil {
		return nil
	}
	return err
}
