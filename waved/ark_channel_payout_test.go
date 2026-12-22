package waved

import (
	"context"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
)

// saveCoin stores a VTXO with a chosen outpoint and status.
func (h *autoHarness) saveCoin(t *testing.T, outpoint wire.OutPoint,
	amount btcutil.Amount, coinStatus vtxo.VTXOStatus) *vtxo.Descriptor {

	t.Helper()
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	desc, _ := newSendOORTestVTXO(t, operator.PubKey(), 0x92, amount)
	desc.Outpoint = outpoint
	desc.BatchExpiry = autoTestHeight + 2_016

	// A new VTXO is always stored as live.
	require.NoError(t, h.coins.SaveVTXO(t.Context(), desc))
	require.NoError(
		t,
		h.coins.UpdateVTXOStatus(
			t.Context(), outpoint, coinStatus,
		),
	)

	return desc
}

// TestBalanceReadsAgain verifies that money which moves while the balance is
// being read does not go missing.
func TestBalanceReadsAgain(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	const payout = 100_400
	txid := chainhash.Hash{0x51}
	record := channelRecord(1, arkchannel.PhaseCoopClosing)
	list := func(context.Context) ([]arkchannel.Record, error) {
		return []arkchannel.Record{record}, nil
	}

	rpc := &RPCServer{server: h.server}
	resp := &waverpc.GetBalanceResponse{}
	reads := 0
	read := func() error {
		reads++
		err := rpc.fillVTXOBalances(t.Context(), resp)
		switch reads {
		case 1:
			settlement := &arkchannel.CooperativeClose{TxID: txid}
			record.Snapshot.Phase = arkchannel.PhaseClosed
			record.Snapshot.CooperativeClose = settlement
			record.Revision++

		case 2:
			h.saveCoin(
				t, wire.OutPoint{
					Hash: txid,
				},
				payout,
				vtxo.VTXOStatusLive,
			)
		}

		return err
	}
	require.NoError(t, h.server.readBetweenMoves(t.Context(), list, read))
	require.Equal(t, 3, reads)
	require.EqualValues(t, payout, resp.GetVtxoBalanceSat())
}

// TestAwaitedPayoutsStopsAtArrival verifies that the search does not walk
// through every channel the wallet ever closed.
func TestAwaitedPayoutsStopsAtArrival(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	closed := func(id byte) arkchannel.Record {
		record := channelRecord(id, arkchannel.PhaseClosed)
		record.Snapshot.CooperativeClose = &arkchannel.CooperativeClose{
			TxID: chainhash.Hash{
				id,
			},
		}

		return record
	}
	h.saveCoin(
		t, wire.OutPoint{
			Hash: chainhash.Hash{2},
		},
		5_000,
		vtxo.VTXOStatusForfeited,
	)

	// A channel that ended on chain has no payout to wait for.
	records := []arkchannel.Record{
		closed(1), closed(2), closed(3),
		channelRecord(4, arkchannel.PhaseClosed),
	}
	awaited, err := h.server.awaitedPayouts(t.Context(), records)
	require.NoError(t, err)
	require.Len(t, awaited, 1)
	require.Equal(
		t, arkchannel.ID{3}, awaited[0].Snapshot.Terms.ID,
	)
}
