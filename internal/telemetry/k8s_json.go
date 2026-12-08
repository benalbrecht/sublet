package telemetry

import (
	"bufio"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/validate"
)

// DefaultMaxPartialBytes caps any single buffered k8s-file "P" partial sequence per
// (service, stream) so newline-less container log spam cannot grow memory unboundedly.
const DefaultMaxPartialBytes = 1 << 20 // 1 MiB

// LogRecord is one logical container log entry emitted as NDJSON/JSONL by `sublet logs --json`.
type LogRecord struct {
	Timestamp string `json:"ts,omitempty"`
	Stream    string `json:"stream,omitempty"`
	Service   string `json:"service"`
	Line      string `json:"line"`
}

// WriteLogRecordJSONL marshals rec as a single newline-terminated JSON object to w.
func WriteLogRecordJSONL(w io.Writer, rec LogRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal log record: %w", err)
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err
}

// FormatLogRecordText renders a parsed LogRecord for human-readable output:
// k8s-file records emit "<prefix><ts> <stream> <line>" (with P/F partials already
// joined and the P/F tag stripped); fallback non-k8s lines emit "<prefix><line>".
func FormatLogRecordText(rec LogRecord, prefix string) string {
	if rec.Timestamp != "" && rec.Stream != "" {
		if rec.Line == "" {
			return prefix + rec.Timestamp + " " + rec.Stream
		}
		return prefix + rec.Timestamp + " " + rec.Stream + " " + rec.Line
	}
	return prefix + rec.Line
}

// WriteLogRecordText writes FormatLogRecordText(rec, prefix) followed by a newline to w.
func WriteLogRecordText(w io.Writer, rec LogRecord, prefix string) error {
	_, err := io.WriteString(w, FormatLogRecordText(rec, prefix)+"\n")
	return err
}

type partialKey struct {
	service string
	stream  string
}

type partialEntry struct {
	ts  string
	buf strings.Builder
}

// K8sLogJoiner parses Podman k8s-file CRI log lines (`<ts> <stream> <P|F> <msg>`) and
// joins consecutive "P" partial records per (service, stream) until an "F" record arrives
// or the per-partial byte cap is reached. Malformed/non-k8s lines emit as fallback records.
type K8sLogJoiner struct {
	maxPartialBytes int
	partials        map[partialKey]*partialEntry
	order           []partialKey
}

// NewK8sLogJoiner constructs a joiner with the given per-partial byte cap
// (defaulting to DefaultMaxPartialBytes when <= 0).
func NewK8sLogJoiner(maxPartialBytes int) *K8sLogJoiner {
	if maxPartialBytes <= 0 {
		maxPartialBytes = DefaultMaxPartialBytes
	}
	return &K8sLogJoiner{
		maxPartialBytes: maxPartialBytes,
		partials:        make(map[partialKey]*partialEntry),
	}
}

type parsedK8sLine struct {
	ts       string
	stream   string
	tag      string
	msg      string
	fallback bool
}

func parseK8sFileLine(raw string) parsedK8sLine {
	line := strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r")
	tsStr, rest, ok := strings.Cut(line, " ")
	if !ok {
		return parsedK8sLine{msg: line, fallback: true}
	}
	if _, err := time.Parse(time.RFC3339Nano, tsStr); err != nil {
		return parsedK8sLine{msg: line, fallback: true}
	}
	stream, rest, ok := strings.Cut(rest, " ")
	if !ok || (stream != "stdout" && stream != "stderr") {
		return parsedK8sLine{msg: line, fallback: true}
	}
	tag, msg, hasSpace := strings.Cut(rest, " ")
	if !hasSpace {
		tag = rest
		msg = ""
	}
	if tag != "P" && tag != "F" {
		return parsedK8sLine{msg: line, fallback: true}
	}
	return parsedK8sLine{
		ts:     tsStr,
		stream: stream,
		tag:    tag,
		msg:    msg,
	}
}

// Push consumes one raw line for service and returns zero or more completed LogRecords.
func (j *K8sLogJoiner) Push(service, rawLine string) []LogRecord {
	p := parseK8sFileLine(rawLine)
	if p.fallback {
		return []LogRecord{{Service: service, Line: p.msg}}
	}
	k := partialKey{service: service, stream: p.stream}
	if p.tag == "P" {
		return j.pushPartial(k, p.ts, p.msg)
	}
	return j.pushFinal(k, p.ts, p.msg)
}

func (j *K8sLogJoiner) ensurePartial(k partialKey, ts string) *partialEntry {
	if entry, ok := j.partials[k]; ok {
		return entry
	}
	entry := &partialEntry{ts: ts}
	j.partials[k] = entry
	j.order = append(j.order, k)
	return entry
}

func (j *K8sLogJoiner) deletePartial(k partialKey) {
	delete(j.partials, k)
	if idx := slices.Index(j.order, k); idx >= 0 {
		j.order = slices.Delete(j.order, idx, idx+1)
	}
}

func (j *K8sLogJoiner) pushPartial(k partialKey, ts, msg string) []LogRecord {
	var out []LogRecord
	entry := j.ensurePartial(k, ts)
	rem := msg
	for len(rem) > 0 {
		space := j.maxPartialBytes - entry.buf.Len()
		if len(rem) < space {
			entry.buf.WriteString(rem)
			return out
		}
		chunk := takeBoundedUTF8(rem, space)
		if chunk == "" && entry.buf.Len() == 0 {
			// Single UTF-8 rune larger than maxPartialBytes: consume at least one byte/rune to guarantee progress.
			chunk = rem[:min(len(rem), max(space, 1))]
		}
		if chunk != "" {
			entry.buf.WriteString(chunk)
			rem = rem[len(chunk):]
		}
		out = append(out, LogRecord{
			Timestamp: entry.ts,
			Stream:    k.stream,
			Service:   k.service,
			Line:      entry.buf.String(),
		})
		entry.buf.Reset()
		entry.ts = ts
		if len(rem) == 0 {
			j.deletePartial(k)
			return out
		}
	}
	return out
}

