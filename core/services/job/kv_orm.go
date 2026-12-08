package job

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/smartcontractkit/chainlink-common/pkg/sqlutil"
)

// KVStore is a simple KV store that can store and retrieve serializable data.
type KVStore interface {
	Store(ctx context.Context, key string, val []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
	PruneExpiredEntries(ctx context.Context, maxAge time.Duration) (int64, error)
}

type kVStore struct {
	jobID int32
	ds    sqlutil.DataSource
}

var _ KVStore = (*kVStore)(nil)

// ErrInvalidKVStoreJobID is returned by the Postgres-backed store when it is scoped to a
// job ID that cannot exist in the jobs table (<= 0). job_kv_store.job_id is a foreign key
// to jobs.id, so every write would fail; callers without a job row must use
// NewInMemoryKVStore instead.
var ErrInvalidKVStoreJobID = errors.New("job KV store requires a persisted job (jobID > 0)")

func NewKVStore(jobID int32, ds sqlutil.DataSource) kVStore {
	return kVStore{
		jobID: jobID,
		ds:    ds,
	}
}

// Store saves []byte value by key.
func (kv kVStore) Store(ctx context.Context, key string, val []byte) error {
	if kv.jobID <= 0 {
		return fmt.Errorf("failed to store key: %s for jobID: %d : %w", key, kv.jobID, ErrInvalidKVStoreJobID)
	}
	sql := `INSERT INTO job_kv_store (job_id, key, val_bytea)
       	 	VALUES ($1, $2, $3)
        	ON CONFLICT (job_id, key) DO UPDATE SET
				val_bytea = EXCLUDED.val_bytea,
				updated_at = $4;`

	if _, err := kv.ds.ExecContext(ctx, sql, kv.jobID, key, val, time.Now()); err != nil {
		return fmt.Errorf("failed to store value: %s for key: %s for jobID: %d : %w", string(val), key, kv.jobID, err)
	}
	return nil
}

// Get retrieves []byte value by key.
func (kv kVStore) Get(ctx context.Context, key string) ([]byte, error) {
	if kv.jobID <= 0 {
		return nil, fmt.Errorf("failed to get key: %s for jobID: %d : %w", key, kv.jobID, ErrInvalidKVStoreJobID)
	}
	var val []byte
	sql := "SELECT val_bytea FROM job_kv_store WHERE job_id = $1 AND key = $2"
	if err := kv.ds.GetContext(ctx, &val, sql, kv.jobID, key); err != nil {
		return nil, fmt.Errorf("failed to get value by key: %s for jobID: %d : %w", key, kv.jobID, err)
	}

	return val, nil
}

// PruneExpiredEntries removes entries older than maxAge from the kv store based on updated_at timestamp.
// Returns the number of entries deleted.
func (kv kVStore) PruneExpiredEntries(ctx context.Context, maxAge time.Duration) (int64, error) {
	if kv.jobID <= 0 {
		return 0, fmt.Errorf("failed to prune for jobID: %d : %w", kv.jobID, ErrInvalidKVStoreJobID)
	}
	cutoffTime := time.Now().Add(-maxAge)
	sql := `DELETE FROM job_kv_store WHERE job_id = $1 AND updated_at < $2`

	result, err := kv.ds.ExecContext(ctx, sql, kv.jobID, cutoffTime)
	if err != nil {
		return 0, fmt.Errorf("failed to prune expired entries for jobID: %d : %w", kv.jobID, err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to get rows affected while pruning for jobID: %d : %w", kv.jobID, err)
	}

	return rowsAffected, nil
}
