package packaging_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type nfpmConfig struct {
	Name       string   `yaml:"name"`
	Arch       string   `yaml:"arch"`
	Platform   string   `yaml:"platform"`
	Version    string   `yaml:"version"`
	Depends    []string `yaml:"depends"`
	Recommends []string `yaml:"recommends"`
	Contents   []struct {
		Src      string `yaml:"src"`
		Dst      string `yaml:"dst"`
		Type     string `yaml:"type"`
		FileInfo struct {
			Mode os.FileMode `yaml:"mode"`
		} `yaml:"file_info"`
	} `yaml:"contents"`
	Scripts struct {
		PreInstall  string `yaml:"preinstall"`
		PostInstall string `yaml:"postinstall"`
		PreRemove   string `yaml:"preremove"`
		PostRemove  string `yaml:"postremove"`
	} `yaml:"scripts"`
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
}

func loadNFPMConfig(t *testing.T, path string) nfpmConfig {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var cfg nfpmConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return cfg
}

func TestMaintainerScriptsPOSIXAndShellcheck(t *testing.T) {
	root := repoRoot(t)
	scripts, err := filepath.Glob(filepath.Join(root, "packaging", "scripts", "*.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if len(scripts) == 0 {
		t.Fatal("no scripts found under packaging/scripts/")
	}

	shellcheckPath, _ := exec.LookPath("shellcheck")

	for _, script := range scripts {
		name := filepath.Base(script)
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(script)
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			if !strings.HasPrefix(text, "#!/bin/sh\n") {
				t.Errorf("%s must start with #!/bin/sh", name)
			}
			if !strings.Contains(text, "\nset -eu\n") {
				t.Errorf("%s must enable `set -eu`", name)
			}

			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-n", script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("sh -n %s failed: %v\n%s", name, err, out)
			}

			if shellcheckPath != "" {
				sc := exec.CommandContext(t.Context(), shellcheckPath, "-s", "sh", script)
				if out, err := sc.CombinedOutput(); err != nil {
					t.Fatalf("shellcheck -s sh %s failed: %v\n%s", name, err, out)
				}
			}
		})
	}
}

