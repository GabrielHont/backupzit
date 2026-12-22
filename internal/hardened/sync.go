package hardened

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

// syncDir makes the names in dir survive a power cut. Windows cannot do it,
// and some mounted storage (FUSE, network) has no such call.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir) // #nosec G304 -- a folder of the local repository
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	return nil
}

// SyncNew makes the name of the new file p survive a power cut.
func SyncNew(p string) error { return syncDir(filepath.Dir(p)) }

// MkdirAll creates dir and its parents, and makes the new names survive a
// power cut.
func MkdirAll(dir string, perm os.FileMode) error {
	var made []string
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); err == nil || !errors.Is(err, os.ErrNotExist) || filepath.Dir(d) == d {
			break
		}
		made = append(made, d)
	}
	if err := os.MkdirAll(dir, perm); err != nil {
		return err
	}
	for _, d := range made {
		if err := syncDir(filepath.Dir(d)); err != nil {
			return err
		}
	}
	return nil
}
