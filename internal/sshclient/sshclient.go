package sshclient

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
)

var (
	hostRe = regexp.MustCompile(`^[A-Za-z0-9._:@-]+$`)
	userRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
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
	if host == "" || strings.HasPrefix(host, "-") || !hostRe.MatchString(host) {
		return "", fmt.Errorf("invalid ssh host %q", host)
	}
	return user + "@" + host, nil
}

// ValidateTarget validates an explicit "user@host" or "host" SSH destination.
func ValidateTarget(target string) error {
	target = strings.TrimSpace(target)
	if target == "" || strings.HasPrefix(target, "-") || !hostRe.MatchString(target) {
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

// SSHOptions returns the reusable ControlMaster options for ssh and rsync -e.
func (c *Client) SSHOptions() []string {
	ctrlDir := cmp.Or(c.ControlDir, os.TempDir())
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

// Run executes a remote command over the multiplexed SSH ControlMaster session.
func (c *Client) Run(ctx context.Context, target string, stdin io.Reader, remoteArgs ...string) (backend.Result, error) {
	if err := ValidateTarget(target); err != nil {
		return backend.Result{}, err
	}
	if len(remoteArgs) == 0 {
		return backend.Result{}, fmt.Errorf("remote command is required")
	}
	quoted := make([]string, len(remoteArgs))
	for i, arg := range remoteArgs {
		quoted[i] = ShellQuote(arg)
	}
	args := append(c.SSHOptions(), "--", target, strings.Join(quoted, " "))
	return c.runner().Run(ctx, backend.Cmd{
		Name:  "ssh",
		Args:  args,
		Stdin: stdin,
	})
}

// SyncSource uploads localDir to remoteDir on target using rsync over the multiplexed SSH
// connection, excluding .git/ and respecting .dockerignore and .gitignore when present.
func (c *Client) SyncSource(ctx context.Context, target, localDir, remoteDir string) (int64, error) {
	if err := ValidateTarget(target); err != nil {
		return 0, err
	}
	if localDir == "" || remoteDir == "" {
		return 0, fmt.Errorf("localDir and remoteDir are required")
	}
	if strings.ContainsAny(remoteDir, "\r\n\x00") || strings.Contains(remoteDir, "..") {
		return 0, fmt.Errorf("invalid remoteDir %q", remoteDir)
	}

	// Ensure remote directory exists before rsync transfers into it.
	if _, err := c.Run(ctx, target, nil, "mkdir", "-p", remoteDir); err != nil {
		return 0, fmt.Errorf("prepare remote src dir %q: %w", remoteDir, err)
	}

	sshCmd := "ssh"
	for _, opt := range c.SSHOptions() {
		sshCmd += " " + ShellQuote(opt)
	}

	args := []string{
		"-az", "--delete",
		"--exclude", ".git/",
	}
	for _, ignoreFile := range []string{".dockerignore", ".gitignore"} {
		full := filepath.Join(localDir, ignoreFile)
		if info, err := os.Stat(full); err == nil && !info.IsDir() {
			args = append(args, "--exclude-from", full)
		}
	}
	src := strings.TrimSuffix(localDir, string(filepath.Separator)) + string(filepath.Separator)
	dst := fmt.Sprintf("%s:%s/", target, strings.TrimSuffix(remoteDir, "/"))
	args = append(args, "-e", sshCmd, src, dst)

	start := time.Now()
	if _, err := c.runner().Run(ctx, backend.Cmd{
		Name: "rsync",
		Args: args,
	}); err != nil {
		return time.Since(start).Milliseconds(), fmt.Errorf("rsync to %s: %w", dst, err)
	}
	return time.Since(start).Milliseconds(), nil
}

// ShellQuote wraps s in POSIX single quotes so it is safe to pass through a remote shell.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
