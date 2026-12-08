package job_test

import (
	"database/sql"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink/v2/core/services/job"
)

func TestInMemoryKVStore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	kv := job.NewInMemoryKVStore()

	t.Run("missing key wraps sql.ErrNoRows", func(t *testing.T) {
		t.Parallel()
		_, err := kv.Get(ctx, "missing")
		require.ErrorIs(t, err, sql.ErrNoRows)
	})

	t.Run("store, get, overwrite", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, kv.Store(ctx, "k", []byte("v1")))
		got, err := kv.Get(ctx, "k")
		require.NoError(t, err)
		require.Equal(t, []byte("v1"), got)

		require.NoError(t, kv.Store(ctx, "k", []byte("v2")))
		got, err = kv.Get(ctx, "k")
		require.NoError(t, err)
		require.Equal(t, []byte("v2"), got)
	})

	t.Run("values are copied", func(t *testing.T) {
		t.Parallel()
		in := []byte("abc")
		require.NoError(t, kv.Store(ctx, "copy", in))
		in[0] = 'X'
		got, err := kv.Get(ctx, "copy")
		require.NoError(t, err)
		require.Equal(t, []byte("abc"), got)
		got[0] = 'Y'
		got2, err := kv.Get(ctx, "copy")
		require.NoError(t, err)
		require.Equal(t, []byte("abc"), got2)
	})

	t.Run("instances are isolated", func(t *testing.T) {
		t.Parallel()
		other := job.NewInMemoryKVStore()
		_, err := other.Get(ctx, "k")
		require.ErrorIs(t, err, sql.ErrNoRows)
	})

	t.Run("prune removes only expired entries", func(t *testing.T) {
		t.Parallel()
		p := job.NewInMemoryKVStore()
		require.NoError(t, p.Store(ctx, "old", []byte("1")))
		time.Sleep(30 * time.Millisecond)
		require.NoError(t, p.Store(ctx, "new", []byte("2")))

		n, err := p.PruneExpiredEntries(ctx, 15*time.Millisecond)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)

		_, err = p.Get(ctx, "old")
		require.ErrorIs(t, err, sql.ErrNoRows)
		_, err = p.Get(ctx, "new")
		require.NoError(t, err)
	})

	t.Run("concurrent use", func(t *testing.T) {
		t.Parallel()
		c := job.NewInMemoryKVStore()
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() {
				key := "k" + strconv.Itoa(i)
				assert.NoError(t, c.Store(ctx, key, []byte(key)))
				_, err := c.Get(ctx, key)
				assert.NoError(t, err)
				_, err = c.PruneExpiredEntries(ctx, time.Hour)
				assert.NoError(t, err)
			})
		}
		wg.Wait()
	})
}

// A Postgres-backed store scoped to a job that cannot exist must fail loudly, not
// attempt a write that the job_id foreign key is guaranteed to reject.
func TestKVStore_RejectsNonPersistedJobID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, id := range []int32{0, -1} {
		kv := job.NewKVStore(id, nil) // ds is never reached
		require.ErrorIs(t, kv.Store(ctx, "k", []byte("v")), job.ErrInvalidKVStoreJobID)
		_, err := kv.Get(ctx, "k")
		require.ErrorIs(t, err, job.ErrInvalidKVStoreJobID)
		_, err = kv.PruneExpiredEntries(ctx, time.Hour)
		require.ErrorIs(t, err, job.ErrInvalidKVStoreJobID)
	}
}
