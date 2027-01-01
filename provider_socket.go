package main

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

type providerSocket struct {
	gateway *providerGateway
	Path    string
	Close   func()
}

// parent must be private to the broker. Mount only the new socket directory.
func startProviderGateway(ctx context.Context, parent, model string) (*providerSocket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g, err := newProviderGateway(model)
	if err != nil {
		return nil, err
	}
	return serveProviderGateway(ctx, parent, g)
}

func serveProviderGateway(ctx context.Context, parent string, g *providerGateway) (*providerSocket, error) {
	dir, err := os.MkdirTemp(parent, "job-")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "provider.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		os.Remove(dir)
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		ln.Close()
		os.Remove(dir)
		return nil, err
	}
	var connections atomic.Int32
	srv := &http.Server{
		Handler:                      g,
		MaxHeaderBytes:               16 << 10,
		ReadHeaderTimeout:            5 * time.Second,
		ReadTimeout:                  30 * time.Second,
		IdleTimeout:                  30 * time.Second,
		WriteTimeout:                 16 * time.Minute,
		ErrorLog:                     log.New(io.Discard, "", 0),
		DisableGeneralOptionsHandler: true,
		ConnState: func(c net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				if connections.Add(1) > 16 {
					c.Close()
				}
			case http.StateClosed:
				connections.Add(-1)
			}
		},
	}
	closeJob := sync.OnceFunc(func() {
		ln.Close()
		srv.Close()
		g.transport.CloseIdleConnections()
		os.Remove(dir)
	})
	stop := context.AfterFunc(ctx, closeJob)
	go func() {
		_ = srv.Serve(ln)
		closeJob()
	}()
	return &providerSocket{gateway: g, Path: path, Close: func() { stop(); closeJob() }}, nil
}
