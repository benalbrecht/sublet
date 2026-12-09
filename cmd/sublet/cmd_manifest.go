package main

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/BurntSushi/toml"

	"github.com/benalbrecht/sublet/internal/manifest"
)

type manifestCmd struct {
	Manifest string `name:"manifest" short:"m" default:"sublet.toml" help:"Path to sublet.toml manifest."`
	JSON     bool   `name:"json" help:"Emit resolved manifest as JSON."`
}

type resolvedRouteView struct {
	Port        int      `toml:"port" json:"port"`
	Domains     []string `toml:"domains" json:"domains"`
	MaxBodySize string   `toml:"max_body_size,omitempty" json:"max_body_size,omitempty"`
	Visibility  string   `toml:"visibility" json:"visibility"`
}

type resolvedBuildView struct {
	Dockerfile string `toml:"dockerfile,omitempty" json:"dockerfile,omitempty"`
	Target     string `toml:"target,omitempty" json:"target,omitempty"`
	Image      string `toml:"image,omitempty" json:"image,omitempty"`
}

type resolvedDeployView struct {
	Release           []string  `toml:"release,omitempty" json:"release,omitempty"`
	ReleaseEntrypoint *[]string `toml:"release_entrypoint" json:"release_entrypoint,omitzero"`
	ReleaseVolumes    []string  `toml:"release_volumes,omitempty" json:"release_volumes,omitempty"`
	Strategy          string    `toml:"strategy" json:"strategy"`
	AutoRollback      bool      `toml:"auto_rollback" json:"auto_rollback"`
	DeployTimeout     string    `toml:"deploy_timeout" json:"deploy_timeout"`
	DrainTimeout      string    `toml:"drain_timeout" json:"drain_timeout"`
}

type resolvedResourcesView struct {
	Memory string `toml:"memory,omitempty" json:"memory,omitempty"`
	CPU    string `toml:"cpu,omitempty" json:"cpu,omitempty"`
}

type resolvedWebView struct {
	Healthcheck              string            `toml:"healthcheck" json:"healthcheck"`
	HealthcheckPort          int               `toml:"healthcheck_port" json:"healthcheck_port"`
	HealthcheckAllowRedirect bool              `toml:"healthcheck_allow_redirect" json:"healthcheck_allow_redirect"`
	Entrypoint               *[]string         `toml:"entrypoint" json:"entrypoint,omitzero"`
	Command                  []string          `toml:"command,omitempty" json:"command,omitempty"`
	Env                      map[string]string `toml:"env,omitempty" json:"env,omitempty"`
	ReadOnly                 bool              `toml:"read_only,omitempty" json:"read_only,omitzero"`
	CapDrop                  []string          `toml:"cap_drop,omitempty" json:"cap_drop,omitempty"`
	Volumes                  []string          `toml:"volumes,omitempty" json:"volumes,omitempty"`
	Files                    []string          `toml:"files,omitempty" json:"files,omitempty"`
}

type resolvedWorkerView struct {
	Entrypoint *[]string         `toml:"entrypoint" json:"entrypoint,omitzero"`
	Command    []string          `toml:"command,omitempty" json:"command,omitempty"`
	Env        map[string]string `toml:"env,omitempty" json:"env,omitempty"`
	ReadOnly   bool              `toml:"read_only,omitempty" json:"read_only,omitzero"`
	CapDrop    []string          `toml:"cap_drop,omitempty" json:"cap_drop,omitempty"`
	Volumes    []string          `toml:"volumes,omitempty" json:"volumes,omitempty"`
	Files      []string          `toml:"files,omitempty" json:"files,omitempty"`
}

type resolvedCronView struct {
	OnCalendar string            `toml:"on_calendar" json:"on_calendar"`
	Entrypoint *[]string         `toml:"entrypoint" json:"entrypoint,omitzero"`
	Command    []string          `toml:"command,omitempty" json:"command,omitempty"`
	Env        map[string]string `toml:"env,omitempty" json:"env,omitempty"`
	ReadOnly   bool              `toml:"read_only,omitempty" json:"read_only,omitzero"`
	CapDrop    []string          `toml:"cap_drop,omitempty" json:"cap_drop,omitempty"`
	Volumes    []string          `toml:"volumes,omitempty" json:"volumes,omitempty"`
	Files      []string          `toml:"files,omitempty" json:"files,omitempty"`
}

