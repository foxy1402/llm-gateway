package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"llm-gateway/internal/config"
	"llm-gateway/internal/middleware"
	"llm-gateway/internal/proxy"
	"llm-gateway/internal/registry"
	"llm-gateway/internal/store"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "gateway:", err)
		os.Exit(1)
	}
}

func run() error {
	env, err := config.LoadEnv()
	if err != nil {
		return err
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.Level(env.SlogLevel())})))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := store.Open(ctx, env.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()

	reg := registry.New()
	if err := reg.Reload(st); err != nil {
		return fmt.Errorf("load registry: %w", err)
	}
	px := proxy.New(reg, st, env.RequestTimeout)
	if len(env.ModelAliases) > 0 {
		px.SetModelAliases(env.ModelAliases)
		slog.Info("model aliases installed", "count", len(env.ModelAliases))
	}
	px.SetMaxBodyBytes(int64(env.MaxRequestBodyMB) << 20)
	px.SetMaxAccountsPerProviderCap(env.MaxAccountAttemptsPerProvider)
	px.SetMinCompletionTokens(env.MinCompletionTokens)
	if env.RequestBudget > 0 {
		px.SetRequestBudget(env.RequestBudget)
	}
	if env.StreamStallTimeout > 0 {
		px.SetStreamStallTimeout(env.StreamStallTimeout)
	}
	if env.AttemptBackoffSet {
		px.SetAttemptBackoff(env.AttemptBackoffBase)
	}

	a := &app{env: env, store: st, reg: reg, px: px}

	// Nightly log pruning: respects the log.retention_days setting (default 30).
	// stopPrune waits for any in-flight prune to finish, so shutdown never closes
	// the store underneath a mid-batch DELETE / wal_checkpoint.
	stopPrune := startLogPruner(st)

	mux := http.NewServeMux()

	registerRoutes(mux, a)

	// Logger OUTSIDE Recover: a recovered panic then goes through the
	// status-tracking writer, so the logger records the 500 Recover writes
	// instead of a statusless 0, and Recover can tell (via the recorded status)
	// whether headers were already committed mid-stream.
	handler := middleware.Logger(middleware.Recover(mux))

	srv := &http.Server{
		Addr:              env.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// Bound idle keep-alive connections so a client that opens sockets and goes
		// away doesn't hold them indefinitely. Deliberately NO WriteTimeout: it is
		// absolute per response and would kill long SSE generations mid-stream (the
		// per-chunk stall detector in stream.go is the right watchdog there). Also no
		// ReadTimeout, because a legitimate 25 MiB vision upload on a slow link would
		// trip it; ReadHeaderTimeout covers the slowloris case.
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", env.Listen)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		slog.Info("shutdown signal", "signal", sig.String())
	case err := <-errCh:
		return err
	}

	stopPrune()

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	shutdownErr := srv.Shutdown(shutdownCtx)
	if shutdownErr != nil {
		// Graceful drain hit the 10s deadline, so handlers are STILL running — a
		// long SSE stream is the normal cause. Shutdown does not touch those
		// connections, so without Close they would keep serving while we tear the
		// store down underneath them. Force them shut so WaitLogs below actually
		// waits for a bounded set of writes instead of racing new ones.
		slog.Warn("graceful shutdown deadline exceeded, forcing connections closed", "err", shutdownErr)
		_ = srv.Close()
	}
	// p.log fires its SQLite writes fire-and-forget — drain them so the final
	// requests' logs actually land before the process exits. CloseLogs (not
	// WaitLogs) first marks the log pipeline closed and THEN waits: a handler
	// that outlived even srv.Close (long SSE stream, hung upstream) could
	// otherwise call p.log after WaitLogs returns and race the WaitGroup. Once
	// closed, those late writes are dropped instead of racing.
	px.CloseLogs()
	return shutdownErr
}

// startLogPruner ticks hourly and prunes request logs older than the retention
// setting (default 30 days). The returned stop function signals the goroutine to
// exit AND blocks until it has, so a caller can safely Close the store right
// after: without the wait, a prune mid-PRAGMA wal_checkpoint(TRUNCATE) could race
// store teardown.
func startLogPruner(st *store.Store) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		// A panic on this background goroutine would take the whole gateway down
		// with it — and log retention is the least important thing running. Contain
		// it: the ticker dies, request serving does not.
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("log pruner panicked, retention disabled until restart",
					"panic", fmt.Sprint(rec), "stack", string(debug.Stack()))
			}
		}()
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		prune := func() {
			daysStr, err := st.GetSetting("log.retention_days")
			days := 30
			if err == nil && daysStr != "" {
				if n, err := parsePositiveInt(daysStr); err == nil {
					days = n
				}
			}
			if removed, err := st.PruneLogs(days); err != nil {
				slog.Warn("log prune failed", "err", err)
			} else if removed > 0 {
				slog.Info("pruned old request logs", "removed", removed, "retention_days", days)
			}
		}
		prune() // initial pass
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				prune()
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

func parsePositiveInt(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 1 {
		return 0, fmt.Errorf("not a positive int: %q", s)
	}
	return n, nil
}
