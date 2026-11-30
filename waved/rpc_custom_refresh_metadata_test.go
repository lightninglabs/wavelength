package waved

import (
	"testing"

	"github.com/lightninglabs/wavelength/internal/expiryfixture"
	"github.com/stretchr/testify/require"
)

// TestCustomRefreshMetadataFromRPCFloorsChainDepth verifies custom refresh and
// indexed vHTLC recovery use the same authenticated depth as incoming receive.
func TestCustomRefreshMetadataFromRPCFloorsChainDepth(t *testing.T) {
	t.Parallel()

	candidate, _ := expiryfixture.Merge(t, false)
	candidate.ChainDepth = 0

	metadata, err := customRefreshMetadataFromRPC(candidate)
	require.NoError(t, err)
	require.Equal(t, 1, metadata.ChainDepth)
}
