package waved

import (
	"testing"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
)

// channelRecord returns a record that has only an identity and a phase.
func channelRecord(id byte, phase arkchannel.Phase) arkchannel.Record {
	return arkchannel.Record{
		Snapshot: arkchannel.Snapshot{
			Terms: arkchannel.Terms{
				ID: arkchannel.ID{
					id,
				},
			},
			Phase: phase,
		},
	}
}

// TestChannelHoldsWalletFunds checks each phase, so that a satoshi moving
// through a channel is counted as channel money or as a VTXO, never both.
func TestChannelHoldsWalletFunds(t *testing.T) {
	t.Parallel()

	want := map[arkchannel.Phase]bool{
		arkchannel.PhaseRequested:          false,
		arkchannel.PhaseNegotiating:        false,
		arkchannel.PhaseBackingReady:       false,
		arkchannel.PhaseActivating:         true,
		arkchannel.PhaseActive:             true,
		arkchannel.PhaseMaterializing:      true,
		arkchannel.PhaseOnChain:            true,
		arkchannel.PhaseClosed:             false,
		arkchannel.PhaseCancelling:         false,
		arkchannel.PhaseFailed:             false,
		arkchannel.PhaseCoopClosing:        true,
		arkchannel.PhaseCoopCloseSigned:    false,
		arkchannel.PhaseCoopClosePublished: false,
	}
	for phase, holds := range want {
		snapshot := channelRecord(1, phase).Snapshot
		require.Equal(
			t, holds, channelHoldsWalletFunds(snapshot), phase,
		)
	}

	// The funding transfer can finalize just before the phase advances.
	committed := channelRecord(1, arkchannel.PhaseBackingReady).Snapshot
	committed.OORFinalized = true
	require.True(t, channelHoldsWalletFunds(committed))
}

// TestAddArkChannelFunds verifies that readable channels are summed and that an
// unreadable one is flagged without hiding the others.
func TestAddArkChannelFunds(t *testing.T) {
	t.Parallel()

	active := channelRecord(1, arkchannel.PhaseActive)
	closing := channelRecord(2, arkchannel.PhaseCoopClosing)
	opening := channelRecord(3, arkchannel.PhaseNegotiating)
	unread := channelRecord(4, arkchannel.PhaseActive)
	controller := &arkChannelControllerStub{
		funds: map[arkchannel.ID]lnruntime.ClientFunds{
			{
				1,
			}: {
				Total:     21_000,
				Spendable: 19_000,
			},
			{
				2,
			}: {
				Total: 30_000,
			},
			{
				3,
			}: {
				Total:     99_000,
				Spendable: 99_000,
			},
		},
	}
	sum := func(controller ArkChannelController,
		records ...arkchannel.Record) *waverpc.GetBalanceResponse {

		resp := &waverpc.GetBalanceResponse{}
		addArkChannelFunds(
			t.Context(), btclog.Disabled, resp, controller, records,
		)

		return resp
	}

	resp := sum(controller, active, closing, opening)
	require.Equal(t, int64(51_000), resp.GetArkChannelSat())
	require.Equal(t, int64(19_000), resp.GetArkChannelSpendableSat())
	require.False(t, resp.GetArkChannelIncomplete())

	resp = sum(controller, active, unread)
	require.Equal(t, int64(21_000), resp.GetArkChannelSat())
	require.True(t, resp.GetArkChannelIncomplete())

	// Before the runtime starts, only a channel with money is a gap.
	require.True(t, sum(nil, active).GetArkChannelIncomplete())
	require.False(t, sum(nil, opening).GetArkChannelIncomplete())
}

// TestBalanceCountsUnnoticedFunding verifies that the money counts once between
// the end of the funding transfer and the moment the channel hears about it.
func TestBalanceCountsUnnoticedFunding(t *testing.T) {
	t.Parallel()

	const amount = 100_000
	opening := channelRecord(1, arkchannel.PhaseBackingReady)
	opening.Snapshot.Source = &arkchannel.VTXOBinding{Amount: amount}
	tests := map[string]*waverpc.GetBalanceResponse{
		"in the transfer": {
			VtxoPendingSat: amount,
		},
		"spent": {},
		"back in a wallet": {
			VtxoBalanceSat: amount,
		},
	}
	for name, resp := range tests {
		addArkChannelFunds(
			t.Context(), btclog.Disabled, resp, nil,
			[]arkchannel.Record{opening},
		)
		total := resp.GetVtxoBalanceSat() + resp.GetVtxoPendingSat() +
			resp.GetArkChannelSat()
		require.EqualValues(t, amount, total, name)
		require.False(t, resp.GetArkChannelIncomplete(), name)
	}
}

// TestClientFundsNeedsStartedEndpoint verifies that reading funds reports a
// stopped endpoint instead of starting it.
func TestClientFundsNeedsStartedEndpoint(t *testing.T) {
	t.Parallel()

	controller := newPaymentTestController(t, nil)
	require.NoError(t, controller.SetNode(nil))
	_, err := controller.ClientFunds(
		channelRecord(1, arkchannel.PhaseActive),
	)
	require.ErrorContains(t, err, "has not started")
}
