// Package logfile is an io.Writer that appends to a file and rolls it over by size, so a
// log can be read without access to the container runtime. One previous file is kept (path + ".1").
package logfile

import (
	"os"
	"sync"
)

type Writer struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
}

// Open creates path (mode 0644) if needed and appends to it. At max bytes it moves the file to
// path+".1" (replacing any older one) and starts a new one.
func Open(path string, max int64) (*Writer, error) {
	w := &Writer{path: path, max: max}
	if err := w.open(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Writer) open() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	_ = f.Chmod(0o644)
	w.f, w.size = f, fi.Size()
	return nil
}

// Write never fails the caller: a log line that can't be written to the file is dropped
// (it still goes to the other destination).
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return len(p), nil
	}
	if w.size+int64(len(p)) > w.max && w.size > 0 {
		w.f.Close()
		_ = os.Rename(w.path, w.path+".1")
		if err := w.open(); err != nil {
			w.f = nil
			return len(p), nil
		}
	}
	n, _ := w.f.Write(p)
	w.size += int64(n)
	return len(p), nil
}

func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}
