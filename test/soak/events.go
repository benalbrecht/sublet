package soak_test

import (
	"bufio"
	"cmp"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	eventRingCapacity = 500
	restartGraceMS    = 1500
)

// soakEvent is the canonical flat wide event written to <runDir>/events.jsonl
// and snapshotted into failure bundles. Field names align with DeployEvent.
type soakEvent struct {
	Timestamp     time.Time `json:"ts"`
	Seq           int64     `json:"seq,omitzero"`
	StartSeq      int64     `json:"start_seq,omitzero"`
	Actor         string    `json:"actor"` // client | nemesis | prober | checker | harness
	Op            string    `json:"op"`
	App           string    `json:"app,omitempty"`
	Result        string    `json:"result"` // ok | error | indeterminate | in_flight | event
	Error         string    `json:"error,omitempty"`
	DurationMS    int64     `json:"duration_ms,omitzero"`
	TStartMS      int64     `json:"t_start_ms"`
	TEndMS        int64     `json:"t_end_ms,omitzero"`
	Batch         int       `json:"batch,omitzero"`
	OpID          int64     `json:"op_id,omitzero"`
	ParentOp      int64     `json:"parent_op,omitzero"`
	ExitCode      int       `json:"exit_code,omitzero"`
	Disposition   string    `json:"disposition,omitempty"`
	Impact        string    `json:"impact,omitempty"` // none | app | ingress | runtime
	Strategy      string    `json:"strategy,omitempty"`
	Version       string    `json:"version,omitempty"`
	HTTPStatus    int       `json:"http_status,omitzero"`
	ProbeAttempts int64     `json:"probe_attempts,omitzero"`
	DelayMS       int64     `json:"delay_ms,omitzero"`
	Detail        string    `json:"detail,omitempty"`
}

type nemesisWindow struct {
	OpID     int64
	Op       string
	App      string
	Impact   string
	StartMS  int64
	EndMS    int64
	Open     bool
	StartSeq int64
	EndSeq   int64
}

type availabilityViolation struct {
	Event  soakEvent
	Reason string
}

// probeWindowState captures the app-level lifecycle window and body-transition IDs
// for a single probe request. Host-restart suppression is tracked separately via
// eventLog.IsCoveredByDisruptiveNemesis so live and offline verdicts agree.
type probeWindowState struct {
	active       bool
	windowID     uint64
	transitionID uint64
}

func sameLiveWindow(start, end probeWindowState) bool {
	return start.active && end.active && start.windowID == end.windowID
}

func sameBodyTransition(start, end probeWindowState) bool {
	return sameLiveWindow(start, end) && start.transitionID == end.transitionID
}

type opSpan struct {
	log      *eventLog
	opID     int64
	startSeq int64
	ended    atomic.Bool
}

func (s *opSpan) OpID() int64 {
	if s == nil {
		return 0
	}
	return s.opID
}

func (s *opSpan) StartSeq() int64 {
	if s == nil {
		return 0
	}
	return s.startSeq
}

// End finalizes the span, writing a single completed wide event to events.jsonl.
func (s *opSpan) End(result, errMsg string, opts ...func(*soakEvent)) {
	_ = s.EndSeq(result, errMsg, opts...)
}

// EndSeq finalizes the span and returns the monotonic end sequence assigned by eventLog.
func (s *opSpan) EndSeq(result, errMsg string, opts ...func(*soakEvent)) int64 {
	if s == nil || s.log == nil || !s.ended.CompareAndSwap(false, true) {
		return 0
	}
	return s.log.endSpan(s.opID, result, errMsg, opts...)
}

type eventLog struct {
	runStart time.Time
	path     string

	mu       sync.Mutex
	file     *os.File
	nextOpID int64
	nextSeq  int64
	ring     []soakEvent
	inFlight map[int64]soakEvent
	windows  []nemesisWindow
}

func newEventLog(path string) (*eventLog, error) {
	var f *os.File
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return nil, fmt.Errorf("mkdir events dir: %w", err)
		}
		var err error
		f, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open events.jsonl: %w", err)
		}
	}
	return &eventLog{
		runStart: time.Now(),
		path:     path,
		file:     f,
		inFlight: make(map[int64]soakEvent),
	}, nil
}