func (j *K8sLogJoiner) pushFinal(k partialKey, ts, msg string) []LogRecord {
	entry, hasPartial := j.partials[k]
	if !hasPartial {
		return []LogRecord{{
			Timestamp: ts,
			Stream:    k.stream,
			Service:   k.service,
			Line:      msg,
		}}
	}
	var out []LogRecord
	rem := msg
	for {
		space := j.maxPartialBytes - entry.buf.Len()
		if len(rem) <= space {
			entry.buf.WriteString(rem)
			out = append(out, LogRecord{
				Timestamp: entry.ts,
				Stream:    k.stream,
				Service:   k.service,
				Line:      entry.buf.String(),
			})
			j.deletePartial(k)
			return out
		}
		chunk := takeBoundedUTF8(rem, space)
		if chunk == "" && entry.buf.Len() == 0 {
			chunk = rem[:min(len(rem), max(space, 1))]
		}
		if chunk != "" {
			entry.buf.WriteString(chunk)
			rem = rem[len(chunk):]
		}
		out = append(out, LogRecord{
			Timestamp: entry.ts,
			Stream:    k.stream,
			Service:   k.service,
			Line:      entry.buf.String(),
		})
		entry.buf.Reset()
		entry.ts = ts
	}
}

func takeBoundedUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) == 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	return validate.TruncateUTF8(s, maxBytes)
}

// Flush emits and clears all buffered dangling partial records in deterministic order.
func (j *K8sLogJoiner) Flush() []LogRecord {
	if len(j.order) == 0 {
		return nil
	}
	out := make([]LogRecord, 0, len(j.order))
	for _, k := range j.order {
		if entry, ok := j.partials[k]; ok {
			out = append(out, LogRecord{
				Timestamp: entry.ts,
				Stream:    k.stream,
				Service:   k.service,
				Line:      entry.buf.String(),
			})
		}
	}
	clear(j.partials)
	j.order = j.order[:0]
	return out
}

// FlushService emits and clears any buffered dangling partial records for service only.
func (j *K8sLogJoiner) FlushService(service string) []LogRecord {
	if len(j.order) == 0 {
		return nil
	}
	var (
		out  []LogRecord
		kept []partialKey
	)
	for _, k := range j.order {
		if k.service != service {
			kept = append(kept, k)
			continue
		}
		if entry, ok := j.partials[k]; ok {
			out = append(out, LogRecord{
				Timestamp: entry.ts,
				Stream:    k.stream,
				Service:   k.service,
				Line:      entry.buf.String(),
			})
			delete(j.partials, k)
		}
	}
	j.order = kept
	return out
}

type logRecordRing struct {
	buf   []LogRecord
	count int
}

func newLogRecordRing(size int) *logRecordRing {
	return &logRecordRing{buf: make([]LogRecord, size)}
}

func (r *logRecordRing) push(rec LogRecord) {
	if len(r.buf) == 0 {
		return
	}
	r.buf[r.count%len(r.buf)] = rec
	r.count++
}

func (r *logRecordRing) snapshot() []LogRecord {
	if r.count == 0 || len(r.buf) == 0 {
		return nil
	}
	if r.count <= len(r.buf) {
		return slices.Clone(r.buf[:r.count])
	}
	start := r.count % len(r.buf)
	out := make([]LogRecord, 0, len(r.buf))
	out = append(out, r.buf[start:]...)
	out = append(out, r.buf[:start]...)
	return out
}

// ReadTrailingLogRecords reads r from start to EOF, joining k8s-file "P"/"F" partials
// into a bounded ring buffer of up to maxRecords logical records (flushing dangling
// partials on EOF).
func ReadTrailingLogRecords(r io.Reader, service string, maxRecords int) ([]LogRecord, error) {
	return readTrailingLogRecordsWithJoiner(r, service, maxRecords, NewK8sLogJoiner(0), true)
}

func readTrailingLogRecordsWithJoiner(r io.Reader, service string, maxRecords int, joiner *K8sLogJoiner, flushEOF bool) ([]LogRecord, error) {
	if maxRecords <= 0 {
		return nil, nil
	}
	ring := newLogRecordRing(maxRecords)
	br := bufio.NewReaderSize(r, 16*1024)
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			for _, rec := range joiner.Push(service, line) {
				ring.push(rec)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}
	if flushEOF {
		for _, rec := range joiner.Flush() {
			ring.push(rec)
		}
	}
	return ring.snapshot(), nil
}

// ReadAppLogsJSON reads up to maxRecords trailing logical k8s-file log records from
// apps/<app>/<service>.log via *os.Root.
func (s *Store) ReadAppLogsJSON(app, service string, maxRecords int) ([]LogRecord, error) {
	relPath, logName, err := resolveAppLogRelPath(app, service)
	if err != nil {
		return nil, err
	}
	if maxRecords <= 0 {
		maxRecords = 100
	}
	f, err := s.root.Open(relPath)
	if err != nil {
		return nil, fmt.Errorf("read %s for %q: %w", logName, app, err)
	}
	defer func() { _ = f.Close() }()

	svcName := strings.TrimSuffix(logName, ".log")
	recs, err := ReadTrailingLogRecords(f, svcName, maxRecords)
	if err != nil {
		return nil, fmt.Errorf("scan %s for %q: %w", logName, app, err)
	}
	return recs, nil
}
