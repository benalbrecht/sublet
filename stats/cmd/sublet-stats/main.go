package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/stats/internal/ingest"
	"github.com/benalbrecht/sublet/stats/internal/store"
	"github.com/benalbrecht/sublet/stats/internal/ui"
)

var version = "dev"

func main() {
	var (
		listenAddr   = flag.String("listen", "127.0.0.1:9090", "HTTP listen address")
		dbPath       = flag.String("db", "/srv/sublet/telemetry/stats/stats.duckdb", "hot DuckDB database path")
		archiveDir   = flag.String("archive-dir", "/srv/sublet/telemetry/stats/archive", "Parquet archive directory")
		telemetryDir = flag.String("telemetry-dir", "/srv/sublet/telemetry", "Sublet telemetry root directory")
		cgroupDir    = flag.String("cgroup-dir", "", "rootless systemd app.slice cgroup v2 directory (auto-detected if empty)")
		runtimeUID   = flag.Int("runtime-uid", envInt("SUBLET_RUNTIME_UID", -1), "sublet-runtime UID for cgroup v2 discovery")
		pollInterval = flag.Duration("poll", 5*time.Second, "log tailer micro-batch interval")
		cgInterval   = flag.Duration("cgroup-poll", 15*time.Second, "cgroup v2 polling interval")
		hotRetention = flag.Duration("hot-retention", 48*time.Hour, "duration to keep rows in hot DuckDB before archiving to Parquet")
		archiveEvery = flag.Duration("archive-interval", 6*time.Hour, "how often to roll closed rows to Parquet")
		showVersion  = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()

	if *showVersion {
		_, _ = os.Stdout.WriteString("sublet-stats " + version + "\n")
		return
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	st, err := store.Open(*dbPath)
	if err != nil {
		slog.Error("open duckdb store", "db", *dbPath, "err", err)
		os.Exit(1)
	}
	defer func() {
		if err := st.Close(); err != nil {
			slog.Warn("close duckdb store", "err", err)
		}
	}()
	if *archiveDir != "" {
		st.SetArchiveDir(*archiveDir)
	}

	tailer, err := ingest.NewTailer(*telemetryDir, st)
	if err != nil {
		slog.Error("init tailer", "telemetry_dir", *telemetryDir, "err", err)
		os.Exit(1)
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

	// Perform an immediate initial ingest before opening the HTTP listener
	// so the very first dashboard request has populated data.
	if _, err := tailer.PollOnce(); err != nil {
		slog.Warn("initial log poll error", "err", err)
	}
	if rows := ingest.PollCgroups(resolvedCgroup, time.Now()); len(rows) > 0 {
		if err := st.AppendCgroupSamples(rows); err != nil {
			slog.Warn("initial cgroup append error", "err", err)
		}
	}

	uiSrv := ui.NewServer(st)
	httpSrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           uiSrv,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var wg sync.WaitGroup

	// 1. Tailer micro-batch loop.
	wg.Go(func() {
		ticker := time.NewTicker(*pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				changed, err := tailer.PollOnce()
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
				case <-ctx.Done():
					return
				case <-ticker.C:
					rows := ingest.PollCgroups(resolvedCgroup, time.Now())
					if len(rows) == 0 {
						continue
					}
					if err := st.AppendCgroupSamples(rows); err != nil {
						slog.Warn("cgroup append failed", "err", err)
						continue
					}
					uiSrv.Notify()
				}
			}
		})
	}

	// 3. Periodic Parquet archive loop.
	if *archiveDir != "" && *hotRetention > 0 && *archiveEvery > 0 {
		wg.Go(func() {
			ticker := time.NewTicker(*archiveEvery)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					cutoff := time.Now().UTC().Add(-*hotRetention)
					n, err := st.ArchiveBefore(*archiveDir, cutoff)
					if err != nil {
						slog.Warn("parquet archive failed", "err", err)
						continue
					}
					if n > 0 {
						slog.Info("archived rows to parquet", "rows", n, "cutoff", cutoff.Format(time.RFC3339))
					}
				}
			}
		})
	}

	// 4. Graceful HTTP shutdown watcher.
	wg.Go(func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			slog.Warn("http shutdown error", "err", err)
		}
	})

	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("http listen failed", "listen", *listenAddr, "err", err)
		stop()
		wg.Wait()
		os.Exit(1)
	}

	wg.Wait()
	slog.Info("sublet-stats stopped")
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
	// Fallback inside a minimal mount namespace without /etc/passwd:
	// look for a mounted /sys/fs/cgroup/user.slice/user-*.slice/user@*.service/app.slice.
	matches, _ := filepath.Glob("/sys/fs/cgroup/user.slice/user-*.slice/user@*.service/app.slice")
	if len(matches) == 1 {
		return matches[0]
	}
	return ""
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