func (l *eventLog) NowMS() int64 {
	if l == nil {
		return 0
	}
	return time.Since(l.runStart).Milliseconds()
}

func (l *eventLog) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// NextSeq advances and returns the monotonic sequence counter shared with Begin/End spans.
func (l *eventLog) NextSeq() int64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nextSeq++
	return l.nextSeq
}

// Begin registers an in-flight operation and, if it is a disruptive nemesis,
// immediately opens a live nemesisWindow so live probers use the same overlap
// rule as the offline checker.
func (l *eventLog) Begin(ev soakEvent) *opSpan {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	l.nextOpID++
	l.nextSeq++
	ev.OpID = l.nextOpID
	ev.StartSeq = l.nextSeq
	if ev.TStartMS == 0 {
		ev.TStartMS = time.Since(l.runStart).Milliseconds()
	}
	ev.Timestamp = time.Now().UTC()
	ev.Result = "in_flight"
	l.inFlight[ev.OpID] = ev

	if ev.Actor == "nemesis" && ev.Impact != "" && ev.Impact != "none" {
		l.windows = append(l.windows, nemesisWindow{
			OpID:     ev.OpID,
			Op:       ev.Op,
			App:      ev.App,
			Impact:   ev.Impact,
			StartMS:  ev.TStartMS,
			Open:     true,
			StartSeq: ev.StartSeq,
		})
	}
	return &opSpan{log: l, opID: ev.OpID, startSeq: ev.StartSeq}
}

func (l *eventLog) endSpan(opID int64, result, errMsg string, opts ...func(*soakEvent)) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()

	ev, ok := l.inFlight[opID]
	if !ok {
		return 0
	}
	delete(l.inFlight, opID)

	l.nextSeq++
	ev.Seq = l.nextSeq
	ev.Timestamp = time.Now().UTC()
	endMS := max(time.Since(l.runStart).Milliseconds(), ev.TStartMS)
	ev.TEndMS = endMS
	ev.DurationMS = endMS - ev.TStartMS
	ev.Result = result
	if errMsg != "" {
		ev.Error = errMsg
	}
	for _, fn := range opts {
		if fn != nil {
			fn(&ev)
		}
	}

	if ev.Actor == "nemesis" && ev.Impact != "" && ev.Impact != "none" {
		for i := len(l.windows) - 1; i >= 0; i-- {
			if l.windows[i].OpID == opID {
				l.windows[i].EndMS = ev.TEndMS
				l.windows[i].EndSeq = ev.Seq
				l.windows[i].Open = false
				break
			}
		}
	} else if isRollbackRejoinWindowEvent(ev) {
		l.windows = append(l.windows, nemesisWindow{
			OpID:     ev.OpID,
			Op:       ev.Op,
			App:      ev.App,
			Impact:   ev.Impact,
			StartMS:  ev.TStartMS,
			EndMS:    ev.TEndMS,
			Open:     false,
			StartSeq: ev.StartSeq,
			EndSeq:   ev.Seq,
		})
	}

	l.appendLocked(ev)
	return ev.Seq
}

// Record appends a point-in-time event (such as a prober anomaly or invariant failure).
func (l *eventLog) Record(ev soakEvent) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	l.nextSeq++
	ev.Seq = l.nextSeq
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	nowMS := time.Since(l.runStart).Milliseconds()
	if ev.TStartMS == 0 {
		ev.TStartMS = nowMS
	}
	if ev.TEndMS == 0 && ev.Actor == "prober" {
		ev.TEndMS = max(nowMS, ev.TStartMS)
	}
	if ev.Result == "" {
		ev.Result = "event"
	}
	l.appendLocked(ev)
}

func (l *eventLog) appendLocked(ev soakEvent) {
	l.ring = append(l.ring, ev)
	if len(l.ring) > eventRingCapacity {
		l.ring = l.ring[len(l.ring)-eventRingCapacity:]
	}
	if l.file != nil {
		if b, err := json.Marshal(ev); err == nil {
			_, _ = l.file.Write(append(b, '\n'))
		}
	}
}

