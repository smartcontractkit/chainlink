package helpers

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOTLPMetricsSinkHasResource(t *testing.T) {
	t.Parallel()
	sink := &OTLPMetricsSink{series: map[string]*otlpSeries{
		"capabilities": {resourceAttrs: map[string]string{"node.don": "capabilities"}},
	}}

	require.True(t, sink.HasResource(map[string]string{"node.don": "capabilities"}))
	require.False(t, sink.HasResource(map[string]string{"node.don": "bootstrap-gateway"}))
}
