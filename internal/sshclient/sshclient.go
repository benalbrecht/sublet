package sshclient

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
)

var (
	hostOnlyRe  = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)
	userRe      = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	remoteDirRe = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	linkDestRe  = regexp.MustCompile(`^\.\./[A-Za-z0-9._-]+$`)
)

// Client manages multiplexed SSH ControlMaster sessions and rsync uploads.
type Client struct {
	Runner     backend.Runner
	ControlDir string
	Port       int
	Identity   string
}

// Target builds a validated "<user>@<host>" SSH destination, replacing any user prefix in host.
func Target(user, host string) (string, error) {
	if !userRe.MatchString(user) {
		return "", fmt.Errorf("invalid ssh user %q", user)
	}
	host = strings.TrimSpace(host)
	if _, after, ok := strings.Cut(host, "@"); ok {
		host = after
	}
	if host == "" || strings.HasPrefix(host, "-") || !hostOnlyRe.MatchString(host) {
		return "", fmt.Errorf("invalid ssh host %q", host)
	}
	return user + "@" + host, nil
}

// ValidateTarget validates an explicit "user@host" or "host" SSH destination.
func ValidateTarget(target string) error {
	target = strings.TrimSpace(target)
	if target == "" || strings.HasPrefix(target, "-") {
		return fmt.Errorf("invalid ssh target %q", target)
	}
	if u, h, hasAt := strings.Cut(target, "@"); hasAt {
		if !userRe.MatchString(u) || h == "" || strings.HasPrefix(h, "-") || !hostOnlyRe.MatchString(h) {
			return fmt.Errorf("invalid ssh target %q", target)
		}
		return nil
	}
	if !hostOnlyRe.MatchString(target) {
		return fmt.Errorf("invalid ssh target %q", target)
	}
	return nil
}

func (c *Client) runner() backend.Runner {
	if c.Runner != nil {
		return c.Runner
	}
	return backend.ExecRunner{}
}

var (
	fallbackCtrlOnce sync.Once
	fallbackCtrlDir  string
)

