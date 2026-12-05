package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strconv"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"
)

const metaKeyFlushed2m = "flushed_2m_through"

func (s *Store) appendPersistedRollupsLocked(rows []persistedRollupRow) error {
	if len(rows) == 0 {
		return nil
	}
	app, err := duckdb.NewAppenderFromConn(s.writeConn, "", "http_rollups")
	if err != nil {
		return fmt.Errorf("new http_rollups appender: %w", err)
	}
	for _, r := range rows {
		if err := app.AppendRow(
			r.tier, r.bucketTS.UTC(), r.app, r.uaClass,
			r.requests, r.error5xx, r.hist, r.visitors, r.lastSlot,
		); err != nil {
			_ = app.Close()
			return fmt.Errorf("append http_rollup: %w", err)
		}
	}
	if err := app.Close(); err != nil {
		return fmt.Errorf("close http_rollups appender: %w", err)
	}
	return nil
}

func upsertRollupMetaOnConn(ctx context.Context, execer driver.ExecerContext, flushed2m int64) error {
	if flushed2m <= 0 {
		return nil
	}
	if _, err := execer.ExecContext(
		ctx,
		`INSERT OR REPLACE INTO rollup_meta (key, val) VALUES (?, ?)`,
		[]driver.NamedValue{
			{Ordinal: 1, Value: metaKeyFlushed2m},
			{Ordinal: 2, Value: strconv.FormatInt(flushed2m, 10)},
		},
	); err != nil {
		return fmt.Errorf("upsert rollup_meta %s: %w", metaKeyFlushed2m, err)
	}
	return nil
}

// hydrateRollupCache populates the in-memory rolling cache on Store.Open using persisted
// http_rollups rows plus only the open <2m tail of raw http_requests.
func (s *Store) hydrateRollupCache(ctx context.Context) error {
	cache := newRollupCache()

	flushed2m, err := s.loadRollupWatermark(ctx)
	if err != nil {
		return err
	}
	cache.flushed2mThrough = flushed2m

	if err := s.loadPersistedHTTPRollups(ctx, cache); err != nil {
		return err
	}

	if flushed2m > 0 {
		if err := s.replayOpenHTTPTail(ctx, cache, time.Unix(flushed2m, 0).UTC()); err != nil {
			return err
		}
	}

	if err := s.hydrateDeploys(ctx, cache); err != nil {
		return err
	}
	if err := s.hydrateAppEvents(ctx, cache); err != nil {
		return err
	}
	if err := s.hydrateCgroups(ctx, cache); err != nil {
		return err
	}
	if err := s.hydrateO11yCounts(ctx, cache); err != nil {
		return err
	}
	cache.evictExpiredLocked()

	s.cacheMu.Lock()
	s.cache = cache
	s.cacheMu.Unlock()
	return nil
}

func (s *Store) loadRollupWatermark(ctx context.Context) (int64, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT val FROM rollup_meta WHERE key = ?`, metaKeyFlushed2m).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("query rollup_meta: %w", err)
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse rollup_meta %s: %w", metaKeyFlushed2m, err)
	}
	return n, nil
}

func (s *Store) loadPersistedHTTPRollups(ctx context.Context, cache *rollupCache) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tier, bucket_ts, app, ua_class, requests, error_5xx, latency_hist, visitors_hll, last_slot
		FROM http_rollups
		ORDER BY bucket_ts ASC`)
	if err != nil {
		return fmt.Errorf("load http_rollups: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var r persistedRollupRow
		if err := rows.Scan(
			&r.tier, &r.bucketTS, &r.app, &r.uaClass,
			&r.requests, &r.error5xx, &r.hist, &r.visitors, &r.lastSlot,
		); err != nil {
			return fmt.Errorf("scan http_rollups: %w", err)
		}
		cache.mergePersistedRow(r)
	}
	return rows.Err()
}

