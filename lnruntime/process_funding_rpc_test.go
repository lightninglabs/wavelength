package lnruntime

import (
	"context"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// TestPeerChannelEventRPC verifies only peer-owned barrier facts survive the
// authenticated mailbox codec.
func TestPeerChannelEventRPC(t *testing.T) {
	t.Parallel()

	expected := &arkchannel.RecoveryPackageInstalled{
		Party: arkchannel.PartyClient,
	}
	message, _, err := channelEventToRPC(expected)
	require.NoError(t, err)
	decoded, err := channelEventFromRPC(message)
	require.NoError(t, err)
	require.Equal(t, expected, decoded)

	message.Party = uint32(arkchannel.PartyHub)
	_, err = channelEventFromRPC(message)
	require.ErrorContains(t, err, "invalid recovery party")

	_, _, err = channelEventToRPC(&arkchannel.Materialize{})
	require.ErrorContains(t, err, "unsupported peer channel event")
}

// TestOORAbortedChannelEventRPC proves peer cancellation carries the exact
// prepared session and stable failure reason.
func TestOORAbortedChannelEventRPC(t *testing.T) {
	t.Parallel()

	expected := &arkchannel.OORAborted{
		SessionID: [32]byte{
			9,
			8,
			7,
		},
		Reason: "pre-PONR channel negotiation expired",
	}
	message, _, err := channelEventToRPC(expected)
	require.NoError(t, err)
	decoded, err := channelEventFromRPC(message)
	require.NoError(t, err)
	actual, ok := decoded.(*arkchannel.OORAborted)
	require.True(t, ok)
	require.Equal(t, expected, actual)
}

// TestGetChannelStateReadsDurablePromotion returns the source and revision
// used for lost-response reconciliation without reentering funding or signing.
func TestGetChannelStateReadsDurablePromotion(t *testing.T) {
	t.Parallel()
	record, _ := testExplicitFundingRecord(t)
	server, backend, signer, recovery := newAuditFundingRPCServer(t, record)
	response, err := server.GetChannelState(
		t.Context(), &arkchannelrpc.GetChannelStateRequest{
			ChannelId: record.Snapshot.Terms.ID[:],
		},
	)
	require.NoError(t, err)
	require.Equal(t, record.Revision, response.GetRevision())
	snap, err := arkchannel.DecodeSnapshot(response.GetSnapshotTlv())
	require.NoError(t, err)
	require.Equal(t, record.Snapshot.Phase, snap.Phase)
	require.Equal(t, record.Snapshot.Terms, snap.Terms)
	require.Equal(t, record.Snapshot.Source, snap.Source)
	require.Nil(t, snap.Backing)
	require.Zero(t, backend.calls.Load())
	require.Zero(t, signer.calls.Load())
	require.Zero(t, recovery.calls.Load())
}

// TestRegisterIncomingPaymentRequiresActiveChannel requires the bridge to
// select an existing channel before returning a registration.
func TestRegisterIncomingPaymentRequiresActiveChannel(t *testing.T) {
	bridge := &recordingPaymentBridgeCoordinator{}
	server := &PeerRPCServer{
		cfg: PeerRPCServerConfig{
			Bridge: bridge,
		},
	}
	hash := lntypes.Hash{1}
	req := &arkchannelrpc.PreparePaymentRequest{
		Direction: &arkchannelrpc.PreparePaymentRequest_Incoming{
			Incoming: &arkchannelrpc.RegisterIncomingPayment{
				PaymentHash:  hash[:],
				AmountSat:    1234,
				ReservedScid: 5,
			},
		},
	}
	_, err := server.PreparePayment(t.Context(), req)
	require.ErrorContains(t, err, "active channel is required")
	bridge.channelID = arkchannel.ID{3}
	response, err := server.PreparePayment(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, bridge.channelID[:], response.GetChannelId())
}

// TestQuotePayment verifies that a quote reaches the hub as the authenticated
// client and that quotes are never journaled.
func TestQuotePayment(t *testing.T) {
	t.Parallel()

	client := [33]byte{2}
	bridge := &recordingPaymentBridgeCoordinator{quoteFee: 7}
	server := &PeerRPCServer{cfg: PeerRPCServerConfig{
		RemoteNode: client,
		Bridge:     bridge,
	}}
	resp, err := server.QuotePayment(
		t.Context(), &arkchannelrpc.QuotePaymentRequest{
			PaymentRequest: "invoice",
		},
	)
	require.NoError(t, err)
	require.Equal(t, int64(7), resp.GetFeeSat())
	require.Equal(t, client, bridge.quoteClient)
	require.Equal(t, "invoice", bridge.quoteInvoice)
	require.Nil(t, bridge.quoteOffers)

	offers := []arkchannel.PaymentPart{
		{
			ChannelID: arkchannel.ID{
				1,
			},
			ReservedSCID: 1,
			Amount:       1_000,
		},
		{
			ChannelID: arkchannel.ID{
				2,
			},
			ReservedSCID: 2,
			Amount:       2_000,
		},
	}
	_, err = server.QuotePayment(
		t.Context(), &arkchannelrpc.QuotePaymentRequest{
			PaymentRequest: "invoice",
			Liquidity: &arkchannelrpc.PaymentLiquidity{
				Available: PaymentPartsToRPC(offers),
			},
		},
	)
	require.NoError(t, err)
	require.Equal(t, offers, bridge.quoteOffers)

	_, err = server.QuotePayment(t.Context(), nil)
	require.ErrorContains(t, err, "payment request is required")

	server.cfg.Bridge = nil
	_, err = server.QuotePayment(t.Context(), nil)
	require.ErrorContains(t, err, "bridge is unavailable")

	// A journaled quote would be replayed later as a stale price.
	require.True(t, IsPeerControlRoute(peerControlService, "QuotePayment"))
	require.True(
		t, PeerControlOwnsReplay(peerControlService, "QuotePayment"),
	)
	require.False(
		t, PeerControlOwnsReplay(peerControlService, "PreparePayment"),
	)
}

// TestCancelIncomingPaymentRPCBindsClient proves pre-publication cleanup is
// applied to the bridge row owned by the authenticated mailbox endpoint.
func TestCancelIncomingPaymentRPCBindsClient(t *testing.T) {
	t.Parallel()

	client := [33]byte{2}
	hash := lntypes.Hash{3}
	bridge := &recordingPaymentBridgeCoordinator{}
	server := &PeerRPCServer{cfg: PeerRPCServerConfig{
		RemoteNode: client,
		Bridge:     bridge,
	}}
	response, err := server.CancelPayment(
		t.Context(), &arkchannelrpc.CancelPaymentRequest{
			PaymentHash: hash[:],
			Incoming:    true,
			Reason:      "invoice publication failed",
		},
	)
	require.NoError(t, err)
	require.True(t, response.GetCancelled())
	require.Equal(t, client, bridge.cancelIncomingClient)
	require.Equal(t, hash, bridge.cancelIncomingHash)
	require.Equal(
		t, "invoice publication failed", bridge.cancelIncomingReason,
	)
}

type recordingPaymentBridgeCoordinator struct {
	PaymentBridgeCoordinator

	channelID            arkchannel.ID
	cancelIncomingClient [33]byte
	cancelIncomingHash   lntypes.Hash
	cancelIncomingReason string
	quoteFee             btcutil.Amount
	quoteClient          [33]byte
	quoteInvoice         string
	quoteOffers          []arkchannel.PaymentPart
}

// QuoteOutgoingPayment records the authenticated caller and offered links.
func (b *recordingPaymentBridgeCoordinator) QuoteOutgoingPayment(
	_ context.Context, client [33]byte, invoice string,
	offers ...arkchannel.PaymentPart) (btcutil.Amount, error) {

	b.quoteClient = client
	b.quoteInvoice = invoice
	b.quoteOffers = offers

	return b.quoteFee, nil
}

func (b *recordingPaymentBridgeCoordinator) RegisterIncomingPayment(
	context.Context, [33]byte, lntypes.Hash, btcutil.Amount, uint64) (
	arkchannel.ID, error) {

	return b.channelID, nil
}

func (b *recordingPaymentBridgeCoordinator) CancelIncomingPayment(
	_ context.Context, client [33]byte, hash lntypes.Hash,
	reason string) error {

	b.cancelIncomingClient = client
	b.cancelIncomingHash = hash
	b.cancelIncomingReason = reason

	return nil
}
