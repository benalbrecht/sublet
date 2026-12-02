package main

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// historyRecord mirrors test/soak/harness.go's soakHistoryRecord.
type historyRecord struct {
	TS                    string  `json:"ts"`
	RunID                 string  `json:"run_id"`
	Host                  string  `json:"host,omitempty"`
	OS                    string  `json:"os,omitempty"`
	Profile               string  `json:"profile,omitempty"`
	GitSHA                string  `json:"git_sha"`
	Suite                 string  `json:"suite"`
	Seed                  int64   `json:"seed"`
	Result                string  `json:"result"`
	DurationS             float64 `json:"duration_s"`
	Batches               int     `json:"batches,omitzero"`
	Cases                 int     `json:"cases,omitzero"`
	OpsTotal              int64   `json:"ops_total"`
	Deploys               int64   `json:"deploys"`
	Rollbacks             int64   `json:"rollbacks"`
	NemesisTotal          int64   `json:"nemesis_total"`
	PauseSameApp          int64   `json:"pause_same_app,omitzero"`
	PauseDomainClaim      int64   `json:"pause_domain_claim,omitzero"`
	PauseEgress           int64   `json:"pause_egress,omitzero"`
	AsyncOverlaps         int64   `json:"async_overlaps,omitzero"`
	IsolationChecks       int64   `json:"isolation_checks"`
	HTTPReqs              int64   `json:"http_reqs"`
	HTTP5xx               int64   `json:"http_5xx"`
	HTTPBodyErrs          int64   `json:"http_body_errs"`
	WSDrops               int64   `json:"ws_drops"`
	PeakStatsRSSKB        int64   `json:"peak_stats_rss_kb"`
	Failures              int     `json:"failures"`
	FirstFailure          string  `json:"first_failure,omitempty"`
	FailureBundle         string  `json:"failure_bundle,omitempty"`
	AppCount              int     `json:"app_count"`
	InvariantChecksPassed int64   `json:"invariant_checks_passed"`
	Drained               bool    `json:"drained,omitzero"`
}

// mergeHistoryFile merges remotePath into localPath, deduplicating by run_id
// (or exact raw line when run_id is absent) and writing atomically.
func mergeHistoryFile(localPath, remotePath string) error {
	var records []string
	byID := make(map[string]int)
	seenRaw := make(map[string]struct{})

	ingest := func(path string) error {
		data, err := os.ReadFile(path) // #nosec G304 -- local soak ledger path
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			raw := strings.TrimSpace(line)
			if raw == "" {
				continue
			}
			var hdr struct {
				RunID string `json:"run_id"`
			}
			if err := json.Unmarshal([]byte(raw), &hdr); err == nil && hdr.RunID != "" {
				if idx, ok := byID[hdr.RunID]; ok {
					records[idx] = raw
				} else {
					byID[hdr.RunID] = len(records)
					records = append(records, raw)
				}
				continue
			}
			if _, ok := seenRaw[raw]; !ok {
				seenRaw[raw] = struct{}{}
				records = append(records, raw)
			}
		}
		return nil
	}

	if err := ingest(localPath); err != nil {
		return err
	}
	if err := ingest(remotePath); err != nil {
		return err
	}
	if len(records) == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(localPath), 0o750); err != nil {
		return err
	}
	out := strings.Join(records, "\n") + "\n"
	return atomicWriteFile(localPath, []byte(out))
}

