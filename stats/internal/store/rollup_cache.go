package store

import (
	"cmp"
	"slices"
	"time"
)

const (
	tierName2m  = "2m"
	tierName10m = "10m"
	tierName30m = "30m"
	tierName4h  = "4h"

	step2mSecs  = 120
	step10mSecs = 600
	step30mSecs = 1800
	step4hSecs  = 14400
	step1hSecs  = 3600

	keep2mSecs  = 3600 + 2*step2mSecs       // 1h + 4m margin
	keep10mSecs = 6*3600 + 2*step10mSecs    // 6h + 20m margin
	keep30mSecs = 24*3600 + 2*step30mSecs   // 24h + 1h margin
	keep4hSecs  = 7*24*3600 + 2*step4hSecs  // 7d + 8h margin
	keepPathSec = 24*3600 + 2*step1hSecs    // 24h + 2h margin
	keepDepSec  = 7*24*3600 + 2*step10mSecs // 7d + 20m margin
	maxPathsKey = 16                        // cap paths per (hour, app, ua_class)
	maxRecentD  = 64                        // recent deploys kept per-app and global
	maxRecentE  = 200                       // recent app events kept globally
	maxAppEvs   = 40                        // recent app events kept per-app
)

// rollupKey groups HTTP traffic by app and collapsed UA class ("bot" vs "other").
type rollupKey struct {
	app     string
	uaClass string
}

func normalizeUAClass(ua string) string {
	if ua == "bot" {
		return "bot"
	}
	return "other"
}

type httpRollupCell struct {
	requests int64
	error5xx int64
	hist     LogHistogram
	visitors VisitorSketch
	latestTS time.Time
	lastSlot string
}

func (c *httpRollupCell) addRow(r HTTPRequestRow) {
	c.requests++
	if r.Status >= 500 {
		c.error5xx++
	}
	c.hist.Add(r.DurationMS)
	c.visitors.Add(r.VisitorHash)
	ts := r.Timestamp.UTC()
	if !ts.Before(c.latestTS) {
		c.latestTS = ts
		if r.Slot != "" {
			c.lastSlot = r.Slot
		}
	}
}

func (c *httpRollupCell) merge(other *httpRollupCell) {
	if other == nil {
		return
	}
	c.requests += other.requests
	c.error5xx += other.error5xx
	c.hist.Merge(&other.hist)
	c.visitors.Merge(&other.visitors)
	if !other.latestTS.Before(c.latestTS) {
		c.latestTS = other.latestTS
		if other.lastSlot != "" {
			c.lastSlot = other.lastSlot
		}
	}
}

type rollupTier struct {
	name     string
	stepSecs int64
	keepSecs int64
	slots    map[int64]map[rollupKey]*httpRollupCell
}

func newRollupTier(name string, stepSecs, keepSecs int64) *rollupTier {
	return &rollupTier{
		name:     name,
		stepSecs: stepSecs,
		keepSecs: keepSecs,
		slots:    make(map[int64]map[rollupKey]*httpRollupCell),
	}
}

func (t *rollupTier) bucketKey(ts time.Time) int64 {
	sec := ts.UTC().Unix()
	return floorDiv(sec, t.stepSecs) * t.stepSecs
}

func floorDiv(a, b int64) int64 {
	q := a / b
	r := a % b
	if r < 0 {
		q--
	}
	return q
}

func (t *rollupTier) cellFor(bSec int64, k rollupKey) *httpRollupCell {
	slot, ok := t.slots[bSec]
	if !ok {
		slot = make(map[rollupKey]*httpRollupCell)
		t.slots[bSec] = slot
	}
	cell, ok := slot[k]
	if !ok {
		cell = &httpRollupCell{}
		slot[k] = cell
	}
	return cell
}

func (t *rollupTier) addRow(r HTTPRequestRow) {
	bSec := t.bucketKey(r.Timestamp)
	k := rollupKey{app: r.App, uaClass: normalizeUAClass(r.UAClass)}
	t.cellFor(bSec, k).addRow(r)
}

func (t *rollupTier) mergeCell(bSec int64, k rollupKey, src *httpRollupCell) {
	t.cellFor(bSec, k).merge(src)
}

func (t *rollupTier) evictBefore(cutoffSec int64) {
	for bSec := range t.slots {
		if bSec < cutoffSec {
			delete(t.slots, bSec)
		}
	}
}

