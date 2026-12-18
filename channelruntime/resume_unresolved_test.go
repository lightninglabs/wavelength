package channelruntime

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// TestResumeObservesUnresolvedFundingOOR proves the resume worker keeps
// re-observing a funding OOR that failed after its point of no return. When an
// incoming self-transfer later resolves the session, the row records
// OORFinalized without waiting for a restart.
func TestResumeObservesUnresolvedFundingOOR(t *testing.T) {
	t.Parallel()

	raw, coordinator := testArkChannelResumeStore(t, t.TempDir())
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	terms := persistBackingReadyChannel(t, coordinator)
	var err error

	// The OOR actor reports a post-PONR failure until the operator's
	// incoming hint replaces the session, which the bridge then reports
	// as finalized and records as OORFinalized.
	var (
		service  *arkchannel.Service
		resolved atomic.Bool
		commits  atomic.Int32
	)
	noOutPoint := func(wire.OutPoint) error { return nil }
	nop := func(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.VTXOBinding) error {

		return nil
	}
	service, err = arkchannel.NewService(
		arkchannel.PartyClient, coordinator, arkchannel.ActionHandlers{
			ConfirmBacking: func(chainhash.Hash) error {
				return nil
			},
			CancelChannel: func(context.Context, arkchannel.ID,
				arkchannel.Terms, arkchannel.VTXOBinding,
				*arkchannel.Backing, string) error {

				return nil
			},
			NegotiateChannel:       nop,
			PrepareChannelRecovery: nop,
			CommitPreparedOOR: func(ctx context.Context,
				id arkchannel.ID, _ arkchannel.Terms,
				source arkchannel.VTXOBinding) error {

				commits.Add(1)
				postPONR := arkchannel.ErrOORPostPONRFailure
				if !resolved.Load() {
					return fmt.Errorf("observe: %w",
						postPONR)
				}
				_, err := service.ApplyLocalEvent(
					ctx, id, &arkchannel.OORFinalized{
						SessionID: source.OORSessionID,
					},
				)

				return err
			},
			HandoffChannel:          noOutPoint,
			EnsureForceCloseChannel: noOutPoint,
			NegotiateCooperativeClose: func(context.Context,
				arkchannel.ID, arkchannel.Terms,
				arkchannel.VTXOBinding, arkchannel.Backing,
				arkchannel.CooperativeCloseRequest) error {

				return nil
			},
			PublishCooperativeClose: func(context.Context,
				arkchannel.ID, arkchannel.Terms,
				arkchannel.VTXOBinding,
				arkchannel.CooperativeClose) error {

				return nil
			},
			FinalizeCooperativeClose: func(context.Context,
				arkchannel.ID, arkchannel.Terms,
				arkchannel.Backing, arkchannel.VTXOBinding,
				arkchannel.CooperativeCloseRequest,
				arkchannel.CooperativeClose) error {

				return nil
			},
		},
	)
	require.NoError(t, err)

	controller := testArkChannelResumeController(t)
	controller.StartResume(service, nil, []arkchannel.ID{terms.ID})

	// The worker records the unknown outcome, then keeps observing.
	require.Eventually(t, func() bool {
		return commits.Load() >= 2
	}, 10*time.Second, 10*time.Millisecond)
	record, err := coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.True(t, record.Snapshot.OORUnresolved)
	require.False(t, record.Snapshot.OORFinalized)

	resolved.Store(true)
	require.Eventually(t, func() bool {
		record, err := coordinator.Get(t.Context(), terms.ID)

		return err == nil && record.Snapshot.OORFinalized
	}, 10*time.Second, 10*time.Millisecond)
	record, err = coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.False(t, record.Snapshot.OORUnresolved)
}

// persistBackingReadyChannel stores a fully signed client-funded channel whose
// funding OOR has not finalized, without executing its pending commit.
func persistBackingReadyChannel(t *testing.T,
	coordinator *arkchannel.Coordinator) arkchannel.Terms {

	t.Helper()

	terms := testPrePONRTerms(t)
	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	hubKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	copy(
		terms.VTXO.ClientChannelKey[:],
		clientKey.PubKey().SerializeCompressed(),
	)
	copy(
		terms.VTXO.HubChannelKey[:],
		hubKey.PubKey().SerializeCompressed(),
	)
	binding := testPrePONRBinding(t, terms)
	packet, err := psbt.New(nil, []*wire.TxOut{{
		Value: int64(terms.Capacity), PkScript: []byte{0x51, 0x20, 1},
	}}, 2, 0, nil)
	require.NoError(t, err)
	template, err := arkchannel.NewBackingTemplate(packet, terms, binding)
	require.NoError(t, err)
	sign := func(party arkchannel.Party,
		key *btcec.PrivateKey) input.Signature {

		desc, err := template.SignDescriptor(
			terms, party, keychain.KeyDescriptor{
				PubKey: key.PubKey(),
			},
		)
		require.NoError(t, err)
		sig, err := input.NewMockSigner([]*btcec.PrivateKey{key}, nil).
			SignOutputRaw(template.Packet().UnsignedTx, desc)
		require.NoError(t, err)

		return sig
	}
	backing, err := template.Complete(
		terms, binding, sign(arkchannel.PartyClient, clientKey),
		sign(arkchannel.PartyHub, hubKey),
	)
	require.NoError(t, err)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	for _, event := range []arkchannel.Event{
		&arkchannel.BindVTXO{
			Binding: binding,
		},
		&arkchannel.BackingSigned{
			Backing: backing,
		},
		&arkchannel.FundingFinalized{
			Party: arkchannel.PartyClient,
		},
		&arkchannel.FundingFinalized{
			Party: arkchannel.PartyHub,
		},
	} {
		_, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}

	return terms
}