func (s *Store) replayOpenHTTPTail(ctx context.Context, cache *rollupCache, since time.Time) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ts, app, slot, status, duration_ms, path, ua_class, visitor_hash
		FROM http_requests
		WHERE ts >= ?
		ORDER BY ts ASC`, since)
	if err != nil {
		return fmt.Errorf("replay open http tail: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var r HTTPRequestRow
		if err := rows.Scan(&r.Timestamp, &r.App, &r.Slot, &r.Status, &r.DurationMS, &r.Path, &r.UAClass, &r.VisitorHash); err != nil {
			return fmt.Errorf("scan http tail: %w", err)
		}
		cache.addHTTPRequest(r)
		k := rollupKey{app: r.App, uaClass: normalizeUAClass(r.UAClass)}
		b2m := floorDiv(r.Timestamp.UTC().Unix(), step2mSecs) * step2mSecs
		addToOpenMap(cache.open2m, b2m, k, r)
	}
	return rows.Err()
}

func (s *Store) hydrateDeploys(ctx context.Context, cache *rollupCache) error {
	recentRows, err := s.db.QueryContext(ctx, `
		SELECT ts, event, app, image, git_sha, strategy, slot_from, slot_to, result, error_stage, duration_ms, healthcheck_ms, drain_ms
		FROM deploys ORDER BY ts DESC LIMIT 64`)
	if err != nil {
		return fmt.Errorf("hydrate recent deploys: %w", err)
	}
	defer recentRows.Close()

	var maxTS time.Time
	for recentRows.Next() {
		var d DeployRow
		if err := recentRows.Scan(
			&d.Timestamp, &d.Event, &d.App, &d.Image, &d.GitSHA, &d.Strategy,
			&d.SlotFrom, &d.SlotTo, &d.Result, &d.ErrorStage,
			&d.DurationMS, &d.HealthcheckMS, &d.DrainMS,
		); err != nil {
			return fmt.Errorf("scan recent deploy: %w", err)
		}
		cache.addKnownApp(d.App)
		cache.recentDeploys = insertRecentDeploy(cache.recentDeploys, d)
		if d.App != "" {
			cache.recentDeploysApp[d.App] = insertRecentDeploy(cache.recentDeploysApp[d.App], d)
		}
		if d.Timestamp.After(maxTS) {
			maxTS = d.Timestamp
		}
	}
	if err := recentRows.Err(); err != nil {
		return err
	}
	if maxTS.IsZero() {
		return nil
	}

	cutoff := maxTS.UTC().Add(-7*24*time.Hour - 20*time.Minute)
	mRows, err := s.db.QueryContext(ctx, `
		SELECT
			floor(epoch(ts) / 600)::BIGINT * 600 AS b,
			app,
			count(*),
			coalesce(sum(CASE WHEN result IN ('failed', 'error') THEN 1 ELSE 0 END), 0),
			coalesce(sum(CASE WHEN result NOT IN ('ok', '', 'failed', 'error') THEN 1 ELSE 0 END), 0),
			max(ts),
			arg_max(git_sha, ts),
			arg_max(slot_from, ts),
			arg_max(slot_to, ts),
			arg_max(result, ts)
		FROM deploys
		WHERE ts >= ?
		GROUP BY 1, 2`, cutoff)
	if err != nil {
		return fmt.Errorf("hydrate deploy markers: %w", err)
	}
	defer mRows.Close()

	for mRows.Next() {
		var bSec int64
		var app string
		var cell deployBucketCell
		if err := mRows.Scan(
			&bSec, &app, &cell.count, &cell.failedCount, &cell.warnCount,
			&cell.latestTS, &cell.gitSHA, &cell.slotFrom, &cell.slotTo, &cell.result,
		); err != nil {
			return fmt.Errorf("scan deploy marker: %w", err)
		}
		cell.app = app
		cell.latestTS = cell.latestTS.UTC()
		cache.observeTS(cell.latestTS)
		cache.addKnownApp(app)
		slot, ok := cache.deploySlots[bSec]
		if !ok {
			slot = make(map[string]*deployBucketCell)
			cache.deploySlots[bSec] = slot
		}
		slot[app] = &cell
	}
	return mRows.Err()
}

func (s *Store) hydrateAppEvents(ctx context.Context, cache *rollupCache) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ts, app, role, stream, event, level, message, attrs
		FROM app_events ORDER BY ts DESC LIMIT 200`)
	if err != nil {
		return fmt.Errorf("hydrate app_events: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ev AppEventRow
		if err := rows.Scan(&ev.Timestamp, &ev.App, &ev.Role, &ev.Stream, &ev.Event, &ev.Level, &ev.Message, &ev.Attrs); err != nil {
			return fmt.Errorf("scan app_event: %w", err)
		}
		cache.addAppEvent(ev)
	}
	return rows.Err()
}

