package ui

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

const (
	chartWidth   = 760.0
	chartHeight  = 200.0
	chartPadL    = 48.0
	chartPadR    = 14.0
	chartPadT    = 18.0
	chartPadB    = 28.0
	chartPlotW   = chartWidth - chartPadL - chartPadR
	chartPlotH   = chartHeight - chartPadT - chartPadB
	chartBottomY = chartPadT + chartPlotH
)

// GridLine is a horizontal y-axis rule with a formatted tick label.
type GridLine struct {
	Y     string
	Label string
}

// XLabel is a formatted timestamp tick along the x-axis.
type XLabel struct {
	X     string
	Label string
}

// MarkerLine is a vertical deploy annotation drawn across a time-series chart.
type MarkerLine struct {
	X       string
	Color   string
	Short   string
	Tooltip string
}

// TrafficBar is one bucket bar in the traffic & 5xx chart.
type TrafficBar struct {
	X       string
	W       string
	TotalY  string
	TotalH  string
	ErrY    string
	ErrH    string
	HasErr  bool
	Tooltip string
}

// TrafficChartSpec holds precomputed SVG coordinates for the traffic bar chart.
type TrafficChartSpec struct {
	GridLines []GridLine
	Bars      []TrafficBar
	XLabels   []XLabel
	Markers   []MarkerLine
	Empty     bool
}

// LatencyDot is one non-zero p95 bucket marker on the latency chart.
type LatencyDot struct {
	CX      string
	CY      string
	Tooltip string
}

// LatencyChartSpec holds precomputed SVG coordinates for the p95 latency line chart.
type LatencyChartSpec struct {
	GridLines []GridLine
	LinePts   string
	AreaPts   string
	Dots      []LatencyDot
	XLabels   []XLabel
	Markers   []MarkerLine
	Empty     bool
}

// BuildTrafficChart computes declarative SVG geometry for requests + 5xx + deploy markers.
func BuildTrafficChart(view *store.DashboardView) TrafficChartSpec {
	spec := TrafficChartSpec{}
	if view == nil || len(view.Buckets) == 0 {
		spec.Empty = true
		return spec
	}

	var maxReq int64
	for _, b := range view.Buckets {
		if b.Requests > maxReq {
			maxReq = b.Requests
		}
	}
	spec.Empty = maxReq == 0
	topY := niceCeil(float64(maxReq), 4)
	if topY < 4 {
		topY = 4
	}

	spec.GridLines = buildGridLines(topY, func(v float64) string {
		return fmtCompactInt(int64(math.Round(v)))
	})
	spec.XLabels = buildXLabels(view.Buckets, view.Filter.Window)
	spec.Markers = buildMarkers(view.DeployMarkers, view.WindowStart, view.WindowEnd)

	n := len(view.Buckets)
	slotW := chartPlotW / float64(n)
	barW := math.Max(2.0, slotW-2.0)

	spec.Bars = make([]TrafficBar, 0, n)
	for i, b := range view.Buckets {
		x := chartPadL + float64(i)*slotW + (slotW-barW)/2
		totH := (float64(b.Requests) / topY) * chartPlotH
		if b.Requests > 0 && totH < 1.5 {
			totH = 1.5
		}
		errH := (float64(b.Error5xx) / topY) * chartPlotH
		if b.Error5xx > 0 && errH < 1.5 {
			errH = 1.5
		}
		spec.Bars = append(spec.Bars, TrafficBar{
			X:       f1(x),
			W:       f1(barW),
			TotalY:  f1(chartBottomY - totH),
			TotalH:  f1(totH),
			ErrY:    f1(chartBottomY - errH),
			ErrH:    f1(errH),
			HasErr:  b.Error5xx > 0,
			Tooltip: fmt.Sprintf("%s UTC: %d req, %d 5xx", b.Timestamp.UTC().Format("15:04"), b.Requests, b.Error5xx),
		})
	}
	return spec
}

