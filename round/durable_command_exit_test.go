package round

import (
	"bytes"
	"testing"

	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/stretchr/testify/require"
)

// TestDurableExitCommandUpgrade keeps both historical uses of command 15
// readable while reserving a distinct kind for newly submitted exits.
func TestDurableExitCommandUpgrade(t *testing.T) {
	exit, err := newDurableClientCommand(&actormsg.RegisterIntentMsg{
		ExitRequestID: "previous-wallet",
		ExitReceipt:   []byte("receipt"),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(16), exit.Kind)

	var buf bytes.Buffer
	exit.Kind = 15
	require.NoError(t, exit.Encode(&buf))
	var decoded durableClientCommand
	require.NoError(t, decoded.Decode(&buf))
	require.Equal(t, clientCommandKeyedExit, decoded.Kind)
	require.Equal(t, exit.Key, decoded.Key)
	require.Equal(t, exit.Payload, decoded.Payload)

	rejection := &durableClientCommand{Kind: 15}
	require.NoError(t, rejection.Encode(&buf))
	require.NoError(t, decoded.Decode(&buf))
	require.Equal(t, clientCommandForfeitReject, decoded.Kind)
	require.Empty(t, decoded.Key)
}
