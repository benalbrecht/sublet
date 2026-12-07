// Package soakhist defines the shared JSONL history record written by the soak harness
// and summarized by soakctl so ledger fields and linearizability metrics never drift.
package soakhist

// Record is one line in .soak/history.jsonl.
type Record struct {
	TS                          string  `json:"ts"`
	RunID                       string  `json:"run_id"`
	Host                        string  `json:"host,omitempty"`
	OS                          string  `json:"os,omitempty"`
	Profile                     string  `json:"profile,omitempty"`
	GitSHA                      string  `json:"git_sha"`
	Suite                       string  `json:"suite"`
	Seed                        int64   `json:"seed"`
	DurationS                   float64 `json:"duration_s"`
	Batches                     int64   `json:"batches,omitzero"`
	Cases                       int64   `json:"cases,omitzero"`
	OpsTotal                    int64   `json:"ops_total"`
	Deploys                     int64   `json:"deploys"`
	Redeploys                   int64   `json:"redeploys,omitzero"`
	Rollbacks                   int64   `json:"rollbacks"`
	SecretImports               int64   `json:"secret_imports,omitzero"`
	CrossAppBursts              int64   `json:"cross_app_bursts,omitzero"`
	BodyAssertions              int64   `json:"body_assertions,omitzero"`
	AddonChecks                 int64   `json:"addon_checks,omitzero"`
	O11yChecks                  int64   `json:"o11y_checks,omitzero"`
	WorkerChecks                int64   `json:"worker_checks,omitzero"`
	CronChecks                  int64   `json:"cron_checks,omitzero"`
	ReleasesChecks              int64   `json:"releases_checks,omitzero"`
	NetNSParityChecks           int64   `json:"netns_parity_checks,omitzero"`
	NetNSParityInconclusive     int64   `json:"netns_parity_inconclusive,omitzero"`
	VolWritesAcked              int64   `json:"vol_writes_acked,omitzero"`
	SlowInFlightOK              int64   `json:"slow_inflight_ok,omitzero"`
	SwapWSReconnects            int64   `json:"swap_ws_reconnects,omitzero"`
	FaultBootDelayOK            int64   `json:"fault_boot_delay_ok,omitzero"`
	FaultBootDelayTimeout       int64   `json:"fault_boot_delay_timeout,omitzero"`
	FaultExitOnBoot             int64   `json:"fault_exit_on_boot,omitzero"`
	FaultCrashRevive            int64   `json:"fault_crash_revive,omitzero"`
	FaultOOMKill                int64   `json:"fault_oom_kill,omitzero"`
	FaultIgnoreSIGTERM          int64   `json:"fault_ignore_sigterm,omitzero"`
	BuildMultiStage             int64   `json:"build_multi_stage,omitzero"`
	BuildMultiLayer             int64   `json:"build_multi_layer,omitzero"`
	BuildFail                   int64   `json:"build_fail,omitzero"`
	NemesisTotal                int64   `json:"nemesis_total"`
	PauseSameApp                int64   `json:"pause_same_app,omitzero"`
	PauseDomainClaim            int64   `json:"pause_domain_claim,omitzero"`
	PauseEgress                 int64   `json:"pause_egress,omitzero"`
	AsyncOverlaps               int64   `json:"async_overlaps,omitzero"`
	IsolationChecks             int64   `json:"isolation_checks"`
	LinearizabilityChecks       int64   `json:"linearizability_checks,omitzero"`
	LinearizabilityDomainChecks int64   `json:"linearizability_domain_checks,omitzero"`
	LinearizabilityMetaChecks   int64   `json:"linearizability_meta_checks,omitzero"`
	LinearizabilityOps          int64   `json:"linearizability_ops,omitzero"`
	LinearizabilityNotChecked   int64   `json:"linearizability_not_checked,omitzero"`
	LinearizabilityInconclusive int64   `json:"linearizability_inconclusive,omitzero"`
	HTTPReqs                    int64   `json:"http_reqs"`
	HTTP5xx                     int64   `json:"http_5xx"`
	HTTPBodyErrs                int64   `json:"http_body_errs,omitzero"`
	WSDrops                     int64   `json:"ws_drops"`
	PeakStatsRSSKB              int64   `json:"peak_stats_rss_kb"`
	Failures                    int     `json:"failures"`
	FirstFailure                string  `json:"first_failure,omitempty"`
	FailureBundle               string  `json:"failure_bundle,omitempty"`
	AppCount                    int     `json:"app_count,omitzero"`
	InvariantChecksPassed       int64   `json:"invariant_checks_passed,omitzero"`
	Result                      string  `json:"result"`
	Drained                     bool    `json:"drained,omitzero"`
}
