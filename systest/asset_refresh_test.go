//go:build systest

package systest

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/tree"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/round"
	"github.com/lightninglabs/wavelength/rpc/roundpb"
	"github.com/lightninglabs/wavelength/serverconn"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/waved"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/clock"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// seedComposedAssetVTXO seeds a live Taproot Asset VTXO with an LND-derived
// client key and composed Taproot output script directly into the daemon's
// SQLite store before startup.
func seedComposedAssetVTXO(t *testing.T, h *SysTestHarness, cfg *waved.Config,
	operatorKey *btcec.PublicKey, carrier btcutil.Amount, batchExpiry int32,
	assetRef string, assetAmount uint64, label string) wire.OutPoint {

	t.Helper()

	networkDir := cfg.NetworkDir()
	require.NoError(t, os.MkdirAll(networkDir, 0o700))

	sqliteStore, err := db.NewSqliteStore(
		db.DefaultSqliteConfig(networkDir), btclog.Disabled,
	)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, sqliteStore.Close())
	}()

	store := db.NewStore(
		sqliteStore.DB, sqliteStore.Queries, sqliteStore.Backend(),
		btclog.Disabled,
	)
	roundStore := store.NewRoundStore(
		&chaincfg.RegressionNetParams, clock.NewDefaultClock(),
	)
	vtxoStore := store.NewVTXOStore(clock.NewDefaultClock())

	keyDesc, err := h.Harness.LND.WalletKit.DeriveNextKey(
		t.Context(), int32(types.VTXOOwnerKeyFamily),
	)
	require.NoError(t, err)

	roundID, err := round.NewRoundID()
	require.NoError(t, err)

	const exitDelay uint32 = 144
	policyTemplate, err := arkscript.EncodeStandardVTXOTemplate(
		keyDesc.PubKey, operatorKey, exitDelay,
	)
	require.NoError(t, err)

	tapScript, err := arkscript.VTXOTapScript(
		keyDesc.PubKey, operatorKey, exitDelay,
	)
	require.NoError(t, err)

	assetRoot := chainhash.HashH(
		[]byte(t.Name() + "-" + label + "-asset-root"),
	)
	policy, err := arkscript.NewVTXOPolicy(
		keyDesc.PubKey, operatorKey, exitDelay,
	)
	require.NoError(t, err)
	composed, err := arkscript.ComposeWithSiblingRoot(
		policy.CompiledPolicy, assetRoot,
	)
	require.NoError(t, err)
	pkScript, err := txscript.PayToTaprootScript(composed.OutputKey())
	require.NoError(t, err)

	outpoint := wire.OutPoint{
		Hash:  chainhash.HashH([]byte(t.Name() + "-" + label)),
		Index: 0,
	}
	commitmentTxID := chainhash.HashH(
		[]byte(t.Name() + "-" + label + "-commitment"),
	)
	treePath := &tree.Tree{
		BatchOutpoint: outpoint,
		Root: &tree.Node{
			Input:     outpoint,
			Outputs:   []*wire.TxOut{},
			CoSigners: []*btcec.PublicKey{},
			Children:  make(map[uint32]*tree.Node),
		},
	}
	commitmentTx := wire.NewMsgTx(2)
	commitmentTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{0x22},
			Index: 0,
		},
	})
	commitmentTx.AddTxOut(&wire.TxOut{
		Value:    int64(carrier),
		PkScript: pkScript,
	})
	commitmentPSBT, err := psbt.NewFromUnsignedTx(commitmentTx)
	require.NoError(t, err)

	err = roundStore.CommitState(t.Context(), &round.Round{
		RoundID:      roundID,
		StartHeight:  1,
		CommitmentTx: fn.Some(commitmentPSBT),
		VTXOTreePaths: fn.Some(map[int]*tree.Tree{
			0: treePath,
		}),
	}, &round.InputSigSentState{
		RoundID:     roundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	})
	require.NoError(t, err)

	err = roundStore.FinalizeRound(
		t.Context(),
		roundID,
		commitmentTx.TxHash(),
		round.ConfInfo{
			Height: 1,
			BlockHash: chainhash.HashH(
				[]byte(t.Name() + "-" + label + "-block"),
			),
		},
		nil,
	)
	require.NoError(t, err)

	err = vtxoStore.SaveVTXO(t.Context(), &vtxo.Descriptor{
		Outpoint:           outpoint,
		Amount:             carrier,
		PolicyTemplate:     policyTemplate,
		PkScript:           pkScript,
		ClientKey:          *keyDesc,
		OperatorKey:        operatorKey,
		TapScript:          tapScript,
		TaprootAssetRoot:   &assetRoot,
		TaprootAssetRef:    assetRef,
		TaprootAssetAmount: assetAmount,
		Ancestry: []types.Ancestry{{
			TreePath:       treePath,
			CommitmentTxID: commitmentTxID,
			TreeDepth:      0,
		}},
		RoundID:        roundID.String(),
		CommitmentTxID: commitmentTxID,
		BatchExpiry:    batchExpiry,
		RelativeExpiry: exitDelay,
		CreatedHeight:  1,
		Status:         vtxo.VTXOStatusLive,
	})
	require.NoError(t, err)

	return outpoint
}

