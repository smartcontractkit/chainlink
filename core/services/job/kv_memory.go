package job

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"
)

type memEntry struct {
	val       []byte
	updatedAt time.Time
}

// inMemoryKVStore is a process-local KVStore. It is used for capabilities that have no
// row in the jobs table (e.g. those launched from the capabilities registry), for which
// the Postgres-backed store cannot persist anything: job_kv_store.job_id is a foreign
// key to jobs.id. Contents are lost on restart.
type inMemoryKVStore struct {
	mu      sync.RWMutex
	entries map[string]memEntry
}

var _ KVStore = (*inMemoryKVStore)(nil)

// NewInMemoryKVStore returns an empty, concurrency-safe KVStore held in memory.
func NewInMemoryKVStore() KVStore {
	return &inMemoryKVStore{entries: make(map[string]memEntry)}
}

func (m *inMemoryKVStore) Store(_ context.Context, key string, val []byte) error {
	cp := make([]byte, len(val))
	copy(cp, val)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[key] = memEntry{val: cp, updatedAt: time.Now()}
	return nil
}

// Get returns the value for key. A missing key yields an error wrapping sql.ErrNoRows,
// matching the Postgres-backed store.
func (m *inMemoryKVStore) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.entries[key]
	if !ok {
		return nil, fmt.Errorf("failed to get value by key: %s : %w", key, sql.ErrNoRows)
	}
	cp := make([]byte, len(e.val))
	copy(cp, e.val)
	return cp, nil
}

func (m *inMemoryKVStore) PruneExpiredEntries(_ context.Context, maxAge time.Duration) (int64, error) {
	cutoff := time.Now().Add(-maxAge)
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for k, e := range m.entries {
		if e.updatedAt.Before(cutoff) {
			delete(m.entries, k)
			n++
		}
	}
	return n, nil
}
