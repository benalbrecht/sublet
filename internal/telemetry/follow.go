package telemetry

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

const (
	defaultFollowPoll = 200 * time.Millisecond
	// webSlotIdleTimeout is how long a non-active web slot must be silent before
	// follow drops it. Apps pause between log lines during drain, so one quiet poll is not enough.
	webSlotIdleTimeout = 5 * time.Second
)

// WebLogFollow configures dual-slot follow of web-blue.log and web-green.log.
// ResolveSlot reports the current active slot ("blue" or "green"). Callers should
// stat meta.toml and skip re-parsing when the file is unchanged.
type WebLogFollow struct {
	App          string
	InitialLines int
	PollInterval time.Duration
	IdleTimeout  time.Duration
	ResolveSlot  func() (string, error)
}

// logTailer follows one log path by name: it keeps the current descriptor across
// an unlink and reopens when that path is replaced or truncated.
type logTailer struct {
	root    *os.Root
	relPath string
	label   string

	f       *os.File
	info    os.FileInfo
	reader  *bufio.Reader
	partial string
}

func newLogTailer(root *os.Root, relPath, label string) *logTailer {
	return &logTailer{root: root, relPath: relPath, label: label}
}

func (t *logTailer) close() {
	if t.f != nil {
		_ = t.f.Close()
	}
	t.f = nil
	t.info = nil
	t.reader = nil
	t.partial = ""
}

func (t *logTailer) open() error {
	if t.f != nil {
		return nil
	}
	f, err := t.root.Open(t.relPath)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	t.f = f
	t.info = info
	return nil
}

func (t *logTailer) resetReader() {
	t.reader = bufio.NewReader(t.f)
	t.partial = ""
}

func (t *logTailer) seek(off int64) error {
	if _, err := t.f.Seek(off, io.SeekStart); err != nil {
		return fmt.Errorf("seek %s: %w", t.label, err)
	}
	t.resetReader()
	return nil
}

// drain writes complete lines to out, prefixing each when prefix is non-empty.
// Any bytes read, including a partial line, count as activity.
func (t *logTailer) drain(out io.Writer, prefix string) (bool, error) {
	if t.reader == nil {
		return false, nil
	}
	activity := false
	for {
		chunk, err := t.reader.ReadString('\n')
		if len(chunk) > 0 {
			activity = true
			t.partial += chunk
			if strings.HasSuffix(t.partial, "\n") {
				line := t.partial
				if prefix != "" {
					line = prefix + line
				}
				if _, werr := io.WriteString(out, line); werr != nil {
					return activity, werr
				}
				t.partial = ""
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return activity, nil
			}
			return activity, err
		}
	}
}

// catchUp drains newly available lines. When the path is replaced or truncated, it drains
// the current descriptor once more before closing it so the last lines of an unlinked file
// are not dropped, then reads the replacement from byte 0. A missing path keeps the current descriptor.
func (t *logTailer) catchUp(out io.Writer, prefix string) (bool, error) {
	wrote, err := t.drain(out, prefix)
	if err != nil {
		return wrote, err
	}
	pending, err := t.replacementPending()
	if err != nil || !pending {
		return wrote, err
	}
	extra, err := t.drain(out, prefix)
	wrote = wrote || extra
	if err != nil {
		return wrote, err
	}
	if err := t.swapPath(); err != nil {
		return wrote, err
	}
	extra, err = t.drain(out, prefix)
	return wrote || extra, err
}

func (t *logTailer) replacementPending() (bool, error) {
	disk, err := t.root.Stat(t.relPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("stat %s: %w", t.label, err)
	}
	if t.f == nil {
		return true, nil
	}
	pos, err := t.f.Seek(0, io.SeekCurrent)
	if err != nil {
		return false, fmt.Errorf("seek %s: %w", t.label, err)
	}
	if os.SameFile(t.info, disk) && disk.Size() >= pos {
		return false, nil
	}
	return true, nil
}

func (t *logTailer) swapPath() error {
	next, err := t.root.Open(t.relPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read %s: %w", t.label, err)
	}
	info, err := next.Stat()
	if err != nil {
		_ = next.Close()
		return fmt.Errorf("stat %s: %w", t.label, err)
	}
	if t.f != nil {
		_ = t.f.Close()
	}
	t.f = next
	t.info = info
	t.resetReader()
	return nil
}

