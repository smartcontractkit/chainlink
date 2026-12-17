package bridges

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink/v2/core/logger"
)

// lastValueORM answers GetCachedResponseWithFinished with err and counts the
// calls. The other ORM methods are not used by these tests.
type lastValueORM struct {
	ORM
	err   error
	reads int
}

func (o *lastValueORM) GetCachedResponseWithFinished(context.Context, string, int32, time.Duration) ([]byte, time.Time, error) {
	o.reads++
	return nil, time.Time{}, o.err
}

func newTestCache(t *testing.T, orm ORM) (*Cache, *time.Time) {
	t.Helper()

	lggr, _ := logger.NewLogger()
	c := NewCache(orm, lggr, DefaultUpsertInterval)
	now := time.Now()
	c.now = func() time.Time { return now }
	return c, &now
}

func TestBridgeCache_LastValueMisses(t *testing.T) {
	t.Parallel()

	const (
		dotID  = "test"
		specID = int32(42)
	)

	t.Run("missing row is not read again", func(t *testing.T) {
		t.Parallel()

		orm := &lastValueORM{err: sql.ErrNoRows}
		c, now := newTestCache(t, orm)

		for range 3 {
			_, err := c.GetCachedResponse(t.Context(), dotID, specID, time.Hour)
			require.ErrorIs(t, err, sql.ErrNoRows)
			*now = now.Add(time.Hour)
		}

		assert.Equal(t, 1, orm.reads)
	})

	t.Run("failed reads back off", func(t *testing.T) {
		t.Parallel()

		orm := &lastValueORM{err: context.DeadlineExceeded}
		c, now := newTestCache(t, orm)

		// Each failed read waits the next readErrorBackoff entry, and the last
		// entry repeats.
		waits := append(append([]time.Duration{}, readErrorBackoff...), readErrorBackoff[len(readErrorBackoff)-1])
		for i, wait := range waits {
			_, err := c.GetCachedResponse(t.Context(), dotID, specID, time.Hour)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, i+1, orm.reads)

			*now = now.Add(wait - time.Millisecond)
			_, err = c.GetCachedResponse(t.Context(), dotID, specID, time.Hour)
			require.ErrorIs(t, err, sql.ErrNoRows)
			require.Equal(t, i+1, orm.reads, "read before the backoff after failure %d elapsed", i+1)

			*now = now.Add(time.Millisecond)
		}
	})

	t.Run("cancelled caller does not delay the next read", func(t *testing.T) {
		t.Parallel()

		orm := &lastValueORM{err: context.Canceled}
		c, _ := newTestCache(t, orm)

		for range 2 {
			_, err := c.GetCachedResponse(t.Context(), dotID, specID, time.Hour)
			require.ErrorIs(t, err, context.Canceled)
		}

		assert.Equal(t, 2, orm.reads)
	})

	t.Run("stored value clears the miss", func(t *testing.T) {
		t.Parallel()

		orm := &lastValueORM{err: sql.ErrNoRows}
		c, _ := newTestCache(t, orm)

		_, err := c.GetCachedResponse(t.Context(), dotID, specID, time.Hour)
		require.ErrorIs(t, err, sql.ErrNoRows)

		require.NoError(t, c.UpsertBridgeResponse(t.Context(), dotID, specID, []byte("new")))
		c.mu.RLock()
		_, missed := c.bridgeLastValueMisses[responseKey(dotID, specID)]
		c.mu.RUnlock()
		assert.False(t, missed)
	})
}
