package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/validate"
)

func (c *cli) cwd() (string, error) {
	var base string
	var err error
	if c.getwd != nil {
		base, err = c.getwd()
	} else {
		base, err = os.Getwd()
	}
	if err != nil {
		return "", err
	}
	if c.chdir == "" {
		return base, nil
	}
	if filepath.IsAbs(c.chdir) {
		return filepath.Clean(c.chdir), nil
	}
	return filepath.Join(base, c.chdir), nil
}

func (c *cli) resolveManifestPath(file string) (string, error) {
	file = cmp.Or(file, "sublet.toml")
	if filepath.IsAbs(file) {
		return filepath.Clean(file), nil
	}
	wd, err := c.cwd()
	if err != nil {
		return "", fmt.Errorf("determine working directory: %w", err)
	}
	return filepath.Join(wd, file), nil
}

func (c *cli) resolveApp(explicit string) (string, error) {
	if explicit != "" {
		if err := validate.AppName(explicit); err != nil {
			return "", err
		}
		return explicit, nil
	}
	wd, err := c.cwd()
	if err != nil {
		return "", fmt.Errorf("determine working directory: %w", err)
	}
	root, err := os.OpenRoot(wd)
	if err != nil {
		return "", fmt.Errorf("open working directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	raw, err := root.ReadFile("sublet.toml")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("no app specified: pass -a <app> or run inside a directory containing sublet.toml")
		}
		return "", fmt.Errorf("read sublet.toml: %w", err)
	}
	return manifest.ParseAppName(raw)
}

type initCmd struct {
	Force bool   `name:"force" help:"Overwrite an existing sublet.toml."`
	Image string `name:"image" help:"Pre-built OCI image reference for [build].image (e.g. ghcr.io/org/app:latest)."`
	App   string `arg:"" optional:"" name:"app" help:"App name (defaults to current directory name)."`
}

func (cmd *initCmd) Execute(_ context.Context, c *cli) error {
	wd, err := c.cwd()
	if err != nil {
		return fmt.Errorf("determine working directory: %w", err)
	}

	app := cmd.App
	if app != "" {
		if err := validate.AppName(app); err != nil {
			return err
		}
	} else {
		app, err = deriveAppName(filepath.Base(wd))
		if err != nil {
			return err
		}
	}

	content := renderStarterManifest(app, cmd.Image)
	if _, err := manifest.Parse([]byte(content)); err != nil {
		return err
	}

	root, err := os.OpenRoot(wd)
	if err != nil {
		return fmt.Errorf("open working directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	flags := os.O_CREATE | os.O_WRONLY
	if cmd.Force {
		flags |= os.O_TRUNC
	} else {
		flags |= os.O_EXCL
	}
	f, err := root.OpenFile("sublet.toml", flags, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("sublet.toml already exists (pass --force to overwrite)")
		}
		return fmt.Errorf("create sublet.toml: %w", err)
	}

	_, writeErr := f.WriteString(content)
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("write sublet.toml: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close sublet.toml: %w", closeErr)
	}

	fmt.Fprintf(c.stdout, "Created sublet.toml for %s (edit [[routes]] port/domains, then run 'sublet deploy').\n", app)
	return nil
}

func deriveAppName(dirBase string) (string, error) {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(dirBase)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	name := strings.Trim(b.String(), "-")
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
	}
	if err := validate.AppName(name); err != nil {
		return "", fmt.Errorf("cannot derive a valid app name from directory %q: pass an explicit name (sublet init <app>)", dirBase)
	}
	return name, nil
}

func renderStarterManifest(app, image string) string {
	domain := app + ".example.com"
	if validate.Domain(domain) != nil {
		trimmed := strings.TrimRight(app, "-")
		if trimmed != "" && validate.Domain(trimmed+".example.com") == nil {
			domain = trimmed + ".example.com"
		} else {
			domain = "app.example.com"
		}
	}
	buildBlock := fmt.Sprintf(`# [build]
# dockerfile = "Dockerfile"
# # Or deploy a pre-built OCI image instead of building from source:
# # image = "ghcr.io/org/%s:latest"`, app)
	if strings.TrimSpace(image) != "" {
		buildBlock = fmt.Sprintf("[build]\nimage = %q", strings.TrimSpace(image))
	}
	return fmt.Sprintf(`app = %q

[[routes]]
port = 8080
domains = [%q]

[web]
healthcheck = "/healthz"
# volumes = ["data:/app/data"]

%s

# [deploy]
# strategy = "blue-green" # default without web volumes; "recreate" when web volumes are mounted
# release = ["migrate", "up"]

# [cron.cleanup]
# on_calendar = "daily"
# command = ["./cleanup"]

# [resources]
# memory = "512M"
# cpu = "100%%"
`, app, domain, buildBlock)
}