// FollowAppLogs streams one log file until ctx is canceled.
// If the file is missing, it polls until the file appears and then reads from byte 0.
// An existing file prints the trailing initialLines (or seeks to the end when initialLines is 0).
func (s *Store) FollowAppLogs(ctx context.Context, app, service string, initialLines int, pollInterval time.Duration, out io.Writer) error {
	relPath, logName, err := resolveAppLogRelPath(app, service)
	if err != nil {
		return err
	}
	t := newLogTailer(s.root, relPath, logName)
	defer t.close()

	ticker := time.NewTicker(cmp.Or(pollInterval, defaultFollowPoll))
	defer ticker.Stop()

	waited, err := t.openOrWait(ctx, ticker)
	if err != nil {
		return err
	}
	if t.f == nil {
		return nil
	}
	if waited {
		t.resetReader()
	} else if err := primeExisting(t, logName, initialLines, out); err != nil {
		return err
	}

	for {
		if _, err := t.catchUp(out, ""); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// openOrWait reports whether the open happened after at least one miss (waited).
// A false waited with a nil file means ctx ended before the file appeared.
func (t *logTailer) openOrWait(ctx context.Context, ticker *time.Ticker) (bool, error) {
	err := t.open()
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("read %s: %w", t.label, err)
	}
	for {
		select {
		case <-ctx.Done():
			return false, nil
		case <-ticker.C:
		}
		err = t.open()
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("read %s: %w", t.label, err)
		}
	}
}

func primeExisting(t *logTailer, logName string, initialLines int, out io.Writer) error {
	if initialLines > 0 {
		lines, err := readTrailingLines(t.f, initialLines)
		if err != nil {
			return fmt.Errorf("scan %s: %w", logName, err)
		}
		for _, line := range lines {
			if _, err := fmt.Fprintln(out, line); err != nil {
				return err
			}
		}
		t.resetReader()
		return nil
	}
	if _, err := t.f.Seek(0, io.SeekEnd); err != nil {
		return fmt.Errorf("seek %s: %w", logName, err)
	}
	t.resetReader()
	return nil
}

// FollowWebLogs follows both web slots. The active slot prints its trailing history.
// The other slot is snapshotted and joined only when it grows, from that baseline
// (or from byte 0 when it was absent, replaced, or truncated). A non-active slot
// is dropped after IdleTimeout with no new bytes, then re-baselined. The active
// slot is never dropped. Lines are prefixed with [blue] or [green] only while both
// slots are emitting.
func (s *Store) FollowWebLogs(ctx context.Context, cfg WebLogFollow, out io.Writer) error {
	if cfg.ResolveSlot == nil {
		return fmt.Errorf("web log follow requires a slot resolver")
	}
	f := &webFollower{
		out:     out,
		initial: cfg.InitialLines,
		idle:    cmp.Or(cfg.IdleTimeout, webSlotIdleTimeout),
		resolve: cfg.ResolveSlot,
		poll:    cmp.Or(cfg.PollInterval, defaultFollowPoll),
	}
	var err error
	if f.blue, err = newSlotWatch(s, cfg.App, "blue"); err != nil {
		return err
	}
	if f.green, err = newSlotWatch(s, cfg.App, "green"); err != nil {
		return err
	}
	defer f.blue.tail.close()
	defer f.green.tail.close()
	return f.run(ctx)
}

type webFollower struct {
	out     io.Writer
	initial int
	idle    time.Duration
	poll    time.Duration
	resolve func() (string, error)
	active  string
	blue    *slotWatch
	green   *slotWatch
}

func (f *webFollower) run(ctx context.Context) error {
	if err := f.prime(); err != nil {
		return err
	}
	if err := f.drainAll(); err != nil {
		return err
	}
	ticker := time.NewTicker(f.poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if err := f.refreshActive(); err != nil {
			return err
		}
		if err := f.blue.adopt(f.active == "blue"); err != nil {
			return err
		}
		if err := f.green.adopt(f.active == "green"); err != nil {
			return err
		}
		if err := f.drainAll(); err != nil {
			return err
		}
		now := time.Now()
		if err := f.blue.dropIfIdle(f.active == "blue", f.idle, now); err != nil {
			return err
		}
		if err := f.green.dropIfIdle(f.active == "green", f.idle, now); err != nil {
			return err
		}
	}
}

func (f *webFollower) prime() error {
	if err := f.refreshActive(); err != nil {
		return err
	}
	for _, w := range []*slotWatch{f.blue, f.green} {
		if w.slot == f.active {
			if err := w.primeActive(f.out, f.initial); err != nil {
				return err
			}
			continue
		}
		if err := w.snapshot(); err != nil {
			return err
		}
	}
	return nil
}

