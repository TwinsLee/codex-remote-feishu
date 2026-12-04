package codexmanaged

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	relayruntime "github.com/kxn/codex-remote-feishu/internal/runtime"
)

func TestEnsureInterruptedReleaseProbePreservesRelease(t *testing.T) {
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled} {
		t.Run(cause.Error(), func(t *testing.T) {
			root := t.TempDir()
			configured := configuredFile(t, "0.173.0")
			release := filepath.Join(root, "releases", "0.174.0")
			if err := writeFakeInstall(release, "0.174.0"); err != nil {
				t.Fatal(err)
			}
			ops := fakeOperations("0.174.0")
			readVersion := ops.readVersion
			ops.readVersion = func(ctx context.Context, path string) (string, error) {
				if path == configured {
					return readVersion(ctx, path)
				}
				return "", cause
			}
			if binary, err := ensure(context.Background(), configured, root, ops); binary != "" || !errors.Is(err, cause) {
				t.Fatalf("want interrupted probe, got %q, %v", binary, err)
			}
			if _, err := installedBinary(release); err != nil {
				t.Fatal("interrupted probe moved the published release:", err)
			}
		})
	}
}

func TestVersionProbeReportsDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	binary := configuredFile(t, "#!/bin/sh\nexec /bin/sleep 10\n")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := readBinaryVersionWithEnv(ctx, binary, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline attribution, got %v", err)
	}
}

func TestSelectDoesNotWaitForUpdaterOrWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	root := t.TempDir()
	lock, err := relayruntime.AcquireLock(context.Background(), filepath.Join(root, "update.lock"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	configured := configuredFile(t, "#!/bin/sh\necho codex-cli 0.173.0\n")
	selectNow := func(binary string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return SelectWithEnv(ctx, binary, root, nil)
	}
	if binary, err := selectNow(configured); binary != configured || err != nil {
		t.Fatalf("verified offline binary with updater holding lock: %s %v", binary, err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 || entries[0].Name() != "update.lock" {
		t.Fatalf("selection wrote to the private root: %v %v", entries, err)
	}
	cache := filepath.Join(root, "check.json")
	if err := os.WriteFile(cache, []byte("invalid JSON"), 0o600); err != nil {
		t.Fatal(err)
	}
	if binary, err := selectNow(configured); binary != configured || err != nil {
		t.Fatalf("invalid cache should allow a verified offline binary: %q %v", binary, err)
	}
	for _, age := range []time.Duration{checkInterval, -checkInterval, 0} {
		if err := writeCheckRecord(root, cache, checkRecord{Latest: "0.174.0", CheckedAt: time.Now().Add(-age)}); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(cache)
		if err != nil {
			t.Fatal(err)
		}
		binary, err := selectNow(configured)
		if age == 0 {
			if binary != "" || err == nil || !strings.Contains(err.Error(), "0.174.0") {
				t.Errorf("fresh confirmation must block an older binary: %q %v", binary, err)
			}
		} else if binary != configured || err != nil {
			t.Errorf("cache age %s should allow a verified offline binary: %q %v", age, binary, err)
		}
		if after, err := os.ReadFile(cache); err != nil || string(after) != string(before) {
			t.Fatalf("selection changed the updater's check record: %v", err)
		}
	}
	preview := configuredFile(t, "#!/bin/sh\necho codex-cli 0.173.1-alpha.1\n")
	if binary, err := selectNow(preview); binary != preview || err != nil {
		t.Fatalf("explicit preview: %q %v", binary, err)
	}
	release := filepath.Join(root, "releases", "0.174.0")
	if err := writeFakeInstall(release, "#!/bin/sh\necho codex-cli 0.174.0\n"); err != nil {
		t.Fatal(err)
	}
	want, err := installedBinary(release)
	if err != nil {
		t.Fatal(err)
	}
	if binary, err := selectNow(configured); binary != want || err != nil {
		t.Fatalf("published release: %q %v", binary, err)
	}
}

func TestInstallPrivateReportsDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX npm executable fixture")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte("#!/bin/sh\nexec /bin/sleep 10\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := installPrivateWithEnv(ctx, t.TempDir(), "0.174.0", []string{"PATH=" + bin})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want npm deadline attribution, got %v", err)
	}
}
