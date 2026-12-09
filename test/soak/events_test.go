package soak_test

import (
	"path/filepath"
	"testing"
	"time"
)

func TestEventLogWideEventsAndInFlightSnapshot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")

	el, err := newEventLog(path)
	if err != nil {
		t.Fatalf("newEventLog: %v", err)
	}

	parent := el.Begin(soakEvent{
		Actor:    "client",
		Op:       "deploy",
		App:      "soak-a",
		Batch:    2,
		Strategy: "blue-green",
		Version:  "v1",
	})
	// Open a second in-flight nemesis to verify Snapshot includes in_flight ops.
	activeNem := el.Begin(soakEvent{
		Actor:    "nemesis",
		Op:       "sigstop_deploy",
		App:      "soak-a",
		Batch:    2,
		ParentOp: parent.OpID(),
		Impact:   "none",
	})
	parent.End("ok", "")

	snapPath := filepath.Join(dir, "bundle-events.jsonl")
	if err := el.Snapshot(snapPath); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	snapEvents, err := readEventsFile(snapPath)
	if err != nil {
		t.Fatalf("readEventsFile(snapshot): %v", err)
	}
	if len(snapEvents) != 2 {
		t.Fatalf("expected 2 events in snapshot (1 completed + 1 in_flight), got %d: %+v", len(snapEvents), snapEvents)
	}
	if snapEvents[0].Result != "ok" || snapEvents[0].Op != "deploy" || snapEvents[0].Strategy != "blue-green" {
		t.Fatalf("unexpected completed wide event: %+v", snapEvents[0])
	}
	if snapEvents[1].Result != "in_flight" || snapEvents[1].Op != "sigstop_deploy" || snapEvents[1].ParentOp != parent.OpID() {
		t.Fatalf("unexpected in_flight event: %+v", snapEvents[1])
	}

	activeNem.End("indeterminate", "killed mid-flight")
	if err := el.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	all, err := readEventsFile(path)
	if err != nil {
		t.Fatalf("readEventsFile(full): %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("expected 2 wide events on disk, got %d", len(all))
	}
	if all[1].Result != "indeterminate" || all[1].Error != "killed mid-flight" {
		t.Fatalf("unexpected second event: %+v", all[1])
	}
}

func TestAvailabilityWindowsAndRegressionCases(t *testing.T) {
	t.Parallel()

	// 1. Excused availability errors inside ingress window, spanning short restart,
	//    and wholly inside the grace tail — while body mismatch is NEVER excused.
	events := []soakEvent{
		// Nemesis: Traefik restart from t=1000..1500ms (StartSeq=10, Seq=12)
		{Actor: "nemesis", Op: "traefik_restart", Result: "ok", Impact: "ingress", TStartMS: 1000, TEndMS: 1500, StartSeq: 10, Seq: 12},
		// Excused: inside restart window
		{Actor: "prober", Op: "http_err", App: "soak-a", Result: "event", TStartMS: 1100, TEndMS: 1150, Seq: 11},
		// Excused: slow request starts BEFORE short restart (t=800) and fails AFTER recovery (t=1700)
		{Actor: "prober", Op: "http_slow_status", App: "soak-a", HTTPStatus: 503, Result: "event", TStartMS: 800, TEndMS: 1700, Seq: 13},
		// Excused: wholly inside grace tail (1500..3000 with grace=1500)
		{Actor: "prober", Op: "ws_drop", App: "soak-ws", Result: "event", TStartMS: 2200, TEndMS: 2250, Seq: 14},
		// NOT excused: wrong-app 200 body mismatch inside restart window
		{Actor: "prober", Op: "http_body_mismatch", App: "soak-a", HTTPStatus: 200, Result: "event", TStartMS: 1200, TEndMS: 1220, Seq: 15},
		// NOT excused: WS still down after grace expires (t=3100 > 1500+1500)
		{Actor: "prober", Op: "ws_dial_err", App: "soak-ws", Result: "event", TStartMS: 3100, TEndMS: 3150, Seq: 16},
	}

	violations := checkAvailabilityWindows(events, 1500)
	if len(violations) != 2 {
		t.Fatalf("expected exactly 2 violations (body_mismatch + post-grace ws_dial_err), got %d: %+v", len(violations), violations)
	}
	if violations[0].Event.Op != "http_body_mismatch" {
		t.Fatalf("expected first violation to be http_body_mismatch, got %+v", violations[0])
	}
	if violations[1].Event.Op != "ws_dial_err" {
		t.Fatalf("expected second violation to be ws_dial_err, got %+v", violations[1])
	}
}