func (s *Store) hydrateCgroups(ctx context.Context, cache *rollupCache) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT app, service, max(ts), arg_max(memory_bytes, ts), max(oom_kills)
		FROM cgroup_samples
		GROUP BY app, service`)
	if err != nil {
		return fmt.Errorf("hydrate cgroups: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var app, svc string
		var ts time.Time
		var mem, oom int64
		if err := rows.Scan(&app, &svc, &ts, &mem, &oom); err != nil {
			return fmt.Errorf("scan cgroup hydrate: %w", err)
		}
		cache.addCgroupSample(CgroupSampleRow{
			Timestamp:   ts,
			App:         app,
			Service:     svc,
			MemoryBytes: mem,
			OOMKills:    oom,
		})
	}
	return rows.Err()
}

func (s *Store) hydrateO11yCounts(ctx context.Context, cache *rollupCache) error {
	if err := s.hydrateO11yTable(ctx, cache, "otlp_spans", true); err != nil {
		return err
	}
	return s.hydrateO11yTable(ctx, cache, "app_metrics", false)
}

func (s *Store) hydrateO11yTable(ctx context.Context, cache *rollupCache, tbl string, isSpans bool) error {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT floor(epoch(ts) / 600)::BIGINT * 600 AS b, app, count(*)
		FROM %s
		GROUP BY 1, 2`, tbl))
	if err != nil {
		return fmt.Errorf("hydrate %s: %w", tbl, err)
	}
	defer rows.Close()

	for rows.Next() {
		var bSec, cnt int64
		var app string
		if err := rows.Scan(&bSec, &app, &cnt); err != nil {
			return fmt.Errorf("scan %s: %w", tbl, err)
		}
		ts := time.Unix(bSec, 0).UTC()
		if isSpans {
			cache.addO11yCount(ts, app, cnt, 0)
		} else {
			cache.addO11yCount(ts, app, 0, cnt)
		}
	}
	return rows.Err()
}

// compactAndPruneRollupsLocked rolls closed 2m rows older than 48h (aligned to a 4h boundary)
// into 4h rows in one transaction before deleting those 2m rows, and prunes 4h rows older than 14d.
// Caller must hold s.mu.Lock.
func (s *Store) compactAndPruneRollupsLocked(ctx context.Context, now time.Time) {
	cutoff2mSec := floorDiv(now.UTC().Add(-48*time.Hour).Unix(), step4hSecs) * step4hSecs
	cutoff2m := time.Unix(cutoff2mSec, 0).UTC()
	cutoff4h := now.UTC().Add(-14 * 24 * time.Hour)

	compacted, err := s.readCompacted4hRowsLocked(ctx, cutoff2m)
	if err == nil && len(compacted) > 0 {
		if tx, txErr := s.db.BeginTx(ctx, nil); txErr == nil {
			ok := true
			for _, r := range compacted {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO http_rollups (tier, bucket_ts, app, ua_class, requests, error_5xx, latency_hist, visitors_hll, last_slot)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					r.tier, r.bucketTS.UTC(), r.app, r.uaClass,
					r.requests, r.error5xx, r.hist, r.visitors, r.lastSlot,
				); err != nil {
					ok = false
					break
				}
			}
			if ok {
				if _, err := tx.ExecContext(ctx, `DELETE FROM http_rollups WHERE tier = '2m' AND bucket_ts < ?`, cutoff2m); err != nil {
					ok = false
				}
			}
			if ok {
				_ = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
		}
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM http_rollups WHERE tier = '4h' AND bucket_ts < ?`, cutoff4h)
}

func (s *Store) readCompacted4hRowsLocked(ctx context.Context, cutoff2m time.Time) ([]persistedRollupRow, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT bucket_ts, app, ua_class, requests, error_5xx, latency_hist, visitors_hll, last_slot
		FROM http_rollups
		WHERE tier = '2m' AND bucket_ts < ?`, cutoff2m)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	grouped := make(map[int64]map[rollupKey]*httpRollupCell)
	for rows.Next() {
		var (
			ts          time.Time
			app, ua     string
			reqs, e5xx  int64
			hBlob, vBlb []byte
			lastSlot    string
		)
		if err := rows.Scan(&ts, &app, &ua, &reqs, &e5xx, &hBlob, &vBlb, &lastSlot); err != nil {
			return nil, err
		}
		b4h := floorDiv(ts.UTC().Unix(), step4hSecs) * step4hSecs
		k := rollupKey{app: app, uaClass: normalizeUAClass(ua)}
		slot, ok := grouped[b4h]
		if !ok {
			slot = make(map[rollupKey]*httpRollupCell)
			grouped[b4h] = slot
		}
		dst, ok := slot[k]
		if !ok {
			dst = &httpRollupCell{}
			slot[k] = dst
		}
		src := &httpRollupCell{requests: reqs, error5xx: e5xx, latestTS: ts.UTC(), lastSlot: lastSlot}
		_ = src.hist.UnmarshalBinary(hBlob)
		_ = src.visitors.UnmarshalBinary(vBlb)
		dst.merge(src)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return appendMapAsPersisted(nil, tierName4h, grouped), nil
}

// verifyArchivedDays fails closed if any archived_days Parquet file intersecting [since, until]
// is missing from disk (preserves the fail-closed contract without scanning Parquet data).
func (s *Store) verifyArchivedDays(ctx context.Context, since, until time.Time) error {
	s.mu.RLock()
	archiveDir := s.archiveDir
	if archiveDir == "" {
		s.mu.RUnlock()
		return nil
	}
	_, err := s.tableSource(ctx, "http_requests", since, until)
	s.mu.RUnlock()
	return err
}