func TestNFPMConfigsContract(t *testing.T) {
	root := repoRoot(t)
	configs := []string{
		filepath.Join(root, "packaging", "nfpm-cli.yaml"),
		filepath.Join(root, "packaging", "nfpm-host.yaml"),
		filepath.Join(root, "packaging", "nfpm-traefik.yaml"),
		filepath.Join(root, "packaging", "nfpm-stats.yaml"),
	}

	seenDst := map[string]string{}

	for _, cfgPath := range configs {
		cfg := loadNFPMConfig(t, cfgPath)
		if cfg.Name == "" || cfg.Arch == "" || cfg.Platform != "linux" {
			t.Errorf("%s: incomplete package metadata: %+v", filepath.Base(cfgPath), cfg)
		}

		for _, entry := range cfg.Contents {
			if entry.Dst == "" || !strings.HasPrefix(entry.Dst, "/") {
				t.Errorf("%s: invalid dst %q", cfg.Name, entry.Dst)
			}
			if prevPkg, dup := seenDst[entry.Dst]; dup {
				t.Errorf("cross-package file conflict on %q between %s and %s", entry.Dst, prevPkg, cfg.Name)
			}
			seenDst[entry.Dst] = cfg.Name

			// Every file installed under /etc/ must be a conffile so apt upgrades preserve operator edits.
			if strings.HasPrefix(entry.Dst, "/etc/") && entry.Type != "config|noreplace" {
				t.Errorf("%s: /etc file %q must have type: config|noreplace (got %q)", cfg.Name, entry.Dst, entry.Type)
			}

			// Every non-binary source file must exist in the repository.
			cleanSrc := strings.TrimPrefix(entry.Src, "./")
			if !strings.HasPrefix(cleanSrc, "bin/") {
				if _, err := os.Stat(filepath.Join(root, cleanSrc)); err != nil {
					t.Errorf("%s: missing source file %q: %v", cfg.Name, entry.Src, err)
				}
			}
		}

		for label, scriptPath := range map[string]string{
			"preinstall":  cfg.Scripts.PreInstall,
			"postinstall": cfg.Scripts.PostInstall,
			"preremove":   cfg.Scripts.PreRemove,
			"postremove":  cfg.Scripts.PostRemove,
		} {
			if scriptPath == "" {
				continue
			}
			clean := strings.TrimPrefix(scriptPath, "./")
			if _, err := os.Stat(filepath.Join(root, clean)); err != nil {
				t.Errorf("%s: missing %s script %q: %v", cfg.Name, label, scriptPath, err)
			}
		}
	}

	// Verify Traefik systemd unit allows writing ACME certs and telemetry logs.
	traefikUnit, err := os.ReadFile(filepath.Join(root, "packaging", "systemd", "sublet-traefik.service"))
	if err != nil {
		t.Fatal(err)
	}
	unitText := string(traefikUnit)
	for _, want := range []string{"/var/lib/sublet/telemetry/traefik", "/var/lib/sublet/traefik/certs"} {
		if !strings.Contains(unitText, want) {
			t.Errorf("sublet-traefik.service missing %s", want)
		}
	}

	// Verify sublet-egress systemd unit uses Type=notify-reload and preserved socket directory.
	egressUnit, err := os.ReadFile(filepath.Join(root, "packaging", "systemd", "sublet-egress.service"))
	if err != nil {
		t.Fatal(err)
	}
	egText := string(egressUnit)
	for _, want := range []string{
		"Type=notify-reload",
		"User=sublet-egress",
		"RuntimeDirectory=sublet-egress",
		"RuntimeDirectoryMode=0711",
		"RuntimeDirectoryPreserve=yes",
		"ReadOnlyPaths=/etc/sublet /etc/subuid /var/lib/sublet/egress",
		"LimitNOFILE=",
	} {
		if !strings.Contains(egText, want) {
			t.Errorf("sublet-egress.service missing %q", want)
		}
	}

	// Verify sublet-nftables.service tracks both restart and reload of nftables.service.
	nftUnit, err := os.ReadFile(filepath.Join(root, "packaging", "systemd", "sublet-nftables.service"))
	if err != nil {
		t.Fatal(err)
	}
	nftText := string(nftUnit)
	for _, want := range []string{
		"DefaultDependencies=no",
		"Wants=network-pre.target local-fs.target",
		"After=local-fs.target",
		"After=nftables.service",
		"Before=network-pre.target shutdown.target",
		"Conflicts=shutdown.target",
		"PartOf=nftables.service",
		"ReloadPropagatedFrom=nftables.service",
		"Type=oneshot",
		"RemainAfterExit=yes",
		"ExecStart=/usr/bin/sublet _nftables-sync",
		"ExecReload=/usr/bin/sublet _nftables-sync",
	} {
		if !strings.Contains(nftText, want) {
			t.Errorf("sublet-nftables.service missing %q", want)
		}
	}

	// Verify sysusers.d and tmpfiles.d split across sublet-traefik and sublet-host.
	traefikSysusers, err := os.ReadFile(filepath.Join(root, "packaging", "sysusers.d", "sublet-traefik.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(traefikSysusers), "u sublet-ingress") {
		t.Errorf("sysusers.d/sublet-traefik.conf missing sublet-ingress user")
	}
	hostSysusers, err := os.ReadFile(filepath.Join(root, "packaging", "sysusers.d", "sublet-host.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hostSysusers), "u sublet-egress") {
		t.Errorf("sysusers.d/sublet-host.conf missing u sublet-egress")
	}
	if strings.Contains(string(hostSysusers), "u sublet-stats") {
		t.Errorf("sysusers.d/sublet-host.conf must not declare u sublet-stats (owned by sublet-stats)")
	}
	statsSysusers, err := os.ReadFile(filepath.Join(root, "packaging", "sysusers.d", "sublet-stats.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(statsSysusers), "u sublet-stats") {
		t.Errorf("sysusers.d/sublet-stats.conf missing u sublet-stats")
	}
	traefikTmpfiles, err := os.ReadFile(filepath.Join(root, "packaging", "tmpfiles.d", "sublet-traefik.conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"d /var/lib/sublet/traefik/certs ",
		"d /var/lib/sublet/telemetry/traefik ",
	} {
		if !strings.Contains(string(traefikTmpfiles), want) {
			t.Errorf("tmpfiles.d/sublet-traefik.conf missing %q", want)
		}
	}
	if strings.Contains(string(traefikTmpfiles), "\nd /var/lib/sublet/traefik/apps.d ") {
		t.Errorf("tmpfiles.d/sublet-traefik.conf must not duplicate /var/lib/sublet/traefik/apps.d (owned by sublet-host.conf)")
	}
	hostTmpfiles, err := os.ReadFile(filepath.Join(root, "packaging", "tmpfiles.d", "sublet-host.conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"d /var/lib/sublet/traefik/apps.d ",
		"d /var/lib/sublet/egress",
		"d /run/sublet-egress ",
		"d /run/sublet-egress/sni ",
		"d /usr/lib/sublet/egress-rootfs ",
		"f /usr/lib/sublet/egress-rootfs/sublet ",
	} {
		if !strings.Contains(string(hostTmpfiles), want) {
			t.Errorf("tmpfiles.d/sublet-host.conf missing %q", want)
		}
	}
}

func findNFPM(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("nfpm"); err == nil {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		cand := filepath.Join(home, "go", "bin", "nfpm")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return ""
}

// readDebArchive parses a Debian .deb (POSIX ar archive) in pure Go and returns a map of member name -> raw bytes.
func readDebArchive(t *testing.T, debPath string) map[string][]byte {
	t.Helper()
	data, err := os.ReadFile(debPath)
	if err != nil {
		t.Fatalf("read %s: %v", debPath, err)
	}
	const arMagic = "!<arch>\n"
	if !bytes.HasPrefix(data, []byte(arMagic)) {
		t.Fatalf("%s: invalid ar magic", debPath)
	}
	members := map[string][]byte{}
	off := len(arMagic)
	for off < len(data) {
		if off+60 > len(data) {
			t.Fatalf("%s: truncated ar header at offset %d", debPath, off)
		}
		hdr := data[off : off+60]
		off += 60
		if hdr[58] != '`' || hdr[59] != '\n' {
			t.Fatalf("%s: malformed ar header terminator at offset %d", debPath, off-60)
		}
		name := strings.TrimRight(strings.TrimSpace(string(hdr[0:16])), "/")
		sizeStr := strings.TrimSpace(string(hdr[48:58]))
		size, err := strconv.Atoi(sizeStr)
		if err != nil || size < 0 || off+size > len(data) {
			t.Fatalf("%s: invalid ar member %q size %q", debPath, name, sizeStr)
		}
		members[name] = data[off : off+size]
		off += size
		if size%2 == 1 && off < len(data) {
			off++ // ar pads odd-length members with '\n'
		}
	}
	return members
}

type tarEntry struct {
	mode int64
	body []byte
}

func readTarGz(t *testing.T, gzBytes []byte) map[string]tarEntry {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	entries := map[string]tarEntry{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read tar member %q: %v", hdr.Name, err)
		}
		clean := strings.TrimPrefix(hdr.Name, "./")
		entries[clean] = tarEntry{mode: hdr.Mode & 0o7777, body: body}
	}
	return entries
}

func TestDebArchiveBuildAndInspect(t *testing.T) {
	nfpmBin := findNFPM(t)
	if nfpmBin == "" {
		t.Skip("nfpm not installed; skipping .deb archive build inspection")
	}

	root := repoRoot(t)
	stageDir := t.TempDir()

	// Symlink packaging/ and provide stub binaries in bin/ so nfpm builds all 3 .debs offline in <1s.
	if err := os.Symlink(filepath.Join(root, "packaging"), filepath.Join(stageDir, "packaging")); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(stageDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{
		"sublet-linux-amd64",
		"sublet-linux-arm64",
		"traefik-linux-amd64",
		"traefik-linux-arm64",
		"traefik-LICENSE.md",
		"sublet-stats-linux-amd64",
		"sublet-stats-linux-arm64",
	} {
		if err := os.WriteFile(filepath.Join(binDir, f), []byte("stub-"+f+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	distDir := filepath.Join(stageDir, "dist")
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		config        string
		pkgName       string
		arches        []string
		version       string
		wantScripts   []string
		forbidScripts []string
		wantDepends   []string
		forbidDepends []string
	}{
		{
			config:        "packaging/nfpm-cli.yaml",
			pkgName:       "sublet",
			arches:        []string{"amd64", "arm64"},
			version:       "0.1.0",
			forbidScripts: []string{"preinst", "postinst", "prerm", "postrm"},
			wantDepends:   []string{"openssh-client", "rsync"},
			forbidDepends: []string{"podman", "systemd", "sublet-host", "sublet-traefik"},
		},
		{
			config:      "packaging/nfpm-host.yaml",
			pkgName:     "sublet-host",
			arches:      []string{"all"},
			version:     "0.1.0",
			wantScripts: []string{"postinst", "postrm"},
			wantDepends: []string{"sublet (= 0.1.0)", "sublet-traefik", "podman (>= 5.4)", "netavark", "fuse-overlayfs", "passt", "uidmap", "nftables"},
		},
		{
			config:        "packaging/nfpm-traefik.yaml",
			pkgName:       "sublet-traefik",
			arches:        []string{"amd64", "arm64"},
			version:       "3.8.0-1",
			wantScripts:   []string{"postinst", "prerm", "postrm"},
			wantDepends:   []string{"systemd"},
			forbidDepends: []string{"sublet"},
		},
		{
			config:      "packaging/nfpm-stats.yaml",
			pkgName:     "sublet-stats",
			arches:      []string{"amd64", "arm64"},
			version:     "0.1.0",
			wantScripts: []string{"postinst", "prerm", "postrm"},
			wantDepends: []string{"sublet-host", "systemd"},
		},
	}

	for _, tc := range cases {
		for _, arch := range tc.arches {
			t.Run(tc.pkgName+"/"+arch, func(t *testing.T) {
				cfg := loadNFPMConfig(t, filepath.Join(root, tc.config))

				cmd := exec.CommandContext(t.Context(), nfpmBin, "package",
					"--config", tc.config,
					"--packager", "deb",
					"--target", distDir,
				)
				cmd.Dir = stageDir
				cmd.Env = append(os.Environ(),
					"ARCH="+arch,
					"VERSION=0.1.0",
					"TRAEFIK_VERSION=3.8.0",
					"TRAEFIK_PKG_REV=1",
				)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("nfpm package %s (%s) failed: %v\n%s", tc.pkgName, arch, err, out)
				}

				debPath := filepath.Join(distDir, fmt.Sprintf("%s_%s_%s.deb", tc.pkgName, tc.version, arch))
				members := readDebArchive(t, debPath)

				if string(members["debian-binary"]) != "2.0\n" {
					t.Fatalf("unexpected debian-binary: %q", string(members["debian-binary"]))
				}
				ctrlGz, ok := members["control.tar.gz"]
				if !ok {
					t.Fatalf("control.tar.gz missing from %s (members: %v)", debPath, members)
				}
				dataGz, ok := members["data.tar.gz"]
				if !ok {
					t.Fatalf("data.tar.gz missing from %s", debPath)
				}

				ctrlEntries := readTarGz(t, ctrlGz)
				controlText := string(ctrlEntries["control"].body)
				for _, want := range append([]string{
					"Package: " + tc.pkgName,
					"Version: " + tc.version,
					"Architecture: " + arch,
				}, tc.wantDepends...) {
					if !strings.Contains(controlText, want) {
						t.Errorf("%s control missing %q:\n%s", tc.pkgName, want, controlText)
					}
				}
				for line := range strings.SplitSeq(controlText, "\n") {
					if !strings.HasPrefix(line, "Depends:") {
						continue
					}
					for _, forbid := range tc.forbidDepends {
						if strings.Contains(line, forbid) {
							t.Errorf("%s Depends line must not contain %q:\n%s", tc.pkgName, forbid, line)
						}
					}
				}

				for _, script := range tc.wantScripts {
					ent, ok := ctrlEntries[script]
					if !ok {
						t.Errorf("%s control archive missing maintainer script %q", tc.pkgName, script)
						continue
					}
					if ent.mode&0o111 == 0 {
						t.Errorf("%s maintainer script %q not executable (mode %04o)", tc.pkgName, script, ent.mode)
					}
					if len(ent.body) == 0 {
						t.Errorf("%s maintainer script %q is empty", tc.pkgName, script)
					}
				}
				for _, script := range tc.forbidScripts {
					if _, ok := ctrlEntries[script]; ok {
						t.Errorf("%s control archive must not contain maintainer script %q", tc.pkgName, script)
					}
				}

				// Verify conffiles contains every /etc/ file from nfpm config.
				var conffiles []string
				if cf, ok := ctrlEntries["conffiles"]; ok {
					for line := range strings.SplitSeq(strings.TrimSpace(string(cf.body)), "\n") {
						if line != "" {
							conffiles = append(conffiles, line)
						}
					}
				}
				dataEntries := readTarGz(t, dataGz)
				for _, item := range cfg.Contents {
					rel := strings.TrimPrefix(item.Dst, "/")
					ent, ok := dataEntries[rel]
					if !ok {
						t.Errorf("%s data.tar.gz missing %q", tc.pkgName, item.Dst)
						continue
					}
					if item.FileInfo.Mode != 0 && ent.mode != int64(item.FileInfo.Mode) {
						t.Errorf("%s %q mode = %04o, want %04o", tc.pkgName, item.Dst, ent.mode, item.FileInfo.Mode)
					}
					if strings.HasPrefix(item.Dst, "/etc/") && !slices.Contains(conffiles, item.Dst) {
						t.Errorf("%s conffiles missing %q (got %v)", tc.pkgName, item.Dst, conffiles)
					}
				}
			})
		}
	}
}
func TestTraefikConfigKeepsAnalyticsHeaders(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "packaging", "traefik", "traefik.yml"))
	if err != nil {
		t.Fatalf("read traefik.yml: %v", err)
	}
	var cfg struct {
		EntryPoints map[string]struct {
			Address string `yaml:"address"`
			HTTP    *struct {
				TLS *struct{} `yaml:"tls"`
			} `yaml:"http"`
		} `yaml:"entryPoints"`
		AccessLog struct {
			Format string `yaml:"format"`
			Fields struct {
				Headers struct {
					DefaultMode string            `yaml:"defaultMode"`
					Names       map[string]string `yaml:"names"`
				} `yaml:"headers"`
			} `yaml:"fields"`
		} `yaml:"accessLog"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unmarshal traefik.yml: %v", err)
	}
	ws, ok := cfg.EntryPoints["websecure"]
	if !ok || ws.HTTP == nil || ws.HTTP.TLS == nil {
		t.Fatalf("packaging/traefik/traefik.yml entryPoints.websecure must declare http.tls so public routers inherit TLS/ACME")
	}
	if cfg.AccessLog.Format != "json" {
		t.Fatalf("accessLog.format = %q, want json", cfg.AccessLog.Format)
	}
	if cfg.AccessLog.Fields.Headers.DefaultMode != "drop" {
		t.Fatalf("accessLog.fields.headers.defaultMode = %q, want drop", cfg.AccessLog.Fields.Headers.DefaultMode)
	}
	for _, hdr := range []string{"User-Agent", "Referer"} {
		if got := cfg.AccessLog.Fields.Headers.Names[hdr]; got != "keep" {
			t.Errorf("accessLog.fields.headers.names[%q] = %q, want keep", hdr, got)
		}
	}

	tmpRaw, err := os.ReadFile(filepath.Join(repoRoot(t), "packaging", "tmpfiles.d", "sublet-traefik.conf"))
	if err != nil {
		t.Fatalf("read tmpfiles.d/sublet-traefik.conf: %v", err)
	}
	if !strings.Contains(string(tmpRaw), "f /var/lib/sublet/traefik/certs/acme.json 0600 sublet-ingress sublet-ingress -") {
		t.Errorf("tmpfiles.d/sublet-traefik.conf missing 0600 acme.json entry")
	}

	unitRaw, err := os.ReadFile(filepath.Join(repoRoot(t), "packaging", "systemd", "sublet-traefik.service"))
	if err != nil {
		t.Fatalf("read sublet-traefik.service: %v", err)
	}
	if !strings.Contains(string(unitRaw), "EnvironmentFile=-/etc/sublet/traefik.env") {
		t.Errorf("sublet-traefik.service missing optional EnvironmentFile=-/etc/sublet/traefik.env")
	}
}

func TestStatsServiceSeccompAndPostinstallDropIn(t *testing.T) {
	root := repoRoot(t)
	unitRaw, err := os.ReadFile(filepath.Join(root, "packaging", "systemd", "sublet-stats.service"))
	if err != nil {
		t.Fatal(err)
	}
	unit := string(unitRaw)
	for _, want := range []string{
		"SystemCallFilter=@system-service",
		"SystemCallErrorNumber=EPERM",
		"-/var/lib/sublet/egress ",
		"-/etc/subuid",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("sublet-stats.service missing %q", want)
		}
	}

	postRaw, err := os.ReadFile(filepath.Join(root, "packaging", "scripts", "postinstall.sh"))
	if err != nil {
		t.Fatal(err)
	}
	post := string(postRaw)
	if !strings.Contains(post, "/etc/systemd/system/sublet-stats.service.d/runtime-uid.conf") {
		t.Error("postinstall.sh missing sublet-stats runtime-uid.conf drop-in sync")
	}
	if !strings.Contains(post, "try-restart sublet-stats.service") {
		t.Error("postinstall.sh missing systemctl try-restart sublet-stats.service")
	}
}

func TestPostinstallRestartTimeoutAndAppArmorFusermount3(t *testing.T) {
	root := repoRoot(t)
	postRaw, err := os.ReadFile(filepath.Join(root, "packaging", "scripts", "postinstall.sh"))
	if err != nil {
		t.Fatal(err)
	}
	post := string(postRaw)
	for _, want := range []string{
		`zz-sublet-restart.conf`,
		`rm -f "${dropin_dir}/sublet-restart.conf"`,
		"TimeoutStopSec=120s",
		`zz-sublet-delegate.conf`,
		"Delegate=cpu cpuset io memory pids",
		`fusermount_local="/etc/apparmor.d/local/fusermount3"`,
		`fusermount_tmp="${fusermount_local}.sublet.tmp"`,
		`awk 'index($0, "# sublet-managed") == 0 { print }'`,
		`chmod 0644 "$fusermount_tmp"`,
		`mv "$fusermount_tmp" "$fusermount_local"`,
		`apparmor_parser -r /etc/apparmor.d/fusermount3`,
	} {
		if !strings.Contains(post, want) {
			t.Errorf("postinstall.sh missing %q", want)
		}
	}
	if strings.Index(post, `chmod 0644 "$fusermount_tmp"`) > strings.Index(post, `mv "$fusermount_tmp" "$fusermount_local"`) {
		t.Error("postinstall.sh must chmod 0644 temp file before mv")
	}

	postrmRaw, err := os.ReadFile(filepath.Join(root, "packaging", "scripts", "postrm.sh"))
	if err != nil {
		t.Fatal(err)
	}
	postrm := string(postrmRaw)
	for _, want := range []string{
		`zz-sublet-restart.conf`,
		`sublet-restart.conf`,
		`zz-sublet-delegate.conf`,
		`fusermount_local="/etc/apparmor.d/local/fusermount3"`,
		`fusermount_tmp="${fusermount_local}.sublet.tmp"`,
		`awk 'index($0, "# sublet-managed") == 0 { print }'`,
		`dpkg-query -S "$fusermount_local"`,
		`chmod 0644 "$fusermount_tmp"`,
		`mv "$fusermount_tmp" "$fusermount_local"`,
		`apparmor_parser -r /etc/apparmor.d/fusermount3`,
	} {
		if !strings.Contains(postrm, want) {
			t.Errorf("postrm.sh missing %q", want)
		}
	}
	if strings.Index(postrm, `chmod 0644 "$fusermount_tmp"`) > strings.Index(postrm, `mv "$fusermount_tmp" "$fusermount_local"`) {
		t.Error("postrm.sh must chmod 0644 temp file before mv")
	}

	nfpmRaw, err := os.ReadFile(filepath.Join(root, "packaging", "nfpm-host.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	nfpm := string(nfpmRaw)
	for _, forbidden := range []string{"user-delegate.conf", "user@.service.d/sublet-delegate.conf"} {
		if strings.Contains(nfpm, forbidden) {
			t.Errorf("packaging/nfpm-host.yaml must not install global delegation drop-in %q", forbidden)
		}
	}
}

func TestHomebrewRenderFormulaScript(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, "packaging", "homebrew", "render_formula.sh")

	raw, err := os.ReadFile(script)
	if err != nil {
		t.Fatalf("read render_formula.sh: %v", err)
	}
	text := string(raw)
	if !strings.HasPrefix(text, "#!/bin/sh\n") {
		t.Error("render_formula.sh must start with #!/bin/sh")
	}
	if !strings.Contains(text, "\nset -eu\n") {
		t.Error("render_formula.sh must enable set -eu")
	}
	if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-n", script).CombinedOutput(); err != nil {
		t.Fatalf("sh -n render_formula.sh failed: %v\n%s", err, out)
	}
	if shellcheckPath, err := exec.LookPath("shellcheck"); err == nil {
		if out, err := exec.CommandContext(t.Context(), shellcheckPath, "-s", "sh", script).CombinedOutput(); err != nil {
			t.Fatalf("shellcheck render_formula.sh failed: %v\n%s", err, out)
		}
	}
}

func TestHomebrewRenderFormulaOutputAndErrors(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, "packaging", "homebrew", "render_formula.sh")
	dir := t.TempDir()

	shaDarwinArm := strings.Repeat("a", 64)
	shaDarwinAmd := strings.Repeat("b", 64)
	shaLinuxArm := strings.Repeat("c", 64)
	shaLinuxAmd := strings.Repeat("d", 64)

	sums := strings.Join([]string{
		strings.Repeat("0", 64) + "  ./sublet_0.2.3_amd64.deb",
		shaDarwinArm + "  ./sublet_0.2.3_darwin_arm64.tar.gz",
		shaDarwinAmd + "  sublet_0.2.3_darwin_amd64.tar.gz",
		shaLinuxArm + "  *sublet_0.2.3_linux_arm64.tar.gz",
		shaLinuxAmd + "  ./sublet_0.2.3_linux_amd64.tar.gz",
	}, "\n") + "\n"

	sumsPath := filepath.Join(dir, "SHA256SUMS")
	if err := os.WriteFile(sumsPath, []byte(sums), 0o600); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(dir, "sublet.rb")

	if out, err := exec.CommandContext(t.Context(), script, "0.2.3", sumsPath, outPath).CombinedOutput(); err != nil {
		t.Fatalf("render_formula.sh failed: %v\n%s", err, out)
	}
	gotBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	for _, want := range []string{
		`class Sublet < Formula`,
		`homepage "https://sublet.dev"`,
		`version "0.2.3"`,
		`license "Apache-2.0"`,
		`url "https://github.com/benalbrecht/sublet/releases/download/v0.2.3/sublet_0.2.3_darwin_arm64.tar.gz"`,
		`sha256 "` + shaDarwinArm + `"`,
		`url "https://github.com/benalbrecht/sublet/releases/download/v0.2.3/sublet_0.2.3_darwin_amd64.tar.gz"`,
		`sha256 "` + shaDarwinAmd + `"`,
		`url "https://github.com/benalbrecht/sublet/releases/download/v0.2.3/sublet_0.2.3_linux_arm64.tar.gz"`,
		`sha256 "` + shaLinuxArm + `"`,
		`url "https://github.com/benalbrecht/sublet/releases/download/v0.2.3/sublet_0.2.3_linux_amd64.tar.gz"`,
		`sha256 "` + shaLinuxAmd + `"`,
		`bin.install "sublet"`,
		`assert_match version.to_s, shell_output("#{bin}/sublet --version")`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered formula missing %q\n%s", want, got)
		}
	}

	if rubyPath, err := exec.LookPath("ruby"); err == nil {
		if out, err := exec.CommandContext(t.Context(), rubyPath, "-c", outPath).CombinedOutput(); err != nil {
			t.Fatalf("ruby -c failed: %v\n%s", err, out)
		}
	}

	// Missing checksum must fail.
	incompletePath := filepath.Join(dir, "SHA256SUMS.incomplete")
	incomplete := shaDarwinArm + "  ./sublet_0.2.3_darwin_arm64.tar.gz\n"
	if err := os.WriteFile(incompletePath, []byte(incomplete), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := exec.CommandContext(t.Context(), script, "0.2.3", incompletePath).Run(); err == nil {
		t.Error("expected render_formula.sh to fail when checksums are missing")
	}

	// Leading 'v' in version must fail.
	if err := exec.CommandContext(t.Context(), script, "v0.2.3", sumsPath).Run(); err == nil {
		t.Error("expected render_formula.sh to reject version with leading 'v'")
	}
}

func TestAPTRepoScriptsAndInstallSh(t *testing.T) {
	root := repoRoot(t)
	shellcheckPath, _ := exec.LookPath("shellcheck")

	installSh := filepath.Join(root, "site", "static", "install.sh")
	raw, err := os.ReadFile(installSh)
	if err != nil {
		t.Fatalf("read install.sh: %v", err)
	}
	text := string(raw)
	if !strings.HasPrefix(text, "#!/bin/sh\n") || !strings.Contains(text, "\nset -eu\n") {
		t.Error("site/static/install.sh must start with #!/bin/sh and enable set -eu")
	}
	for _, want := range []string{
		"https://sublet.dev/apt",
		"/etc/apt/keyrings",
		"sublet-archive-keyring.pgp",
		"/etc/apt/sources.list.d/sublet.sources",
		"Signed-By:",
		"sublet-host",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("site/static/install.sh missing %q", want)
		}
	}
	if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-n", installSh).CombinedOutput(); err != nil {
		t.Fatalf("sh -n install.sh failed: %v\n%s", err, out)
	}
	if shellcheckPath != "" {
		if out, err := exec.CommandContext(t.Context(), shellcheckPath, "-s", "sh", installSh).CombinedOutput(); err != nil {
			t.Fatalf("shellcheck install.sh failed: %v\n%s", err, out)
		}
	}

	buildSh := filepath.Join(root, "packaging", "apt", "build_repo.sh")
	if out, err := exec.CommandContext(t.Context(), "bash", "-n", buildSh).CombinedOutput(); err != nil {
		t.Fatalf("bash -n build_repo.sh failed: %v\n%s", err, out)
	}
	if shellcheckPath != "" {
		if out, err := exec.CommandContext(t.Context(), shellcheckPath, "-S", "warning", buildSh).CombinedOutput(); err != nil {
			t.Fatalf("shellcheck build_repo.sh failed: %v\n%s", err, out)
		}
	}
}

func TestAPTMergePackages(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed; skipping merge_packages.py test")
	}
	root := repoRoot(t)
	merger := filepath.Join(root, "packaging", "apt", "merge_packages.py")
	dir := t.TempDir()

	stanza := func(pkg, ver, arch, filename, sha string) string {
		return fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: %s\nFilename: %s\nSHA256: %s\n", pkg, ver, arch, filename, sha)
	}
	shaA := strings.Repeat("a", 64)
	shaB := strings.Repeat("b", 64)
	shaC := strings.Repeat("c", 64)
	shaD := strings.Repeat("d", 64)

	// 1. Fresh merge rewrites Filename to pool/<tag>/<basename>.
	new1 := filepath.Join(dir, "new1.Packages")
	out1 := filepath.Join(dir, "out1.Packages")
	body1 := strings.Join([]string{
		stanza("sublet", "0.1.0", "amd64", "./sublet_0.1.0_amd64.deb", shaA),
		stanza("sublet-traefik", "3.8.0-1", "amd64", "./sublet-traefik_3.8.0-1_amd64.deb", shaB),
	}, "\n")
	if err := os.WriteFile(new1, []byte(body1), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), py, merger, "--new", new1, "--tag", "v0.1.0", "--out", out1).CombinedOutput(); err != nil {
		t.Fatalf("merge v0.1.0 failed: %v\n%s", err, out)
	}
	got1, err := os.ReadFile(out1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got1), "Filename: pool/v0.1.0/sublet_0.1.0_amd64.deb") ||
		!strings.Contains(string(got1), "Filename: pool/v0.1.0/sublet-traefik_3.8.0-1_amd64.deb") {
		t.Fatalf("unexpected v0.1.0 merged output:\n%s", got1)
	}

	// 2. Subsequent release v0.1.1: new sublet version added, unchanged sublet-traefik 3.8.0-1
	//    with a different rebuild SHA256 reuses the original pool/v0.1.0 entry.
	new2 := filepath.Join(dir, "new2.Packages")
	out2 := filepath.Join(dir, "out2.Packages")
	body2 := strings.Join([]string{
		stanza("sublet", "0.1.1", "amd64", "./sublet_0.1.1_amd64.deb", shaC),
		stanza("sublet-traefik", "3.8.0-1", "amd64", "./sublet-traefik_3.8.0-1_amd64.deb", shaD),
	}, "\n")
	if err := os.WriteFile(new2, []byte(body2), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), py, merger, "--existing", out1, "--new", new2, "--tag", "v0.1.1", "--out", out2).CombinedOutput(); err != nil {
		t.Fatalf("merge v0.1.1 failed: %v\n%s", err, out)
	}
	got2, err := os.ReadFile(out2)
	if err != nil {
		t.Fatal(err)
	}
	s2 := string(got2)
	if !strings.Contains(s2, "Filename: pool/v0.1.0/sublet_0.1.0_amd64.deb") ||
		!strings.Contains(s2, "Filename: pool/v0.1.1/sublet_0.1.1_amd64.deb") ||
		!strings.Contains(s2, "Filename: pool/v0.1.0/sublet-traefik_3.8.0-1_amd64.deb") ||
		strings.Contains(s2, "pool/v0.1.1/sublet-traefik_3.8.0-1_amd64.deb") {
		t.Fatalf("unexpected v0.1.1 merged output:\n%s", s2)
	}

	// 3. Conflicting SHA256 for non-traefik package with same (Package, Version, Arch) must fail.
	conflict := filepath.Join(dir, "conflict.Packages")
	if err := os.WriteFile(conflict, []byte(stanza("sublet", "0.1.0", "amd64", "./sublet_0.1.0_amd64.deb", shaD)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := exec.CommandContext(t.Context(), py, merger, "--existing", out2, "--new", conflict, "--tag", "v0.1.2", "--out", filepath.Join(dir, "bad.Packages")).Run(); err == nil {
		t.Error("expected merge_packages.py to fail on SHA256 conflict for sublet 0.1.0")
	}

	// 4. Asset filename containing '~' must fail (GitHub Releases rewrites '~' to '.').
	tilde := filepath.Join(dir, "tilde.Packages")
	if err := os.WriteFile(tilde, []byte(stanza("sublet", "0.2.0~rc.1", "amd64", "./sublet_0.2.0~rc.1_amd64.deb", shaD)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := exec.CommandContext(t.Context(), py, merger, "--new", tilde, "--tag", "v0.2.0-rc.1", "--out", filepath.Join(dir, "tilde.out")).Run(); err == nil {
		t.Error("expected merge_packages.py to reject '~' in asset filename")
	}
}
