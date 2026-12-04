package codexmanaged

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
)

// BinaryOverrideEnv explicitly selects one verified executable instead of the
// managed stable channel. It is read only from the supplied child environment.
const BinaryOverrideEnv = "CODEX_REMOTE_MANAGED_CODEX_BINARY"

func explicitBinary(ctx context.Context, env []string) (string, bool, error) {
	// exec.Cmd uses the last entry when a child environment contains duplicates.
	for i := len(env) - 1; i >= 0; i-- {
		key, path, ok := strings.Cut(env[i], "=")
		if !ok || (key != BinaryOverrideEnv && (runtime.GOOS != "windows" || !strings.EqualFold(key, BinaryOverrideEnv))) {
			continue
		}
		if !filepath.IsAbs(path) {
			return "", true, fmt.Errorf("%s requires an absolute Codex executable path", BinaryOverrideEnv)
		}
		binary, err := configuredCodexBinary(path, env)
		if err == nil {
			var text string
			text, err = readBinaryVersionWithEnv(ctx, binary, env)
			if err == nil {
				_, err = parseVersion(text)
			}
		}
		if err != nil {
			return "", true, fmt.Errorf("%s: verify explicit Codex executable: %w", BinaryOverrideEnv, err)
		}
		return binary, true, nil
	}
	return "", false, nil
}