// persistedRollupRow is one append-only row written to DuckDB's http_rollups table.
type persistedRollupRow struct {
	tier     string
	bucketTS time.Time
	app      string
	uaClass  string
	requests int64
	error5xx int64
	hist     []byte
	visitors []byte
	lastSlot string
}

type pathRollupKey struct {
	app     string
	uaClass string
	path    string
}

type pathRollupCell struct {
	requests int64
	error5xx int64
	hist     LogHistogram
}

type deployBucketCell struct {
	count       int64
	failedCount int64
	warnCount   int64
	latestTS    time.Time
	app         string
	gitSHA      string
	slotFrom    string
	slotTo      string
	result      string
}

func (d *deployBucketCell) addDeploy(r DeployRow) {
	d.count++
	switch r.Result {
	case "failed", "error":
		d.failedCount++
	case "ok", "":
	default:
		d.warnCount++
	}
	ts := r.Timestamp.UTC()
	if !ts.Before(d.latestTS) {
		d.latestTS = ts
		d.app = r.App
		d.gitSHA = r.GitSHA
		d.slotFrom = r.SlotFrom
		d.slotTo = r.SlotTo
		d.result = r.Result
	}
}

func (d *deployBucketCell) merge(other *deployBucketCell) {
	d.count += other.count
	d.failedCount += other.failedCount
	d.warnCount += other.warnCount
	if !other.latestTS.Before(d.latestTS) {
		d.latestTS = other.latestTS
		d.app = other.app
		d.gitSHA = other.gitSHA
		d.slotFrom = other.slotFrom
		d.slotTo = other.slotTo
		d.result = other.result
	}
}

type cgroupServiceState struct {
	latestTS    time.Time
	memoryBytes int64
	maxOOM      int64
}

type o11yCountCell struct {
	spans   int64
	metrics int64
}

// rollupCache holds the bounded 4-tier in-memory rolling cache used to serve
// QueryDashboard and /api/stats in <5ms with zero DuckDB lock contention.
type rollupCache struct {
	tiers map[string]*rollupTier // "2m", "10m", "30m", "4h"

	// Single closed-bucket watermark for append-only DuckDB persistence.
	// open2m collects exact 2m buckets not yet flushed to http_rollups.
	// Closed 2m rows are compacted into 4h rows during ArchiveBefore right before pruning.
	open2m           map[int64]map[rollupKey]*httpRollupCell
	flushed2mThrough int64 // epoch secs; buckets < this are in http_rollups (tier='2m' or compacted '4h')

	// 1h-bucketed bounded top-paths for the last 24h.
	pathSlots map[int64]map[pathRollupKey]*pathRollupCell

	// 10m-bucketed deploy summaries for last 7d (re-bucketed to winDur/60 on query).
	deploySlots map[int64]map[string]*deployBucketCell

	// 10m-bucketed O11y span/metric counts for last 7d.
	o11ySlots map[int64]map[string]*o11yCountCell

	// Live per-app/service cgroup state.
	cgroups map[string]map[string]*cgroupServiceState

	// Bounded recent deploys & events rings (newest first).
	recentDeploys    []DeployRow
	recentDeploysApp map[string][]DeployRow
	recentEvents     []AppEventRow
	recentEventsApp  map[string][]AppEventRow

	// Known apps seen across all telemetry streams.
	knownApps map[string]struct{}

	// Max observed event timestamp (drives eviction cleanly for both wall-clock and synthetic tests).
	maxSeenSec int64
}

func newRollupCache() *rollupCache {
	return &rollupCache{
		tiers: map[string]*rollupTier{
			tierName2m:  newRollupTier(tierName2m, step2mSecs, keep2mSecs),
			tierName10m: newRollupTier(tierName10m, step10mSecs, keep10mSecs),
			tierName30m: newRollupTier(tierName30m, step30mSecs, keep30mSecs),
			tierName4h:  newRollupTier(tierName4h, step4hSecs, keep4hSecs),
		},
		open2m:           make(map[int64]map[rollupKey]*httpRollupCell),
		pathSlots:        make(map[int64]map[pathRollupKey]*pathRollupCell),
		deploySlots:      make(map[int64]map[string]*deployBucketCell),
		o11ySlots:        make(map[int64]map[string]*o11yCountCell),
		cgroups:          make(map[string]map[string]*cgroupServiceState),
		recentDeploysApp: make(map[string][]DeployRow),
		recentEventsApp:  make(map[string][]AppEventRow),
		knownApps:        make(map[string]struct{}),
	}
}

