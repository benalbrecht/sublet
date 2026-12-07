package main

import (
	"bufio"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultLocalVMEnv         = "local/vm.env"
	defaultVMSoakDir          = "~/sublet-soak"
	defaultSoakUnit           = "sublet-soak"
	defaultFleetConf          = ".soak/fleet.conf"
	defaultPromTextfileDir    = "/var/lib/prometheus/node-exporter"
	defaultMaxConsecutiveFail = 3
	defaultMaxDiskPct         = 85
	defaultHegelCases         = 3
	defaultHegelSteps         = 10
	defaultDrainTimeout       = 240 * time.Second
	minGoTimeout              = 45 * time.Minute
	goTimeoutBuffer           = 30 * time.Minute
	hardTimeoutBuffer         = 5 * time.Minute
)

// soakConfig holds all workload and runtime configuration resolved from env vars.
type soakConfig struct {
	VM                 string
	VMSoakDir          string
	Unit               string
	Host               string
	Profile            string
	Loop               bool
	OnFail             string
	MaxConsecutiveFail int
	MaxDiskPct         int
	KeepRemote         bool
	SkipStats          bool

	Duration             string
	HegelDuration        string
	ScaleDuration        string
	HegelCases           int
	HegelSteps           int
	ScaleApps            int
	Seed                 string
	Timeout              string
	Run                  string
	AsyncNemesisInterval string
	KeepEvents           bool

	hasDuration      bool
	hasHegelDuration bool
	hasScaleDuration bool
	hasRun           bool
	hasScaleApps     bool
}

func configFromEnv(getenv func(string) string, lookupEnv func(string) (string, bool)) soakConfig {
	dur, hasDur := lookupEnv("SOAK_DURATION")
	hegelDur, hasHegelDur := lookupEnv("SOAK_HEGEL_DURATION")
	scaleDur, hasScaleDur := lookupEnv("SOAK_SCALE_DURATION")
	runExpr, hasRun := lookupEnv("SOAK_RUN")
	scaleRaw, hasScale := lookupEnv("SOAK_SCALE_APPS")

	return soakConfig{
		VM:                   cmp.Or(strings.TrimSpace(getenv("SUBLET_VM")), readLocalVM(defaultLocalVMEnv)),
		VMSoakDir:            cmp.Or(strings.TrimSpace(getenv("VM_SOAK_DIR")), defaultVMSoakDir),
		Unit:                 cmp.Or(strings.TrimSpace(getenv("SOAK_UNIT")), defaultSoakUnit),
		Host:                 strings.TrimSpace(getenv("SOAK_HOST")),
		Profile:              cmp.Or(strings.TrimSpace(getenv("SOAK_PROFILE")), "default"),
		Loop:                 strings.TrimSpace(getenv("SOAK_LOOP")) == "1",
		OnFail:               cmp.Or(strings.TrimSpace(getenv("SOAK_ON_FAIL")), "continue"),
		MaxConsecutiveFail:   parseEnvInt(getenv("SOAK_MAX_CONSECUTIVE_FAILS"), defaultMaxConsecutiveFail),
		MaxDiskPct:           parseEnvInt(getenv("SOAK_MAX_DISK_PCT"), defaultMaxDiskPct),
		KeepRemote:           strings.TrimSpace(getenv("SOAK_KEEP_REMOTE")) == "1",
		SkipStats:            strings.TrimSpace(getenv("SOAK_SKIP_STATS")) == "1",
		Duration:             strings.TrimSpace(dur),
		HegelDuration:        strings.TrimSpace(hegelDur),
		ScaleDuration:        strings.TrimSpace(scaleDur),
		HegelCases:           parseEnvInt(getenv("SOAK_HEGEL_CASES"), defaultHegelCases),
		HegelSteps:           parseEnvInt(getenv("SOAK_HEGEL_STEPS"), defaultHegelSteps),
		ScaleApps:            parseEnvInt(scaleRaw, 0),
		Seed:                 strings.TrimSpace(getenv("SOAK_SEED")),
		Timeout:              strings.TrimSpace(getenv("SOAK_TIMEOUT")),
		Run:                  strings.TrimSpace(runExpr),
		AsyncNemesisInterval: strings.TrimSpace(getenv("SOAK_ASYNC_NEMESIS_INTERVAL")),
		KeepEvents:           strings.TrimSpace(getenv("SOAK_KEEP_EVENTS")) == "1",
		hasDuration:          hasDur,
		hasHegelDuration:     hasHegelDur,
		hasScaleDuration:     hasScaleDur,
		hasRun:               hasRun,
		hasScaleApps:         hasScale,
	}
}