type resolvedAddonView struct {
	Image       string            `toml:"image" json:"image"`
	Entrypoint  *[]string         `toml:"entrypoint" json:"entrypoint,omitzero"`
	Command     []string          `toml:"command,omitempty" json:"command,omitempty"`
	Healthcheck []string          `toml:"healthcheck,omitempty" json:"healthcheck,omitempty"`
	Env         map[string]string `toml:"env,omitempty" json:"env,omitempty"`
	ReadOnly    bool              `toml:"read_only,omitempty" json:"read_only,omitzero"`
	CapDrop     []string          `toml:"cap_drop,omitempty" json:"cap_drop,omitempty"`
	Volumes     []string          `toml:"volumes,omitempty" json:"volumes,omitempty"`
	Files       []string          `toml:"files,omitempty" json:"files,omitempty"`
}

type resolvedTelemetryView struct {
	OTLP            bool   `toml:"otlp,omitempty" json:"otlp,omitzero"`
	MetricsPath     string `toml:"metrics_path,omitempty" json:"metrics_path,omitempty"`
	MetricsPort     int    `toml:"metrics_port,omitempty" json:"metrics_port,omitzero"`
	MetricsInterval string `toml:"metrics_interval,omitempty" json:"metrics_interval,omitempty"`
}

type resolvedManifestView struct {
	App       string                        `toml:"app" json:"app"`
	Build     resolvedBuildView             `toml:"build" json:"build"`
	Env       map[string]string             `toml:"env,omitempty" json:"env,omitempty"`
	Deploy    resolvedDeployView            `toml:"deploy" json:"deploy"`
	Resources *resolvedResourcesView        `toml:"resources,omitempty" json:"resources,omitempty"`
	Routes    []resolvedRouteView           `toml:"routes" json:"routes"`
	Web       resolvedWebView               `toml:"web" json:"web"`
	Workers   map[string]resolvedWorkerView `toml:"workers,omitempty" json:"workers,omitempty"`
	Cron      map[string]resolvedCronView   `toml:"cron,omitempty" json:"cron,omitempty"`
	Addons    map[string]resolvedAddonView  `toml:"addons,omitempty" json:"addons,omitempty"`
	Telemetry *resolvedTelemetryView        `toml:"telemetry,omitempty" json:"telemetry,omitempty"`
}

func resolvedEntrypoint(ep manifest.Entrypoint) *[]string {
	if !ep.IsSet() {
		return nil
	}
	if ep.IsCleared() {
		return new([]string{})
	}
	return new(ep.Args())
}

func combineEnvWithSecretRefs(plain, secRefs map[string]string) map[string]string {
	if len(plain) == 0 && len(secRefs) == 0 {
		return nil
	}
	out := make(map[string]string, len(plain)+len(secRefs))
	maps.Copy(out, plain)
	for k, secKey := range secRefs {
		out[k] = "${secret:" + secKey + "}"
	}
	return out
}

