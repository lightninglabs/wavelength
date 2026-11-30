//go:build systest

package systest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	tapgrpc "github.com/lightninglabs/tap-sdk/grpc"
	"github.com/lightninglabs/wavelength/harness"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
)

// TestAssetAddressSend pays Taproot Asset addresses from the daemon: one of
// the issuer's tapd and one of another daemon. The daemon wallet pays for the
// anchor transactions, and a retry under the same request ID pays nothing.
func TestAssetAddressSend(t *testing.T) {
	ParallelN(t)

	h := NewSysTestHarness(t, func(opts *harness.Options) {
		opts.StartTapd = true
	})
	h.Harness.FundOperatorLND(btcutil.SatoshiPerBitcoin)

	// The harness tapd issues the asset and is the proof courier of every
	// address.
	issuer := newAssetTestTapd(t, h)
	ref := mintAssetTestAsset(t, h, issuer, 1_000)

	sender := startEmbeddedAssetDaemon(t, h, t.TempDir(), nil, ref)
	receiveEmbeddedAsset(t, h, issuer, sender.client, ref, 600)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()

	version := tapsdk.AddressVersionV2
	issuerAddr, err := issuer.NewAddr(ctx, &tapsdk.NewAddressRequest{
		AssetRef: ref,
		ProofCourierAddr: "authmailbox+universerpc://" +
			h.Harness.TapdUniverseHost(),
		AddressVersion: &version,
	})
	require.NoError(t, err)

	// The estimate prices the send, and a fee rate the daemon wallet
	// cannot pay reports what it lacks and where to fund it.
	estimate, err := sender.client.EstimateAssetSend(
		ctx, &waverpc.EstimateAssetSendRequest{
			Address: issuerAddr.Encoded,
			Amount:  250,
		},
	)
	require.NoError(t, err)
	require.Positive(t, estimate.ChainFeeSat)
	require.EqualValues(t, 1_000, estimate.RecipientAnchorSat)
	require.Zero(t, estimate.FundingShortfallSat)
	require.Empty(t, estimate.FundingAddress)

	short, err := sender.client.EstimateAssetSend(
		ctx, &waverpc.EstimateAssetSendRequest{
			Address:     issuerAddr.Encoded,
			Amount:      250,
			SatPerVbyte: 2_000,
		},
	)
	require.NoError(t, err)
	require.Positive(t, short.FundingShortfallSat)
	require.NotEmpty(t, short.FundingAddress)
	require.Zero(t, short.ChainFeeSat)

	// A retry under the request ID returns the first send.
	req := &waverpc.SendAssetRequest{
		RequestId: "pay-issuer",
		Address:   issuerAddr.Encoded,
		Amount:    250,
	}
	toIssuer, err := sender.client.SendAsset(ctx, req)
	require.NoError(t, err)
	require.EqualValues(t, 250, toIssuer.Amount)
	require.Equal(t, ref.String(), toIssuer.AssetRef)
	require.Positive(t, toIssuer.ChainFeeSat)
	retried, err := sender.client.SendAsset(ctx, req)
	require.NoError(t, err)
	require.Equal(t, toIssuer.AnchorTxid, retried.AnchorTxid)

	h.Harness.WaitMempoolTx(toIssuer.AnchorTxid)
	h.Harness.Generate(1)
	waitForIssuerReceive(t, issuer, issuerAddr, toIssuer.AnchorTxid)
	waitForAssetUnits(t, sender.client, ref, 350)

	// Another daemon receives at its own address.
	recipient := startEmbeddedAssetDaemon(t, h, t.TempDir(), nil, ref)
	recipientAddr, err := recipient.client.NewAssetAddress(
		ctx, &waverpc.NewAssetAddressRequest{
			AssetRef: ref.String(),
		},
	)
	require.NoError(t, err)
	toDaemon, err := sender.client.SendAsset(
		ctx, &waverpc.SendAssetRequest{
			RequestId: "pay-daemon",
			Address:   recipientAddr.Address,
			Amount:    100,
		},
	)
	require.NoError(t, err)

	h.Harness.WaitMempoolTx(toDaemon.AnchorTxid)
	h.Harness.Generate(1)
	waitForAssetReceive(
		t, recipient.client, toDaemon.AnchorTxid,
		waverpc.AssetReceiveStatus_ASSET_RECEIVE_STATUS_CONFIRMED, true,
	)
	require.EqualValues(
		t, 100, embeddedAssetUnits(t, recipient.client, ref),
	)
	waitForAssetUnits(t, sender.client, ref, 250)

	// The sends list oldest first, each once and confirmed.
	sends, err := sender.client.ListAssetSends(
		ctx, &waverpc.ListAssetSendsRequest{},
	)
	require.NoError(t, err)
	require.Len(t, sends.Sends, 2)
	for idx, want := range []*waverpc.AssetSend{toIssuer, toDaemon} {
		got := sends.Sends[idx]
		require.Equal(t, want.RequestId, got.RequestId)
		require.Equal(t, want.AnchorTxid, got.AnchorTxid)
		require.Equal(t, want.Amount, got.Amount)
		require.NotZero(t, got.ConfirmationHeight)
	}
}

// waitForIssuerReceive waits until the issuer's tapd completes the receive of
// a transfer to its address.
func waitForIssuerReceive(t *testing.T, issuer *tapgrpc.Client,
	addr *tapsdk.Address, txid string) {

	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	var (
		events []*tapsdk.AddressEvent
		err    error
	)
	require.Eventually(t, func() bool {
		events, err = issuer.AddrReceives(
			ctx, &tapsdk.AddressReceivesQuery{
				FilterAddr: addr.Encoded,
			},
		)
		if err != nil {
			return false
		}
		for _, event := range events {
			if strings.HasPrefix(event.Outpoint, txid+":") &&
				event.Status ==
					tapsdk.AddressEventStatusCompleted {
				return true
			}
		}

		return false
	}, 3*time.Minute, time.Second, "issuer never received %s: %v, %v",
		txid, events, err)
}

// waitForAssetUnits waits until the daemon's asset wallet holds units of ref.
func waitForAssetUnits(t *testing.T, client waverpc.DaemonServiceClient,
	ref tapsdk.AssetRef, units uint64) {

	t.Helper()

	require.Eventually(t, func() bool {
		return embeddedAssetUnits(t, client, ref) == units
	}, 3*time.Minute, time.Second, "daemon never held %d units", units)
}
