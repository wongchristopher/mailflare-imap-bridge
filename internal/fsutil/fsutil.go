// Package fsutil has small file helpers shared by the bridge's state files.
package fsutil

import (
	"os"
	"path/filepath"
)

// WriteAtomic writes data to a temp file in the same directory and renames it over
// path, so readers never see a half-written file; on failure the old file is untouched.
func WriteAtomic(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, perm)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	// Make the rename itself durable: after a power cut the directory could otherwise
	// still name the old file (or none, for a new one).
	if d, derr := os.Open(filepath.Dir(path)); derr == nil {
		_ = d.Sync() // not supported everywhere; the data itself is synced above
		d.Close()
	}
	return nil
}