func (c *rollupCache) observeTS(ts time.Time) {
	sec := ts.UTC().Unix()
	if sec > c.maxSeenSec {
		c.maxSeenSec = sec
	}
}

func (c *rollupCache) addKnownApp(app string) {
	if app != "" {
		c.knownApps[app] = struct{}{}
	}
}

// ingestBatchLocked applies a committed IngestBatch to all in-memory rings.
func (c *rollupCache) ingestBatchLocked(batch IngestBatch) {
	for _, r := range batch.HTTPRequests {
		c.addHTTPRequest(r)
	}
	for _, r := range batch.Deploys {
		c.addDeploy(r)
	}
	for _, r := range batch.AppEvents {
		c.addAppEvent(r)
	}
	for _, r := range batch.CgroupSamples {
		c.addCgroupSample(r)
	}
	for _, r := range batch.OTLPSpans {
		c.addO11yCount(r.Timestamp, r.App, 1, 0)
	}
	for _, r := range batch.AppMetrics {
		c.addO11yCount(r.Timestamp, r.App, 0, 1)
	}
	c.evictExpiredLocked()
}

func (c *rollupCache) addHTTPRequest(r HTTPRequestRow) {
	c.observeTS(r.Timestamp)
	c.addKnownApp(r.App)
	for _, t := range c.tiers {
		t.addRow(r)
	}
	// Track bounded hourly path stats.
	hSec := floorDiv(r.Timestamp.UTC().Unix(), step1hSecs) * step1hSecs
	pSlot, ok := c.pathSlots[hSec]
	if !ok {
		pSlot = make(map[pathRollupKey]*pathRollupCell)
		c.pathSlots[hSec] = pSlot
	}
	pk := pathRollupKey{app: r.App, uaClass: normalizeUAClass(r.UAClass), path: r.Path}
	pc, ok := pSlot[pk]
	if !ok {
		pc = &pathRollupCell{}
		pSlot[pk] = pc
	}
	pc.requests++
	if r.Status >= 500 {
		pc.error5xx++
	}
	pc.hist.Add(r.DurationMS)
}

func (c *rollupCache) addDeploy(r DeployRow) {
	c.observeTS(r.Timestamp)
	c.addKnownApp(r.App)
	bSec := floorDiv(r.Timestamp.UTC().Unix(), step10mSecs) * step10mSecs
	slot, ok := c.deploySlots[bSec]
	if !ok {
		slot = make(map[string]*deployBucketCell)
		c.deploySlots[bSec] = slot
	}
	cell, ok := slot[r.App]
	if !ok {
		cell = &deployBucketCell{}
		slot[r.App] = cell
	}
	cell.addDeploy(r)

	c.recentDeploys = insertRecentDeploy(c.recentDeploys, r)
	if r.App != "" {
		c.recentDeploysApp[r.App] = insertRecentDeploy(c.recentDeploysApp[r.App], r)
	}
}

func (c *rollupCache) addAppEvent(r AppEventRow) {
	c.observeTS(r.Timestamp)
	c.addKnownApp(r.App)
	c.recentEvents = insertRecentEvent(c.recentEvents, r, maxRecentE)
	if r.App != "" {
		c.recentEventsApp[r.App] = insertRecentEvent(c.recentEventsApp[r.App], r, maxAppEvs)
	}
}

func (c *rollupCache) addCgroupSample(r CgroupSampleRow) {
	c.observeTS(r.Timestamp)
	c.addKnownApp(r.App)
	if r.App == "" || r.Service == "" {
		return
	}
	svcs, ok := c.cgroups[r.App]
	if !ok {
		svcs = make(map[string]*cgroupServiceState)
		c.cgroups[r.App] = svcs
	}
	st, ok := svcs[r.Service]
	if !ok {
		svcs[r.Service] = &cgroupServiceState{
			latestTS:    r.Timestamp.UTC(),
			memoryBytes: r.MemoryBytes,
			maxOOM:      r.OOMKills,
		}
		return
	}
	if !r.Timestamp.UTC().Before(st.latestTS) {
		st.latestTS = r.Timestamp.UTC()
		st.memoryBytes = r.MemoryBytes
	}
	if r.OOMKills > st.maxOOM {
		st.maxOOM = r.OOMKills
	}
}