func isSafeControlDir(dir string) bool {
	//nolint:gosec // G703: dir is restricted to XDG_RUNTIME_DIR or /tmp/sublet-ssh-<uid> and verified below
	fi, err := os.Lstat(dir)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

func makeFallbackControlDir(tmpBase string) string {
	if tmpBase != "" {
		if dir, err := os.MkdirTemp(tmpBase, "sublet-ssh-*"); err == nil && isSafeControlDir(dir) {
			return dir
		}
	}
	if dir, err := os.MkdirTemp("", "sublet-ssh-*"); err == nil && isSafeControlDir(dir) {
		return dir
	}
	return ""
}

func resolveControlDir(tmpBase, xdg string, cachedFallback func() string) string {
	// Keep the ControlPath directory short so "<dir>/sublet-ssh-%C.<16-char-tmp>"
	// stays under macOS's 104-byte Unix domain socket sun_path limit.
	if xdg != "" && len(xdg) <= 32 && isSafeControlDir(xdg) {
		return xdg
	}
	if tmpBase != "" {
		shortDir := filepath.Join(tmpBase, fmt.Sprintf("sublet-ssh-%d", os.Getuid()))
		_ = os.MkdirAll(shortDir, 0o700)
		if isSafeControlDir(shortDir) {
			return shortDir
		}
	}
	if cachedFallback != nil {
		return cachedFallback()
	}
	return makeFallbackControlDir(tmpBase)
}

func defaultControlDir() string {
	return resolveControlDir("/tmp", os.Getenv("XDG_RUNTIME_DIR"), func() string {
		fallbackCtrlOnce.Do(func() {
			fallbackCtrlDir = makeFallbackControlDir("/tmp")
		})
		return fallbackCtrlDir
	})
}

const staleControlSocketMinAge = 5 * time.Second

func pruneStaleControlSockets(ctx context.Context, ctrlDir string) {
	if ctrlDir == "" {
		return
	}
	entries, err := os.ReadDir(ctrlDir)
	if err != nil {
		return
	}
	now := time.Now()
	d := net.Dialer{Timeout: 50 * time.Millisecond}
	for _, ent := range entries {
		name := ent.Name()
		if !strings.HasPrefix(name, "sublet-ssh-") {
			continue
		}
		path := filepath.Join(ctrlDir, name)
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode()&os.ModeSocket == 0 {
			continue
		}
		if now.Sub(fi.ModTime()) <= staleControlSocketMinAge {
			continue
		}
		conn, dialErr := d.DialContext(ctx, "unix", path)
		if dialErr == nil {
			_ = conn.Close()
			continue
		}
		if errors.Is(dialErr, syscall.ECONNREFUSED) {
			_ = os.Remove(path)
		}
	}
}

// PruneStaleControlSockets removes dead ControlMaster Unix sockets older than 5s in the control dir.
func (c *Client) PruneStaleControlSockets(ctx context.Context) {
	pruneStaleControlSockets(ctx, cmp.Or(c.ControlDir, defaultControlDir()))
}

// SSHOptions returns the reusable ControlMaster options for ssh and rsync -e.
func (c *Client) SSHOptions() []string {
	ctrlDir := cmp.Or(c.ControlDir, defaultControlDir())
	ctrlPath := filepath.Join(ctrlDir, "sublet-ssh-%C")
	opts := []string{
		"-o", "ControlMaster=auto",
		"-o", "ControlPersist=60",
		"-o", "ControlPath=" + ctrlPath,
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
	}
	if c.Port > 0 {
		opts = append(opts, "-p", fmt.Sprintf("%d", c.Port))
	}
	if c.Identity != "" {
		opts = append(opts, "-i", c.Identity)
	}
	return opts
}

// ExecOptions configures an SSH passthrough command built by Client.Command.
type ExecOptions struct {
	AllocateTTY bool
	Stdin       io.Reader
}

// ProtocolPrefix returns the remote `env` prefix setting loop-prevention and
// CLI protocol version environment variables before invoking remote `sublet`.
func ProtocolPrefix(protocol int) []string {
	return []string{
		"env",
		"SUBLET_NO_REMOTE=1",
		"SUBLET_CLI_PROTOCOL=" + strconv.Itoa(protocol),
	}
}

// ExitCode extracts the process exit status from err (e.g. *exec.ExitError or custom exitCoder).
func ExitCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	if ec, ok := errors.AsType[interface {
		error
		ExitCode() int
	}](err); ok {
		return ec.ExitCode(), true
	}
	return 0, false
}

// Command builds a multiplexed SSH backend.Cmd for passthrough execution (preserving stdio wiring).
func (c *Client) Command(target string, opts ExecOptions, remoteArgs ...string) (backend.Cmd, error) {
	if err := ValidateTarget(target); err != nil {
		return backend.Cmd{}, err
	}
	if len(remoteArgs) == 0 {
		return backend.Cmd{}, fmt.Errorf("remote command is required")
	}
	quoted := make([]string, len(remoteArgs))
	for i, arg := range remoteArgs {
		quoted[i] = ShellQuote(arg)
	}
	args := c.SSHOptions()
	if opts.AllocateTTY {
		args = append(args, "-t")
	}
	args = append(args, "--", target, strings.Join(quoted, " "))
	return backend.Cmd{
		Name:  "ssh",
		Args:  args,
		Stdin: opts.Stdin,
	}, nil
}

// Run executes a remote command over the multiplexed SSH ControlMaster session.
func (c *Client) Run(ctx context.Context, target string, stdin io.Reader, remoteArgs ...string) (backend.Result, error) {
	c.PruneStaleControlSockets(ctx)
	cmd, err := c.Command(target, ExecOptions{Stdin: stdin}, remoteArgs...)
	if err != nil {
		return backend.Result{}, err
	}
	return c.runner().Run(ctx, cmd)
}