func TestAvailabilityWindowsEqualMillisecondOrdering(t *testing.T) {
	t.Parallel()

	// Regression: probe finishes and fails at t=1000ms (Seq=5), and a restart begins
	// later in the exact same millisecond t=1000ms (StartSeq=6). The later restart
	// must NOT excuse the earlier failure.
	events := []soakEvent{
		{Actor: "prober", Op: "http_5xx", App: "soak-a", HTTPStatus: 502, Result: "event", TStartMS: 995, TEndMS: 1000, Seq: 5},
		{Actor: "nemesis", Op: "traefik_restart", Result: "ok", Impact: "ingress", TStartMS: 1000, TEndMS: 1400, StartSeq: 6, Seq: 8},
	}
	violations := checkAvailabilityWindows(events, 1500)
	if len(violations) != 1 || violations[0].Event.Seq != 5 {
		t.Fatalf("expected earlier equal-ms probe failure to remain unexcused, got %+v", violations)
	}

	// Conversely, a probe recorded AFTER the restart began in the same ms (Seq=7 >= StartSeq=6) IS excused.
	eventsAfter := []soakEvent{
		{Actor: "nemesis", Op: "traefik_restart", Result: "ok", Impact: "ingress", TStartMS: 1000, TEndMS: 1400, StartSeq: 6, Seq: 8},
		{Actor: "prober", Op: "http_5xx", App: "soak-a", HTTPStatus: 502, Result: "event", TStartMS: 1000, TEndMS: 1000, Seq: 7},
	}
	if got := checkAvailabilityWindows(eventsAfter, 1500); len(got) != 0 {
		t.Fatalf("expected probe after restart StartSeq in same ms to be excused, got %+v", got)
	}
}

func TestAvailabilityWindowsSiblingAndNonDisruptiveImpact(t *testing.T) {
	t.Parallel()

	events := []soakEvent{
		// App-scoped nemesis on soak-b only
		{Actor: "nemesis", Op: "podman_kill", App: "soak-b", Result: "ok", Impact: "app", TStartMS: 1000, TEndMS: 1500, StartSeq: 1, Seq: 3},
		// Non-disruptive async nemesis (impact: none)
		{Actor: "nemesis", Op: "async_daemon_reload", Result: "ok", Impact: "none", TStartMS: 4000, TEndMS: 4500, StartSeq: 4, Seq: 6},
		// Excused: soak-b during soak-b podman_kill
		{Actor: "prober", Op: "http_err", App: "soak-b", Result: "event", TStartMS: 1100, TEndMS: 1120, Seq: 2},
		// NOT excused: soak-a during soak-b podman_kill (sibling isolation)
		{Actor: "prober", Op: "http_err", App: "soak-a", Result: "event", TStartMS: 1100, TEndMS: 1120, Seq: 2},
		// NOT excused: soak-a during impact="none" async_daemon_reload
		{Actor: "prober", Op: "http_err", App: "soak-a", Result: "event", TStartMS: 4100, TEndMS: 4120, Seq: 5},
	}

	violations := checkAvailabilityWindows(events, 500)
	if len(violations) != 2 {
		t.Fatalf("expected 2 violations (sibling + non-disruptive), got %d: %+v", len(violations), violations)
	}
}

func TestLiveAndOfflineParitySpanningAndGrace(t *testing.T) {
	t.Parallel()

	windows := []nemesisWindow{
		{OpID: 1, Op: "traefik_restart", Impact: "ingress", StartMS: 1000, EndMS: 1400, StartSeq: 10, EndSeq: 12},
	}
	// Request starts before restart (800) and completes after recovery (1600):
	if !isCoveredByNemesis(windows, "soak-a", 800, 1600, 0, 1500) {
		t.Fatal("expected spanning request to be covered live")
	}
	// Request wholly inside grace tail (2000..2100 <= 1400+1500):
	if !isCoveredByNemesis(windows, "soak-a", 2000, 2100, 0, 1500) {
		t.Fatal("expected grace-tail request to be covered live")
	}
	// Request after grace tail (3000..3050 > 1400+1500):
	if isCoveredByNemesis(windows, "soak-a", 3000, 3050, 0, 1500) {
		t.Fatal("expected post-grace request NOT to be covered")
	}
}

