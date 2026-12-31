// Command logwren is a self-hosted log and trace server.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/netutil"

	"logwren/internal/api"
	"logwren/internal/assistant"
	"logwren/internal/auth"
	"logwren/internal/config"
	"logwren/internal/ingest"
	"logwren/internal/pipeline"
	"logwren/internal/store"
	"logwren/internal/web"
)

const (
	// maxConnections bounds the memory that clients can use without logging in.
	maxConnections = 4096

	// A client that sends a body very slowly occupies a connection. Handlers can
	// allow more time after they have checked who it is.
	bodyTimeout = 5 * time.Second

	// Above this, Go collects garbage more often. DuckDB has a limit of its own.
	goMemoryLimit = 1 << 30
)

func main() {
	cfg, err := config.FromEnv()
	if err == nil {
		err = command(cfg, os.Args[1:])
	}
	if err != nil {
		slog.Error("logwren stopped", "error", err)
		os.Exit(1)
	}
}

func command(cfg config.Config, args []string) error {
	name := ""
	if len(args) == 3 && args[0] == "user" && args[1] != "list" {
		args, name = args[:2], args[2]
	}
	switch strings.Join(args, " ") {
	case "":
		return run(cfg)
	case "healthcheck":
		return healthcheck(cfg.Addr)
	case "credentials":
		return printCredentials(cfg)
	case "credentials reset":
		if err := auth.Reset(cfg.DataDir); err != nil {
			return err
		}
		fmt.Println("Created a new password and ingest key. Restart the server to use them.")
		return printCredentials(cfg)
	case "user list":
		return listUsers(cfg.DataDir)
	case "user add":
		password, err := auth.AddUser(cfg.DataDir, name)
		if err != nil {
			return err
		}
		fmt.Printf("Password of %s: %s\nIt is not shown again.\n", name, password)
		return nil
	case "user remove":
		return auth.RemoveUser(cfg.DataDir, name)
	default:
		return errors.New("usage: logwren [healthcheck | credentials | credentials reset | user list | user add NAME | user remove NAME]")
	}
}

func run(cfg config.Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(goMemoryLimit)
	}
	if warning := checkMemory(cfg.MemoryLimitMB); warning != "" {
		slog.Warn(warning)
	}

	creds, created, err := auth.LoadOrCreate(cfg.DataDir, cfg.Credentials)
	if err != nil {
		return err
	}
	if created {
		slog.Info("created a password and an ingest key, run \"logwren credentials\" to see them")
	}

	guard, err := auth.New(creds, cfg.DataDir, fromProxy(cfg))
	if err != nil {
		return err
	}

	db, err := store.Open(ctx, store.Options{
		Dir:           cfg.DataDir,
		MaxBytes:      cfg.MaxStorageBytes,
		Retention:     cfg.Retention,
		MemoryLimitMB: cfg.MemoryLimitMB,
	})
	if err != nil {
		return err
	}

	var listeners []net.Listener
	for _, addr := range []string{cfg.Addr, cfg.ProxyAddr} {
		if addr == "" {
			continue
		}
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			return errors.Join(err, db.Close())
		}
		// Each has its own limit, so that too many clients of the proxy do not
		// lock out those who connect directly.
		listeners = append(listeners, netutil.LimitListener(listener, maxConnections))
	}

	pipe := pipeline.New(db, pipeline.Options{
		FlushInterval:   cfg.FlushInterval,
		DebugSampleRate: cfg.DebugSampleRate,
		MaxChunkBytes:   cfg.MaxStorageBytes / 64,
	})
	server := &http.Server{
		Handler:           routes(cfg, guard, db, pipe),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
	}

	// The writer has its own context: it must outlive the HTTP server so that
	// it can flush what the last requests queued.
	writerCtx, stopWriter := context.WithCancel(context.Background())
	defer stopWriter()
	writerDone := make(chan error, 1)
	go func() { writerDone <- pipe.Run(writerCtx) }()

	serverDone := make(chan error, len(listeners))
	for _, listener := range listeners {
		go func() { serverDone <- server.Serve(listener) }()
	}
	slog.Info("logwren listening", "addr", cfg.Addr, "data_dir", cfg.DataDir,
		"max_storage_mb", cfg.MaxStorageBytes>>20, "retention", cfg.Retention.String(),
		"debug_sample_rate", cfg.DebugSampleRate)

	select {
	case <-ctx.Done():
		slog.Info("shutting down")
	case err = <-serverDone:
		err = fmt.Errorf("http server: %w", err)
	case err = <-writerDone:
		// Exit so that a supervisor can restart us and reopen the database.
		return errors.Join(fmt.Errorf("database writer: %w", err), db.Close())
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if serr := server.Shutdown(shutdownCtx); serr != nil {
		slog.Warn("some requests did not finish", "error", serr)
	}
	stopWriter()
	return errors.Join(err, <-writerDone, db.Close())
}

