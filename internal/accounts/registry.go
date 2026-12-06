package accounts

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"sync"

	"mailflare-imap-bridge/internal/fsutil"
)

// Registry maps each served address to its gluon user ID, so a restart reloads the
// same gluon user (same UIDs, flags and cache) instead of creating a new one. It is
// bridge-managed state (/data/registry.json); people edit the accounts file instead.
type Registry struct {
	path string
	mu   sync.Mutex
	ids  map[string]string
}

func OpenRegistry(path string) (*Registry, error) {
	r := &Registry{path: path, ids: map[string]string{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &r.ids); err != nil {
		return nil, err
	}
	return r, nil
}

// UserID returns the gluon user ID registered for addr.
func (r *Registry) UserID(addr string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id, ok := r.ids[addr]
	return id, ok
}

func (r *Registry) Set(addr, userID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ids[addr] = userID
	return r.saveLocked()
}

func (r *Registry) Delete(addr string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.ids[addr]; !ok {
		return nil
	}
	delete(r.ids, addr)
	return r.saveLocked()
}

// Addresses lists the registered addresses, sorted.
func (r *Registry) Addresses() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.ids))
}

func (r *Registry) saveLocked() error {
	data, err := json.MarshalIndent(r.ids, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteAtomic(r.path, append(data, '\n'), 0o600)
}