// IsCoveredByDisruptiveNemesis reports whether a probe request spanning [reqStartMS, reqEndMS]
// for app overlaps any active or recently closed disruptive nemesis window (within graceMS).
// Because live probers invoke this before any subsequent nemesis opens, live and offline
// verdicts stay identical even on equal-millisecond boundaries.
func (l *eventLog) IsCoveredByDisruptiveNemesis(app string, reqStartMS, reqEndMS, graceMS int64) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return isCoveredByNemesis(l.windows, app, reqStartMS, reqEndMS, 0, graceMS)
}

// Snapshot writes the recent completed events plus all currently in-flight operations
// (marked result="in_flight") to dstPath for failure-bundle forensics.
func (l *eventLog) Snapshot(dstPath string) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	events := slices.Clone(l.ring)
	inFlight := make([]soakEvent, 0, len(l.inFlight))
	for _, ev := range l.inFlight {
		inFlight = append(inFlight, ev)
	}
	l.mu.Unlock()

	slices.SortFunc(inFlight, func(a, b soakEvent) int {
		return cmp.Compare(a.OpID, b.OpID)
	})
	events = append(events, inFlight...)

	var buf strings.Builder
	for _, ev := range events {
		b, err := json.Marshal(ev)
		if err != nil {
			continue
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return os.WriteFile(dstPath, []byte(buf.String()), 0o600)
}

// Close flushes any still-open in-flight operations to events.jsonl and closes the file.
func (l *eventLog) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.inFlight) > 0 {
		remaining := make([]soakEvent, 0, len(l.inFlight))
		for _, ev := range l.inFlight {
			remaining = append(remaining, ev)
		}
		slices.SortFunc(remaining, func(a, b soakEvent) int {
			return cmp.Compare(a.OpID, b.OpID)
		})
		for _, ev := range remaining {
			l.nextSeq++
			ev.Seq = l.nextSeq
			ev.Timestamp = time.Now().UTC()
			l.appendLocked(ev)
		}
		clear(l.inFlight)
	}
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

func readEventsFile(path string) ([]soakEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []soakEvent
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev soakEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return nil, fmt.Errorf("parse event line: %w", err)
		}
		out = append(out, ev)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func isCoveredByNemesis(windows []nemesisWindow, app string, reqStartMS, reqEndMS, eventSeq, graceMS int64) bool {
	if reqEndMS < reqStartMS {
		reqEndMS = reqStartMS
	}
	for _, w := range windows {
		switch w.Impact {
		case "ingress", "runtime":
			// Covers all apps.
		case "app":
			if w.App == "" || w.App != app {
				continue
			}
		default:
			continue
		}
		if !w.Open && reqStartMS > w.EndMS+graceMS {
			continue
		}
		if reqEndMS < w.StartMS {
			continue
		}
		// Equal-millisecond tie-break: a probe that finished before the nemesis began
		// in the same millisecond must not be excused by the later nemesis.
		if reqEndMS == w.StartMS && eventSeq > 0 && w.StartSeq > 0 && eventSeq < w.StartSeq {
			continue
		}
		return true
	}
	return false
}

func isExcusableAvailabilityOp(op string) bool {
	switch op {
	case "http_err", "http_5xx", "http_status_mismatch", "http_slow_err", "http_slow_status",
		"ws_drop", "ws_dial_err", "swap_ws_err":
		return true
	default:
		return false
	}
}

// isRollbackRejoinWindowEvent reports whether ev is a failed blue-green deploy
// or redeploy whose rollback explicitly restarted a displaced live web slot to
// rejoin a restarted addon/egress/o11y unit in the live rootless-netns (REL-013/REL-007).
func isRollbackRejoinWindowEvent(ev soakEvent) bool {
	return ev.Actor == "client" && (ev.Op == "deploy" || ev.Op == "redeploy") && ev.Strategy == "blue-green" &&
		ev.Result == "error" && ev.Impact == "app" && ev.App != ""
}

func isDisruptiveWindowEvent(ev soakEvent) bool {
	if ev.Impact == "" || ev.Impact == "none" {
		return false
	}
	return ev.Actor == "nemesis" || isRollbackRejoinWindowEvent(ev)
}