func (c *rollupCache) addO11yCount(ts time.Time, app string, spans, metrics int64) {
	c.observeTS(ts)
	c.addKnownApp(app)
	bSec := floorDiv(ts.UTC().Unix(), step10mSecs) * step10mSecs
	slot, ok := c.o11ySlots[bSec]
	if !ok {
		slot = make(map[string]*o11yCountCell)
		c.o11ySlots[bSec] = slot
	}
	cell, ok := slot[app]
	if !ok {
		cell = &o11yCountCell{}
		slot[app] = cell
	}
	cell.spans += spans
	cell.metrics += metrics
}

func (c *rollupCache) evictExpiredLocked() {
	if c.maxSeenSec == 0 {
		return
	}
	for _, t := range c.tiers {
		t.evictBefore(c.maxSeenSec - t.keepSecs)
	}
	pathCutoff := c.maxSeenSec - keepPathSec
	for hSec, pSlot := range c.pathSlots {
		if hSec < pathCutoff {
			delete(c.pathSlots, hSec)
			continue
		}
		prunePathSlot(pSlot)
	}
	depCutoff := c.maxSeenSec - keepDepSec
	for bSec := range c.deploySlots {
		if bSec < depCutoff {
			delete(c.deploySlots, bSec)
		}
	}
	for bSec := range c.o11ySlots {
		if bSec < depCutoff {
			delete(c.o11ySlots, bSec)
		}
	}
}

// prunePathSlot caps each (app, uaClass) within an hour slot to maxPathsKey top paths.
func prunePathSlot(pSlot map[pathRollupKey]*pathRollupCell) {
	if len(pSlot) <= maxPathsKey {
		return
	}
	type entry struct {
		k pathRollupKey
		c *pathRollupCell
	}
	byGroup := make(map[rollupKey][]entry)
	for k, cell := range pSlot {
		gk := rollupKey{app: k.app, uaClass: k.uaClass}
		byGroup[gk] = append(byGroup[gk], entry{k: k, c: cell})
	}
	for _, list := range byGroup {
		if len(list) <= maxPathsKey {
			continue
		}
		slices.SortFunc(list, func(a, b entry) int {
			if d := cmp.Compare(b.c.requests, a.c.requests); d != 0 {
				return d
			}
			return cmp.Compare(a.k.path, b.k.path)
		})
		for _, drop := range list[maxPathsKey:] {
			delete(pSlot, drop.k)
		}
	}
}

func insertRecentDeploy(list []DeployRow, r DeployRow) []DeployRow {
	r.Timestamp = r.Timestamp.UTC()
	idx := 0
	for idx < len(list) && list[idx].Timestamp.After(r.Timestamp) {
		idx++
	}
	list = slices.Insert(list, idx, r)
	if len(list) > maxRecentD {
		list = list[:maxRecentD]
	}
	return list
}

func insertRecentEvent(list []AppEventRow, r AppEventRow, limit int) []AppEventRow {
	r.Timestamp = r.Timestamp.UTC()
	idx := 0
	for idx < len(list) && list[idx].Timestamp.After(r.Timestamp) {
		idx++
	}
	list = slices.Insert(list, idx, r)
	if len(list) > limit {
		list = list[:limit]
	}
	return list
}

// preparePersistRollups computes the append-only http_rollups (tier='2m') rows to write for
// newly closed 2m buckets (plus any late-arriving rows for already-flushed 2m buckets),
// returning the rows and tentative watermark WITHOUT mutating c until commit succeeds.
func (c *rollupCache) preparePersistRollups(rows []HTTPRequestRow) (
	toWrite []persistedRollupRow,
	newOpen2m map[int64]map[rollupKey]*httpRollupCell,
	newFlushed2m int64,
) {
	if len(rows) == 0 {
		return nil, nil, c.flushed2mThrough
	}
	maxSec := c.maxSeenSec
	for _, r := range rows {
		if s := r.Timestamp.UTC().Unix(); s > maxSec {
			maxSec = s
		}
	}
	newFlushed2m = c.flushed2mThrough

	late2m := make(map[int64]map[rollupKey]*httpRollupCell)
	newOpen2m = cloneOpenMap(c.open2m)

	for _, r := range rows {
		k := rollupKey{app: r.App, uaClass: normalizeUAClass(r.UAClass)}
		b2m := floorDiv(r.Timestamp.UTC().Unix(), step2mSecs) * step2mSecs
		if newFlushed2m > 0 && b2m < newFlushed2m {
			addToOpenMap(late2m, b2m, k, r)
		} else {
			addToOpenMap(newOpen2m, b2m, k, r)
		}
	}

	toWrite = appendMapAsPersisted(toWrite, tierName2m, late2m)

	// Close any 2m buckets strictly before the current 2m bucket containing maxSec.
	cur2m := floorDiv(maxSec, step2mSecs) * step2mSecs
	for bSec, slot := range newOpen2m {
		if bSec < cur2m {
			toWrite = appendSlotAsPersisted(toWrite, tierName2m, bSec, slot)
			delete(newOpen2m, bSec)
		}
	}
	if cur2m > newFlushed2m {
		newFlushed2m = cur2m
	}

	return toWrite, newOpen2m, newFlushed2m
}