// BuildLatencyChart computes declarative SVG geometry for p95 latency + deploy markers.
func BuildLatencyChart(view *store.DashboardView) LatencyChartSpec {
	spec := LatencyChartSpec{}
	if view == nil || len(view.Buckets) == 0 {
		spec.Empty = true
		return spec
	}

	var maxP95 float64
	for _, b := range view.Buckets {
		if b.P95MS > maxP95 {
			maxP95 = b.P95MS
		}
	}
	spec.Empty = maxP95 == 0
	topY := niceCeil(maxP95, 10)
	if topY < 10 {
		topY = 10
	}

	spec.GridLines = buildGridLines(topY, func(v float64) string {
		if v >= 1000 {
			return fmt.Sprintf("%.1fs", v/1000)
		}
		return fmt.Sprintf("%.0fms", v)
	})
	spec.XLabels = buildXLabels(view.Buckets, view.Filter.Window)
	spec.Markers = buildMarkers(view.DeployMarkers, view.WindowStart, view.WindowEnd)

	n := len(view.Buckets)
	var lineBuf, areaBuf strings.Builder
	var firstX, lastX float64
	for i, b := range view.Buckets {
		var x float64
		if n == 1 {
			x = chartPadL + chartPlotW/2
		} else {
			x = chartPadL + (float64(i)/float64(n-1))*chartPlotW
		}
		y := chartBottomY - (b.P95MS/topY)*chartPlotH
		if i == 0 {
			firstX = x
		}
		lastX = x
		if i > 0 {
			lineBuf.WriteByte(' ')
			areaBuf.WriteByte(' ')
		}
		pt := fmt.Sprintf("%s,%s", f1(x), f1(y))
		lineBuf.WriteString(pt)
		areaBuf.WriteString(pt)
		if b.Requests > 0 {
			spec.Dots = append(spec.Dots, LatencyDot{
				CX:      f1(x),
				CY:      f1(y),
				Tooltip: fmt.Sprintf("%s UTC: p95 %.1f ms (%d req)", b.Timestamp.UTC().Format("15:04"), b.P95MS, b.Requests),
			})
		}
	}
	spec.LinePts = lineBuf.String()
	spec.AreaPts = fmt.Sprintf("%s,%s %s %s,%s", f1(firstX), f1(chartBottomY), areaBuf.String(), f1(lastX), f1(chartBottomY))
	return spec
}

func buildGridLines(topY float64, fmtLabel func(float64) string) []GridLine {
	const ticks = 4
	lines := make([]GridLine, 0, ticks+1)
	for i := 0; i <= ticks; i++ {
		frac := float64(i) / float64(ticks)
		val := topY * (1 - frac)
		y := chartPadT + frac*chartPlotH
		lines = append(lines, GridLine{
			Y:     f1(y),
			Label: fmtLabel(val),
		})
	}
	return lines
}

func buildXLabels(buckets []store.TimeBucket, window string) []XLabel {
	n := len(buckets)
	if n == 0 {
		return nil
	}
	format := "15:04"
	if window == "7d" {
		format = "Jan 02"
	}
	count := min(5, n)
	out := make([]XLabel, 0, count)
	if n == 1 {
		out = append(out, XLabel{
			X:     f1(chartPadL + chartPlotW/2),
			Label: buckets[0].Timestamp.UTC().Format(format),
		})
		return out
	}
	for i := range count {
		idx := (i * (n - 1)) / (count - 1)
		x := chartPadL + (float64(idx)/float64(n-1))*chartPlotW
		out = append(out, XLabel{
			X:     f1(x),
			Label: buckets[idx].Timestamp.UTC().Format(format),
		})
	}
	return out
}

const minMarkerGapPx = 8.0

type markerCluster struct {
	anchorX     float64
	latestX     float64
	latest      store.DeployMarker
	count       int64
	failedCount int64
	warnCount   int64
}

func buildMarkers(markers []store.DeployMarker, winStart, winEnd time.Time) []MarkerLine {
	span := winEnd.Sub(winStart).Seconds()
	if span <= 0 || len(markers) == 0 {
		return nil
	}
	clusters := clusterMarkers(markers, winStart, span)
	out := make([]MarkerLine, 0, len(clusters))
	for _, c := range clusters {
		out = append(out, formatMarkerLine(c))
	}
	return out
}

func clusterMarkers(markers []store.DeployMarker, winStart time.Time, span float64) []markerCluster {
	maxClusters := int(math.Ceil(chartPlotW/minMarkerGapPx)) + 2
	clusters := make([]markerCluster, 0, min(len(markers), maxClusters))
	for _, m := range markers {
		frac := m.Timestamp.Sub(winStart).Seconds() / span
		if frac < 0 || frac > 1 {
			continue
		}
		x := chartPadL + frac*chartPlotW
		cnt, failed, warn := markerOutcomeCounts(m)
		if n := len(clusters); n > 0 && math.Abs(x-clusters[n-1].anchorX) < minMarkerGapPx {
			c := &clusters[n-1]
			c.count += cnt
			c.failedCount += failed
			c.warnCount += warn
			if !m.Timestamp.Before(c.latest.Timestamp) {
				c.latest = m
				c.latestX = x
			}
			continue
		}
		clusters = append(clusters, markerCluster{
			anchorX:     x,
			latestX:     x,
			latest:      m,
			count:       cnt,
			failedCount: failed,
			warnCount:   warn,
		})
	}
	return clusters
}

