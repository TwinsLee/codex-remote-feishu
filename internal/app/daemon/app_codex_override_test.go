package daemon

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/kxn/codex-remote-feishu/internal/app/codexmanaged"
	relayruntime "github.com/kxn/codex-remote-feishu/internal/runtime"
)

func TestManagedCodexExplicitWarmup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell executable fixture")
	}
	root := t.TempDir()
	binary := filepath.Join(root, "patched codex")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\necho codex-cli 0.174.0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	app := &App{headlessRuntime: HeadlessRuntimeConfig{
		CodexRealBinary: filepath.Join(root, "missing-default"),
		BaseEnv:         []string{codexmanaged.BinaryOverrideEnv + "=" + binary},
		Paths:           relayruntime.Paths{StateDir: root},
	}}
	app.warmManagedCodex(context.Background(), true, nil)
	if got := app.headlessRuntime.CodexRealBinary; got != binary {
		t.Fatalf("startup selected %q, want explicit candidate %q", got, binary)
	}
	app.headlessRuntime.BaseEnv = []string{codexmanaged.BinaryOverrideEnv + "=" + filepath.Join(root, "missing-patch")}
	app.warmManagedCodex(context.Background(), true, nil)
	if app.headlessRuntime.CodexRealBinary != binary {
		t.Fatal("failed explicit warmup replaced the current runtime")
	}
	if _, err := os.Stat(filepath.Join(root, "codex-runtime")); !os.IsNotExist(err) {
		t.Fatalf("explicit warmup touched private installation: %v", err)
	}
}

func TestManagedCodexExplicitNativeWarmup(t *testing.T) {
	binary := os.Getenv("TEST_PATCHED_CODEX_BINARY")
	if binary == "" {
		t.Skip("requires an explicitly supplied isolated native candidate")
	}
	root := t.TempDir()
	app := &App{headlessRuntime: HeadlessRuntimeConfig{
		CodexRealBinary: filepath.Join(root, "missing-default"),
		BaseEnv:         append(os.Environ(), codexmanaged.BinaryOverrideEnv+"="+binary),
		Paths:           relayruntime.Paths{StateDir: root},
	}}
	app.warmManagedCodex(context.Background(), true, nil)
	if app.headlessRuntime.CodexRealBinary != binary {
		t.Fatal("native startup prewarm did not select the explicit candidate")
	}
}
