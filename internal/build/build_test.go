package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
)

type fakeBuildRunner struct {
	cmds    []backend.Cmd
	outputs map[string]string
	errs    map[string]error
	onPush  func(stagePath string)
}

func TestPromoteSourcePreservesNonSymlinks(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "directory"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"file", "directory/contents"} {
		path = filepath.Join(root, path)
		if err := os.WriteFile(path, []byte("preserve"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, app := range []string{"file", "directory"} {
		if err := PromoteSourceStage(root, app, ".stage-web-v1"); err == nil {
			t.Errorf("promoted over %s", app)
		}
	}
	for _, path := range []string{"file", "directory/contents"} {
		if got, err := os.ReadFile(filepath.Join(root, path)); string(got) != "preserve" || err != nil {
			t.Fatalf("%s changed: %q, %v", path, got, err)
		}
	}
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
	return backend.Result{Stdout: f.outputs[key]}, f.errs[key]
}

func TestBuildAndStageAndPull(t *testing.T) {
	stageRoot := t.TempDir()
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
		Target:     "prod",
		StageRoot:  stageRoot,
	})
	if err != nil {
		t.Fatalf("BuildAndStage failed: %v", err)
	}
	if res.Image != "localhost/sublet-myapp:a1b2c3d" || !strings.HasPrefix(res.StageName, "myapp_a1b2c3d_") {
		t.Fatalf("unexpected BuildResult: %+v", res)
	}

	// Verify staged manifest.json was chmodded 0640 for sublet-runtime group read.
	fi, err := os.Stat(filepath.Join(stageRoot, res.StageName, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("staged file mode = %o, want 0640", fi.Mode().Perm())
	}

	// Verify systemd-run build scope + --target + podman push --format oci dir:... commands.
	if len(fr.cmds) != 2 || fr.cmds[0].Name != "systemd-run" || fr.cmds[1].Name != "podman" {
		t.Fatalf("unexpected commands: %+v", fr.cmds)
	}
	joinedBuild := strings.Join(fr.cmds[0].Args, " ")
	if !strings.Contains(joinedBuild, "podman build --layers") || !strings.Contains(joinedBuild, "--target prod") {
		t.Fatalf("build command missing expected flags: %v", fr.cmds[0].Args)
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
	if _, err := os.Stat(filepath.Join(stageRoot, res.StageName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected staged directory to be removed")
	}
	// CleanupStage on missing root is idempotent.
	if err := CleanupStage(filepath.Join(t.TempDir(), "missing"), res.StageName); err != nil {
		t.Fatalf("idempotent CleanupStage failed: %v", err)
	}
}

func TestBuildPushFailureCleansUpStageAndRejectsBadRefs(t *testing.T) {
	stageRoot := t.TempDir()
	srcDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(srcDir, "Dockerfile"), []byte("FROM scratch\n"), 0o644)
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})
	fr := &fakeBuildRunner{errs: map[string]error{"podman push": errors.New("disk full")}}

	builder := &Builder{Backend: b, Runner: fr}
	if _, err := builder.BuildAndStage(t.Context(), Request{
		App:       "myapp",
		Tag:       "v1",
		SrcDir:    srcDir,
		StageRoot: stageRoot,
	}); err == nil {
		t.Fatal("expected BuildAndStage error when push fails")
	}
	entries, _ := os.ReadDir(stageRoot)
	for _, ent := range entries {
		if ent.Name() != builderStoreLockName {
			t.Fatalf("expected failed stage dir to be cleaned up, found unexpected entry %q", ent.Name())
		}
	}

	if _, err := PullStagedImage(t.Context(), b, fr, stageRoot, "myapp-v1", "--flag-injection"); err == nil {
		t.Fatal("expected PullStagedImage to reject leading-dash image tag")
	}
	if _, _, err := InspectImageUser(t.Context(), b, fr, "-bad"); err == nil {
		t.Fatal("expected InspectImageUser to reject invalid image ref")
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

func TestPromoteAndCleanupSourceStagePreservesPinnedTarget(t *testing.T) {
	srcRoot := t.TempDir()
	stage1 := ".stage-web-v1-aaaa1111"
	stage2 := ".stage-web-v2-bbbb2222"
	if err := os.MkdirAll(filepath.Join(srcRoot, stage1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcRoot, stage2), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := PromoteSourceStage(srcRoot, "web", stage1); err != nil {
		t.Fatalf("PromoteSourceStage(stage1): %v", err)
	}
	// CleanupSourceStage must NOT delete the directory currently pinned by src/web.
	if err := CleanupSourceStage(srcRoot, stage1); err != nil {
		t.Fatalf("CleanupSourceStage(pinned stage1): %v", err)
	}
	if _, err := os.Stat(filepath.Join(srcRoot, stage1)); err != nil {
		t.Fatalf("pinned stage1 was unexpectedly deleted: %v", err)
	}

	// Promote stage2 -> stage1 is now unpinned and must be removed by CleanupSourceStage.
	if err := PromoteSourceStage(srcRoot, "web", stage2); err != nil {
		t.Fatalf("PromoteSourceStage(stage2): %v", err)
	}
	if err := CleanupSourceStage(srcRoot, stage1); err != nil {
		t.Fatalf("CleanupSourceStage(unpinned stage1): %v", err)
	}
	if _, err := os.Stat(filepath.Join(srcRoot, stage1)); !os.IsNotExist(err) {
		t.Fatalf("unpinned stage1 should have been deleted, stat err=%v", err)
	}
	target, err := os.Readlink(filepath.Join(srcRoot, "web"))
	if err != nil || target != stage2 {
		t.Fatalf("src/web symlink = (%q, %v), want %q", target, err, stage2)
	}
}