// checkAvailabilityWindows verifies that every prober anomaly in events is either
// covered by a disruptive nemesis window (within graceMS) or flagged as a violation.
// Routing/body mismatches (http_body_mismatch) are never excused.
func checkAvailabilityWindows(events []soakEvent, graceMS int64) []availabilityViolation {
	var windows []nemesisWindow
	for _, ev := range events {
		if !isDisruptiveWindowEvent(ev) {
			continue
		}
		w := nemesisWindow{
			OpID:     ev.OpID,
			Op:       ev.Op,
			App:      ev.App,
			Impact:   ev.Impact,
			StartMS:  ev.TStartMS,
			EndMS:    ev.TEndMS,
			Open:     ev.Result == "in_flight",
			StartSeq: ev.StartSeq,
			EndSeq:   ev.Seq,
		}
		if !w.Open && w.EndMS < w.StartMS {
			w.EndMS = w.StartMS
		}
		windows = append(windows, w)
	}

	var violations []availabilityViolation
	for _, ev := range events {
		if ev.Actor != "prober" {
			continue
		}
		if ev.Op == "http_body_mismatch" {
			violations = append(violations, availabilityViolation{
				Event:  ev,
				Reason: "wrong-app or unexpected body is never excused during restarts",
			})
			continue
		}
		if !isExcusableAvailabilityOp(ev.Op) {
			continue
		}
		reqEnd := max(ev.TEndMS, ev.TStartMS)
		if !isCoveredByNemesis(windows, ev.App, ev.TStartMS, reqEnd, ev.Seq, graceMS) {
			violations = append(violations, availabilityViolation{
				Event:  ev,
				Reason: "prober anomaly outside any covering disruptive nemesis window",
			})
		}
	}
	return violations
}

// countAsyncClientOverlaps counts how many async_* nemesis events had a monotonic
// [TStartMS, TEndMS] interval that overlapped at least one client operation.
func countAsyncClientOverlaps(events []soakEvent) int64 {
	type interval struct {
		start int64
		end   int64
		open  bool
	}
	var clients []interval
	for _, ev := range events {
		if ev.Actor != "client" {
			continue
		}
		end := max(ev.TEndMS, ev.TStartMS)
		clients = append(clients, interval{
			start: ev.TStartMS,
			end:   end,
			open:  ev.Result == "in_flight",
		})
	}
	var overlaps int64
	for _, ev := range events {
		if ev.Actor != "nemesis" || !strings.HasPrefix(ev.Op, "async_") {
			continue
		}
		nStart := ev.TStartMS
		nEnd := max(ev.TEndMS, ev.TStartMS)
		nOpen := ev.Result == "in_flight"
		for _, c := range clients {
			if !nOpen && c.start > nEnd {
				continue
			}
			if !c.open && nStart > c.end {
				continue
			}
			overlaps++
			break
		}
	}
	return overlaps
}

