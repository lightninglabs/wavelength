//go:build systest

package systest

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	tapgrpc "github.com/lightninglabs/tap-sdk/grpc"
	"github.com/lightninglabs/tap-sdk/macaroon"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/serverconn"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
)

// confirmDirectAssetTestDeposit creates a composed V2 boarding address on
// waved, sends amount units directly from issuer in one L1 transaction, mines
// to the operator's boarding depth, and waits until SyncAssetDeposits reports
// the deposit as confirmed.
func confirmDirectAssetTestDeposit(t *testing.T, h *SysTestHarness,
	issuer *tapgrpc.Client, client waverpc.DaemonServiceClient,
	ref tapsdk.AssetRef, amount uint64) *waverpc.AssetDeposit {

	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	addr, err := client.NewAssetBoardingAddress(
		ctx, &waverpc.NewAssetBoardingAddressRequest{
			AssetRef: ref.String(),
		},
	)
	require.NoError(t, err)
	require.NotEmpty(t, addr.Address)

	txid := payAssetAddress(t, h, issuer, addr.Address, amount)

	// Reach the operator's two-block boarding depth.
	h.Harness.Generate(1)

	confirmed := waverpc.AssetDepositStatus_ASSET_DEPOSIT_STATUS_CONFIRMED
	var deposit *waverpc.AssetDeposit
	require.Eventually(t, func() bool {
		resp, err := client.SyncAssetDeposits(
			ctx, &waverpc.SyncAssetDepositsRequest{},
		)
		if err != nil {
			return false
		}
		for _, candidate := range resp.Deposits {
			if candidate.Status == confirmed &&
				len(candidate.Outpoint) > len(txid) &&
				candidate.Outpoint[:len(txid)] == txid {

				deposit = candidate

				return true
			}
		}

		return false
	}, 2*time.Minute, time.Second, "direct asset deposit never confirmed: "+
		"%v",
		deposit)
	require.NotZero(t, deposit.ConfirmedHeight)
	require.Empty(t, deposit.Error)
	require.EqualValues(t, amount, deposit.AssetAmount)

	return deposit
}

// newAssetTestTapd connects a tap-sdk client to the harness tapd.
func newAssetTestTapd(t *testing.T, h *SysTestHarness) *tapgrpc.Client {
	t.Helper()

	client, err := tapgrpc.NewClient(&tapgrpc.Config{
		Host: net.JoinHostPort(
			"127.0.0.1", h.Harness.TapdGRPCPort,
		),
		Network:  tapsdk.Network("regtest"),
		TLS:      tapgrpc.TLSFromPath(h.Harness.TapdTLSCertPath()),
		Macaroon: macaroon.FromPath(h.Harness.TapdMacaroonPath()),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	return client
}

// assetTestName and assetTestDecimalDisplay are the name and the decimal
// display of the asset that mintAssetTestAsset issues.
const (
	assetTestName           = "deposit-test"
	assetTestDecimalDisplay = 2
)

// mintAssetTestAsset mints an ungrouped fungible asset in the harness tapd
// and waits until tapd holds it.
func mintAssetTestAsset(t *testing.T, h *SysTestHarness, tapd *tapgrpc.Client,
	amount uint64) tapsdk.AssetRef {

	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	_, err := tapd.MintAsset(ctx, &tapsdk.MintAssetRequest{
		Asset: &tapsdk.MintAsset{
			AssetType:     tapsdk.AssetTypeNormal,
			Name:          assetTestName,
			InitialSupply: amount,
			AssetMeta: &tapsdk.AssetMeta{
				Data: []byte("deposit test asset"),
			},
			DecimalDisplay: assetTestDecimalDisplay,
		},
		ShortResponse: true,
	})
	require.NoError(t, err)
	batch, err := tapd.FinalizeBatch(ctx, &tapsdk.FinalizeBatchRequest{
		ShortResponse: true,
	})
	require.NoError(t, err)
	h.Harness.WaitMempoolTx(batch.BatchTxid)
	h.Harness.Generate(1)

	var ref tapsdk.AssetRef
	require.Eventually(t, func() bool {
		utxos, err := tapd.ListUtxos(ctx, &tapsdk.ListUtxosRequest{})
		if err != nil {
			return false
		}
		for _, utxo := range utxos {
			for _, asset := range utxo.Assets {
				if asset != nil && asset.Amount == amount {
					ref = asset.AssetRef
				}
			}
		}

		return ref != ""
	}, time.Minute, time.Second, "minted asset never appeared")

	return ref
}

// startAssetTestOperator runs a fake operator mailbox that quotes the test
// round fee and admits ref into rounds, and returns its address.
func startAssetTestOperator(t *testing.T,
	ref tapsdk.AssetRef) (string, *fakeMailboxServer) {

	t.Helper()

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorInfo := &arkrpc.GetInfoResponse{
		Pubkey: operatorPriv.
			PubKey().
			SerializeCompressed(),
		BoardingExitDelay:    144,
		VtxoExitDelay:        144,
		DustLimit:            testDustLimitSat,
		MinVtxoAmountSat:     1_000,
		AssetCarrierFloorSat: 330,
		MinOperatorFee:       200,
		MinConfirmations:     2,
		SelectedArkVersion:   arkrpc.ArkProtocolVersionV1,
		ArkVersionPolicies: []*arkrpc.ArkVersionPolicy{{
			Version: arkrpc.ArkProtocolVersionV1,
			State:   arkrpc.ArkVersionPolicy_STATE_ACTIVE,
		}},
		Assets: []*arkrpc.AssetPolicy{{
			AssetRef: ref.String(),
		}},
	}
	mailboxAddr, mailbox, stopMailbox := startFakeMailboxServer(
		t,
		serverconn.PubKeyMailboxID(
			operatorPriv.PubKey(),
		),
		operatorInfo,
	)
	t.Cleanup(stopMailbox)
	mailbox.setFeeQuote(&arkrpc.EstimateFeeResponse{
		TotalFeeSat: 200,
	})

	return mailboxAddr, mailbox
}

// assetTestWalletFunds is what the daemon wallet starts with.
const assetTestWalletFunds = btcutil.Amount(100_000)
