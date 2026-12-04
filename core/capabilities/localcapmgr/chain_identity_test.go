package localcapmgr

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWithChainIdentity(t *testing.T) {
	t.Parallel()
	const evmSepolia = "evm:ChainSelector:16015286601757825753@1.0.0"

	t.Run("fills chainId and network from the capability ID", func(t *testing.T) {
		t.Parallel()
		in := map[string]any{"creForwarderAddress": "0xa"}
		got := withChainIdentity(in, evmSepolia)
		assert.Equal(t, uint64(11155111), got["chainId"])
		assert.Equal(t, "evm", got["network"])
		assert.Equal(t, "0xa", got["creForwarderAddress"])
		assert.NotContains(t, in, "chainId", "the input is not modified")
	})

	t.Run("an empty config gets them too", func(t *testing.T) {
		t.Parallel()
		got := withChainIdentity(nil, evmSepolia)
		assert.Equal(t, map[string]any{"chainId": uint64(11155111), "network": "evm"}, got)
	})

	t.Run("authored values win", func(t *testing.T) {
		t.Parallel()
		got := withChainIdentity(map[string]any{"chainId": int64(5), "network": "custom"}, evmSepolia)
		assert.Equal(t, int64(5), got["chainId"])
		assert.Equal(t, "custom", got["network"])
	})

	t.Run("other capabilities are unchanged", func(t *testing.T) {
		t.Parallel()
		assert.Nil(t, withChainIdentity(nil, "cron-trigger@1.0.0"))
		in := map[string]any{"k": "v"}
		assert.Equal(t, in, withChainIdentity(in, "consensus@1.0.0-alpha"))
	})
}
