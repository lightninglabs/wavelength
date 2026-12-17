package channelruntime

import (
	"context"
	"errors"
	"testing"

	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightninglabs/wavelength/lwwallet"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// TestHubBridgeUnavailable checks both incomplete and quiesced sessions.
func TestHubBridgeUnavailable(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	hash := lntypes.Hash{1}
	preimage := lntypes.Preimage{2}
	hub := &HubController{Endpoint: &Endpoint{}}
	for range 2 {
		require.Error(t, hub.AddHoldInvoice(ctx, hash, 1))
		require.Error(t, hub.AddInvoiceWithPreimage(ctx, preimage, 1))
		require.Error(t, hub.WaitInvoiceAccepted(ctx, hash))
		require.Error(t, hub.WaitInvoiceSettled(ctx, hash))
		require.Error(t, hub.SettleHoldInvoice(ctx, preimage))
		require.Error(t, hub.CancelInvoice(ctx, hash))
		_, err := hub.PayHash(ctx, arkchannel.ID{1}, hash, 1, 100)
		require.Error(t, err)

		hub.service = &arkchannel.Service{}
		hub.node = &lnruntime.NativeNode{}
		hub.Quiesce()
	}
}

type stubPeerSender struct{}

func (stubPeerSender) SendPeerEvent(context.Context,
	lnruntime.PeerEvent) error {

	return nil
}

// TestHubStartupRecoveryDelta checks the actual arbitrator configuration at
// construction. The advertised offer is independent of the shared floor.
func TestHubStartupRecoveryDelta(t *testing.T) {
	t.Parallel()

	terms := testPrePONRTerms(t)
	store := arkChannelResumeInventory{records: []arkchannel.Record{
		{
			Snapshot: arkchannel.Snapshot{
				Terms: terms,
			},
		},
	}}
	coordinator, err := arkchannel.NewCoordinator(store)
	require.NoError(t, err)
	stop := errors.New("inspected node configuration")
	info := lnruntime.FundingPeerInfo{
		HubNodeKey:       terms.HubNodeKey,
		HubArkKey:        terms.VTXO.HubArkKey,
		HubChannelKey:    terms.VTXO.HubChannelKey,
		ArkOperatorKey:   terms.VTXO.ArkOperatorKey,
		ChannelDelay:     terms.VTXO.ChannelDelay,
		FunderDelay:      terms.VTXO.FunderDelay,
		MinimumExitDelay: terms.VTXO.MinExitDelay,
	}
	ep := NewStubEndpoint(
		arkchannel.PartyHub,
		EndpointConfig{
			IdentityKey: testKeyDescriptor(t, 9),
			Wallet:      &lwwallet.Wallet{},
		},
		Keys{}, coordinator, nil, nil,
	)
	c := &HubController{
		Endpoint: ep,
		peerInfo: info,
	}
	for _, tc := range []struct{ offer, shared, want uint32 }{
		{
			575,
			0,
			576,
		},
		{
			575,
			600,
			600,
		},
		{
			601,
			600,
			601,
		},
	} {
		c.peerInfo.FunderDelay = tc.offer
		err := c.prepare(t.Context(), HubConfig{
			RemoteNode:         terms.ClientNodeKey,
			PeerSender:         stubPeerSender{},
			RecoveryDeltaFloor: tc.shared,
			NodeFactory: func(cfg lnruntime.NativeNodeConfig) (
				*lnruntime.NativeNode, error) {

				require.Equal(
					t, tc.want, cfg.MaterializationDelta,
				)

				return nil, stop
			},
		})
		require.ErrorIs(t, err, stop)
		require.Equal(t, tc.offer, c.peerInfo.FunderDelay)
	}
}
