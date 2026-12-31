package main

import (
	"bytes"
	"context"
	"crypto/rsa"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.yaml.in/yaml/v3"
)

type Gate struct {
	Name string
	App  int64
}
type Policy struct {
	Installation             int64
	Target                   string
	Live, Repair, Merge      bool
	RepairPrefix             string `yaml:"repair_prefix"`
	Batch                    int
	Prerequisites, Candidate []Gate
	AllowSkip                []string `yaml:"allow_skip"`
}
type workerCount int

// Zero is reserved for an omitted class limit. Don't silently truncate YAML floats.
func (n *workerCount) UnmarshalYAML(node *yaml.Node) error {
	var v int
	if node.ShortTag() != "!!int" || node.Decode(&v) != nil || v < 1 || v > 32 {
		return fmt.Errorf("line %d: worker count must be an integer from 1 to 32", node.Line)
	}
	*n = workerCount(v)
	return nil
}

type Config struct {
	Workers       workerCount
	ReviewWorkers workerCount `yaml:"review_workers"`
	RepairWorkers workerCount `yaml:"repair_workers"`
	Timeout       int         `yaml:"timeout_seconds"`
	Review        string      `yaml:"-"`
	Coding        string      `yaml:"-"`
	Sandbox       Sandbox
	Repos         map[string]Policy
}

var repoName = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)
var refName = regexp.MustCompile(`^[a-zA-Z0-9_][\w./-]*$`)
var digest = regexp.MustCompile(`^[a-z0-9][\w./:-]*@sha256:[a-f0-9]{64}$`)

func validRef(r string) bool {
	return refName.MatchString(r) && !strings.Contains(r, "..") && !strings.Contains(r, "//") && !strings.Contains(r, "/.") && !strings.HasSuffix(r, ".") && !strings.HasSuffix(r, "/") && !strings.HasSuffix(r, ".lock") && !strings.HasPrefix(r, "doov/")
}
func config(data []byte) (Config, error) {
	c := Config{Workers: 2, Timeout: 600, Review: "openai/gpt-6.3-astra#low", Coding: "openai/gpt-6.3-astra#medium"}
	// Omission keeps the defaults. An explicit YAML null must not silently
	// select a provider, so decode through pointers to the default strings.
	input := struct {
		*Config `yaml:",inline"`
		Review  *string `yaml:"review_model"`
		Coding  *string `yaml:"coding_model"`
	}{&c, &c.Review, &c.Coding}
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	if err := d.Decode(&input); err != nil {
		// YAML type errors can quote a misplaced credential.
		return c, errors.New("invalid YAML, field name or value type in config")
	}
	bad := errors.New("invalid config: check workers, timeout, models, sandbox and repo policies")
	if c.ReviewWorkers == 0 {
		c.ReviewWorkers = c.Workers
	}
	if c.RepairWorkers == 0 {
		c.RepairWorkers = c.Workers
	}
	if c.ReviewWorkers > c.Workers || c.RepairWorkers > c.Workers {
		return c, errors.New("review_workers and repair_workers must each be <= workers")
	}
	if d.Decode(new(any)) != io.EOF || input.Review == nil || input.Coding == nil || c.Timeout < 30 || c.Timeout > 1800 || len(c.Repos) == 0 {
		return c, bad
	}
	s := c.Sandbox
	for _, m := range []string{c.Review, c.Coding} {
		if _, err := s.route(m); err != nil {
			return c, err
		}
	}
	for name, p := range c.Repos {
		if p.Repair && (!strings.HasSuffix(p.RepairPrefix, "/") || !validRef(p.RepairPrefix+"branch") || strings.HasPrefix(p.Target, p.RepairPrefix)) {
			return c, bad
		}
		if p.Batch == 0 {
			p.Batch = 1
			c.Repos[name] = p
		}
		if !repoName.MatchString(name) || strings.Contains(name, "..") || !validRef(p.Target) || p.Installation <= 0 || p.Batch < 1 || p.Batch > 4 || p.Live && !s.enabled() || p.Merge && len(p.Candidate) == 0 {
			return c, bad
		}
		for _, g := range append(p.Prerequisites, p.Candidate...) {
			if g.Name == "" || g.App <= 0 || g.Name == "doov/review" {
				return c, bad
			}
		}
		for _, skip := range p.AllowSkip {
			if skip != "candidate" && skip != "prerequisites" {
				return c, bad
			}
		}
	}
	return c, nil
}

type Service struct {
	Config
	runnerClient *runnerClient
	// Tests only: resolve a configured repository to a local bare repository.
	testRemote func(repo string) string
	db         *pgxpool.Pool
	secret     []byte
	key        *rsa.PrivateKey
	app        string
}

//go:embed schema.sql
var schema string

func (s *Service) openDB(ctx context.Context, url string) error {
	cfg, e := pgxpool.ParseConfig(url)
	if e != nil {
		return e
	}
	// Each execution pins a connection. Keep room for webhook ingestion,
	// health checks and the dashboard even at full utilization.
	need := int32(s.Workers) + 4
	if cfg.MaxConns < need {
		// pgxpool consumes pool_max_conns when parsing the URL.
		raw, err := pgx.ParseConfig(url)
		if err != nil {
			return err
		}
		if _, explicit := raw.RuntimeParams["pool_max_conns"]; explicit {
			return fmt.Errorf("pool_max_conns must be at least %d", need)
		}
		cfg.MaxConns = need
	}
	s.db, e = pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		return e
	}
	if e = s.bootstrap(ctx); e != nil {
		s.db.Close()
	}
	return e
}

