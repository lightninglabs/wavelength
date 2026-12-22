package wavewalletdk

import (
	"testing"

	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	"github.com/stretchr/testify/require"
)

// TestAutomaticChannelStatus verifies that every state on the wire has a name,
// and that apps can tell a missing answer from a setting that is off.
func TestAutomaticChannelStatus(t *testing.T) {
	t.Parallel()

	names := make(map[AutomaticChannelState]struct{})
	for value := range arkchannelrpc.AutomaticChannelState_name {
		if value == 0 {
			continue
		}
		state := arkchannelrpc.AutomaticChannelState(value)
		got, err := automaticChannelStatus(
			&arkchannelrpc.AutomaticChannelStatus{
				State: state,
			},
		)
		require.NoError(t, err)
		require.NotEqual(t, state.String(), string(got.State))
		names[got.State] = struct{}{}
	}
	require.Len(t, names, len(arkchannelrpc.AutomaticChannelState_name)-1)

	got, err := automaticChannelStatus(
		&arkchannelrpc.AutomaticChannelStatus{
			Available: true,
			Enabled:   true,
			State: arkchannelrpc.
				AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_READY, //nolint:ll
			RequiredBalanceSat: 42_000,
			BlocksUntilOnChain: 1_400,
			LastError:          "busy",
		},
	)
	require.NoError(t, err)
	require.Equal(t, &AutomaticChannelStatus{
		Available: true, Enabled: true, State: AutomaticChannelReady,
		RequiredBalanceSat: 42_000, BlocksUntilOnChain: 1_400,
		LastError: "busy",
	}, got)

	_, err = automaticChannelStatus(nil)
	require.ErrorContains(t, err, "no automatic channel status")
}
