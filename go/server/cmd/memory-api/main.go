// Command memory-api is the llm-memory-api server.
//
// It reads the same environment as the Node server (/etc/memory-api/env):
// DATABASE_URL, PORT (default 3100), MEMORY_API_HOST (default 127.0.0.1),
// BASE_URL and LOG_DIR. It refuses to start when BASE_URL is missing or not
// an https origin (baseurl.go), or when the config table cannot be read.
//
// `memory-api staleness-check <recipient>` instead runs the weekly staleness
// check once (staleness.go), `memory-api create-user <username>
// [<password>]` creates an admin web user (createuser.go), `memory-api
// create-agents <set.json>` creates the accounts an application needs
// (createagents.go), and `memory-api --version` prints the version.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/activity"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apibase"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/cleanup"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/cron"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/dream"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/server"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/watchdog"
)

const (
	shutdownGrace   = 10 * time.Second
	backgroundDrain = 5 * time.Second
	poolCloseWait   = 5 * time.Second
)

const (
	// bodyTimeout is for the whole body of one request. nginx sends a body on
	// only when it has all of it, so it arrives in well under a second.
	bodyTimeout = 60 * time.Second
	// maxHeaderBytes is twice what nginx accepts by default (4 x 8 KB).
	maxHeaderBytes = 64 * 1024
)

