package oidcauth

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBackgroundGroup_CloseCancelsAndWaits(t *testing.T) {
	t.Parallel()
	var g backgroundGroup
	var exited atomic.Int32
	started := make(chan struct{}, 3)
	for range 3 {
		require.True(t, g.goCtx(func(ctx context.Context) {
			started <- struct{}{}
			<-ctx.Done()
			exited.Add(1)
		}))
	}
	for range 3 {
		<-started
	}

	g.close()
	assert.Equal(t, int32(3), exited.Load(), "close returns only after every goroutine has")

	assert.False(t, g.goCtx(func(context.Context) { t.Error("ran after close") }))
	g.close() // a second close is a no-op
}

func TestBackgroundGroup_CloseWithoutGoroutines(t *testing.T) {
	t.Parallel()
	var g backgroundGroup
	g.close()
	assert.False(t, g.goCtx(func(context.Context) { t.Error("ran after close") }))
}