// parseProcLocksForInode parses /proc/locks content and returns deduplicated holder PIDs
// and blocked waiter PIDs ("->") for FLOCK entries matching the filesystem device major/minor
// and inode. /proc/locks encodes major:minor in hexadecimal and inode in decimal.
func parseProcLocksForInode(procLocks string, devMajor, devMinor, targetIno uint64) (holders []int, waiters []int) {
	for line := range strings.SplitSeq(procLocks, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		idx := 1
		isWaiter := false
		if fields[idx] == "->" {
			isWaiter = true
			idx++
		}
		if len(fields) < idx+5 {
			continue
		}
		if fields[idx] != "FLOCK" {
			continue
		}
		pid, err := strconv.Atoi(fields[idx+3])
		if err != nil || pid <= 0 {
			continue
		}
		majStr, rest, ok := strings.Cut(fields[idx+4], ":")
		if !ok {
			continue
		}
		minStr, inoStr, ok := strings.Cut(rest, ":")
		if !ok {
			continue
		}
		maj, err1 := strconv.ParseUint(majStr, 16, 32)
		minVal, err2 := strconv.ParseUint(minStr, 16, 32)
		ino, err3 := strconv.ParseUint(inoStr, 10, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		if maj != devMajor || minVal != devMinor || ino != targetIno {
			continue
		}
		if isWaiter {
			if !slices.Contains(waiters, pid) {
				waiters = append(waiters, pid)
			}
		} else {
			if !slices.Contains(holders, pid) {
				holders = append(holders, pid)
			}
		}
	}
	return holders, waiters
}

// selectSafeAppLockHolder returns the first descendant PID holding app.lock that
// is not simultaneously holding .alloc.lock (e.g. during ensureExistingAppLocked
// port backfill or post-commit SyncAppDomains).
func selectSafeAppLockHolder(descendants, appHolders, allocHolders []int) int {
	for _, h := range appHolders {
		if slices.Contains(descendants, h) && !slices.Contains(allocHolders, h) {
			return h
		}
	}
	return 0
}

type pidState string

const (
	pidStateRunning pidState = "running"
	pidStateStopped pidState = "stopped"
	pidStateUnknown pidState = "unknown"
)

// parseProcStatusState parses /proc/<pid>/status content and distinguishes
// running (R/S/D/I), stopped (T/t), and unknown (unreadable/missing/zombie).
func parseProcStatusState(status string) pidState {
	for line := range strings.SplitSeq(status, "\n") {
		if rest, ok := strings.CutPrefix(line, "State:"); ok {
			val := strings.TrimSpace(rest)
			if val == "" {
				return pidStateUnknown
			}
			switch val[0] {
			case 'T', 't':
				return pidStateStopped
			case 'R', 'S', 'D', 'I':
				return pidStateRunning
			default:
				return pidStateUnknown
			}
		}
	}
	return pidStateUnknown
}

// awaitContenderOrWaiter polls checkWaiter until either the waiter is observed,
// the contender exits early on contDone, or deadline expires. It consumes contDone
// at most once so the caller never hangs on a second receive.
func awaitContenderOrWaiter(deadline time.Time, interval time.Duration, contDone <-chan error, checkWaiter func() bool) (observed bool, exited bool, exitErr error) {
	for time.Now().Before(deadline) {
		if checkWaiter() {
			return true, false, nil
		}
		select {
		case err := <-contDone:
			return false, true, err
		case <-time.After(interval):
		}
	}
	select {
	case err := <-contDone:
		return false, true, err
	default:
		return false, false, nil
	}
}

type deferredProbeFailure struct {
	batch    int
	category string
	msg      string
}

type bgGateState struct {
	token   uint64
	pending []deferredProbeFailure
}

// blueGreenProbeGate defers live prober availability failures (5xx/probe_err/slow_status)
// for an app strictly while a blue-green deploy is in-flight so that:
//   - if the deploy succeeds or fails normally (excused=false), every buffered failure is
//     emitted immediately with zero false negatives;
//   - if the deploy failed and its rollback explicitly rejoined a displaced live web slot
//     into the live rootless-netns (rejoined_displaced_web=true, excused=true), only those
//     app-scoped transient rollback anomalies are excused.
//
// Routing/body mismatches (http_body_mismatch) must never pass through this gate.
type blueGreenProbeGate struct {
	mu      sync.Mutex
	nextTok uint64
	active  map[string]*bgGateState
}

func newBlueGreenProbeGate() *blueGreenProbeGate {
	return &blueGreenProbeGate{active: map[string]*bgGateState{}}
}

func (g *blueGreenProbeGate) Begin(app string) uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.nextTok++
	tok := g.nextTok
	g.active[app] = &bgGateState{token: tok}
	return tok
}

func (g *blueGreenProbeGate) RecordOrDefer(app string, f deferredProbeFailure, emit func(deferredProbeFailure)) {
	g.mu.Lock()
	st := g.active[app]
	if st != nil {
		st.pending = append(st.pending, f)
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()
	emit(f)
}

func (g *blueGreenProbeGate) Resolve(app string, token uint64, excused bool, emit func(deferredProbeFailure)) {
	g.mu.Lock()
	st := g.active[app]
	if st == nil || st.token != token {
		g.mu.Unlock()
		return
	}
	pending := st.pending
	delete(g.active, app)
	g.mu.Unlock()
	if excused {
		return
	}
	for _, f := range pending {
		emit(f)
	}
}