func (f *webFollower) refreshActive() error {
	slot, err := f.resolve()
	if err != nil {
		if f.active != "" && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	switch slot {
	case "blue", "green":
		f.active = slot
		return nil
	default:
		return fmt.Errorf("active web slot %q", slot)
	}
}

func (f *webFollower) drainAll() error {
	both := f.blue.emitting && f.green.emitting
	for _, w := range []*slotWatch{f.blue, f.green} {
		if err := w.drain(f.out, both); err != nil {
			return err
		}
	}
	return nil
}

type slotWatch struct {
	tail     *logTailer
	slot     string
	mark     os.FileInfo
	markSize int64
	emitting bool
	lastByte time.Time
}

func newSlotWatch(s *Store, app, slot string) (*slotWatch, error) {
	rel, label, err := resolveAppLogRelPath(app, "web-"+slot)
	if err != nil {
		return nil, err
	}
	return &slotWatch{tail: newLogTailer(s.root, rel, label), slot: slot}, nil
}

func (w *slotWatch) stat() (os.FileInfo, error) {
	fi, err := w.tail.root.Stat(w.tail.relPath)
	if err != nil {
		return nil, err
	}
	return fi, nil
}

func (w *slotWatch) clearMark() {
	w.mark = nil
	w.markSize = 0
}

func (w *slotWatch) snapshot() error {
	fi, err := w.stat()
	if errors.Is(err, os.ErrNotExist) {
		w.clearMark()
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", w.tail.label, err)
	}
	w.mark = fi
	w.markSize = fi.Size()
	return nil
}

func (w *slotWatch) primeActive(out io.Writer, initialLines int) error {
	err := w.tail.open()
	if errors.Is(err, os.ErrNotExist) {
		w.clearMark()
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", w.tail.label, err)
	}
	if err := primeExisting(w.tail, w.tail.label, initialLines, out); err != nil {
		return err
	}
	w.emitting = true
	w.lastByte = time.Now()
	w.mark = w.tail.info
	w.markSize = w.tail.info.Size()
	return nil
}

func (w *slotWatch) adopt(isActive bool) error {
	if w.emitting {
		return nil
	}
	fi, err := w.stat()
	if errors.Is(err, os.ErrNotExist) {
		w.clearMark()
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", w.tail.label, err)
	}
	from, read := w.offsetFor(fi, isActive)
	if !read {
		return nil
	}
	return w.startAt(from)
}

// offsetFor decides where a newly joined slot starts reading.
// A same-inode append resumes at the snapshotted size so the first candidate burst is kept.
// Absence, replacement, and truncation start at byte 0. An empty inactive file is only baselined.
func (w *slotWatch) offsetFor(fi os.FileInfo, isActive bool) (int64, bool) {
	if w.mark != nil && os.SameFile(w.mark, fi) {
		switch {
		case fi.Size() > w.markSize:
			return w.markSize, true
		case fi.Size() < w.markSize:
			if fi.Size() == 0 && !isActive {
				w.mark = fi
				w.markSize = 0
				return 0, false
			}
			return 0, true
		default:
			return 0, isActive && fi.Size() == 0
		}
	}
	if !isActive && fi.Size() == 0 {
		w.mark = fi
		w.markSize = 0
		return 0, false
	}
	return 0, true
}

func (w *slotWatch) startAt(off int64) error {
	if err := w.tail.open(); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			w.clearMark()
			return nil
		}
		return fmt.Errorf("read %s: %w", w.tail.label, err)
	}
	if err := w.tail.seek(off); err != nil {
		w.tail.close()
		return err
	}
	w.emitting = true
	w.lastByte = time.Now()
	if info, err := w.tail.f.Stat(); err == nil {
		w.mark = info
		w.markSize = info.Size()
	}
	return nil
}

func (w *slotWatch) drain(out io.Writer, both bool) error {
	if !w.emitting {
		return nil
	}
	prefix := ""
	if both {
		prefix = "[" + w.slot + "] "
	}
	wrote, err := w.tail.catchUp(out, prefix)
	if wrote {
		w.lastByte = time.Now()
	}
	return err
}

func (w *slotWatch) dropIfIdle(isActive bool, idle time.Duration, now time.Time) error {
	if !w.emitting || isActive || now.Sub(w.lastByte) < idle {
		return nil
	}
	w.tail.close()
	w.emitting = false
	return w.snapshot()
}