func TestProbeWindowEligibilityCutoverVsMaintenance(t *testing.T) {
	t.Parallel()

	start := probeWindowState{active: true, windowID: 3, transitionID: 10}
	// Blue-green cutover bumps transitionID only; slow requests MUST stay eligible.
	afterCutover := probeWindowState{active: true, windowID: 3, transitionID: 11}
	if !sameLiveWindow(start, afterCutover) {
		t.Fatal("slow request spanning blue-green cutover must remain in same live window")
	}
	if sameBodyTransition(start, afterCutover) {
		t.Fatal("body assertion spanning blue-green cutover must detect transition change")
	}

	// Maintenance on bumps windowID and sets active=false; requests MUST be discarded.
	afterMaint := probeWindowState{active: false, windowID: 4, transitionID: 11}
	if sameLiveWindow(start, afterMaint) {
		t.Fatal("request spanning maintenance transition must be discarded")
	}
}

func TestCountAsyncClientOverlaps(t *testing.T) {
	t.Parallel()

	events := []soakEvent{
		{Actor: "client", Op: "deploy", Result: "ok", TStartMS: 1000, TEndMS: 2000},
		{Actor: "nemesis", Op: "async_daemon_reload", Result: "ok", Impact: "none", TStartMS: 1500, TEndMS: 1700},
		{Actor: "nemesis", Op: "async_egress_reload", Result: "ok", Impact: "none", TStartMS: 2500, TEndMS: 2700},
		{Actor: "nemesis", Op: "traefik_restart", Result: "ok", Impact: "ingress", TStartMS: 1200, TEndMS: 1400},
	}
	if got := countAsyncClientOverlaps(events); got != 1 {
		t.Fatalf("expected 1 async client overlap, got %d", got)
	}
}

func TestParseProcLocksForInode(t *testing.T) {
	t.Parallel()

	sample := `
1: FLOCK  ADVISORY  WRITE 4242 fe:01:123456 0 EOF
1: -> FLOCK  ADVISORY  WRITE 4343 fe:01:123456 0 EOF
2: FLOCK  ADVISORY  WRITE 9999 fe:01:654321 0 EOF
3: POSIX  ADVISORY  WRITE 7777 fe:01:123456 0 EOF
4: FLOCK  ADVISORY  WRITE 8888 00:00:123456 0 EOF
`
	holders, waiters := parseProcLocksForInode(sample, 0xfe, 0x01, 123456)
	if len(holders) != 1 || holders[0] != 4242 {
		t.Fatalf("unexpected holders: %v", holders)
	}
	if len(waiters) != 1 || waiters[0] != 4343 {
		t.Fatalf("unexpected waiters: %v", waiters)
	}
}

func TestSelectSafeAppLockHolder(t *testing.T) {
	t.Parallel()

	if got := selectSafeAppLockHolder([]int{100, 101}, []int{101}, nil); got != 101 {
		t.Fatalf("app.lock only: got %d, want 101", got)
	}
	if got := selectSafeAppLockHolder([]int{100, 101}, []int{101}, []int{101}); got != 0 {
		t.Fatalf("holding both app.lock and .alloc.lock: got %d, want 0", got)
	}
	if got := selectSafeAppLockHolder([]int{100, 101}, []int{101}, []int{202}); got != 101 {
		t.Fatalf("unrelated PID holding .alloc.lock: got %d, want 101", got)
	}
	if got := selectSafeAppLockHolder([]int{100, 101}, []int{202}, nil); got != 0 {
		t.Fatalf("non-descendant holding app.lock: got %d, want 0", got)
	}
}

