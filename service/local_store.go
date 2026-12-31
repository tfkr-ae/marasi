package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tfkr-ae/marasi/localstore"
)

var errLocalStoreUnavailable = errors.New("local store unavailable")

// localStoreHandle lazily opens and caches the machine-local SQLite store for
// one config directory so a service instance shares a single marasi.db pool
// across ProjectLifecycle and Server without opening it when configDir is empty.
type localStoreHandle struct {
	mu        sync.Mutex
	configDir string
	store     *localstore.Store
}

func newLocalStoreHandle(configDir string) *localStoreHandle {
	return &localStoreHandle{configDir: configDir}
}

func (h *localStoreHandle) get(ctx context.Context) (*localstore.Store, error) {
	if h == nil || strings.TrimSpace(h.configDir) == "" {
		return nil, errLocalStoreUnavailable
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.store != nil {
		return h.store, nil
	}
	store, err := localstore.Open(ctx, h.configDir)
	if err != nil {
		return nil, err
	}
	h.store = store
	return store, nil
}

// getIfExists returns the opened local store when marasi.db already exists on
// disk, or (nil, nil) when it has never been created yet so read-only GET
// routes never mutate configDir.
func (h *localStoreHandle) getIfExists(ctx context.Context) (*localstore.Store, error) {
	if h == nil || strings.TrimSpace(h.configDir) == "" {
		return nil, errLocalStoreUnavailable
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.store != nil {
		return h.store, nil
	}
	if _, err := os.Stat(filepath.Join(h.configDir, "marasi.db")); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	store, err := localstore.Open(ctx, h.configDir)
	if err != nil {
		return nil, err
	}
	h.store = store
	return store, nil
}

func (h *localStoreHandle) close() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	store := h.store
	h.store = nil
	h.mu.Unlock()
	if store == nil {
		return nil
	}
	return store.Close()
}

// withLocalStore runs fn against the shared local store handle when available,
// or opens and closes configDir/marasi.db transiently for standalone callers.
func withLocalStore(ctx context.Context, handle *localStoreHandle, configDir string, fn func(*localstore.Store) error) error {
	if handle != nil && strings.TrimSpace(handle.configDir) != "" {
		store, err := handle.get(ctx)
		if err != nil {
			return err
		}
		return fn(store)
	}
	if strings.TrimSpace(configDir) == "" {
		return errLocalStoreUnavailable
	}
	store, err := localstore.Open(ctx, configDir)
	if err != nil {
		return err
	}
	fnErr := fn(store)
	closeErr := store.Close()
	if fnErr != nil {
		return fnErr
	}
	return closeErr
}
