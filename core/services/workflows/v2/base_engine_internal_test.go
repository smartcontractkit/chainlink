package v2

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUserLogChanSize(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		limit int
		want  int
	}{
		{name: "default limit is unchanged", limit: 1_000, want: 1_000},
		{name: "zero", limit: 0, want: 0},
		{name: "negative does not panic make", limit: -1, want: 0},
		{name: "at cap", limit: maxUserLogChanBuffer, want: maxUserLogChanBuffer},
		{name: "above cap is clamped", limit: maxUserLogChanBuffer + 1, want: maxUserLogChanBuffer},
		{name: "effectively unbounded is clamped", limit: math.MaxInt32, want: maxUserLogChanBuffer},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, userLogChanSize(tt.limit))
		})
	}
}