// version is set at build time with -ldflags "-X main.version=...": the
// version for a server release (its tag without "server-v", release-server.yml),
// the commit for a per-commit build (build-artifacts in ci.yml, both in
// .github/workflows). A plain `go build` leaves "dev".
var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println(version)
		return
	}
	// The weekly staleness check is a root cron job, not part of the
	// server: it runs once and exits.
	if len(os.Args) > 1 && os.Args[1] == "staleness-check" {
		os.Exit(stalenessCheck(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "create-user" {
		os.Exit(createUserCommand(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "recount-usage" {
		os.Exit(recountUsageCommand(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "create-agents" {
		os.Exit(createAgentsCommand(os.Args[2:]))
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "memory-api:", err)
		os.Exit(1)
	}
}

func envOr(key, fallback string) string {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	return value
}

// newHTTPServer sets the limits on what one connection can hold.
//
// It has no WriteTimeout and no ReadTimeout on purpose. Both count from the
// start of the request, so a WriteTimeout would cut the /mcp streams and the
// answers that wait for a model. A ReadTimeout cancels the request's context
// when it passes, even after the whole body has been read. BodyTimeout bounds
// the reading of the body alone.
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           httpapi.BodyTimeout(bodyTimeout, handler),
		ReadHeaderTimeout: 30 * time.Second,
		// Longer than the 90 s after which Go clients, the salem engine's
		// among them, close an idle connection: a server that closes first
		// can lose a request the client is just sending.
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: maxHeaderBytes,
	}
}

func run() error {
	build := server.Build{Version: version, StartedAt: time.Now()}
	// First, so that the log names the build also when the start fails.
	fmt.Printf("Memory API version %s\n", build.Version)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// A bad *_API_BASE value stops the server here, with its name, instead
	// of failing every provider or embeddings call later.
	if err := apibase.Check(); err != nil {
		return err
	}
	if err := checkBaseURL(os.Getenv("BASE_URL")); err != nil {
		return err
	}

	pool, err := db.Open(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}

	store := config.NewStore()
	if err := store.Load(ctx, pool); err != nil {
		return fmt.Errorf("load config table: %w", err)
	}

	services := server.NewServices(pool, store, server.LogDir(), build)
	// Before the listener, so that no request is counted twice. A failed read
	// only gives addresses a new day.
	if err := services.Signups.Load(ctx, pool); err != nil {
		services.Log.Errorf("signup limits: read the last day: %v", err)
	}
	if err := services.NameChecks.Load(ctx, pool); err != nil {
		services.Log.Errorf("name check limits: read the last day: %v", err)
	}
	// At start and every hour, in the background: the addresses matter only
	// once an account has many wrong guesses, and a failed read must not stop
	// the server.
	go func() {
		for {
			db.Background(func(ctx context.Context) {
				if err := services.Logins.LoadKnown(ctx, pool); err != nil {
					services.Log.Errorf("login limits: read the known addresses: %v", err)
				}
			})
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()
	// Started after the config load and before the listener, as in Node.
	if err := services.Agents.StartErrorPing(ctx); err != nil {
		return err
	}
	// server.js starts the stale-vote scanner next.
	services.Discussions.StartStaleVoteScanner(ctx)

	// The Node server failed to start when its dream or cleanup scheduler
	// threw (a missing config key, a schedule with no time to run); so does
	// this. server.js starts the dream scheduler first.
	dreamTask, err := (&dream.Job{
		DB: pool, Conns: dream.Pool{Pool: pool}, Config: store, Log: services.Log,
		Notes: services.Notes, Agents: services.Agents, Trust: services.Admin,
	}).Start()
	if err != nil {
		pool.Close()
		return fmt.Errorf("dream scheduler: %w", err)
	}
	cleanupTask, err := (&cleanup.Job{DB: pool, Config: store, Log: services.Log}).Start()
	if err != nil {
		stopJobs(dreamTask)
		pool.Close()
		return fmt.Errorf("cleanup scheduler: %w", err)
	}

	// Loopback by default: nginx and the salem engine reach the server on
	// 127.0.0.1. The login rate limits trust the X-Forwarded-For hop nginx
	// appends, so a request that reached this port directly could forge its
	// client address.
	host := envOr("MEMORY_API_HOST", "127.0.0.1")
	port := envOr("PORT", "3100")
	srv := newHTTPServer(net.JoinHostPort(host, port), server.Handler(services))
	// Shutdown does not track hijacked connections, so the admin WebSocket
	// clients are dropped when it starts.
	srv.RegisterOnShutdown(services.Hub.Close)

	listener, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		stopJobs(dreamTask, cleanupTask)
		pool.Close()
		return err
	}
	// The bound port, not the setting: with PORT=0 the OS picks it, and this
	// line is the only place it shows.
	fmt.Printf("Memory API listening on %s:%d\n", host, listener.Addr().(*net.TCPAddr).Port)
	watchdog.Start(services.Log)
	// The admin WebSocket ping timer (events.js's setInterval).
	go services.Hub.Run(ctx)

	sweeper := &activity.Sweeper{DB: pool, Events: services.Events, Errorf: services.Log.Errorf}
	// Run drains its own sweeps once ctx ends; sweptClean says whether
	// they all returned.
	sweeperDone := make(chan struct{})
	sweptClean := true
	go func() {
		sweptClean = sweeper.Run(ctx, backgroundDrain)
		close(sweeperDone)
	}()

	// The re-embed pass fills chunk embeddings an ingest could not get
	// during a provider outage. Like the sweeper, it drains its own pass.
	reembedder := &memory.Reembedder{Service: services.Memory}
	reembedDone := make(chan struct{})
	reembedClean := true
	go func() {
		reembedClean = reembedder.Run(ctx, backgroundDrain)
		close(reembedDone)
	}()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Serve(listener)
	}()

	select {
	case err := <-serveErr:
		stopJobs(dreamTask, cleanupTask)
		pool.Close()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	// No new dream or cleanup runs or sweeps from here; the stale-activity
	// sweeper drains its sweeps in progress on its own (2*backgroundDrain at
	// most, from now). Stop taking requests
	// and let the running ones finish. Past the grace period the remaining
	// connections are closed, which cancels their requests' contexts and so
	// their queries. Then a running dream run and cleanup pass get
	// backgroundDrain to finish before their contexts are cancelled (each
	// decay note and each retention stage is one transaction, so a cancel
	// rolls back whole steps; a dream run stops at its next chunk, villager
	// or agent and keeps the cursors it advanced), and the background writes
	// are drained. pool.Close waits for
	// every borrowed connection, so it gets a deadline too; past it the
	// process exits anyway, and Postgres drops the connections when the
	// process is gone. Total time is bounded by shutdownGrace +
	// 4*backgroundDrain + poolCloseWait.
	for _, task := range []*cron.Task{dreamTask, cleanupTask} {
		if task != nil {
			task.Stop()
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	if err != nil {
		srv.Close()
	}
	if !stopJobs(dreamTask, cleanupTask) {
		fmt.Fprintln(os.Stderr, "memory-api: dream run or cleanup pass still running at shutdown")
	}
	<-sweeperDone
	if !sweptClean {
		fmt.Fprintln(os.Stderr, "memory-api: stale-activity sweep still running at shutdown")
	}
	<-reembedDone
	if !reembedClean {
		fmt.Fprintln(os.Stderr, "memory-api: re-embed pass still running at shutdown")
	}
	if !db.DrainBackground(backgroundDrain) {
		fmt.Fprintln(os.Stderr, "memory-api: background writes still running at shutdown")
	}
	closed := make(chan struct{})
	go func() {
		pool.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(poolCloseWait):
		fmt.Fprintln(os.Stderr, "memory-api: database pool did not close in time")
	}
	return err
}

// stopJobs stops the dream and cleanup schedules and drains the runs in
// progress, at the same time. It reports whether nothing was left running.
func stopJobs(tasks ...*cron.Task) bool {
	clean := make(chan bool, len(tasks))
	for _, task := range tasks {
		go func() {
			clean <- task == nil || task.Drain(backgroundDrain)
		}()
	}
	all := true
	for range tasks {
		all = <-clean && all
	}
	return all
}
