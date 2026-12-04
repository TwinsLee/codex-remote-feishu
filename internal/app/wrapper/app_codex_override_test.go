package wrapper

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/app/codexmanaged"
	relayruntime "github.com/kxn/codex-remote-feishu/internal/runtime"
)

func TestManagedCodexExplicitOwnedSelectionAndFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell executable fixture")
	}
	root := t.TempDir()
	binary := filepath.Join(root, "patched codex")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\necho codex-cli 0.174.0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Source: "headless", Managed: true, Lifetime: "daemon-owned", CodexRealBinary: filepath.Join(root, "missing-default"), RuntimePaths: relayruntime.Paths{StateDir: root}}
	app := New(cfg)
	got, err := app.selectCodexChildBinary(context.Background(), []string{codexmanaged.BinaryOverrideEnv + "=" + binary}, nil)
	if err != nil || got != binary {
		t.Fatalf("owned selector returned %q, %v", got, err)
	}
	for _, external := range []Config{
		{Source: "vscode", Managed: true, Lifetime: "host-bound"},
		{Source: "headless", Lifetime: "standalone"},
	} {
		external.CodexRealBinary = cfg.CodexRealBinary
		got, err := New(external).selectCodexChildBinary(context.Background(), []string{codexmanaged.BinaryOverrideEnv + "=" + binary}, nil)
		if err != nil || got != cfg.CodexRealBinary {
			t.Fatalf("external client changed binary: %q, %v", got, err)
		}
	}
	t.Setenv(codexmanaged.BinaryOverrideEnv, filepath.Join(root, "missing-patch"))
	stopped := false
	current := &childSession{cancel: func() { stopped = true }}
	next, err := app.restartChildSession(context.Background(), restartRequest{}, current, nil, nil, nil, nil, nil, nil, nil, 0, nil, nil, nil)
	if err == nil || next != current || stopped {
		t.Fatalf("invalid override disturbed current child: stopped=%v err=%v", stopped, err)
	}
}

func TestManagedCodexExplicitNativeLaunchAndRestart(t *testing.T) {
	binary := os.Getenv("TEST_PATCHED_CODEX_BINARY")
	if binary == "" {
		t.Skip("requires an explicitly supplied isolated native candidate")
	}
	t.Setenv(codexmanaged.BinaryOverrideEnv, binary)
	root := t.TempDir()
	app := New(Config{Source: "headless", Managed: true, Lifetime: "daemon-owned", CodexRealBinary: filepath.Join(root, "missing-default"), WorkspaceRoot: root, Args: []string{"app-server"}, RuntimePaths: relayruntime.Paths{StateDir: root}})
	defer cleanupBackendRuntime(app.runtime)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	current, err := app.launchCodexChildSession(ctx, nil, nil)
	if err != nil {
		t.Fatalf("native wrapper bootstrap: %v", err)
	}
	defer stopChildSession(current, nil)
	if current.cmd.Path != binary {
		t.Fatalf("launched %q, want %q", current.cmd.Path, binary)
	}
	writeCh := make(chan []byte, 8)
	errCh := make(chan error, 8)
	var generation int64
	next, err := app.restartChildSession(ctx, restartRequest{}, current, io.Discard, io.Discard, writeCh, nil, newCommandResponseTracker(), newRuntimeTurnTracker(), &generation, 2, errCh, nil, nil)
	if next != nil && next != current {
		defer stopChildSession(next, nil)
	}
	if err != nil {
		t.Fatalf("native wrapper restart: %v", err)
	}
	if next == current || next.cmd.Path != binary || next.cmd.Process.Pid == current.cmd.Process.Pid {
		t.Fatal("restart did not launch a new process from the explicit candidate")
	}
	if len(writeCh) != 0 {
		t.Fatal("bootstrap-only trial unexpectedly queued a thread restore request")
	}
	t.Log("real candidate selected through owned wrapper bootstrap and replacement; no thread or model turn started")
}
