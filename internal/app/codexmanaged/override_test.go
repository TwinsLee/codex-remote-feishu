package codexmanaged

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	relayruntime "github.com/kxn/codex-remote-feishu/internal/runtime"
)

const explicitTestEnv = "CODEX_REMOTE_MANAGED_CODEX_BINARY"

var explicitAPIs = []struct {
	name string
	call func(context.Context, string, string, []string) (string, error)
}{
	{"ensure", EnsureWithEnv},
	{"select", SelectWithEnv},
}

func explicitFixture(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	return configuredFile(t, "#!/bin/sh\n"+body+"\n")
}

func explicitTree(t *testing.T, root string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files[path] = string(raw)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestExplicitBinaryPrecedesManagedReleasesWithoutWritesOrLockWait(t *testing.T) {
	patched := explicitFixture(t, "echo codex-cli 0.174.0")
	for _, privateVersion := range []string{"0.174.0", "0.175.0"} {
		for _, api := range explicitAPIs {
			t.Run(privateVersion+"/"+api.name, func(t *testing.T) {
				root := t.TempDir()
				if err := writeFakeInstall(filepath.Join(root, "releases", privateVersion), "#!/bin/sh\necho codex-cli "+privateVersion+"\n"); err != nil {
					t.Fatal(err)
				}
				if err := writeCheckRecord(root, filepath.Join(root, "check.json"), checkRecord{Latest: "0.176.0", CheckedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
				lock, err := relayruntime.AcquireLock(context.Background(), filepath.Join(root, "update.lock"), false)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Release()
				before := explicitTree(t, root)
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				got, err := api.call(ctx, patched, root, []string{explicitTestEnv + "=" + patched})
				if err != nil || got != patched {
					t.Fatalf("explicit candidate lost to managed state: got=%q err=%v", got, err)
				}
				if after := explicitTree(t, root); !reflect.DeepEqual(after, before) {
					t.Fatal("explicit selection changed managed releases/check record")
				}
			})
		}
	}
}

func TestExplicitBinaryDoesNotRequireConfiguredDefaultOrPrivateRoot(t *testing.T) {
	patched := explicitFixture(t, "echo codex-cli 0.174.0+patched")
	for _, api := range explicitAPIs {
		t.Run(api.name, func(t *testing.T) {
			got, err := api.call(context.Background(), "missing-default-codex", "", []string{explicitTestEnv + "=" + patched})
			if err != nil || got != patched {
				t.Fatalf("unrelated defaults blocked explicit candidate: got=%q err=%v", got, err)
			}
		})
	}
}

func TestExplicitBinaryRejectsInvalidChoiceWithoutFallback(t *testing.T) {
	configured := explicitFixture(t, "echo codex-cli 0.174.0")
	nonExecutable := explicitFixture(t, "echo codex-cli 0.174.0")
	if err := os.Chmod(nonExecutable, 0o600); err != nil {
		t.Fatal(err)
	}
	choices := []struct{ name, path string }{
		{"empty", ""},
		{"blank", " \t"},
		{"relative", "./codex"},
		{"missing", filepath.Join(t.TempDir(), "missing")},
		{"directory", t.TempDir()},
		{"not-executable", nonExecutable},
		{"wrong-program", explicitFixture(t, "echo other-cli 0.174.0")},
		{"invalid-version", explicitFixture(t, "echo codex-cli invalid")},
	}
	for _, choice := range choices {
		for _, api := range explicitAPIs {
			t.Run(choice.name+"/"+api.name, func(t *testing.T) {
				root := t.TempDir()
				if err := writeCheckRecord(root, filepath.Join(root, "check.json"), checkRecord{Latest: "0.174.0", CheckedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
				before := explicitTree(t, root)
				got, err := api.call(context.Background(), configured, root, []string{explicitTestEnv + "=" + choice.path})
				if got != "" || err == nil || !strings.Contains(err.Error(), explicitTestEnv) {
					t.Fatalf("invalid explicit choice silently fell back: got=%q err=%v", got, err)
				}
				if after := explicitTree(t, root); !reflect.DeepEqual(after, before) {
					t.Fatal("invalid explicit selection changed managed state")
				}
			})
		}
	}
}

func TestExplicitBinaryPreservesContextErrors(t *testing.T) {
	slow := explicitFixture(t, "exec /bin/sleep 10")
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled} {
		for _, api := range explicitAPIs {
			t.Run(cause.Error()+"/"+api.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
				if cause == context.Canceled {
					cancel()
				}
				got, err := api.call(ctx, "missing-default", "", []string{explicitTestEnv + "=" + slow})
				if got != "" || !errors.Is(err, cause) || !strings.Contains(err.Error(), explicitTestEnv) {
					t.Fatalf("lost explicit probe context cause: got=%q err=%v", got, err)
				}
			})
		}
	}
}

func TestExplicitBinaryUsesOnlySuppliedEnvironmentAndLastDuplicate(t *testing.T) {
	configured := explicitFixture(t, "echo codex-cli 0.174.0")
	patched := explicitFixture(t, "echo codex-cli 0.174.0")
	t.Setenv(explicitTestEnv, "invalid-host-environment")
	for _, api := range explicitAPIs {
		t.Run(api.name, func(t *testing.T) {
			root := t.TempDir()
			if err := writeCheckRecord(root, filepath.Join(root, "check.json"), checkRecord{Latest: "0.174.0", CheckedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			got, err := api.call(context.Background(), configured, root, nil)
			if err != nil || got != configured {
				t.Fatalf("host override leaked into supplied environment: got=%q err=%v", got, err)
			}
			env := []string{explicitTestEnv + "=invalid", explicitTestEnv + "=" + patched}
			got, err = api.call(context.Background(), configured, root, env)
			if err != nil || got != patched {
				t.Fatalf("last explicit value did not win: got=%q err=%v", got, err)
			}
			env = append(env, explicitTestEnv+"=")
			if got, err = api.call(context.Background(), configured, root, env); got != "" || err == nil {
				t.Fatalf("last empty explicit value did not fail: got=%q err=%v", got, err)
			}
		})
	}
}

func TestExplicitBinaryRemovalRestoresManagedPrivateSelection(t *testing.T) {
	patched := explicitFixture(t, "echo codex-cli 0.174.0")
	root := t.TempDir()
	release := filepath.Join(root, "releases", "0.175.0")
	if err := writeFakeInstall(release, "#!/bin/sh\necho codex-cli 0.175.0\n"); err != nil {
		t.Fatal(err)
	}
	official, err := installedBinary(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeCheckRecord(root, filepath.Join(root, "check.json"), checkRecord{Latest: "0.175.0", CheckedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	lock, err := relayruntime.AcquireLock(context.Background(), filepath.Join(root, "update.lock"), false)
	if err != nil {
		t.Fatal(err)
	}
	lock.Release()
	rollback := filepath.Join(t.TempDir(), "rollback-marker")
	if err := os.WriteFile(rollback, []byte("original outside release"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := explicitTree(t, root)
	for _, api := range explicitAPIs {
		t.Run(api.name, func(t *testing.T) {
			got, err := api.call(context.Background(), patched, root, []string{explicitTestEnv + "=" + patched})
			if err != nil || got != patched {
				t.Fatalf("explicit candidate not selected: got=%q err=%v", got, err)
			}
			got, err = api.call(context.Background(), patched, root, nil)
			if err != nil || got != official {
				t.Fatalf("removing override did not restore private official: got=%q err=%v", got, err)
			}
			if after := explicitTree(t, root); !reflect.DeepEqual(after, before) {
				t.Fatal("override/default transition changed releases/check record")
			}
			if raw, err := os.ReadFile(rollback); err != nil || string(raw) != "original outside release" {
				t.Fatalf("rollback artifact changed: %q, %v", raw, err)
			}
		})
	}
}

func TestExplicitNativeCandidateAndOfficialRollback(t *testing.T) {
	patched, official := os.Getenv("TEST_PATCHED_CODEX_BINARY"), os.Getenv("TEST_OFFICIAL_CODEX_BINARY")
	if patched == "" || official == "" || runtime.GOOS == "windows" {
		t.Skip("requires explicitly supplied isolated POSIX native binaries")
	}
	root := t.TempDir()
	version, err := readBinaryVersionWithEnv(context.Background(), official, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(root, "releases", version)
	if err := writeFakeInstall(release, version); err != nil {
		t.Fatal(err)
	}
	private, err := installedBinary(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(private); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(official, private); err != nil {
		t.Fatal(err)
	}
	if err := writeCheckRecord(root, filepath.Join(root, "check.json"), checkRecord{Latest: "0.999.0", CheckedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), explicitTestEnv+"="+patched)
	for _, api := range explicitAPIs {
		got, err := api.call(context.Background(), official, root, env)
		if err != nil || got != patched {
			t.Fatalf("%s selected %q with real official present: %v", api.name, got, err)
		}
	}
	quarantine := filepath.Join(root, ".quarantine-test")
	if err := os.Rename(release, quarantine); err != nil {
		t.Fatal(err)
	}
	// The independent official fixture remains outside the renamed release.
	if _, err := readBinaryVersionWithEnv(context.Background(), official, os.Environ()); err != nil {
		t.Fatalf("rollback executable lost after release rename: %v", err)
	}
	if got, err := SelectWithEnv(context.Background(), official, root, env); err != nil || got != patched {
		t.Fatalf("release rename disturbed explicit candidate: %q, %v", got, err)
	}
	if err := os.Rename(quarantine, release); err != nil {
		t.Fatal(err)
	}
	if err := writeCheckRecord(root, filepath.Join(root, "check.json"), checkRecord{Latest: version, CheckedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, api := range explicitAPIs {
		got, err := api.call(context.Background(), official, root, os.Environ())
		if err != nil || got != private {
			t.Fatalf("%s default official selection not restored: %q, %v", api.name, got, err)
		}
	}
}
