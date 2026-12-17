package lnruntime

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/input"
	"github.com/stretchr/testify/require"
)

// interruptedFundingPeer loses a response after the peer accepted the
// request. Reject a retry that changes either signed artifact.
type interruptedFundingPeer struct {
	*statusPollCounterparty
	interrupt string
	signCalls int
	packet    []byte
	signature input.Signature
	installed *arkchannel.Backing
}

// SignBacking models the durable signature returned by a replayed request.
func (p *interruptedFundingPeer) SignBacking(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms, source arkchannel.VTXOBinding,
	packet *psbt.Packet) (input.Signature, error) {

	p.signCalls++
	var raw bytes.Buffer
	if err := packet.Serialize(&raw); err != nil {
		return nil, err
	}
	if p.signature != nil {
		if !bytes.Equal(raw.Bytes(), p.packet) {
			return nil, errors.New("different PSBT on retry")
		}

		return p.signature, nil
	}
	sig, err := p.statusPollCounterparty.SignBacking(
		ctx, id, terms, source, packet,
	)
	if err != nil {
		return nil, err
	}
	p.signature, p.packet = sig, raw.Bytes()
	if p.interrupt == "sign" {
		return nil, context.DeadlineExceeded
	}

	return sig, nil
}

// InstallBacking accepts only the first signed transaction, byte for byte.
func (p *interruptedFundingPeer) InstallBacking(_ context.Context,
	_ arkchannel.ID, terms arkchannel.Terms, source arkchannel.VTXOBinding,
	backing arkchannel.Backing) error {

	if p.installed != nil && !sameFundingBacking(*p.installed, backing) {
		return errors.New("different backing on retry")
	}
	clone := backing.Clone()
	p.installed = &clone
	if p.interrupt == "install" {
		return context.DeadlineExceeded
	}

	return backing.Validate(terms, source)
}

// FundingFinalized interrupts the barrier after local PSBT submission.
func (p *interruptedFundingPeer) FundingFinalized(context.Context,
	arkchannel.Terms, arkchannel.Backing) (bool, error) {

	if p.interrupt == "poll" {
		return false, context.DeadlineExceeded
	}

	return true, nil
}

// TestNegotiateChannelReplay checks live retries and fresh-process recovery
// on either side of lnd persisting its pending channel.
func TestNegotiateChannelReplay(t *testing.T) {
	for _, step := range []string{"sign", "install", "finalize", "poll"} {
		for _, restart := range []bool{false, true} {
			name := step + "/retry"
			if restart {
				name = step + "/restart"
			}
			t.Run(name, func(t *testing.T) {
				testNegotiationReplay(t, step, restart)
			})
		}
	}
}