func markerOutcomeCounts(m store.DeployMarker) (cnt, failed, warn int64) {
	cnt = max(m.Count, 1)
	failed = m.FailedCount
	warn = m.WarnCount
	if m.Count <= 0 {
		switch m.Result {
		case "failed", "error":
			failed = 1
		case "ok", "":
		default:
			warn = 1
		}
	}
	return cnt, failed, warn
}

func formatMarkerLine(c markerCluster) MarkerLine {
	color := "var(--ink-soft)" // successful deploys stay neutral; only failures/warnings get signal colour
	switch {
	case c.failedCount > 0:
		color = "var(--deny)"
	case c.warnCount > 0:
		color = "var(--warn)"
	}
	m := c.latest
	short := m.App
	if m.GitSHA != "" {
		short += "@" + shortSHA(m.GitSHA)
	}
	var tooltip string
	if c.count == 1 {
		slotInfo := m.SlotTo
		if m.SlotFrom != "" && m.SlotTo != "" {
			slotInfo = m.SlotFrom + "→" + m.SlotTo
		}
		tooltip = fmt.Sprintf("%s UTC deploy %s (%s) %s", m.Timestamp.UTC().Format("15:04:05"), short, slotInfo, m.Result)
	} else {
		okCount := max(c.count-c.failedCount-c.warnCount, 0)
		var breakdown []string
		if okCount > 0 {
			breakdown = append(breakdown, fmt.Sprintf("%d ok", okCount))
		}
		if c.failedCount > 0 {
			breakdown = append(breakdown, fmt.Sprintf("%d failed", c.failedCount))
		}
		if c.warnCount > 0 {
			breakdown = append(breakdown, fmt.Sprintf("%d warn", c.warnCount))
		}
		tooltip = fmt.Sprintf("%s UTC: %d deploys (%s) · latest %s", m.Timestamp.UTC().Format("15:04"), c.count, strings.Join(breakdown, ", "), short)
	}
	return MarkerLine{
		X:       f1(c.latestX),
		Color:   color,
		Short:   short,
		Tooltip: tooltip,
	}
}

func niceCeil(maxVal, minStep float64) float64 {
	if maxVal <= 0 {
		return minStep
	}
	exp := math.Pow(10, math.Floor(math.Log10(maxVal)))
	norm := maxVal / exp
	var nice float64
	switch {
	case norm <= 1.2:
		nice = 1.2
	case norm <= 2:
		nice = 2
	case norm <= 5:
		nice = 5
	default:
		nice = 10
	}
	return math.Max(minStep, nice*exp)
}

func f1(v float64) string {
	return fmt.Sprintf("%.1f", v)
}

func fmtCompactInt(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func fmtMS(v float64) string {
	if v == 0 {
		return "0 ms"
	}
	if v >= 1000 {
		return fmt.Sprintf("%.2f s", v/1000)
	}
	if v >= 100 {
		return fmt.Sprintf("%.0f ms", v)
	}
	return fmt.Sprintf("%.1f ms", v)
}

func fmtMB(v float64) string {
	if v == 0 {
		return "—"
	}
	if v >= 1024 {
		return fmt.Sprintf("%.2f GB", v/1024)
	}
	return fmt.Sprintf("%.1f MB", v)
}

func fmtPct(v float64) string {
	if v == 0 {
		return "0%"
	}
	if v < 0.1 {
		return "<0.1%"
	}
	return fmt.Sprintf("%.1f%%", v)
}

func fmtDurationMS(ms int64) string {
	if ms <= 0 {
		return "—"
	}
	if ms >= 1000 {
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	}
	return fmt.Sprintf("%dms", ms)
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

func slotTransition(from, to string) string {
	if from != "" && to != "" {
		return from + " → " + to
	}
	if to != "" {
		return to
	}
	return "—"
}

func resultClass(res string) string {
	switch res {
	case "ok":
		return "badge badge-ok"
	case "failed", "error":
		return "badge badge-err"
	default:
		return "badge badge-warn"
	}
}

func levelClass(lvl string) string {
	switch strings.ToLower(lvl) {
	case "error", "fatal", "err":
		return "badge badge-err"
	case "warn", "warning":
		return "badge badge-warn"
	default:
		return "badge badge-info"
	}
}

func windowBtnClass(active, current string) string {
	if active == current {
		return "win-btn active"
	}
	return "win-btn"
}
