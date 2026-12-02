package o11y

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

const (
	// MaxRowsPerBatch caps rows decoded from a single OTLP or Prometheus request.
	MaxRowsPerBatch = 5000
	maxFieldLen     = 512
)

// DecodeTraces parses an OTLP/HTTP ExportTraceServiceRequest (protobuf or JSON)
// and stamps every span with canonical app.
func DecodeTraces(app, contentType string, body []byte, now time.Time) ([]store.OTLPSpanRow, error) {
	if isJSONContentType(contentType) {
		return decodeTracesJSON(app, body, now)
	}
	return decodeTracesProto(app, body, now)
}

// DecodeMetrics parses an OTLP/HTTP ExportMetricsServiceRequest (protobuf or JSON)
// and stamps every data point with canonical app.
func DecodeMetrics(app, contentType string, body []byte, now time.Time) ([]store.AppMetricRow, error) {
	if isJSONContentType(contentType) {
		return decodeMetricsJSON(app, body, now)
	}
	return decodeMetricsProto(app, body, now)
}

// DecodeLogs parses an OTLP/HTTP ExportLogsServiceRequest (protobuf or JSON)
// into AppEventRow entries stamped with canonical app.
func DecodeLogs(app, contentType string, body []byte, now time.Time) ([]store.AppEventRow, error) {
	if isJSONContentType(contentType) {
		return decodeLogsJSON(app, body, now)
	}
	return decodeLogsProto(app, body, now)
}

