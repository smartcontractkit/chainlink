package v2

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildCapabilityConfig(t *testing.T) {
	t.Parallel()

	t.Run("no overrides leaves spec_config empty", func(t *testing.T) {
		t.Parallel()
		cfg, err := BuildCapabilityConfig(nil, true)
		require.NoError(t, err)
		assert.True(t, cfg.LocalOnly)
		assert.Nil(t, cfg.SpecConfig)
	})

	t.Run("overrides go to spec_config", func(t *testing.T) {
		t.Parallel()
		cfg, err := BuildCapabilityConfig(map[string]any{"requestTimeout": "30s"}, false)
		require.NoError(t, err)
		assert.False(t, cfg.LocalOnly)
		require.NotNil(t, cfg.SpecConfig)
		assert.Contains(t, cfg.SpecConfig.Fields, "requestTimeout")
	})
}
