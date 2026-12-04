package codexmanaged

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// SelectWithEnv verifies the configured binary and already-published releases.
// Only the updater installs releases or refreshes the stable version record.
func SelectWithEnv(ctx context.Context, configuredBinary, root string, env []string) (string, error) {
	env = append([]string{}, env...)
	if binary, explicit, err := explicitBinary(ctx, env); explicit {
		return binary, err
	}
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("private Codex install root is empty")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve private Codex install root: %w", err)
	}
	resolved, err := configuredCodexBinary(configuredBinary, env)
	if err != nil {
		return "", fmt.Errorf("resolve configured Codex: %w", err)
	}
	best, preview, err := bestInstalled(ctx, resolved, root, operations{
		readVersion: func(ctx context.Context, binary string) (string, error) {
			return readBinaryVersionWithEnv(ctx, binary, env)
		},
	})
	if err != nil {
		return "", err
	}
	if preview {
		return best.binary, nil
	}
	confirmed, checkedAt, err := readConfirmedVersion(filepath.Join(root, "check.json"))
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("read private Codex version record: %w", err)
	}
	age := time.Since(checkedAt)
	if age >= 0 && age < checkInterval && confirmed.newerThan(best.version) {
		return "", fmt.Errorf("private Codex %s is not ready; waiting for the managed update", confirmed.text)
	}
	return best.binary, nil
}

func bestInstalled(ctx context.Context, binary, root string, ops operations) (candidate, bool, error) {
	configured, err := verifyCandidate(ctx, binary, ops)
	if err != nil {
		return candidate{}, false, fmt.Errorf("verify configured Codex before private update: %w", err)
	}
	best, err := newestPrivate(ctx, root, ops)
	if err != nil {
		return candidate{}, false, err
	}
	if best.binary == "" || configured.version.newerThan(best.version) {
		best = configured
	}
	// A configured preview opts out of the stable-channel requirement.
	return best, configured.version.preview != "", nil
}

func readConfirmedVersion(path string) (version, time.Time, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return version{}, time.Time{}, err
	}
	var record checkRecord
	if json.Unmarshal(raw, &record) != nil || record.CheckedAt.IsZero() {
		return version{}, time.Time{}, nil
	}
	latest, err := parseVersion(record.Latest)
	if err != nil || latest.preview != "" {
		return version{}, time.Time{}, nil
	}
	return latest, record.CheckedAt, nil
}
