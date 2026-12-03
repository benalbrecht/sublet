package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/stats/internal/ingest"
	"github.com/benalbrecht/sublet/stats/internal/o11y"
	"github.com/benalbrecht/sublet/stats/internal/store"
	"github.com/benalbrecht/sublet/stats/internal/ui"
)

var version = "dev"

func main() {
	os.Exit(runMain())
}

func runMain() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		slog.Error("sublet-stats failed", "err", err)
		return 1
	}
	return 0
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("sublet-stats", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		listenAddr       = fs.String("listen", "127.0.0.1:9090", "HTTP listen address")
		dbPath           = fs.String("db", "/var/lib/sublet/telemetry/stats/stats.duckdb", "hot DuckDB database path")
		archiveDir       = fs.String("archive-dir", "/var/lib/sublet/telemetry/stats/archive", "Parquet archive directory")
		telemetryDir     = fs.String("telemetry-dir", "/var/lib/sublet/telemetry", "Sublet telemetry root directory")
		cgroupDir        = fs.String("cgroup-dir", "", "rootless systemd app.slice cgroup v2 directory (auto-detected if empty)")
		runtimeUID       = fs.Int("runtime-uid", envInt("SUBLET_RUNTIME_UID", -1), "sublet-runtime UID for cgroup v2 discovery")
		pollInterval     = fs.Duration("poll", 5*time.Second, "log tailer micro-batch interval")
		cgInterval       = fs.Duration("cgroup-poll", 15*time.Second, "cgroup v2 polling interval")
		hotRetention     = fs.Duration("hot-retention", 48*time.Hour, "duration to keep rows in hot DuckDB before archiving to Parquet")
		archiveRetention = fs.Duration("archive-retention", 90*24*time.Hour, "duration to retain archived Parquet day files (0 disables pruning)")
		archiveEvery     = fs.Duration("archive-interval", 6*time.Hour, "how often to roll closed UTC days to Parquet")
		o11ySock         = fs.String("o11y-sock", "", "optional O11y UDS collector socket path (e.g. /run/sublet-o11y/otlp.sock)")
		uidMapPath       = fs.String("uidmap", o11y.DefaultUIDMapPath, "Sublet app UID slice map for SO_PEERCRED verification")
		showVersion      = fs.Bool("version", false, "print version and exit")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *showVersion {
		_, err := fmt.Fprintf(stdout, "sublet-stats %s\n", version)
		return err
	}
	if *pollInterval <= 0 {
		return fmt.Errorf("--poll must be positive, got %s", *pollInterval)
	}
	if *cgInterval <= 0 {
		return fmt.Errorf("--cgroup-poll must be positive, got %s", *cgInterval)
	}
	if !isLoopbackListenAddr(*listenAddr) {
		return fmt.Errorf("--listen %q must be a loopback address (e.g. 127.0.0.1:9090 or [::1]:9090); sublet-stats has no built-in authentication", *listenAddr)
	}

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	initCtx, initCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer initCancel()

	st, err := store.Open(initCtx, *dbPath)
	if err != nil {
		return fmt.Errorf("open duckdb store %q: %w", *dbPath, err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			slog.Warn("close duckdb store", "err", err)
		}
	}()
	if *archiveDir != "" {
		st.SetArchiveDir(*archiveDir)
	}

	tailer, err := ingest.NewTailer(initCtx, *telemetryDir, st)
	if err != nil {
		return fmt.Errorf("init tailer %q: %w", *telemetryDir, err)
	}

	resolvedCgroup := resolveCgroupDir(*cgroupDir, *runtimeUID)
	slog.Info("starting sublet-stats",
		"version", version,
		"listen", *listenAddr,
		"db", *dbPath,
		"archive_dir", *archiveDir,
		"telemetry_dir", *telemetryDir,
		"cgroup_dir", resolvedCgroup,
	)

	// Immediate initial ingest + archive sweep before opening the HTTP listener.
	if _, err := tailer.PollOnce(ctx); err != nil {
		slog.Warn("initial log poll error", "err", err)
	}
	if resolvedCgroup != "" {
		if rows := ingest.PollCgroups(resolvedCgroup, time.Now()); len(rows) > 0 {
			if err := st.IngestBatch(ctx, store.IngestBatch{CgroupSamples: rows}); err != nil {
				slog.Warn("initial cgroup append error", "err", err)
			}
		}
	}
	runArchivePass := func(passCtx context.Context) {
		if *archiveDir == "" || *hotRetention <= 0 {
			return
		}
		now := time.Now().UTC()
		cutoff := now.Add(-*hotRetention)
		if n, err := st.ArchiveBefore(passCtx, *archiveDir, cutoff); err != nil {
			slog.Warn("parquet archive failed", "err", err)
		} else if n > 0 {
			slog.Info("archived rows to parquet", "rows", n, "cutoff", cutoff.Format(time.RFC3339))
		}
		if *archiveRetention > 0 {
			if pruned, err := st.PruneArchiveBefore(passCtx, *archiveDir, now.Add(-*archiveRetention)); err != nil {
				slog.Warn("parquet prune failed", "err", err)
			} else if pruned > 0 {
				slog.Info("pruned expired parquet day files", "files", pruned)
			}
		}
	}
	runArchivePass(ctx)

	uiSrv := ui.NewServer(st)
	httpSrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           uiSrv,
		ReadHeaderTimeout: 5 * time.Second,
	}

	loopCtx, cancelLoops := context.WithCancel(ctx)
	defer cancelLoops()

	var wg sync.WaitGroup

	// 1. Tailer micro-batch loop.
	wg.Go(func() {
		ticker := time.NewTicker(*pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				changed, err := tailer.PollOnce(loopCtx)
				if err != nil {
					slog.Warn("tailer poll failed", "err", err)
					continue
				}
				if changed {
					uiSrv.Notify()
				}
			}
		}
	})

	// 2. Cgroup v2 resource poller loop.
	if resolvedCgroup != "" {
		wg.Go(func() {
			ticker := time.NewTicker(*cgInterval)
			defer ticker.Stop()
			for {
				select {
				case <-loopCtx.Done():
					return
				case <-ticker.C:
					rows := ingest.PollCgroups(resolvedCgroup, time.Now())
					if len(rows) == 0 {
						continue
					}
					if err := st.IngestBatch(loopCtx, store.IngestBatch{CgroupSamples: rows}); err != nil {
						slog.Warn("cgroup append failed", "err", err)
						continue
					}
					uiSrv.Notify()
				}
			}
		})
	}

	// 3. Periodic Parquet archive + retention loop.
	if *archiveDir != "" && *hotRetention > 0 && *archiveEvery > 0 {
		wg.Go(func() {
			ticker := time.NewTicker(*archiveEvery)
			defer ticker.Stop()
			for {
				select {
				case <-loopCtx.Done():
					return
				case <-ticker.C:
					runArchivePass(loopCtx)
				}
			}
		})
	}

	// 3b. Optional UDS O11y collector (SO_PEERCRED -> uidmap.json -> DuckDB).
	if *o11ySock != "" {
		o11ySrv := o11y.NewServer(o11y.ServerConfig{
			SocketPath: *o11ySock,
			UIDMapPath: *uidMapPath,
			Store:      st,
		})
		wg.Go(func() {
			if err := o11ySrv.Run(loopCtx); err != nil {
				slog.Warn("o11y UDS collector exited with error", "sock", *o11ySock, "err", err)
			}
		})
	}

	// 4. Graceful HTTP shutdown watcher.
	wg.Go(func() {
		<-loopCtx.Done()
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(loopCtx), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			slog.Warn("http shutdown error", "err", err)
		}
	})

	listenErr := httpSrv.ListenAndServe()
	cancelLoops()
	wg.Wait()
	if listenErr != nil && !errors.Is(listenErr, http.ErrServerClosed) {
		return fmt.Errorf("http listen %q: %w", *listenAddr, listenErr)
	}
	slog.Info("sublet-stats stopped")
	return nil
}

func resolveCgroupDir(explicit string, runtimeUID int) string {
	if explicit != "" {
		return explicit
	}
	if runtimeUID >= 0 {
		return ingest.RootlessCgroupSlicePath(runtimeUID)
	}
	if u, err := user.Lookup("sublet-runtime"); err == nil {
		if uid, err := strconv.Atoi(u.Uid); err == nil {
			return ingest.RootlessCgroupSlicePath(uid)
		}
	}
	matches, _ := filepath.Glob("/sys/fs/cgroup/user.slice/user-*.slice/user@*.service/app.slice")
	if len(matches) == 1 {
		return matches[0]
	}
	return ""
}

func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func envInt(key string, fallback int) int {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}