func parseEnvInt(raw string, def int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return n
}

// applyProfileDefaults fills in workload defaults for the configured profile
// without clobbering knobs explicitly set by the caller.
func (c *soakConfig) applyProfileDefaults() error {
	switch c.Profile {
	case "chaos":
		defaultNonEmpty(&c.Run, c.hasRun, "TestSoakChaosDuration")
		defaultNonEmpty(&c.Duration, c.hasDuration, "2h")
		defaultIfUnset(&c.HegelDuration, c.hasHegelDuration, "")
	case "hegel":
		defaultNonEmpty(&c.Run, c.hasRun, "TestSoakHegelLifecycle")
		defaultNonEmpty(&c.Duration, c.hasDuration, "2m")
		defaultNonEmpty(&c.HegelDuration, c.hasHegelDuration, "2h")
	case "scale":
		defaultNonEmpty(&c.Run, c.hasRun, "TestSoakScale")
		defaultNonEmpty(&c.ScaleDuration, c.hasScaleDuration, "2h")
		defaultIfUnset(&c.HegelDuration, c.hasHegelDuration, "")
		defaultIfUnset(&c.Duration, c.hasDuration, "")
		if !c.hasScaleApps {
			c.ScaleApps = 25
		}
	case "default", "":
		c.Profile = "default"
		defaultNonEmpty(&c.Duration, c.hasDuration, "2m")
	default:
		return fmt.Errorf("unknown SOAK_PROFILE=%q (expected: default|chaos|hegel|scale)", c.Profile)
	}
	if c.OnFail != "continue" && c.OnFail != "stop" {
		return fmt.Errorf("unknown SOAK_ON_FAIL=%q (expected: continue|stop)", c.OnFail)
	}
	return nil
}

func defaultNonEmpty(dst *string, has bool, val string) {
	if !has || *dst == "" {
		*dst = val
	}
}

func defaultIfUnset(dst *string, has bool, val string) {
	if !has {
		*dst = val
	}
}

// computeTimeouts returns the go test timeout and the hard per-slice ceiling.
func (c *soakConfig) computeTimeouts() (goTimeout, hardTimeout time.Duration, err error) {
	chaosDur, err := parseOptionalDuration(c.Duration)
	if err != nil {
		return 0, 0, fmt.Errorf("SOAK_DURATION: %w", err)
	}
	hegelDur, err := parseOptionalDuration(c.HegelDuration)
	if err != nil {
		return 0, 0, fmt.Errorf("SOAK_HEGEL_DURATION: %w", err)
	}
	scaleDur, err := parseOptionalDuration(c.ScaleDuration)
	if err != nil {
		return 0, 0, fmt.Errorf("SOAK_SCALE_DURATION: %w", err)
	}
	if c.Timeout != "" {
		goTimeout, err = parseOptionalDuration(c.Timeout)
		if err != nil || goTimeout <= 0 {
			return 0, 0, fmt.Errorf("SOAK_TIMEOUT: invalid duration %q", c.Timeout)
		}
	} else {
		scaleBuf := time.Duration(max(c.ScaleApps, 0)) * 10 * time.Second
		goTimeout = max(chaosDur+hegelDur+scaleDur+scaleBuf+goTimeoutBuffer, minGoTimeout)
	}
	hardTimeout = goTimeout + hardTimeoutBuffer
	return goTimeout, hardTimeout, nil
}

func parseOptionalDuration(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid Go duration %q: %w", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("duration must be positive: %q", raw)
	}
	return d, nil
}

// fleetHostEntry is one row from .soak/fleet.conf.
type fleetHostEntry struct {
	Name    string
	Target  string
	Profile string
}

func loadFleetConf(path, filterHost string) ([]fleetHostEntry, error) {
	f, err := os.Open(path) // #nosec G304 -- user-configured fleet file path
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("fleet config not found at %s (copy test/soak/fleet.conf.example to %s)", path, path)
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()

	var hosts []fleetHostEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := fields[0]
		if filterHost != "" && name != filterHost {
			continue
		}
		profile := "default"
		if len(fields) >= 3 {
			profile = fields[2]
		}
		hosts = append(hosts, fleetHostEntry{
			Name:    name,
			Target:  fields[1],
			Profile: profile,
		})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		if filterHost != "" {
			return nil, fmt.Errorf("host %q not found in %s", filterHost, path)
		}
		return nil, fmt.Errorf("no hosts configured in %s", path)
	}
	return hosts, nil
}

