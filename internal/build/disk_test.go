package build_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
)

type noopRunner struct {
	called bool
}

func (n *noopRunner) Run(_ context.Context, _ backend.Cmd) (backend.Result, error) {
	n.called = true
	return backend.Result{}, nil
}

func TestBuildAndStageFailsOnLowDiskOrInodeHeadroom(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stageRoot := t.TempDir()
	runner := &noopRunner{}
	b := &build.Builder{
		Backend: backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir(), Runner: runner}),
		Runner:  runner,
		DiskStat: func(string) (build.DiskUsage, error) {
			return build.DiskUsage{
				FreeBytes:   128 << 20, // below default 512 MiB
				TotalBytes:  10 << 30,
				FreeInodes:  100000,
				TotalInodes: 200000,
			}, nil
		},
	}

	_, err := b.BuildAndStage(t.Context(), build.Request{
		App:       "demo",
		Tag:       "v1",
		SrcDir:    srcDir,
		StageRoot: stageRoot,
	})
	if err == nil || !strings.Contains(err.Error(), "insufficient free disk space") {
		t.Fatalf("expected low disk error, got %v", err)
	}
	if runner.called {
		t.Fatal("build command should not execute when disk headroom check fails")
	}

	b.DiskStat = func(string) (build.DiskUsage, error) {
		return build.DiskUsage{
			FreeBytes:   2 << 30,
			TotalBytes:  10 << 30,
			FreeInodes:  100, // below default 1024
			TotalInodes: 200000,
		}, nil
	}
	_, err = b.BuildAndStage(t.Context(), build.Request{
		App:       "demo",
		Tag:       "v1",
		SrcDir:    srcDir,
		StageRoot: stageRoot,
	})
	if err == nil || !strings.Contains(err.Error(), "insufficient free inodes") {
		t.Fatalf("expected low inode error, got %v", err)
	}
}