func buildResolvedManifestView(m *manifest.Manifest) resolvedManifestView {
	routes := make([]resolvedRouteView, 0, len(m.Routes))
	for _, r := range m.Routes {
		routes = append(routes, resolvedRouteView{
			Port:        r.Port,
			Domains:     slices.Clone(r.Domains),
			MaxBodySize: r.MaxBodySize,
			Visibility:  string(r.Visibility),
		})
	}

	webEnv := combineEnvWithSecretRefs(m.Web.Env, m.Web.SecretRefs)
	if envPort, ok := m.DefaultEnvPort(); ok {
		_, topPlain := m.Env["PORT"]
		_, topSec := m.SecretRefs["PORT"]
		_, webHas := webEnv["PORT"]
		if !topPlain && !topSec && !webHas {
			if webEnv == nil {
				webEnv = make(map[string]string, 1)
			}
			webEnv["PORT"] = strconv.Itoa(envPort)
		}
	}

	view := resolvedManifestView{
		App: m.App,
		Build: resolvedBuildView{
			Dockerfile: m.Build.Dockerfile,
			Target:     m.Build.Target,
			Image:      m.Build.Image,
		},
		Env: combineEnvWithSecretRefs(m.Env, m.SecretRefs),
		Deploy: resolvedDeployView{
			Release:           m.Deploy.Release.Args(),
			ReleaseEntrypoint: resolvedEntrypoint(m.Deploy.ReleaseEntrypoint),
			ReleaseVolumes:    slices.Clone(m.Deploy.ReleaseVolumes),
			Strategy:          string(m.EffectiveStrategy()),
			AutoRollback:      m.Deploy.AutoRollback == nil || *m.Deploy.AutoRollback,
			DeployTimeout:     m.DeployTimeoutDuration().String(),
			DrainTimeout:      m.DrainTimeoutDuration().String(),
		},
		Routes: routes,
		Web: resolvedWebView{
			Healthcheck:              m.Web.Healthcheck,
			HealthcheckPort:          m.EffectiveHealthcheckPort(),
			HealthcheckAllowRedirect: m.Web.HealthcheckAllowsRedirect(),
			Entrypoint:               resolvedEntrypoint(m.Web.Entrypoint),
			Command:                  m.Web.Command.Args(),
			Env:                      webEnv,
			ReadOnly:                 m.Web.ReadOnly,
			CapDrop:                  slices.Clone(m.Web.CapDrop),
			Volumes:                  slices.Clone(m.Web.Volumes),
			Files:                    slices.Clone(m.Web.Files),
		},
	}

	if m.Resources.Memory != "" || m.Resources.CPU != "" {
		view.Resources = &resolvedResourcesView{
			Memory: m.Resources.Memory,
			CPU:    m.Resources.CPU,
		}
	}
	if len(m.Workers) > 0 {
		view.Workers = make(map[string]resolvedWorkerView, len(m.Workers))
		for name, wk := range m.Workers {
			view.Workers[name] = resolvedWorkerView{
				Entrypoint: resolvedEntrypoint(wk.Entrypoint),
				Command:    wk.Command.Args(),
				Env:        combineEnvWithSecretRefs(wk.Env, wk.SecretRefs),
				ReadOnly:   wk.ReadOnly,
				CapDrop:    slices.Clone(wk.CapDrop),
				Volumes:    slices.Clone(wk.Volumes),
				Files:      slices.Clone(wk.Files),
			}
		}
	}
	if len(m.Cron) > 0 {
		view.Cron = make(map[string]resolvedCronView, len(m.Cron))
		for name, cr := range m.Cron {
			view.Cron[name] = resolvedCronView{
				OnCalendar: cr.OnCalendar,
				Entrypoint: resolvedEntrypoint(cr.Entrypoint),
				Command:    cr.Command.Args(),
				Env:        combineEnvWithSecretRefs(cr.Env, cr.SecretRefs),
				ReadOnly:   cr.ReadOnly,
				CapDrop:    slices.Clone(cr.CapDrop),
				Volumes:    slices.Clone(cr.Volumes),
				Files:      slices.Clone(cr.Files),
			}
		}
	}
	if len(m.Addons) > 0 {
		view.Addons = make(map[string]resolvedAddonView, len(m.Addons))
		for name, a := range m.Addons {
			view.Addons[name] = resolvedAddonView{
				Image:       a.Image,
				Entrypoint:  resolvedEntrypoint(a.Entrypoint),
				Command:     a.Command.Args(),
				Healthcheck: a.Healthcheck.Args(),
				Env:         combineEnvWithSecretRefs(a.Env, a.SecretRefs),
				ReadOnly:    a.ReadOnly,
				CapDrop:     slices.Clone(a.CapDrop),
				Volumes:     slices.Clone(a.Volumes),
				Files:       slices.Clone(a.Files),
			}
		}
	}
	if m.HasTelemetry() {
		tv := &resolvedTelemetryView{
			OTLP:            m.Telemetry.OTLP,
			MetricsPath:     m.Telemetry.MetricsPath,
			MetricsInterval: m.Telemetry.MetricsInterval,
		}
		if m.Telemetry.MetricsPath != "" {
			tv.MetricsPort = m.EffectiveMetricsPort()
		}
		view.Telemetry = tv
	}
	return view
}

func (cmd *manifestCmd) Execute(_ context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	absPath, err := c.resolveManifestPath(cmd.Manifest)
	if err != nil {
		return fail(err)
	}
	root, err := os.OpenRoot(filepath.Dir(absPath))
	if err != nil {
		return fail(err)
	}
	defer func() { _ = root.Close() }()

	m, err := manifest.Load(root, filepath.Base(absPath))
	if err != nil {
		return fail(err)
	}

	view := buildResolvedManifestView(m)
	if cmd.JSON {
		return writeJSONValue(c, view)
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(view); err != nil {
		return fmt.Errorf("encode resolved manifest: %w", err)
	}
	_, err = c.stdout.Write(buf.Bytes())
	return err
}