func TestParseProcStatusState(t *testing.T) {
	t.Parallel()
	if got := parseProcStatusState("Name:\tsublet\nState:\tT (stopped)\n"); got != pidStateStopped {
		t.Fatalf("got %q, want stopped", got)
	}
	if got := parseProcStatusState("Name:\tsublet\nState:\tS (sleeping)\n"); got != pidStateRunning {
		t.Fatalf("got %q, want running", got)
	}
	if got := parseProcStatusState(""); got != pidStateUnknown {
		t.Fatalf("got %q, want unknown", got)
	}
	if got := parseProcStatusState("Name:\tsublet\nState:\tZ (zombie)\n"); got != pidStateUnknown {
		t.Fatalf("got %q, want unknown", got)
	}
}

func TestAwaitContenderEarlyExitDoesNotHang(t *testing.T) {
	t.Parallel()
	contDone := make(chan error, 1)
	contDone <- nil

	observed, exited, exitErr := awaitContenderOrWaiter(
		time.Now().Add(2*time.Second),
		10*time.Millisecond,
		contDone,
		func() bool { return false },
	)
	if observed {
		t.Fatal("expected observed=false when contender exited early")
	}
	if !exited || exitErr != nil {
		t.Fatalf("expected exited=true, exitErr=nil; got exited=%v err=%v", exited, exitErr)
	}
}

func TestAvailabilityWindowsBlueGreenRollbackNetNSRejoin(t *testing.T) {
	t.Parallel()

	events := []soakEvent{
		// Double-fault failed blue-green deploy that restarted displaced web-<oldSlot> on rollback.
		{Actor: "client", Op: "deploy", App: "soak-c", Strategy: "blue-green", Result: "error", Impact: "app", TStartMS: 1000, TEndMS: 1600, StartSeq: 1, Seq: 6},
		// Excused: soak-c 502 during rollback rejoin window.
		{Actor: "prober", Op: "http_5xx", App: "soak-c", HTTPStatus: 502, Result: "event", TStartMS: 1400, TEndMS: 1410, Seq: 2},
		// Excused: soak-c 502 inside grace tail (1600 + 500 = 2100).
		{Actor: "prober", Op: "http_5xx", App: "soak-c", HTTPStatus: 502, Result: "event", TStartMS: 1850, TEndMS: 1860, Seq: 7},
		// NOT excused: sibling app soak-a 502 during soak-c rollback rejoin.
		{Actor: "prober", Op: "http_5xx", App: "soak-a", HTTPStatus: 502, Result: "event", TStartMS: 1420, TEndMS: 1430, Seq: 3},
		// NOT excused: body mismatch on soak-c even inside rollback rejoin window.
		{Actor: "prober", Op: "http_body_mismatch", App: "soak-c", HTTPStatus: 200, Result: "event", TStartMS: 1440, TEndMS: 1450, Seq: 4},
		// NOT excused: soak-c 502 after grace tail expires (2200 > 1600+500).
		{Actor: "prober", Op: "http_5xx", App: "soak-c", HTTPStatus: 502, Result: "event", TStartMS: 2200, TEndMS: 2210, Seq: 8},
		// Healthy blue-green deploy must NEVER excuse 502s even if Impact were set.
		{Actor: "client", Op: "deploy", App: "soak-c", Strategy: "blue-green", Result: "ok", Impact: "app", TStartMS: 3000, TEndMS: 3500, StartSeq: 9, Seq: 11},
		{Actor: "prober", Op: "http_5xx", App: "soak-c", HTTPStatus: 502, Result: "event", TStartMS: 3200, TEndMS: 3210, Seq: 10},
		// Normal failed blue-green deploy (no rollback rejoin -> Impact="") must NEVER excuse 502s.
		{Actor: "client", Op: "deploy", App: "soak-c", Strategy: "blue-green", Result: "error", TStartMS: 5000, TEndMS: 5500, StartSeq: 12, Seq: 14},
		{Actor: "prober", Op: "http_5xx", App: "soak-c", HTTPStatus: 502, Result: "event", TStartMS: 5200, TEndMS: 5210, Seq: 13},
	}

	violations := checkAvailabilityWindows(events, 500)
	if len(violations) != 5 {
		t.Fatalf("expected 5 violations (sibling, body_mismatch, post-grace, healthy-bg, normal-failed-bg), got %d: %+v", len(violations), violations)
	}

	// Verify live eventLog.endSpan registers the closed app-scoped window for the grace tail.
	log, err := newEventLog("")
	if err != nil {
		t.Fatalf("newEventLog: %v", err)
	}
	sp := log.Begin(soakEvent{Actor: "client", Op: "deploy", App: "soak-c", Strategy: "blue-green"})
	sp.End("error", "healthcheck failed", func(ev *soakEvent) {
		ev.Impact = "app"
	})
	nowMS := log.NowMS()
	if !log.IsCoveredByDisruptiveNemesis("soak-c", nowMS, nowMS+10, 500) {
		t.Fatal("expected live grace tail to cover soak-c after rollback rejoin")
	}
	if log.IsCoveredByDisruptiveNemesis("soak-a", nowMS, nowMS+10, 500) {
		t.Fatal("expected live grace tail NOT to cover sibling soak-a")
	}

	// Verify blue-green redeploy rollback rejoin windows behave identically.
	redeployEvents := []soakEvent{
		{Actor: "client", Op: "redeploy", App: "soak-b", Strategy: "blue-green", Result: "error", Impact: "app", TStartMS: 1000, TEndMS: 1600, StartSeq: 1, Seq: 4},
		{Actor: "prober", Op: "http_5xx", App: "soak-b", HTTPStatus: 502, Result: "event", TStartMS: 1400, TEndMS: 1410, Seq: 2},
		{Actor: "prober", Op: "http_5xx", App: "soak-a", HTTPStatus: 502, Result: "event", TStartMS: 1420, TEndMS: 1430, Seq: 3},
	}
	redeployViolations := checkAvailabilityWindows(redeployEvents, 500)
	if len(redeployViolations) != 1 || redeployViolations[0].Event.App != "soak-a" {
		t.Fatalf("expected only sibling soak-a violation during redeploy rollback rejoin, got %+v", redeployViolations)
	}
}

