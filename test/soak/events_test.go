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