// newAssetRefreshFixture starts waved with Taproot Assets enabled and an
// operator advertising a 288-block free refresh window and 330-sat asset
// carrier floor. Caller supplies seedFn to populate VTXOs before startup.
func newAssetRefreshFixture(t *testing.T, assetRef string,
	seedFn func(*SysTestHarness, *waved.Config, *btcec.PublicKey)) (
	*directedSendFixture, int32) {

	t.Helper()

	h := NewSysTestHarness(t)
	tip := int32(h.Harness.BlockCount())

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorInfo := &arkrpc.GetInfoResponse{
		Pubkey: operatorPriv.
			PubKey().
			SerializeCompressed(),
		BoardingExitDelay:       144,
		VtxoExitDelay:           144,
		DustLimit:               testDustLimitSat,
		MinVtxoAmountSat:        1_000,
		AssetCarrierFloorSat:    330,
		MinOperatorFee:          testOperatorFeeSat,
		MinConfirmations:        1,
		FreeRefreshWindowBlocks: 288,
		SelectedArkVersion:      arkrpc.ArkProtocolVersionV1,
		ArkVersionPolicies: []*arkrpc.ArkVersionPolicy{{
			Version: arkrpc.ArkProtocolVersionV1,
			State:   arkrpc.ArkVersionPolicy_STATE_ACTIVE,
		}},
		Assets: []*arkrpc.AssetPolicy{{
			AssetRef: assetRef,
		}},
	}

	operatorMailbox := serverconn.PubKeyMailboxID(operatorPriv.PubKey())
	mailboxAddr, mailboxServer, stopMailbox := startFakeMailboxServer(
		t, operatorMailbox, operatorInfo,
	)
	t.Cleanup(stopMailbox)

	dataDir := t.TempDir()
	cfg := waved.DefaultConfig()
	cfg.DataDir = dataDir
	cfg.Network = "regtest"
	cfg.DebugLevel = "info"
	cfg.Wallet.Type = waved.WalletTypeLnd
	cfg.Lnd.Host = net.JoinHostPort("localhost", h.Harness.LNDGRPCPort)
	lndDataDir := filepath.Join(h.Harness.BaseDir(), "lnd")
	cfg.Lnd.TLSPath = filepath.Join(lndDataDir, "tls.cert")
	cfg.Lnd.MacaroonPath = filepath.Join(
		lndDataDir, "data", "chain", "bitcoin", "regtest",
		"admin.macaroon",
	)
	cfg.Server.Host = mailboxAddr
	cfg.Server.Insecure = true
	cfg.RPC.ListenAddr = "127.0.0.1:0"
	cfg.RPC.Gateway.ListenAddr = "127.0.0.1:0"
	cfg.RPC.NoTLS = true
	cfg.RPC.NoMacaroons = true
	cfg.Assets = &waved.AssetsConfig{
		Enabled: true,
	}

	if seedFn != nil {
		seedFn(h, cfg, operatorPriv.PubKey())
	}

	fixture := &directedSendFixture{
		t:             t,
		harness:       h,
		mailboxServer: mailboxServer,
		operatorKey:   operatorPriv.PubKey(),
		cfg:           cfg,
	}
	t.Cleanup(fixture.shutdown)
	fixture.launch()

	return fixture, tip
}

