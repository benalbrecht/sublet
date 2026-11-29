package build

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
)

type fakeBuildRunner struct {
	cmds    []backend.Cmd
	outputs map[string]string
	onPush  func(stagePath string)
}

func (f *fakeBuildRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	f.cmds = append(f.cmds, cmd)
	if cmd.Name == "podman" && len(cmd.Args) >= 5 && cmd.Args[0] == "push" {
		if dirPath, ok := strings.CutPrefix(cmd.Args[4], "dir:"); ok && f.onPush != nil {
			f.onPush(dirPath)
		}
	}
	key := cmd.Name
	if len(cmd.Args) > 0 {
		key += " " + cmd.Args[0]
	}
	return backend.Result{Stdout: f.outputs[key]}, nil
}

func TestBuildAndStageAndPull(t *testing.T) {
	stageRoot := t.TempDir()
	srcDir := t.TempDir()
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})

	fr := &fakeBuildRunner{
		outputs: map[string]string{
			"podman pull":  "3d8fcdac8e57ea8bb0855d9c0db0860242df0240285c3e2ed07c7aa123c45a56\n",
			"podman image": "1000:1001\n",
		},
		onPush: func(stagePath string) {
			_ = os.WriteFile(filepath.Join(stagePath, "manifest.json"), []byte(`{}`), 0o600)
		},
	}

	builder := &Builder{Backend: b, Runner: fr}
	res, err := builder.BuildAndStage(t.Context(), Request{
		App:        "myapp",
		Tag:        "a1b2c3d",
		SrcDir:     srcDir,
		Dockerfile: "Dockerfile",
		StageRoot:  stageRoot,
	})
	if err != nil {
		t.Fatalf("BuildAndStage failed: %v", err)
	}
	if res.Image != "localhost/sublet-myapp:a1b2c3d" || res.StageName != "myapp-a1b2c3d" {
		t.Fatalf("unexpected BuildResult: %+v", res)
	}

	// Verify staged manifest.json was chmodded 0640 for sublet-runtime group read.
	fi, err := os.Stat(filepath.Join(stageRoot, "myapp-a1b2c3d", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("staged file mode = %o, want 0640", fi.Mode().Perm())
	}

	// Verify systemd-run build scope + podman push --format oci dir:... commands.
	if len(fr.cmds) != 2 || fr.cmds[0].Name != "systemd-run" || fr.cmds[1].Name != "podman" {
		t.Fatalf("unexpected commands: %+v", fr.cmds)
	}
	if !strings.Contains(strings.Join(fr.cmds[0].Args, " "), "podman build --layers") {
		t.Fatalf("build command missing podman build --layers: %v", fr.cmds[0].Args)
	}

	// Pull staged image into runtime and inspect user.
	if _, err := PullStagedImage(t.Context(), b, fr, stageRoot, res.StageName, res.Image); err != nil {
		t.Fatalf("PullStagedImage failed: %v", err)
	}
	uid, gid, err := InspectImageUser(t.Context(), b, fr, res.Image)
	if err != nil {
		t.Fatalf("InspectImageUser failed: %v", err)
	}
	if uid != 1000 || gid != 1001 {
		t.Fatalf("InspectImageUser = (%d, %d), want (1000, 1001)", uid, gid)
	}

	// Cleanup stage directory leaves 0 bytes at rest.
	if err := CleanupStage(stageRoot, res.StageName); err != nil {
		t.Fatalf("CleanupStage failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stageRoot, res.StageName)); !os.IsNotExist(err) {
		t.Fatal("expected staged directory to be removed")
	}
}

func TestParseImageUser(t *testing.T) {
	cases := []struct {
		in      string
		wantUID int
		wantGID int
	}{
		{"", 0, 0},
		{"root", 0, 0},
		{"root:root", 0, 0},
		{"1000", 1000, 1000},
		{"1000:2000", 1000, 2000},
		{"1000:", 1000, 1000},
		{"node", 0, 0},
		{"1000:staff", 1000, 1000},
		{"999999", 0, 0},
		{"-1:1000", 0, 0},
	}
	for _, tc := range cases {
		u, g := ParseImageUser(tc.in)
		if u != tc.wantUID || g != tc.wantGID {
			t.Errorf("ParseImageUser(%q) = (%d, %d), want (%d, %d)", tc.in, u, g, tc.wantUID, tc.wantGID)
		}
	}
}

func TestStageValidationRejectsTraversal(t *testing.T) {
	for _, bad := range []string{"../escape", "a/b", "", "..", "BAD_UPPER"} {
		if err := ValidateStageName(bad); err == nil {
			t.Errorf("expected ValidateStageName(%q) error", bad)
		}
	}
}
