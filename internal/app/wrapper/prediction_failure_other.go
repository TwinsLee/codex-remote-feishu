//go:build !darwin && !linux

package wrapper

// Do not store plaintext on systems without the Unix ownership checks.
func (*predictionFailure) write(string) error { return nil }