// lastRunEnv represents the key=value metadata stored in .soak/last-run.env.
type lastRunEnv struct {
	SoakUnit          string
	Host              string
	Profile           string
	GitSHA            string
	SoakLoop          string
	SliceNum          int
	SliceStartedAt    string
	SliceStartedEpoch int64
	PassTotal         int
	FailTotal         int
	ConsecutiveFails  int
	StopReason        string
	SoakDuration      string
	SoakHegelDuration string
	SoakScaleDuration string
	SoakHegelCases    int
	SoakHegelSteps    int
	SoakScaleApps     int
	SoakSeed          string
	SoakTimeout       string
	SoakRun           string
	LogRel            string
	StartedAt         string
	DrainSignal       string
}

func (e lastRunEnv) format() string {
	var b strings.Builder
	fmt.Fprintf(&b, "SOAK_UNIT=%s\n", e.SoakUnit)
	fmt.Fprintf(&b, "HOST=%s\n", e.Host)
	fmt.Fprintf(&b, "PROFILE=%s\n", e.Profile)
	fmt.Fprintf(&b, "GIT_SHA=%s\n", e.GitSHA)
	fmt.Fprintf(&b, "SOAK_LOOP=%s\n", e.SoakLoop)
	fmt.Fprintf(&b, "SLICE_NUM=%d\n", e.SliceNum)
	fmt.Fprintf(&b, "SLICE_STARTED_AT=%s\n", e.SliceStartedAt)
	fmt.Fprintf(&b, "SLICE_STARTED_EPOCH=%d\n", e.SliceStartedEpoch)
	fmt.Fprintf(&b, "PASS_TOTAL=%d\n", e.PassTotal)
	fmt.Fprintf(&b, "FAIL_TOTAL=%d\n", e.FailTotal)
	fmt.Fprintf(&b, "CONSECUTIVE_FAILS=%d\n", e.ConsecutiveFails)
	fmt.Fprintf(&b, "STOP_REASON=%s\n", e.StopReason)
	fmt.Fprintf(&b, "SOAK_DURATION=%s\n", e.SoakDuration)
	fmt.Fprintf(&b, "SOAK_HEGEL_DURATION=%s\n", e.SoakHegelDuration)
	fmt.Fprintf(&b, "SOAK_SCALE_DURATION=%s\n", e.SoakScaleDuration)
	fmt.Fprintf(&b, "SOAK_HEGEL_CASES=%d\n", e.SoakHegelCases)
	fmt.Fprintf(&b, "SOAK_HEGEL_STEPS=%d\n", e.SoakHegelSteps)
	fmt.Fprintf(&b, "SOAK_SCALE_APPS=%d\n", e.SoakScaleApps)
	fmt.Fprintf(&b, "SOAK_SEED=%s\n", e.SoakSeed)
	fmt.Fprintf(&b, "SOAK_TIMEOUT=%s\n", e.SoakTimeout)
	fmt.Fprintf(&b, "SOAK_RUN=%s\n", e.SoakRun)
	fmt.Fprintf(&b, "LOG_REL=%s\n", e.LogRel)
	fmt.Fprintf(&b, "STARTED_AT=%s\n", e.StartedAt)
	if e.DrainSignal != "" {
		fmt.Fprintf(&b, "DRAIN_SIGNAL=%s\n", e.DrainSignal)
	}
	return b.String()
}

func writeLastRunEnv(path string, e lastRunEnv) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil { // #nosec G703 -- soak metadata dir from configured soakDir
		return err
	}
	return atomicWriteFile(path, []byte(e.format()))
}

func parseLastRunEnv(data []byte) map[string]string {
	m := make(map[string]string)
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		m[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return m
}

func readLocalVM(path string) string {
	m, err := readLastRunEnvMap(path)
	if err != nil {
		return ""
	}
	return strings.Trim(m["SUBLET_VM"], `"'`)
}

func readLastRunEnvMap(path string) (map[string]string, error) {
	data, err := os.ReadFile(path) // #nosec G304,G703 -- local or soak-dir metadata file
	if err != nil {
		return nil, err
	}
	return parseLastRunEnv(data), nil
}

func atomicWriteFile(path string, data []byte) error {
	tmp := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o644); err != nil { // #nosec G306,G703 -- atomic temp file alongside target path
		return err
	}
	if err := os.Rename(tmp, path); err != nil { // #nosec G703 -- atomic rename to target path
		_ = os.Remove(tmp) // #nosec G703 -- cleanup temp file
		return err
	}
	return nil
}

func boolToFlag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}