// TestFreeWindowAssetOnlyRefreshEndToEnd verifies the full waved -> wallet ->
// round -> mailbox flow for a manual free-window asset-only refresh without
// plain Bitcoin fee funding, and checks that a conflicting plain-Bitcoin
// refresh is rejected with FailedPrecondition while the asset assembly is open.
func TestFreeWindowAssetOnlyRefreshEndToEnd(t *testing.T) {
	ParallelN(t)

	assetRef := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0xa1}).String()

	var (
		assetOp wire.OutPoint
		btcOp   wire.OutPoint
	)
	fixture, _ := newAssetRefreshFixture(
		t, assetRef,
		func(h *SysTestHarness, cfg *waved.Config,
			opKey *btcec.PublicKey) {

			tip := int32(h.Harness.BlockCount())
			// BatchExpiry = tip + 250 sits inside the 288-block
			// free window and above the 150-block critical exit
			// threshold. Seed BTC far from expiry so auto-refresh
			// does not fire on it.
			assetOp = seedComposedAssetVTXO(
				t, h, cfg, opKey, 330, tip+250, assetRef, 500,
				"asset-manual",
			)
			btcOp = seedVTXO(
				t, cfg, opKey, 50_000, "btc-manual",
				vtxo.VTXOStatusLive,
			)
		},
	)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// Dry-run of the asset-only selection reports free_refresh_eligible
	// with zero total fee even though no plain BTC VTXO is selected.
	dryResp, err := fixture.client.RefreshVTXOs(
		ctx, &waverpc.RefreshVTXOsRequest{
			Selection: &waverpc.RefreshVTXOsRequest_Outpoints{
				Outpoints: &waverpc.OutpointSelection{
					Outpoints: []string{
						outpointString(assetOp),
					},
				},
			},
			DryRun: true,
		},
	)
	require.NoError(t, err)
	require.Equal(
		t, []string{outpointString(assetOp)}, dryResp.QueuedOutpoints,
	)
	require.NotNil(t, dryResp.FeeEstimate)
	require.True(t, dryResp.FeeEstimate.FreeRefreshEligible)
	require.NotNil(t, dryResp.FeeEstimate.EstimatedTotalFeeSat)
	require.Zero(t, *dryResp.FeeEstimate.EstimatedTotalFeeSat)

	// Real dispatch queues the asset VTXO into an isolated assembly.
	resp, err := fixture.client.RefreshVTXOs(
		ctx, &waverpc.RefreshVTXOsRequest{
			Selection: &waverpc.RefreshVTXOsRequest_Outpoints{
				Outpoints: &waverpc.OutpointSelection{
					Outpoints: []string{
						outpointString(assetOp),
					},
				},
			},
		},
	)
	require.NoError(t, err)
	require.Equal(t, "queued", resp.Status)
	requireVTXOStatusEventually(
		t, fixture.client, assetOp,
		waverpc.VTXOStatus_VTXO_STATUS_PENDING_FORFEIT, 15*time.Second,
	)

	// Queueing a plain BTC refresh while the manual asset-only assembly is
	// still open fails closed with FailedPrecondition rather than opening
	// a second concurrent round that would replace the first at the
	// operator.
	_, err = fixture.client.RefreshVTXOs(
		ctx, &waverpc.RefreshVTXOsRequest{
			Selection: &waverpc.RefreshVTXOsRequest_Outpoints{
				Outpoints: &waverpc.OutpointSelection{
					Outpoints: []string{
						outpointString(btcOp),
					},
				},
			},
		},
	)
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// JoinNextRound submits the single isolated asset-only JoinRoundRequest
	// with the promoted change marker (IsChange=true, FixedAmount=false).
	_, err = fixture.client.JoinNextRound(
		ctx, &waverpc.JoinNextRoundRequest{},
	)
	require.NoError(t, err)

	var join *roundpb.JoinRoundRequest
	require.Eventually(t, func() bool {
		reqs := fixture.mailboxServer.joinRoundRequests()
		if len(reqs) != 1 {
			return false
		}
		join = reqs[0]

		return true
	}, 20*time.Second, 100*time.Millisecond, "expected JoinRoundRequest")

	require.Len(t, join.ForfeitRequests, 1)
	require.Equal(
		t, assetOp.Hash[:], join.ForfeitRequests[0].VtxoOutpoint.TxHash,
	)
	require.Equal(
		t, assetOp.Index,
		join.ForfeitRequests[0].VtxoOutpoint.OutputIndex,
	)
	require.NotEmpty(t, join.ForfeitRequests[0].AuthSpendPath)

	require.Len(t, join.VtxoRequests, 1)
	require.Equal(t, assetRef, join.VtxoRequests[0].AssetRef)
	require.EqualValues(t, 500, join.VtxoRequests[0].AssetAmount)
	require.True(t, join.VtxoRequests[0].IsChange)
	require.False(t, join.VtxoRequests[0].FixedAmount)
	require.NotNil(t, join.Auth)
}