func cloneOpenMap(src map[int64]map[rollupKey]*httpRollupCell) map[int64]map[rollupKey]*httpRollupCell {
	dst := make(map[int64]map[rollupKey]*httpRollupCell, len(src))
	for bSec, slot := range src {
		slotCopy := make(map[rollupKey]*httpRollupCell, len(slot))
		for k, cell := range slot {
			cp := *cell
			if cell.visitors.dense != nil {
				regs := *cell.visitors.dense
				cp.visitors.dense = &regs
			} else if len(cell.visitors.sparse) > 0 {
				cp.visitors.sparse = slices.Clone(cell.visitors.sparse)
			}
			slotCopy[k] = &cp
		}
		dst[bSec] = slotCopy
	}
	return dst
}

func addToOpenMap(m map[int64]map[rollupKey]*httpRollupCell, bSec int64, k rollupKey, r HTTPRequestRow) {
	slot, ok := m[bSec]
	if !ok {
		slot = make(map[rollupKey]*httpRollupCell)
		m[bSec] = slot
	}
	cell, ok := slot[k]
	if !ok {
		cell = &httpRollupCell{}
		slot[k] = cell
	}
	cell.addRow(r)
}

func appendMapAsPersisted(dst []persistedRollupRow, tier string, m map[int64]map[rollupKey]*httpRollupCell) []persistedRollupRow {
	for bSec, slot := range m {
		dst = appendSlotAsPersisted(dst, tier, bSec, slot)
	}
	return dst
}

func appendSlotAsPersisted(dst []persistedRollupRow, tier string, bSec int64, slot map[rollupKey]*httpRollupCell) []persistedRollupRow {
	ts := time.Unix(bSec, 0).UTC()
	for k, cell := range slot {
		dst = append(dst, persistedRollupRow{
			tier:     tier,
			bucketTS: ts,
			app:      k.app,
			uaClass:  k.uaClass,
			requests: cell.requests,
			error5xx: cell.error5xx,
			hist:     cell.hist.MarshalBinary(),
			visitors: cell.visitors.MarshalBinary(),
			lastSlot: cell.lastSlot,
		})
	}
	return dst
}

// mergePersistedRow folds a hydrated http_rollups row into the appropriate in-memory tiers.
func (c *rollupCache) mergePersistedRow(row persistedRollupRow) {
	bSec := row.bucketTS.UTC().Unix()
	c.observeTS(row.bucketTS)
	c.addKnownApp(row.app)

	cell := &httpRollupCell{
		requests: row.requests,
		error5xx: row.error5xx,
		latestTS: row.bucketTS.UTC(),
		lastSlot: row.lastSlot,
	}
	_ = cell.hist.UnmarshalBinary(row.hist)
	_ = cell.visitors.UnmarshalBinary(row.visitors)
	k := rollupKey{app: row.app, uaClass: normalizeUAClass(row.uaClass)}

	switch row.tier {
	case tierName4h:
		c.tiers[tierName4h].mergeCell(bSec, k, cell)
	case tierName2m:
		c.tiers[tierName2m].mergeCell(bSec, k, cell)
		b10m := floorDiv(bSec, step10mSecs) * step10mSecs
		c.tiers[tierName10m].mergeCell(b10m, k, cell)
		b30m := floorDiv(bSec, step30mSecs) * step30mSecs
		c.tiers[tierName30m].mergeCell(b30m, k, cell)
		// 4h rows are only created when 2m rows are deleted during ArchiveBefore,
		// so persisted 2m and 4h rows are strictly disjoint in time.
		b4h := floorDiv(bSec, step4hSecs) * step4hSecs
		c.tiers[tierName4h].mergeCell(b4h, k, cell)
	}
}