func readHistoryRecords(path string) ([]historyRecord, error) {
	data, err := os.ReadFile(path) // #nosec G304,G703 -- local soak ledger path from CLI arg
	if err != nil {
		return nil, err
	}
	var rows []historyRecord
	for line := range strings.SplitSeq(string(data), "\n") {
		raw := strings.TrimSpace(line)
		if raw == "" {
			continue
		}
		var r historyRecord
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			return nil, fmt.Errorf("parse history record: %w", err)
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// detectNewFailures compares failing records in histPath against seenPath,
// returning newly discovered failures and updating seenPath.
func detectNewFailures(histPath, seenPath string) ([]historyRecord, error) {
	seen := make(map[string]struct{})
	if data, err := os.ReadFile(seenPath); err == nil { // #nosec G304 -- local .soak/.seen_failures
		for line := range strings.SplitSeq(string(data), "\n") {
			if s := strings.TrimSpace(line); s != "" {
				seen[s] = struct{}{}
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	rows, err := readHistoryRecords(histPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var newFails []historyRecord
	allFails := make(map[string]struct{}, len(seen))
	for id := range seen {
		allFails[id] = struct{}{}
	}

	for _, r := range rows {
		if r.Result == "pass" {
			continue
		}
		rid := cmp.Or(r.RunID, fmt.Sprintf("%s-%s-%d", r.TS, r.Suite, r.Seed))
		if _, ok := seen[rid]; !ok {
			newFails = append(newFails, r)
		}
		allFails[rid] = struct{}{}
	}

	if len(newFails) > 0 {
		ids := slices.Sorted(maps.Keys(allFails))
		if err := os.MkdirAll(filepath.Dir(seenPath), 0o750); err != nil {
			return nil, err
		}
		if err := atomicWriteFile(seenPath, []byte(strings.Join(ids, "\n")+"\n")); err != nil {
			return nil, err
		}
	}
	return newFails, nil
}

type hostAggregate struct {
	runs     int
	pass     int
	fail     int
	dur      float64
	osSet    map[string]struct{}
	profiles map[string]struct{}
}

type shaAggregate struct {
	runs int
	pass int
	fail int
	dur  float64
}

type historySummary struct {
	dur                                                         float64
	passed                                                      int
	ops, deploys, rollbacks, nemesis, iso                       int64
	pauseSameApp, pauseDomainClaim, pauseEgress, asyncOverlaps  int64
	httpReqs, http5xx, httpBodyErrs, wsDrops, peakStatsRSSBytes int64
	byHost                                                      map[string]*hostAggregate
	bySHA                                                       map[string]*shaAggregate
	shaOrder                                                    []string
}

func summarizeHistory(rows []historyRecord) historySummary {
	s := historySummary{
		byHost: make(map[string]*hostAggregate),
		bySHA:  make(map[string]*shaAggregate),
	}
	for _, r := range rows {
		s.dur += r.DurationS
		isPass := r.Result == "pass"
		if isPass {
			s.passed++
		}
		s.ops += r.OpsTotal
		s.deploys += r.Deploys
		s.rollbacks += r.Rollbacks
		s.nemesis += r.NemesisTotal
		s.pauseSameApp += r.PauseSameApp
		s.pauseDomainClaim += r.PauseDomainClaim
		s.pauseEgress += r.PauseEgress
		s.asyncOverlaps += r.AsyncOverlaps
		s.iso += r.IsolationChecks
		s.httpReqs += r.HTTPReqs
		s.http5xx += r.HTTP5xx
		s.httpBodyErrs += r.HTTPBodyErrs
		s.wsDrops += r.WSDrops
		s.peakStatsRSSBytes = max(s.peakStatsRSSBytes, r.PeakStatsRSSKB)
		s.recordHost(r, isPass)
		s.recordSHA(r, isPass)
	}
	return s
}

func (s *historySummary) recordHost(r historyRecord, isPass bool) {
	h := cmp.Or(r.Host, "(legacy)")
	ha, ok := s.byHost[h]
	if !ok {
		ha = &hostAggregate{osSet: make(map[string]struct{}), profiles: make(map[string]struct{})}
		s.byHost[h] = ha
	}
	ha.runs++
	ha.dur += r.DurationS
	if isPass {
		ha.pass++
	} else {
		ha.fail++
	}
	if r.OS != "" {
		ha.osSet[r.OS] = struct{}{}
	}
	if r.Profile != "" {
		ha.profiles[r.Profile] = struct{}{}
	}
}

func (s *historySummary) recordSHA(r historyRecord, isPass bool) {
	sha := cmp.Or(r.GitSHA, "unknown")
	sa, ok := s.bySHA[sha]
	if !ok {
		sa = &shaAggregate{}
		s.bySHA[sha] = sa
	}
	sa.runs++
	sa.dur += r.DurationS
	if isPass {
		sa.pass++
	} else {
		sa.fail++
	}
	if idx := slices.Index(s.shaOrder, sha); idx >= 0 {
		s.shaOrder = slices.Delete(s.shaOrder, idx, idx+1)
	}
	s.shaOrder = append(s.shaOrder, sha)
}

func printStats(w io.Writer, path string) error {
	rows, err := readHistoryRecords(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("no soak history found at %s", path)
		}
		return err
	}
	if len(rows) == 0 {
		_, err = fmt.Fprintf(w, "No soak records in %s\n", path)
		return err
	}

	s := summarizeHistory(rows)
	failed := len(rows) - s.passed
	_, _ = fmt.Fprintf(w, "Soak runs:        %d (%d pass, %d fail)\n", len(rows), s.passed, failed)
	_, _ = fmt.Fprintf(w, "Cumulative time:  %.2f h (%.1f s)\n", s.dur/3600.0, s.dur)
	_, _ = fmt.Fprintf(w, "Operations:       %d (deploys=%d, rollbacks=%d, nemesis=%d, isolation=%d)\n", s.ops, s.deploys, s.rollbacks, s.nemesis, s.iso)
	if s.pauseSameApp > 0 || s.pauseDomainClaim > 0 || s.pauseEgress > 0 || s.asyncOverlaps > 0 {
		_, _ = fmt.Fprintf(w, "Jepsen nemeses:   pause_same_app=%d, pause_domain_claim=%d, pause_egress=%d, async_overlaps=%d\n",
			s.pauseSameApp, s.pauseDomainClaim, s.pauseEgress, s.asyncOverlaps)
	}
	_, _ = fmt.Fprintf(w, "Live prober:      http_reqs=%d, http_5xx=%d, body_errs=%d, ws_drops=%d, peak_stats_rss=%d KB\n",
		s.httpReqs, s.http5xx, s.httpBodyErrs, s.wsDrops, s.peakStatsRSSBytes)

	if _, hasLegacy := s.byHost["(legacy)"]; len(s.byHost) > 1 || !hasLegacy {
		_, _ = fmt.Fprintln(w, "\nBy host:")
		for _, h := range slices.Sorted(maps.Keys(s.byHost)) {
			ha := s.byHost[h]
			osStr := joinSortedSet(ha.osSet, "-")
			profStr := joinSortedSet(ha.profiles, "-")
			_, _ = fmt.Fprintf(w, "  %-16s  os=%-13s  profile=%-8s  %6.2fh  runs=%3d (%d pass, %d fail)\n",
				h, osStr, profStr, ha.dur/3600.0, ha.runs, ha.pass, ha.fail)
		}
	}

	_, _ = fmt.Fprintln(w, "\nBy git SHA (most recent 8):")
	startSHA := max(len(s.shaOrder)-8, 0)
	for _, sha := range s.shaOrder[startSHA:] {
		sa := s.bySHA[sha]
		_, _ = fmt.Fprintf(w, "  %-10s  %6.2fh  runs=%3d (%d pass, %d fail)\n",
			sha, sa.dur/3600.0, sa.runs, sa.pass, sa.fail)
	}

	_, _ = fmt.Fprintln(w, "\nRecent runs:")
	startRecent := max(len(rows)-12, 0)
	for _, r := range rows[startRecent:] {
		host := cmp.Or(r.Host, "-")
		prof := cmp.Or(r.Profile, "-")
		drainTag := ""
		if r.Drained {
			drainTag = "  [drained]"
		}
		_, _ = fmt.Fprintf(w, "  %s  %-14s  %-7s  %-5s  %-4s  %6.1fs  sha=%s  seed=%d  ops=%d  fail=%d%s\n",
			cmp.Or(r.TS, "?"), host, prof, cmp.Or(r.Suite, "?"), cmp.Or(r.Result, "?"),
			r.DurationS, cmp.Or(r.GitSHA, "?"), r.Seed, r.OpsTotal, r.Failures, drainTag)
	}
	return nil
}

func joinSortedSet(m map[string]struct{}, fallback string) string {
	if len(m) == 0 {
		return fallback
	}
	return strings.Join(slices.Sorted(maps.Keys(m)), ",")
}