func (s *Service) bootstrap(ctx context.Context) error {
	return pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// "doov", 0: serialize even concurrent first starts. Avoid taking
		// ALTER TABLE locks on jobs held by already-running replicas.
		if _, e := tx.Exec(ctx, `select pg_advisory_xact_lock(1685024630, 0)`); e != nil {
			return e
		}
		if _, e := tx.Exec(ctx, `create table if not exists doov_migrations(version int primary key)`); e != nil {
			return e
		}
		// Bump the version when extending the idempotent schema.
		tag, e := tx.Exec(ctx, `insert into doov_migrations values(3) on conflict do nothing`)
		if e != nil || tag.RowsAffected() == 0 {
			return e
		}
		_, e = tx.Exec(ctx, schema)
		return e
	})
}

func main() {
	file := flag.String("config", "doov.yaml", "trusted policy")
	validate := flag.Bool("validate", false, "validate configuration and exit")
	broker := flag.Bool("broker", false, "serve private Docker runner only")
	runnerHealth := flag.Bool("runner-health", false, "probe the configured runner socket and exit")
	httpHealth := flag.Bool("http-health", false, "probe the local app and exit")
	flag.Parse()
	if *httpHealth {
		client := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Get("http://127.0.0.1:8080/health")
		if err != nil {
			os.Exit(1)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		return
	}
	b, e := os.ReadFile(*file)
	if e != nil {
		log.Fatal(e)
	}
	c, e := config(b)
	if e != nil {
		log.Fatal(e)
	}
	if *runnerHealth {
		if c.Sandbox.RunnerSocket == "" || c.runner().runnerHealth(context.Background()) != nil {
			log.Fatal(runnerFailure)
		}
		return
	}
	if *broker {
		if e = runBroker(c, *validate); e != nil {
			log.Fatal(e)
		}
		return
	}
	if e = c.checkModelKeys(); e != nil {
		log.Fatal(e)
	}
	dashboardKey := os.Getenv("DASHBOARD_ACCESS_KEY")
	mcpKey := os.Getenv("MCP_ACCESS_KEY")
	if mcpKey != "" && (len(mcpKey) < 32 || strings.ContainsAny(mcpKey, " \t\r\n")) {
		log.Fatal("MCP_ACCESS_KEY must have at least 32 bytes and no whitespace")
	}
	if dashboardKey != "" && len(dashboardKey) < 32 {
		log.Fatal("DASHBOARD_ACCESS_KEY must contain at least 32 bytes")
	}
	if *validate {
		fmt.Println("valid")
		return
	}
	s := Service{Config: c, app: os.Getenv("GITHUB_APP_ID"), secret: []byte(os.Getenv("WEBHOOK_SECRET"))}
	if c.Sandbox.RunnerSocket != "" {
		client := c.runner()
		if e = client.runnerHealth(context.Background()); e != nil {
			log.Fatal(e)
		}
		s.runnerClient = &client
	}
	if len(s.secret) < 16 || !regexp.MustCompile(`^[1-9]\d*$`).MatchString(s.app) || os.Getenv("DATABASE_URL") == "" {
		log.Fatal("missing or invalid environment")
	}
	key, e := os.ReadFile(os.Getenv("GITHUB_PRIVATE_KEY_FILE"))
	if e != nil {
		log.Fatal(e)
	}
	s.key, e = parseKey(key)
	if e != nil {
		log.Fatal(e)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if e = s.openDB(ctx, os.Getenv("DATABASE_URL")); e != nil {
		log.Fatal(e)
	}
	defer s.db.Close()
	mux := http.NewServeMux()
	if dashboardKey != "" {
		d, err := newDashboard(&s, dashboardKey)
		if err != nil {
			log.Fatal(err)
		}
		d.register(mux)
	}
	if mcpKey != "" {
		h, err := newMCPHandler(&s, mcpKey)
		if err != nil {
			log.Fatal(err)
		}
		mux.Handle("/mcp", h)
	}
	ln, e := net.Listen("tcp", ":8080")
	if e != nil {
		log.Fatal(e)
	}
	if e = s.serveApp(ctx, ln, mux, dashboardKey != "" || mcpKey != "", drainTime); e != nil {
		log.Fatal(e)
	}
}

const drainTime = 45 * time.Second

func (s *Service) serveApp(parent context.Context, ln net.Listener, mux *http.ServeMux, inventory bool, grace time.Duration) error {
	admit, stop := context.WithCancel(parent)
	defer stop()
	work, cancel := context.WithCancel(context.Background())
	defer cancel()
	mux.HandleFunc("POST /webhook", s.webhook)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if s.db.Ping(r.Context()) != nil || s.runnerClient != nil && s.runnerClient.runnerHealth(r.Context()) != nil || admit.Err() != nil {
			w.WriteHeader(503)
		}
	})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if admit.Err() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		mux.ServeHTTP(w, r)
	})
	server := http.Server{Handler: handler, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: time.Minute,
		BaseContext: func(net.Listener) context.Context { return work }}
	var workers sync.WaitGroup
	if inventory {
		workers.Go(func() { s.inventoryLoop(admit) })
	}
	for range s.Workers {
		workers.Go(func() { s.worker(admit, work) })
	}
	served := make(chan error, 1)
	go func() {
		served <- server.Serve(ln)
		stop() // listener failure also stops admission
	}()
	<-admit.Done()
	log.Print("app draining")
	done := make(chan struct{})
	go func() { workers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		log.Print("drain deadline reached; cancelling jobs")
		cancel()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			server.Close()
			return errors.New("worker cleanup timed out; check leases")
		}
	}
	shutdown, finish := context.WithTimeout(context.Background(), 10*time.Second)
	defer finish()
	if err := server.Shutdown(shutdown); err != nil {
		server.Close()
		return err
	}
	if err := <-served; err != http.ErrServerClosed {
		return err
	}
	log.Print("app drained")
	return nil
}