// TestAutomaticAssetRefreshEndToEnd verifies that a live asset VTXO entering
// the operator's free refresh window triggers automatic refresh on a real block
// epoch, builds a valid composed-auth JoinRoundRequest with promoted change
// marker, and leaves unrelated plain Bitcoin VTXOs untouched.
func TestAutomaticAssetRefreshEndToEnd(t *testing.T) {
	ParallelN(t)

	assetRef := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0xa2}).String()

	var (
		assetOp wire.OutPoint
		btcOp   wire.OutPoint
	)
	fixture, _ := newAssetRefreshFixture(
		t, assetRef,
		func(h *SysTestHarness, cfg *waved.Config,
			opKey *btcec.PublicKey) {

			tip := int32(h.Harness.BlockCount())
			// BatchExpiry = tip + 217 is 1 block outside the
			// 216-block refresh safety floor (144 exit delay + 72
			// buffer) at startup, so the VTXO stays LIVE until we
			// mine 1 block (remaining = 216 <= 216, inside the
			// 288-block free window, above the 144-block critical
			// threshold).
			assetOp = seedComposedAssetVTXO(
				t, h, cfg, opKey, 330, tip+217, assetRef, 750,
				"asset-auto",
			)
			btcOp = seedVTXO(
				t, cfg, opKey, 100_000, "btc-untouched",
				vtxo.VTXOStatusLive,
			)
		},
	)

	// Mine a block so the VTXO actor receives a live block epoch inside
	// the free refresh window and drives automatic asset refresh.
	fixture.harness.Harness.GenerateAndWait(1)

	requireVTXOStatusEventually(
		t, fixture.client, assetOp,
		waverpc.VTXOStatus_VTXO_STATUS_PENDING_FORFEIT, 30*time.Second,
	)

	var join *roundpb.JoinRoundRequest
	require.Eventually(t, func() bool {
		reqs := fixture.mailboxServer.joinRoundRequests()
		if len(reqs) != 1 {
			return false
		}
		join = reqs[0]

		return true
	}, 30*time.Second, 100*time.Millisecond,
		"expected automatic asset refresh JoinRoundRequest")

	require.Len(t, join.ForfeitRequests, 1)
	require.Equal(
		t, assetOp.Hash[:], join.ForfeitRequests[0].VtxoOutpoint.TxHash,
	)
	require.Equal(
		t, assetOp.Index,
		join.ForfeitRequests[0].VtxoOutpoint.OutputIndex,
	)
	require.NotEmpty(t, join.ForfeitRequests[0].AuthSpendPath)

	require.Len(t, join.VtxoRequests, 1)
	require.Equal(t, assetRef, join.VtxoRequests[0].AssetRef)
	require.EqualValues(t, 750, join.VtxoRequests[0].AssetAmount)
	require.True(t, join.VtxoRequests[0].IsChange)
	require.False(t, join.VtxoRequests[0].FixedAmount)
	require.NotNil(t, join.Auth)

	// Plain Bitcoin VTXO remains LIVE and was not co-batched.
	btcInfo := findVTXOByOutpoint(listAllVTXOs(t, fixture.client), btcOp)
	require.NotNil(t, btcInfo)
	require.Equal(t, waverpc.VTXOStatus_VTXO_STATUS_LIVE, btcInfo.Status)
}