func routes(cfg config.Config, guard *auth.Auth, db *store.Store, pipe *pipeline.Pipeline) http.Handler {
	dashboard := api.New(db, api.Options{
		Counters:        pipe.Counters,
		Assistant:       newAssistant(cfg, db),
		Retention:       cfg.Retention,
		DebugSampleRate: cfg.DebugSampleRate,
	})
	readRoutes, writeRoutes := http.NewServeMux(), http.NewServeMux()
	dashboard.Register(readRoutes)
	ingest.NewHandler(pipe, cfg.Retention).Register(writeRoutes)

	mux := http.NewServeMux()
	// Everything under /v1/ needs a login, unless it is listed here.
	mux.Handle("/v1/", guard.RequireUser(readRoutes))
	mux.Handle("POST /v1/logs", guard.RequireIngestKey(writeRoutes))
	mux.Handle("POST /v1/traces", guard.RequireIngestKey(writeRoutes))
	// Many SDKs send metrics unless they are told not to. Status 501 makes them
	// say why in their log.
	mux.Handle("POST /v1/metrics", guard.RequireIngestKey(http.HandlerFunc(noMetrics)))
	guard.Register(mux)
	mux.HandleFunc("GET /healthz", dashboard.Health)
	mux.Handle("/", web.Handler())

	// Refuse requests that other websites make through a visitor's browser.
	return web.SecurityHeaders(limitBodyTime(http.NewCrossOriginProtection().Handler(mux)))
}

// fromProxy returns a function that says whether a request comes from a reverse
// proxy, whose headers can be trusted.
func fromProxy(cfg config.Config) func(*http.Request) bool {
	_, proxyPort, _ := net.SplitHostPort(cfg.ProxyAddr) // listening fails if it is invalid
	return func(r *http.Request) bool {
		if cfg.TrustProxy {
			return true
		}
		local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
		if !ok || proxyPort == "" {
			return false
		}
		_, port, err := net.SplitHostPort(local.String())
		return err == nil && port == proxyPort
	}
}

func noMetrics(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "metrics are not supported, set OTEL_METRICS_EXPORTER=none", http.StatusNotImplemented)
}

func limitBodyTime(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 {
			if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyTimeout)); err != nil {
				slog.Debug("set read deadline", "error", err)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// newAssistant returns nil if no provider is configured.
func newAssistant(cfg config.Config, db *store.Store) *assistant.Assistant {
	var provider assistant.Provider
	switch cfg.AI.Provider {
	case config.ProviderAnthropic:
		provider = assistant.NewAnthropic(cfg.AI.APIKey, cfg.AI.Model)
	case config.ProviderOpenAI:
		provider = assistant.NewOpenAI(cfg.AI.APIKey, cfg.AI.Model, cfg.AI.BaseURL)
	default:
		return nil
	}
	slog.Info("assistant enabled", "provider", provider.Name(), "model", provider.Model())
	return assistant.New(db, provider, cfg.DebugSampleRate)
}

func printCredentials(cfg config.Config) error {
	creds, err := auth.Load(cfg.DataDir, cfg.Credentials)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("start the server once to create credentials: %w", err)
	}
	if err != nil {
		return err
	}
	fmt.Printf("Admin password: %s\nIngest key:     %s\n", creds.Password, creds.IngestKey)
	return nil
}

func listUsers(dir string) error {
	users, err := auth.LoadUsers(dir)
	if err != nil {
		return err
	}
	fmt.Println(auth.Admin)
	for _, name := range slices.Sorted(maps.Keys(users)) {
		fmt.Println(name)
	}
	return nil
}

// healthcheck lets the container test itself: the image has no shell or curl.
func healthcheck(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("parse address %q: %w", addr, err)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	res, err := client.Get("http://" + net.JoinHostPort("127.0.0.1", port) + "/healthz")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("unhealthy: %s", res.Status)
	}
	return nil
}
