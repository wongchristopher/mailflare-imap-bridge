package accounts

import (
	"context"
	"os"
	"slices"
	"time"
)

// Watch calls onChange with the parsed accounts list whenever the file's contents
// change, checking every interval. It does not call onChange for the initial
// contents; load those with Load first and pass them as current. A file that fails
// to parse is reported to onError and otherwise ignored, so the last good list stays
// in force. Polling (not inotify) because editors replace files in many ways and the
// data volume may be a bind mount.
func Watch(ctx context.Context, path string, interval time.Duration, current []string, onChange func([]string), onError func(error)) {
	WatchFiles(ctx, []string{path}, interval, current, func() ([]string, error) { return Load(path) }, onChange, onError)
}

// WatchFiles is Watch for an accounts list that is assembled by load from several files:
// it calls load whenever any of paths changes.
func WatchFiles(ctx context.Context, paths []string, interval time.Duration, current []string, load func() ([]string, error), onChange func([]string), onError func(error)) {
	stamps := statStamps(paths)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s := statStamps(paths)
		if slices.Equal(s, stamps) {
			continue
		}
		stamps = s
		addrs, err := load()
		if err != nil {
			onError(err)
			continue
		}
		if !slices.Equal(addrs, current) {
			current = addrs
			onChange(slices.Clone(addrs))
		}
	}
}

func statStamps(paths []string) []stamp {
	out := make([]stamp, len(paths))
	for i, p := range paths {
		out[i] = statStamp(p)
	}
	return out
}

type stamp struct {
	mod  time.Time
	size int64
	ok   bool
}

func statStamp(path string) stamp {
	fi, err := os.Stat(path)
	if err != nil {
		return stamp{}
	}
	return stamp{fi.ModTime(), fi.Size(), true}
}
