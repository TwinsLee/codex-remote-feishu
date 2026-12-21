//go:build darwin || linux

package wrapper

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"golang.org/x/sys/unix"
)

const predictionFailureLimit = 1000

var predictionFailureName = regexp.MustCompile("^sample-[0-9]{8}T[0-9]{6}[.][0-9]{9}Z-[A-Z2-7]{26,}[.]json$")

// The owner explicitly enables capture by creating this private directory.
// Keep all operations relative to its verified descriptor, even during rotation.
func (f *predictionFailure) write(stateDir string) error {
	path := filepath.Join(stateDir, "prediction-failures")
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), path)
	defer dir.Close()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if stat.Uid != uint32(os.Geteuid()) || stat.Mode&0777 != 0700 {
		return os.ErrPermission
	}

	name := "sample-" + f.Time.UTC().Format("20060102T150405.000000000Z") + "-" + rand.Text() + ".json"
	tmp := "." + name
	out, err := unix.Openat(fd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(out), tmp)
	writeErr := json.NewEncoder(file).Encode(f)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = unix.Unlinkat(fd, tmp, 0)
		return err
	}
	if err := unix.Renameat(fd, tmp, fd, name); err != nil {
		_ = unix.Unlinkat(fd, tmp, 0)
		return err
	}
	// Each writer publishes a complete record before listing the directory.
	// Concurrent writers may already have removed the same oldest records.
	names, err := dir.Readdirnames(-1)
	if err != nil || len(names) <= predictionFailureLimit {
		return err
	}
	names = slices.DeleteFunc(names, func(name string) bool { return !predictionFailureName.MatchString(name) })
	slices.Sort(names)
	for _, old := range names[:max(0, len(names)-predictionFailureLimit)] {
		if err := unix.Unlinkat(fd, old, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return err
		}
	}
	return nil
}