// DecodePrometheus parses Prometheus/OpenMetrics text exposition lines into AppMetricRow entries.
func DecodePrometheus(app string, body []byte, now time.Time) []store.AppMetricRow {
	var out []store.AppMetricRow
	for line := range strings.SplitSeq(string(body), "\n") {
		if len(out) >= MaxRowsPerBatch {
			break
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		row, ok := parsePromLine(app, line, now)
		if ok {
			out = append(out, row)
		}
	}
	return out
}

func parsePromLine(app, line string, now time.Time) (store.AppMetricRow, bool) {
	var name, labels, rest string
	if idx := strings.IndexByte(line, '{'); idx > 0 {
		end := strings.IndexByte(line[idx:], '}')
		if end < 0 {
			return store.AppMetricRow{}, false
		}
		name = strings.TrimSpace(line[:idx])
		labels = truncate(line[idx+1:idx+end], maxFieldLen)
		rest = strings.TrimSpace(line[idx+end+1:])
	} else {
		var ok bool
		name, rest, ok = strings.Cut(line, " ")
		if !ok {
			name, rest, ok = strings.Cut(line, "\t")
		}
		if !ok {
			return store.AppMetricRow{}, false
		}
		rest = strings.TrimSpace(rest)
	}
	if name == "" || rest == "" {
		return store.AppMetricRow{}, false
	}
	valTok, _, _ := strings.Cut(rest, " ")
	val, err := strconv.ParseFloat(valTok, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return store.AppMetricRow{}, false
	}
	return store.AppMetricRow{
		Timestamp: now.UTC(),
		App:       app,
		Name:      truncate(name, maxFieldLen),
		Labels:    labels,
		Value:     val,
		Source:    "prom",
	}, true
}

func isJSONContentType(ct string) bool {
	return strings.Contains(strings.ToLower(ct), "json")
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

func unixNanoToTime(ns uint64, fallback time.Time) time.Time {
	if ns == 0 {
		return fallback.UTC()
	}
	return time.Unix(0, int64(ns)).UTC() //nolint:gosec // G115: OTLP unix nano fits int64 until year 2262
}

// --- OTLP JSON decoders ---

type otlpTracesJSON struct {
	ResourceSpans []struct {
		ScopeSpans []struct {
			Spans []struct {
				TraceID           string `json:"traceId"`
				SpanID            string `json:"spanId"`
				Name              string `json:"name"`
				StartTimeUnixNano string `json:"startTimeUnixNano"`
				EndTimeUnixNano   string `json:"endTimeUnixNano"`
				Status            struct {
					Code int32 `json:"code"`
				} `json:"status"`
			} `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

func decodeTracesJSON(app string, body []byte, now time.Time) ([]store.OTLPSpanRow, error) {
	var req otlpTracesJSON
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("decode otlp traces json: %w", err)
	}
	var out []store.OTLPSpanRow
	for _, rs := range req.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				if len(out) >= MaxRowsPerBatch {
					return out, nil
				}
				startNS, _ := strconv.ParseUint(sp.StartTimeUnixNano, 10, 64)
				endNS, _ := strconv.ParseUint(sp.EndTimeUnixNano, 10, 64)
				var durMS float64
				if endNS > startNS {
					durMS = float64(endNS-startNS) / 1e6
				}
				out = append(out, store.OTLPSpanRow{
					Timestamp:  unixNanoToTime(startNS, now),
					App:        app,
					TraceID:    truncate(sp.TraceID, 64),
					SpanID:     truncate(sp.SpanID, 32),
					Name:       truncate(sp.Name, maxFieldLen),
					DurationMS: durMS,
					StatusCode: sp.Status.Code,
				})
			}
		}
	}
	return out, nil
}

type otlpNumberDPJSON struct {
	TimeUnixNano string   `json:"timeUnixNano"`
	AsDouble     *float64 `json:"asDouble"`
	AsInt        string   `json:"asInt"`
}

type otlpMetricsJSON struct {
	ResourceMetrics []struct {
		ScopeMetrics []struct {
			Metrics []struct {
				Name  string `json:"name"`
				Gauge *struct {
					DataPoints []otlpNumberDPJSON `json:"dataPoints"`
				} `json:"gauge"`
				Sum *struct {
					DataPoints []otlpNumberDPJSON `json:"dataPoints"`
				} `json:"sum"`
			} `json:"metrics"`
		} `json:"scopeMetrics"`
	} `json:"resourceMetrics"`
}

func decodeMetricsJSON(app string, body []byte, now time.Time) ([]store.AppMetricRow, error) {
	var req otlpMetricsJSON
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("decode otlp metrics json: %w", err)
	}
	var out []store.AppMetricRow
	appendDPs := func(metricName string, dps []otlpNumberDPJSON) {
		for _, dp := range dps {
			if len(out) >= MaxRowsPerBatch {
				return
			}
			var val float64
			if dp.AsDouble != nil {
				val = *dp.AsDouble
			} else if dp.AsInt != "" {
				if iv, err := strconv.ParseInt(dp.AsInt, 10, 64); err == nil {
					val = float64(iv)
				}
			}
			if math.IsNaN(val) || math.IsInf(val, 0) {
				continue
			}
			tsNS, _ := strconv.ParseUint(dp.TimeUnixNano, 10, 64)
			out = append(out, store.AppMetricRow{
				Timestamp: unixNanoToTime(tsNS, now),
				App:       app,
				Name:      truncate(metricName, maxFieldLen),
				Value:     val,
				Source:    "otlp",
			})
		}
	}
	for _, rm := range req.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Gauge != nil {
					appendDPs(m.Name, m.Gauge.DataPoints)
				}
				if m.Sum != nil {
					appendDPs(m.Name, m.Sum.DataPoints)
				}
			}
		}
	}
	return out, nil
}

type otlpLogsJSON struct {
	ResourceLogs []struct {
		ScopeLogs []struct {
			LogRecords []struct {
				TimeUnixNano string `json:"timeUnixNano"`
				SeverityText string `json:"severityText"`
				TraceID      string `json:"traceId"`
				Body         struct {
					StringValue string `json:"stringValue"`
				} `json:"body"`
			} `json:"logRecords"`
		} `json:"scopeLogs"`
	} `json:"resourceLogs"`
}

func decodeLogsJSON(app string, body []byte, now time.Time) ([]store.AppEventRow, error) {
	var req otlpLogsJSON
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("decode otlp logs json: %w", err)
	}
	var out []store.AppEventRow
	for _, rl := range req.ResourceLogs {
		for _, sl := range rl.ScopeLogs {
			for _, lr := range sl.LogRecords {
				if len(out) >= MaxRowsPerBatch {
					return out, nil
				}
				tsNS, _ := strconv.ParseUint(lr.TimeUnixNano, 10, 64)
				attrs := ""
				if lr.TraceID != "" {
					attrs = fmt.Sprintf(`{"trace_id":%q}`, truncate(lr.TraceID, 64))
				}
				out = append(out, store.AppEventRow{
					Timestamp: unixNanoToTime(tsNS, now),
					App:       app,
					Role:      "o11y",
					Stream:    "otlp",
					Event:     "otlp.log",
					Level:     truncate(strings.ToLower(lr.SeverityText), 16),
					Message:   truncate(lr.Body.StringValue, maxFieldLen),
					Attrs:     attrs,
				})
			}
		}
	}
	return out, nil
}

// --- Minimal zero-dependency OTLP protobuf wire decoders ---

func walkProtoFields(b []byte, fn func(fieldNum int, wireType int, val uint64, raw []byte) error) error {
	for len(b) > 0 {
		fieldNum, wireType, val, raw, rest, err := readProtoField(b)
		if err != nil {
			return err
		}
		b = rest
		if err := fn(fieldNum, wireType, val, raw); err != nil {
			return err
		}
	}
	return nil
}

func readProtoField(b []byte) (fieldNum, wireType int, val uint64, raw, rest []byte, err error) {
	tag, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, 0, 0, nil, nil, fmt.Errorf("invalid protobuf tag")
	}
	b = b[n:]
	fieldNum = int(tag >> 3)
	wireType = int(tag & 0x7)
	switch wireType {
	case 0: // varint
		v, m := binary.Uvarint(b)
		if m <= 0 {
			return 0, 0, 0, nil, nil, fmt.Errorf("invalid varint for field %d", fieldNum)
		}
		return fieldNum, wireType, v, nil, b[m:], nil
	case 1: // 64-bit
		if len(b) < 8 {
			return 0, 0, 0, nil, nil, fmt.Errorf("truncated fixed64 for field %d", fieldNum)
		}
		return fieldNum, wireType, binary.LittleEndian.Uint64(b[:8]), nil, b[8:], nil
	case 2: // length-delimited
		l, m := binary.Uvarint(b)
		rem := len(b) - m
		if m <= 0 || rem < 0 || l > uint64(rem) {
			return 0, 0, 0, nil, nil, fmt.Errorf("invalid length-delimited field %d", fieldNum)
		}
		nBytes := int(l) //nolint:gosec // G115: bounded by rem <= len(b)
		return fieldNum, wireType, 0, b[m : m+nBytes], b[m+nBytes:], nil
	case 5: // 32-bit
		if len(b) < 4 {
			return 0, 0, 0, nil, nil, fmt.Errorf("truncated fixed32 for field %d", fieldNum)
		}
		return fieldNum, wireType, uint64(binary.LittleEndian.Uint32(b[:4])), nil, b[4:], nil
	default:
		return 0, 0, 0, nil, nil, fmt.Errorf("unsupported protobuf wire type %d", wireType)
	}
}

func decodeTracesProto(app string, body []byte, now time.Time) ([]store.OTLPSpanRow, error) {
	var out []store.OTLPSpanRow
	err := walkProtoFields(body, func(f, wt int, _ uint64, rsBytes []byte) error {
		if f != 1 || wt != 2 {
			return nil
		}
		return walkProtoFields(rsBytes, func(f2, wt2 int, _ uint64, ssBytes []byte) error {
			if f2 != 2 || wt2 != 2 {
				return nil
			}
			return walkProtoFields(ssBytes, func(f3, wt3 int, _ uint64, spBytes []byte) error {
				if f3 != 2 || wt3 != 2 || len(out) >= MaxRowsPerBatch {
					return nil
				}
				sp, err := parseProtoSpan(app, spBytes, now)
				if err != nil {
					return err
				}
				out = append(out, sp)
				return nil
			})
		})
	})
	return out, err
}

func parseProtoSpan(app string, b []byte, now time.Time) (store.OTLPSpanRow, error) {
	var traceID, spanID, name string
	var startNS, endNS uint64
	var statusCode int32
	err := walkProtoFields(b, func(f, wt int, v uint64, raw []byte) error {
		switch {
		case f == 1 && wt == 2:
			traceID = hex.EncodeToString(raw)
		case f == 2 && wt == 2:
			spanID = hex.EncodeToString(raw)
		case f == 5 && wt == 2:
			name = truncate(string(raw), maxFieldLen)
		case f == 7 && wt == 1:
			startNS = v
		case f == 8 && wt == 1:
			endNS = v
		case f == 15 && wt == 2:
			_ = walkProtoFields(raw, func(sf, swt int, sv uint64, _ []byte) error {
				if sf == 3 && swt == 0 {
					statusCode = int32(sv) //nolint:gosec // G115: OTLP status code is 0..2
				}
				return nil
			})
		}
		return nil
	})
	var durMS float64
	if endNS > startNS {
		durMS = float64(endNS-startNS) / 1e6
	}
	return store.OTLPSpanRow{
		Timestamp:  unixNanoToTime(startNS, now),
		App:        app,
		TraceID:    truncate(traceID, 64),
		SpanID:     truncate(spanID, 32),
		Name:       name,
		DurationMS: durMS,
		StatusCode: statusCode,
	}, err
}

func decodeMetricsProto(app string, body []byte, now time.Time) ([]store.AppMetricRow, error) {
	var out []store.AppMetricRow
	err := walkProtoFields(body, func(f, wt int, _ uint64, rmBytes []byte) error {
		if f != 1 || wt != 2 {
			return nil
		}
		return walkProtoFields(rmBytes, func(f2, wt2 int, _ uint64, smBytes []byte) error {
			if f2 != 2 || wt2 != 2 {
				return nil
			}
			return walkProtoFields(smBytes, func(f3, wt3 int, _ uint64, mBytes []byte) error {
				if f3 != 2 || wt3 != 2 || len(out) >= MaxRowsPerBatch {
					return nil
				}
				rows, err := parseProtoMetric(app, mBytes, now, MaxRowsPerBatch-len(out))
				if err != nil {
					return err
				}
				out = append(out, rows...)
				return nil
			})
		})
	})
	return out, err
}

func parseProtoMetric(app string, b []byte, now time.Time, limit int) ([]store.AppMetricRow, error) {
	var name string
	var dpBlobs [][]byte
	err := walkProtoFields(b, func(f, wt int, _ uint64, raw []byte) error {
		switch {
		case f == 1 && wt == 2:
			name = truncate(string(raw), maxFieldLen)
		case (f == 5 || f == 7) && wt == 2: // Gauge (5) or Sum (7)
			return walkProtoFields(raw, func(df, dwt int, _ uint64, dpRaw []byte) error {
				if df == 1 && dwt == 2 && len(dpBlobs) < limit {
					dpBlobs = append(dpBlobs, dpRaw)
				}
				return nil
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]store.AppMetricRow, 0, len(dpBlobs))
	for _, dpRaw := range dpBlobs {
		var tsNS uint64
		var val float64
		hasVal := false
		_ = walkProtoFields(dpRaw, func(f, wt int, v uint64, _ []byte) error {
			switch {
			case f == 3 && wt == 1:
				tsNS = v
			case f == 4 && wt == 1:
				val = math.Float64frombits(v)
				hasVal = true
			case f == 6 && wt == 1:
				val = float64(int64(v)) //nolint:gosec // G115: sfixed64 wire encoding
				hasVal = true
			}
			return nil
		})
		if !hasVal || math.IsNaN(val) || math.IsInf(val, 0) {
			continue
		}
		out = append(out, store.AppMetricRow{
			Timestamp: unixNanoToTime(tsNS, now),
			App:       app,
			Name:      name,
			Value:     val,
			Source:    "otlp",
		})
	}
	return out, nil
}

func decodeLogsProto(app string, body []byte, now time.Time) ([]store.AppEventRow, error) {
	var out []store.AppEventRow
	err := walkProtoFields(body, func(f, wt int, _ uint64, rlBytes []byte) error {
		if f != 1 || wt != 2 {
			return nil
		}
		return walkProtoFields(rlBytes, func(f2, wt2 int, _ uint64, slBytes []byte) error {
			if f2 != 2 || wt2 != 2 {
				return nil
			}
			return walkProtoFields(slBytes, func(f3, wt3 int, _ uint64, lrBytes []byte) error {
				if f3 != 2 || wt3 != 2 || len(out) >= MaxRowsPerBatch {
					return nil
				}
				ev, err := parseProtoLogRecord(app, lrBytes, now)
				if err != nil {
					return err
				}
				out = append(out, ev)
				return nil
			})
		})
	})
	return out, err
}

func parseProtoLogRecord(app string, b []byte, now time.Time) (store.AppEventRow, error) {
	var tsNS uint64
	var sev, msg, traceID string
	err := walkProtoFields(b, func(f, wt int, v uint64, raw []byte) error {
		switch {
		case f == 1 && wt == 1:
			tsNS = v
		case f == 3 && wt == 2:
			sev = truncate(strings.ToLower(string(raw)), 16)
		case f == 5 && wt == 2:
			_ = walkProtoFields(raw, func(bf, bwt int, _ uint64, braw []byte) error {
				if bf == 1 && bwt == 2 {
					msg = truncate(string(braw), maxFieldLen)
				}
				return nil
			})
		case f == 9 && wt == 2:
			traceID = hex.EncodeToString(raw)
		}
		return nil
	})
	attrs := ""
	if traceID != "" {
		attrs = fmt.Sprintf(`{"trace_id":%q}`, truncate(traceID, 64))
	}
	return store.AppEventRow{
		Timestamp: unixNanoToTime(tsNS, now),
		App:       app,
		Role:      "o11y",
		Stream:    "otlp",
		Event:     "otlp.log",
		Level:     sev,
		Message:   msg,
		Attrs:     attrs,
	}, err
}