// testNegotiationReplay keeps only durable channel evidence across restart.
func testNegotiationReplay(t *testing.T, step string, restart bool) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	terms, source, client, hub := statusPollChannel(t)
	coordinator := statusPollCoordinator(t)
	newBackend := func() *statusPollFundingBackend {
		return newStatusPollFundingBackend(
			t, terms.PendingChannelID, terms.Capacity,
		)
	}
	backend := newBackend()
	if step == "finalize" {
		backend.finalizeErr = context.DeadlineExceeded
	}
	if step == "poll" {
		// Interrupt before the local notification. A live retry sees
		// one more negative DB lookup while submission is in flight.
		backend.notReadyPolls.Store(2)
	}
	remote := &interruptedFundingPeer{
		statusPollCounterparty: &statusPollCounterparty{
			party: arkchannel.PartyHub,
			key:   hub,
		},
		interrupt: step,
	}
	service, _ := statusPollService(
		t, coordinator, terms, client, backend, remote,
		&statusPollRecoveryManager{},
	)
	_, err := service.PromoteVTXO(ctx, terms, source)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	if step == "sign" || step == "install" {
		require.ErrorIs(t, err, ErrFundingNegotiationAmbiguous)
	}
	before, err := service.GetChannel(ctx, terms.ID)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseNegotiating, before.Snapshot.Phase)
	require.NotNil(t, before.AuthorizedBackingTxID)
	require.NotEmpty(t, before.FundingSignature)
	require.False(t, before.Snapshot.ClientFinalized)
	require.Equal(
		t, step == "finalize" || step == "poll",
		before.Snapshot.Backing != nil,
	)
	require.Equal(t, int32(1), backend.openCalls.Load())

	remote.interrupt = ""
	backend.finalizeErr = nil
	if restart {
		persisted := backend.finalized.Load()
		backend = newBackend()
		backend.finalized.Store(persisted)
	}
	remote.cancelBackend = backend
	service, _ = statusPollService(
		t, coordinator, terms, client, backend, remote,
		&statusPollRecoveryManager{},
	)
	after, err := service.ResumeChannelAction(ctx, terms.ID)
	require.NoError(t, err)
	require.Equal(
		t, before.AuthorizedBackingTxID, after.AuthorizedBackingTxID,
	)
	require.Equal(t, before.FundingSignature, after.FundingSignature)
	if restart {
		require.Zero(t, backend.openCalls.Load())
		require.Zero(t, backend.finalizeCalls.Load())
		require.Equal(t, 1, remote.signCalls)
	} else {
		require.Equal(t, int32(1), backend.openCalls.Load())
		calls := int32(1)
		if step == "finalize" {
			calls++
		}
		require.Equal(t, calls, backend.finalizeCalls.Load())
		if step != "sign" {
			require.Equal(t, 1, remote.signCalls)
		}
	}
	if restart && step != "poll" {
		require.Equal(t, arkchannel.PhaseFailed, after.Snapshot.Phase)
		require.True(t, after.Snapshot.OORAborted)
		require.False(t, after.Snapshot.OORFinalized)
		require.True(t, remote.abortObservedAfterCancel())

		return
	}
	require.Equal(t, arkchannel.PhaseActive, after.Snapshot.Phase)
	require.Equal(t, remote.installed, after.Snapshot.Backing)
	require.False(t, backend.cancelled.Load())
}

// TestNegotiateChannelReplayIdentity rejects a stale action before opening,
// resuming or aborting the current reservation, even with an identical txid.
func TestNegotiateChannelReplayIdentity(t *testing.T) {
	ctx := t.Context()
	terms, source, client, hub := statusPollChannel(t)
	backend := newStatusPollFundingBackend(
		t, terms.PendingChannelID, terms.Capacity,
	)
	remote := &interruptedFundingPeer{
		statusPollCounterparty: &statusPollCounterparty{
			party: arkchannel.PartyHub, key: hub,
		},
		interrupt: "sign",
	}
	service, _ := statusPollService(
		t, statusPollCoordinator(t), terms, client, backend, remote,
		&statusPollRecoveryManager{},
	)
	_, err := service.PromoteVTXO(ctx, terms, source)
	require.ErrorIs(t, err, ErrFundingNegotiationAmbiguous)
	negotiator := &ChannelNegotiator{
		local: &NativeFundingEndpoint{
			funding: backend,
			sink:    service,
		},
		peer: &Peer{
			cfg: PeerConfig{
				RemoteKey: hub.PubKey(),
			},
		},
	}
	other := terms
	other.PendingChannelID[0]++
	err = negotiator.NegotiateChannel(ctx, terms.ID, other, source)
	require.ErrorContains(t, err, "does not match channel intent")

	tx := wire.NewMsgTx(2)
	require.NoError(
		t,
		tx.Deserialize(
			bytes.NewReader(source.ArkTransaction),
		),
	)
	tx.TxIn[0].Witness = wire.TxWitness{{1}}
	var raw bytes.Buffer
	require.NoError(t, tx.Serialize(&raw))
	source.ArkTransaction = raw.Bytes()
	require.NoError(t, source.Validate(terms))
	err = negotiator.NegotiateChannel(ctx, terms.ID, terms, source)
	require.ErrorContains(t, err, "does not match channel intent")
	require.Equal(t, int32(1), backend.openCalls.Load())
	require.Equal(t, 1, remote.signCalls)
	require.False(t, backend.cancelled.Load())
}