func TestBlueGreenProbeGateDeferAndResolve(t *testing.T) {
	t.Parallel()
	gate := newBlueGreenProbeGate()

	var emitted []deferredProbeFailure
	emit := func(f deferredProbeFailure) { emitted = append(emitted, f) }

	// 1. Outside any gate: emits immediately.
	gate.RecordOrDefer("soak-c", deferredProbeFailure{batch: 1, category: "http_5xx", msg: "outside"}, emit)
	if len(emitted) != 1 || emitted[0].msg != "outside" {
		t.Fatalf("expected immediate emit outside gate, got %+v", emitted)
	}

	// 2. Inside gate resolved with excused=false (healthy or normal failed blue-green):
	// sibling still emits immediately; gated app flushes on Resolve.
	emitted = nil
	tok := gate.Begin("soak-c")
	gate.RecordOrDefer("soak-c", deferredProbeFailure{batch: 2, category: "http_5xx", msg: "bg-502-a"}, emit)
	gate.RecordOrDefer("soak-a", deferredProbeFailure{batch: 2, category: "http_5xx", msg: "sibling-502"}, emit)
	gate.RecordOrDefer("soak-c", deferredProbeFailure{batch: 2, category: "http_5xx", msg: "bg-502-b"}, emit)
	if len(emitted) != 1 || emitted[0].msg != "sibling-502" {
		t.Fatalf("expected only sibling emitted before Resolve, got %+v", emitted)
	}
	gate.Resolve("soak-c", tok, false, emit)
	if len(emitted) != 3 || emitted[1].msg != "bg-502-a" || emitted[2].msg != "bg-502-b" {
		t.Fatalf("expected buffered failures flushed in order on excused=false, got %+v", emitted)
	}

	// 3. Inside gate resolved with excused=true (double-fault rollback rejoin):
	// buffered failures for soak-c are dropped.
	emitted = nil
	tok2 := gate.Begin("soak-c")
	gate.RecordOrDefer("soak-c", deferredProbeFailure{batch: 3, category: "http_5xx", msg: "rejoin-502"}, emit)
	gate.Resolve("soak-c", tok2, true, emit)
	if len(emitted) != 0 {
		t.Fatalf("expected buffered failures dropped on excused=true, got %+v", emitted)
	}
	// Stale token Resolve is a no-op.
	gate.Resolve("soak-c", tok, false, emit)
	if len(emitted) != 0 {
		t.Fatalf("stale token Resolve must be a no-op, got %+v", emitted)
	}
}