// SyncSource uploads localDir to remoteDir on target using rsync over the multiplexed SSH
// connection, excluding .git/ and respecting .gitignore (via rsync's native :- filter) and .dockerignore.
func (c *Client) SyncSource(ctx context.Context, target, localDir, remoteDir string) (int64, error) {
	return c.SyncSourceWithLinkDest(ctx, target, localDir, remoteDir, "")
}

// SyncSourceWithLinkDest uploads localDir to remoteDir on target using rsync, optionally
// hard-linking unchanged files from linkDest (e.g. "../<app>") so concurrent deploys build
// from immutable staging directories while keeping incremental rsync fast.
func (c *Client) SyncSourceWithLinkDest(ctx context.Context, target, localDir, remoteDir, linkDest string) (int64, error) {
	if err := ValidateTarget(target); err != nil {
		return 0, err
	}
	if localDir == "" || remoteDir == "" {
		return 0, fmt.Errorf("localDir and remoteDir are required")
	}
	if !remoteDirRe.MatchString(remoteDir) || strings.HasPrefix(remoteDir, "-") || strings.Contains(remoteDir, "..") {
		return 0, fmt.Errorf("invalid remoteDir %q", remoteDir)
	}
	if linkDest != "" && !linkDestRe.MatchString(linkDest) {
		return 0, fmt.Errorf("invalid linkDest %q", linkDest)
	}

	// Ensure remote directory exists before rsync transfers into it.
	if _, err := c.Run(ctx, target, nil, "mkdir", "-p", "--", remoteDir); err != nil {
		return 0, fmt.Errorf("prepare remote src dir %q: %w", remoteDir, err)
	}

	var sshCmd strings.Builder
	sshCmd.WriteString("ssh")
	for _, opt := range c.SSHOptions() {
		sshCmd.WriteByte(' ')
		sshCmd.WriteString(ShellQuote(opt))
	}

	args := []string{
		"-az", "--delete",
		"--exclude", ".git/",
	}
	if linkDest != "" {
		args = append(args, "--link-dest="+linkDest)
	}
	if info, err := os.Stat(filepath.Join(localDir, ".gitignore")); err == nil && !info.IsDir() {
		args = append(args, "--filter=:- .gitignore")
	}
	var rsyncStdin io.Reader
	dockerignorePath := filepath.Join(localDir, ".dockerignore")
	if info, err := os.Stat(dockerignorePath); err == nil && !info.IsDir() {
		if fileHasNegationRule(dockerignorePath) {
			fileList, err := collectDockerignoreFiles(localDir, dockerignorePath)
			if err != nil {
				return 0, fmt.Errorf("evaluate .dockerignore: %w", err)
			}
			args = append(args, "--files-from=-", "--from0")
			rsyncStdin = bytes.NewReader(fileList)
		} else {
			args = append(args, "--exclude-from", dockerignorePath)
		}
	}
	src := strings.TrimSuffix(localDir, string(filepath.Separator)) + string(filepath.Separator)
	dst := fmt.Sprintf("%s:%s/", target, strings.TrimSuffix(remoteDir, "/"))
	args = append(args, "-e", sshCmd.String(), "--", src, dst)

	start := time.Now()
	if _, err := c.runner().Run(ctx, backend.Cmd{
		Name:  "rsync",
		Args:  args,
		Stdin: rsyncStdin,
	}); err != nil {
		return time.Since(start).Milliseconds(), fmt.Errorf("rsync to %s: %w", dst, err)
	}
	return time.Since(start).Milliseconds(), nil
}

func fileHasNegationRule(path string) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return true
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "!") {
			return true
		}
	}
	return false
}

// ShellQuote wraps s in POSIX single quotes so it is safe to pass through a remote shell.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
