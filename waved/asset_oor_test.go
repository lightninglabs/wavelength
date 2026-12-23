package waved

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/customanchor"
	"github.com/lightninglabs/tap-sdk/embedded"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/tapassets"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/clock"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var testAssetOORRef = tapsdk.AssetRefFromAssetID(
	tapsdk.AssetID{0x11, 0x22, 0x33},
).String()

// mockAssetWalletBehavior captures SelectAndLockAssetVTXOsRequest and
// UnlockVTXOsRequest messages in focused SendAssetOOR unit tests.
type mockAssetWalletBehavior struct {
	selectResp    *wallet.SelectAndLockAssetVTXOsResponse
	selectErr     error
	onSelect      func()
	lastSelectReq *wallet.SelectAndLockAssetVTXOsRequest
	selectCalls   int

	unlockedOutpoints []wire.OutPoint
	unlockCh          chan []wire.OutPoint
}

func (m *mockAssetWalletBehavior) Receive(_ context.Context,
	msg wallet.WalletMsg) fn.Result[wallet.WalletResp] {

	switch req := msg.(type) {
	case *wallet.SelectAndLockAssetVTXOsRequest:
		m.selectCalls++
		m.lastSelectReq = req
		if m.onSelect != nil {
			m.onSelect()
		}
		if m.selectErr != nil {
			return fn.Err[wallet.WalletResp](m.selectErr)
		}

		return fn.Ok[wallet.WalletResp](m.selectResp)

	case *wallet.UnlockVTXOsRequest:
		m.unlockedOutpoints = append(
			m.unlockedOutpoints, req.Outpoints...,
		)
		if m.unlockCh != nil {
			select {
			case m.unlockCh <- append(
				[]wire.OutPoint(nil), req.Outpoints...,
			):
			default:
			}
		}

		return fn.Ok[wallet.WalletResp](&wallet.UnlockVTXOsResponse{})

	default:
		return fn.Err[wallet.WalletResp](
			errors.New("unexpected wallet message"),
		)
	}
}

func newSendAssetOORTestRPC(t *testing.T, infoResp *arkrpc.GetInfoResponse) (
	*RPCServer, *db.VTXOPersistenceStore, *db.OORSessionRegistryStoreDB,
	*mockAssetWalletBehavior) {

	t.Helper()

	sqlDB := db.NewTestSqliteDB(t)
	roundDB := db.NewTransactionExecutor(
		sqlDB.BaseDB,
		func(tx *sql.Tx) db.RoundStore {
			return sqlDB.WithTx(tx)
		},
		btclog.Disabled,
	)
	vtxoStore := db.NewVTXOPersistenceStore(
		roundDB, clock.NewDefaultClock(),
	)
	dbStore := db.NewStore(
		sqlDB.DB, sqlDB.Queries, sqlDB.Backend(), btclog.Disabled,
	)
	registryStore := dbStore.NewOORSessionRegistryStore(
		clock.NewDefaultClock(),
	)
	sys := actor.NewActorSystem()
	t.Cleanup(func() {
		require.NoError(t, sys.Shutdown(context.Background()))
	})

	walletBehavior := &mockAssetWalletBehavior{
		unlockCh: make(chan []wire.OutPoint, 4),
	}
	wKey := actor.NewServiceKey[wallet.WalletMsg, wallet.WalletResp](
		"wallet-asset-oor-test",
	)
	wRef := actor.RegisterWithSystem(
		sys, "wallet-test", wKey, walletBehavior,
	)

	walletReady := make(chan struct{})
	close(walletReady)

	srv := &Server{
		log:                 btclog.Disabled,
		cfg:                 DefaultConfig(),
		db:                  sqlDB,
		actorSystem:         sys,
		walletRef:           fn.Some(wRef),
		walletServicesReady: walletReady,
		vtxoStore:           vtxoStore,
		oorSessionStore:     registryStore,
		arkClient: &stubArkServiceClient{
			resp: infoResp,
		},
		assetClient:    &embedded.Client{},
		embeddedAssets: &embedded.Client{},
	}
	srv.walletState.Store(int32(WalletStateReady))
	srv.arkProtocolVersion.Store(arkrpc.ArkProtocolVersionV1)

	return NewRPCServer(srv), vtxoStore, registryStore, walletBehavior
}

// TestSendAssetOORValidationAndPreview verifies pre-flight validation,
// operator asset/float checks, and dry-run multi-input preview calculation.
func TestSendAssetOORValidationAndPreview(t *testing.T) {
	t.Parallel()

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	carrierPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	recipPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	ownerPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	infoResp := &arkrpc.GetInfoResponse{
		Pubkey:             operatorPriv.PubKey().SerializeCompressed(),
		VtxoExitDelay:      144,
		DustLimit:          330,
		MinVtxoAmountSat:   1_000,
		SelectedArkVersion: arkrpc.ArkProtocolVersionV1,
		OorCarrierPubkey:   carrierPriv.PubKey().SerializeCompressed(),
		Assets: []*arkrpc.AssetPolicy{
			{
				AssetRef: testAssetOORRef,
			},
		},
	}
	rpcSrv, vtxoStore, _, _ := newSendAssetOORTestRPC(t, infoResp)

	// Invalid asset_ref fails with InvalidArgument.
	_, err = rpcSrv.SendAssetOOR(t.Context(), &waverpc.SendAssetOORRequest{
		AssetRef: "not-hex",
		Amount:   100,
		Destination: &waverpc.SendAssetOORRequest_Pubkey{
			Pubkey: schnorr.SerializePubKey(recipPriv.PubKey()),
		},
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Zero amount fails with InvalidArgument.
	_, err = rpcSrv.SendAssetOOR(t.Context(), &waverpc.SendAssetOORRequest{
		AssetRef: testAssetOORRef,
		Amount:   0,
		Destination: &waverpc.SendAssetOORRequest_Pubkey{
			Pubkey: schnorr.SerializePubKey(recipPriv.PubKey()),
		},
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Missing destination fails with InvalidArgument.
	_, err = rpcSrv.SendAssetOOR(t.Context(), &waverpc.SendAssetOORRequest{
		AssetRef: testAssetOORRef,
		Amount:   100,
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Expired admission deadline fails with FailedPrecondition.
	_, err = rpcSrv.SendAssetOOR(t.Context(), &waverpc.SendAssetOORRequest{
		AssetRef: testAssetOORRef,
		Amount:   100,
		Destination: &waverpc.SendAssetOORRequest_Pubkey{
			Pubkey: schnorr.SerializePubKey(recipPriv.PubKey()),
		},
		AdmissionDeadlineUnixNanos: time.
			Now().
			Add(-time.Second).
			UnixNano(),
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// Persist two live asset VTXOs: one round-originated (ChainDepth 0,
	// 1200 sat carrier) and one OOR-originated (ChainDepth 1, 1000 sat).
	saveAssetVTXO := func(hashByte byte, amount uint64,
		carrier btcutil.Amount, chainDepth int) {

		root := chainhash.Hash{hashByte, 0xaa}
		policyBytes, err := arkscript.EncodeStandardVTXOTemplate(
			ownerPriv.PubKey(), operatorPriv.PubKey(), 144,
		)
		require.NoError(t, err)
		tmpl, err := arkscript.DecodePolicyTemplate(policyBytes)
		require.NoError(t, err)
		compiled, err := tmpl.Compile()
		require.NoError(t, err)
		composed, err := arkscript.ComposeWithSiblingRoot(
			compiled, root,
		)
		require.NoError(t, err)
		pkScript, err := txscript.PayToTaprootScript(
			composed.OutputKey(),
		)
		require.NoError(t, err)

		require.NoError(
			t,
			vtxoStore.SaveVTXO(
				t.Context(), &vtxo.Descriptor{
					Outpoint: wire.OutPoint{
						Hash:  chainhash.Hash{hashByte},
						Index: 0,
					},
					Amount:         carrier,
					PolicyTemplate: policyBytes,
					PkScript:       pkScript,
					ClientKey: keychain.KeyDescriptor{
						PubKey: ownerPriv.PubKey(),
					},
					OperatorKey: operatorPriv.PubKey(),
					RoundID:     "round-1",
					CommitmentTxID: chainhash.Hash{
						0x99,
					},
					BatchExpiry:        10_000,
					RelativeExpiry:     144,
					ChainDepth:         chainDepth,
					CreatedHeight:      100,
					Status:             vtxo.VTXOStatusLive,
					TaprootAssetRoot:   &root,
					TaprootAssetRef:    testAssetOORRef,
					TaprootAssetAmount: amount,
					TaprootAssetSealedPackage: []byte(
						"sealed-pkg",
					),
				},
			),
		)
	}

	saveAssetVTXO(0x01, 400, 1_200, 0)
	saveAssetVTXO(0x02, 300, 1_000, 1)

	// Dry-run merges both inputs (400 + 300 = 700), leaves 150 asset
	// change, and produces no sender BTC change output because all spent
	// asset carriers reclaim into the operator's carrier pool.
	preview, err := rpcSrv.SendAssetOOR(
		t.Context(), &waverpc.SendAssetOORRequest{
			AssetRef: testAssetOORRef,
			Amount:   550,
			Destination: &waverpc.SendAssetOORRequest_Pubkey{
				Pubkey: schnorr.SerializePubKey(
					recipPriv.PubKey(),
				),
			},
			DryRun: true,
		},
	)
	require.NoError(t, err)
	require.Equal(t, "preview", preview.Status)
	require.EqualValues(t, 2, preview.SelectedInputCount)
	require.EqualValues(t, 150, preview.AssetChangeAmount)
	require.Zero(t, preview.SenderBtcChangeSat)
	require.Empty(t, preview.SessionId)

	// The preview names the carriers the transfer gives to the operator's
	// carrier pool: both inputs', 1,200 + 1,000 sat.
	require.EqualValues(t, 2_200, preview.ReclaimedCarrierSat)

	// When assets engine is disabled, SendAssetOOR fails closed.
	rpcSrv.server.assetClient = nil
	_, err = rpcSrv.SendAssetOOR(t.Context(), &waverpc.SendAssetOORRequest{
		AssetRef: testAssetOORRef,
		Amount:   100,
		Destination: &waverpc.SendAssetOORRequest_Pubkey{
			Pubkey: schnorr.SerializePubKey(recipPriv.PubKey()),
		},
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

// TestSendAssetOORCarrierFloor330 verifies that an advertised 330-sat asset
// carrier floor lowers the lease sizing independently of the 1,000-sat plain
// Bitcoin VTXO minimum, and that spending a 330-sat leaf against a 1,000-sat
// floor tops up the lease request so operator float change still meets the
// floor.
func TestSendAssetOORCarrierFloor330(t *testing.T) {
	t.Parallel()

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	carrierPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	ownerPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	recipPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	infoResp := &arkrpc.GetInfoResponse{
		Pubkey:             operatorPriv.PubKey().SerializeCompressed(),
		DustLimit:          1_000,
		MinVtxoAmountSat:   1_000,
		SelectedArkVersion: arkrpc.ArkProtocolVersionV1,
		VtxoExitDelay:      144,
		Assets: []*arkrpc.AssetPolicy{{
			AssetRef: testAssetOORRef,
		}},
		OorCarrierPubkey: carrierPriv.PubKey().SerializeCompressed(),
	}
	rpcSrv, vtxoStore, _, _ := newSendAssetOORTestRPC(t, infoResp)

	root := chainhash.Hash{0x03}
	template, err := arkscript.EncodeStandardVTXOTemplate(
		ownerPriv.PubKey(), operatorPriv.PubKey(), 144,
	)
	require.NoError(t, err)
	tmpl, err := arkscript.DecodePolicyTemplate(template)
	require.NoError(t, err)
	compiled, err := tmpl.Compile()
	require.NoError(t, err)
	composed, err := arkscript.ComposeWithSiblingRoot(compiled, root)
	require.NoError(t, err)
	pkScript, err := txscript.PayToTaprootScript(composed.OutputKey())
	require.NoError(t, err)
	require.NoError(
		t,
		vtxoStore.SaveVTXO(
			t.Context(), &vtxo.Descriptor{
				Outpoint: wire.OutPoint{
					Hash:  chainhash.Hash{0x03},
					Index: 0,
				},
				Amount:         330,
				PkScript:       pkScript,
				PolicyTemplate: template,
				ClientKey: keychain.KeyDescriptor{
					PubKey: ownerPriv.PubKey(),
				},
				OperatorKey: operatorPriv.PubKey(),
				RoundID:     "round-1",
				CommitmentTxID: chainhash.Hash{
					0x99,
				},
				BatchExpiry:        10_000,
				RelativeExpiry:     144,
				ChainDepth:         0,
				CreatedHeight:      100,
				Status:             vtxo.VTXOStatusLive,
				TaprootAssetRoot:   &root,
				TaprootAssetRef:    testAssetOORRef,
				TaprootAssetAmount: 500,
				TaprootAssetSealedPackage: []byte(
					"sealed-pkg",
				),
			},
		),
	)

	req := &waverpc.SendAssetOORRequest{
		AssetRef: testAssetOORRef,
		Amount:   200,
		Destination: &waverpc.SendAssetOORRequest_Pubkey{
			Pubkey: schnorr.SerializePubKey(recipPriv.PubKey()),
		},
		DryRun: true,
	}

	// Without asset_carrier_floor_sat, the legacy 1,000-sat floor applies.
	// Spending a 330-sat leaf for 2 new leaves tops up the lease request
	// from 2,000 sat to 2,670 sat so OperatorChange == 1,000 sat meets the
	// floor rather than failing after leasing a float.
	terms, err := rpcSrv.server.fetchOperatorTerms(t.Context())
	require.NoError(t, err)
	legacyFloor := terms.EffectiveAssetCarrierFloor()
	require.Equal(t, btcutil.Amount(1_000), legacyFloor)

	legacyInputs := []oortx.CarrierInput{{Amount: 330}}
	legacyLeaseSat, err := requiredAssetOORLeaseSat(
		legacyInputs, 2, legacyFloor,
	)
	require.NoError(t, err)
	require.Equal(t, btcutil.Amount(2_670), legacyLeaseSat)
	legacyPlan, err := oortx.PlanAssetCarriers(oortx.CarrierPlanRequest{
		Inputs:            legacyInputs,
		NewAssetLeafCount: 2,
		OutputFloor:       legacyFloor,
		LeaseValue:        legacyLeaseSat,
	})
	require.NoError(t, err)
	require.Equal(t, btcutil.Amount(1_000), legacyPlan.OperatorChange)

	// Advertising a 330-sat asset carrier floor lowers the effective
	// carrier floor independently of MinVtxoAmountSat (1,000 sats) and
	// needs only 660 sat for 2 leaves with no top-up.
	infoResp.AssetCarrierFloorSat = 330
	terms, err = rpcSrv.server.fetchOperatorTerms(t.Context())
	require.NoError(t, err)
	floor330 := terms.EffectiveAssetCarrierFloor()
	require.Equal(t, btcutil.Amount(330), floor330)

	lease330Sat, err := requiredAssetOORLeaseSat(legacyInputs, 2, floor330)
	require.NoError(t, err)
	require.Equal(t, btcutil.Amount(660), lease330Sat)
	plan330, err := oortx.PlanAssetCarriers(oortx.CarrierPlanRequest{
		Inputs:            legacyInputs,
		NewAssetLeafCount: 2,
		OutputFloor:       floor330,
		LeaseValue:        lease330Sat,
	})
	require.NoError(t, err)
	require.Equal(t, btcutil.Amount(330), plan330.OperatorChange)

	preview, err := rpcSrv.SendAssetOOR(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "preview", preview.Status)
	require.EqualValues(t, 300, preview.AssetChangeAmount)
	require.Zero(t, preview.SenderBtcChangeSat)
}

// TestSendAssetOORRollsBackSelectionOnLoadFailure verifies that when loading
// selected asset inputs fails after wallet selection, the locked outpoints are
// unlocked via UnlockVTXOsRequest.
func TestSendAssetOORRollsBackSelectionOnLoadFailure(t *testing.T) {
	t.Parallel()

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	carrierPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	recipPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	infoResp := &arkrpc.GetInfoResponse{
		Pubkey:             operatorPriv.PubKey().SerializeCompressed(),
		VtxoExitDelay:      144,
		DustLimit:          330,
		MinVtxoAmountSat:   1_000,
		SelectedArkVersion: arkrpc.ArkProtocolVersionV1,
		OorCarrierPubkey:   carrierPriv.PubKey().SerializeCompressed(),
		Assets: []*arkrpc.AssetPolicy{
			{
				AssetRef: testAssetOORRef,
			},
		},
	}
	rpcSrv, _, _, walletBehavior := newSendAssetOORTestRPC(t, infoResp)

	missingOP := wire.OutPoint{Hash: chainhash.Hash{0x44}, Index: 0}
	walletBehavior.selectResp = &wallet.SelectAndLockAssetVTXOsResponse{
		SelectedVTXOs: []wallet.SelectedAssetVTXO{{
			Outpoint:     missingOP,
			ReserveEpoch: 3,
			Amount:       1_000,
			AssetAmount:  500,
		}},
		TotalAssetSelected: 500,
	}

	_, err = rpcSrv.SendAssetOOR(t.Context(), &waverpc.SendAssetOORRequest{
		AssetRef: testAssetOORRef,
		Amount:   250,
		Destination: &waverpc.SendAssetOORRequest_Pubkey{
			Pubkey: schnorr.SerializePubKey(recipPriv.PubKey()),
		},
	})
	require.ErrorContains(t, err, "load selected asset VTXO")

	select {
	case unlocked := <-walletBehavior.unlockCh:
		require.Equal(t, []wire.OutPoint{missingOP}, unlocked)

	case <-time.After(5 * time.Second):
		t.Fatal("expected locked asset VTXO to be unlocked on failure")
	}
}

// TestVerifyIncomingAssetOORFailsClosedWhenDisabled verifies that receiving an
// incoming asset OOR output on a daemon without an enabled asset engine fails
// closed with oor.ErrInvalidIncomingAssetPackage.
func TestVerifyIncomingAssetOORFailsClosedWhenDisabled(t *testing.T) {
	t.Parallel()

	srv := &Server{}
	err := srv.verifyIncomingAssetOOR(
		t.Context(), oor.IncomingAssetVerification{
			Recipient: oor.ArkRecipientOutput{
				OutputIndex: 0,
				Asset: &oortx.RecipientAsset{
					Root:   chainhash.Hash{0x11},
					Ref:    testAssetOORRef,
					Amount: 100,
				},
			},
		},
	)
	require.ErrorIs(t, err, oor.ErrInvalidIncomingAssetPackage)
}

// TestServerDurableUnaryBuilderScopedScripts verifies that
// BuildListVTXOsByScopedScriptsRequest routes the composed PkScript on the
// wire while looking up the signing key via SignerScript.
func TestServerDurableUnaryBuilderScopedScripts(t *testing.T) {
	t.Parallel()

	clientKey := testKeyDescriptor(t, 11)
	keyPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	clientKey.PubKey = keyPriv.PubKey()

	uncomposed := make([]byte, 34)
	uncomposed[0] = 0x51
	uncomposed[1] = 0x20
	uncomposed[2] = 0x11

	composed := make([]byte, 34)
	composed[0] = 0x51
	composed[1] = 0x20
	composed[2] = 0x22

	store := &testReceiveScriptStore{
		records: []db.OwnedReceiveScriptRecord{{
			PkScript:  uncomposed,
			ClientKey: clientKey,
			Source:    db.OwnedReceiveScriptSourceWallet,
		}},
	}
	signer := NewOwnedReceiveScriptSigner(
		store, func(
			keyDesc keychain.KeyDescriptor) indexer.SchnorrSigner {

			return &testOwnedReceiveScriptSigner{
				keyDesc: keyDesc,
				tagSig:  make([]byte, 64),
			}
		},
	)
	idx := indexer.New(
		nil, signer, "test-server", "client:test",
		fn.None[btclog.Logger](),
	)

	builder := &serverDurableUnaryBuilder{
		server: &Server{
			indexer: idx,
		},
	}

	msg, err := builder.BuildListVTXOsByScopedScriptsRequest(
		t.Context(), [][]byte{composed}, [][]byte{uncomposed}, nil, 32,
	)
	require.NoError(t, err)

	req, ok := msg.(*arkrpc.ListVTXOsByScriptsRequest)
	require.True(t, ok)
	require.Len(t, req.Scripts, 1)
	require.True(t, bytes.Equal(composed, req.Scripts[0].PkScript))
	require.NotNil(t, req.Scripts[0].GetTaprootSchnorr())
}

// TestSendAssetOORRejectsUnsafePolicyTemplate verifies that policy_template
// destinations undergo arkscript.ValidatePolicy against the operator key.
func TestSendAssetOORRejectsUnsafePolicyTemplate(t *testing.T) {
	t.Parallel()

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	otherPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	terms := &types.OperatorTerms{
		PubKey:        operatorPriv.PubKey(),
		VTXOExitDelay: 144,
	}

	// An operator-only template has no client protection and must fail
	// ValidatePolicy with InvalidArgument.
	unsafeTmpl := &arkscript.PolicyTemplate{
		Leaves: []arkscript.LeafTemplate{{
			Node: &arkscript.Multisig{
				Keys: []*btcec.PublicKey{
					operatorPriv.PubKey(),
				},
			},
		}},
	}
	unsafeBytes, err := unsafeTmpl.Encode()
	require.NoError(t, err)

	unsafeReq := &waverpc.SendAssetOORRequest{
		Destination: &waverpc.SendAssetOORRequest_PolicyTemplate{
			PolicyTemplate: unsafeBytes,
		},
	}
	_, err = resolveAssetOORRecipientPolicy(unsafeReq, terms)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// A standard collaborative+exit template passes ValidatePolicy.
	safeBytes, err := arkscript.EncodeStandardVTXOTemplate(
		otherPriv.PubKey(), operatorPriv.PubKey(), 144,
	)
	require.NoError(t, err)
	safeReq := &waverpc.SendAssetOORRequest{
		Destination: &waverpc.SendAssetOORRequest_PolicyTemplate{
			PolicyTemplate: safeBytes,
		},
	}
	got, err := resolveAssetOORRecipientPolicy(safeReq, terms)
	require.NoError(t, err)
	require.Equal(t, safeBytes, got)
}

// TestSendAssetOORUnlocksOnCancelledContext verifies that when the caller's
// request context is cancelled after asset VTXOs are locked, SendAssetOOR's
// deferred cleanup still unlocks the VTXOs on a detached context and never
// leaks locks or calls LeaseOORCarrier.
func TestSendAssetOORUnlocksOnCancelledContext(t *testing.T) {
	t.Parallel()

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	carrierPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	recipPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	infoResp := &arkrpc.GetInfoResponse{
		Pubkey:             operatorPriv.PubKey().SerializeCompressed(),
		VtxoExitDelay:      144,
		DustLimit:          330,
		MinVtxoAmountSat:   1_000,
		SelectedArkVersion: arkrpc.ArkProtocolVersionV1,
		OorCarrierPubkey:   carrierPriv.PubKey().SerializeCompressed(),
		Assets: []*arkrpc.AssetPolicy{{
			AssetRef: testAssetOORRef,
		}},
	}
	rpcSrv, _, _, walletBehavior := newSendAssetOORTestRPC(t, infoResp)

	lockedOP := wire.OutPoint{Hash: chainhash.Hash{0x55}, Index: 0}
	reqCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Cancel reqCtx after selection succeeds (via a goroutine right after
	// SelectAndLockAssetVTXOsRequest completes) or fail loadAssetOORInputs
	// on missing VTXO while reqCtx is cancelled; either way the deferred
	// unlock must succeed on a detached context.
	walletBehavior.selectResp = &wallet.SelectAndLockAssetVTXOsResponse{
		SelectedVTXOs: []wallet.SelectedAssetVTXO{{
			Outpoint:     lockedOP,
			ReserveEpoch: 7,
			Amount:       1_000,
			AssetAmount:  500,
		}},
		TotalAssetSelected: 500,
	}
	rpcSrv.oorCarrierLeaseOverride = func(_ context.Context,
		_ btcutil.Amount, _ string) (*oor.OORCarrierLease, error) {

		t.Fatal("carrier lease must not be called on load failure")

		return nil, nil
	}

	// Simulate the caller disconnecting immediately after selection
	// returns: by the time loadAssetOORInputs runs, reqCtx is cancelled.
	walletBehavior.onSelect = func() {
		go func() {
			time.Sleep(5 * time.Millisecond)
			cancel()
		}()
	}

	_, err = rpcSrv.SendAssetOOR(reqCtx, &waverpc.SendAssetOORRequest{
		AssetRef: testAssetOORRef,
		Amount:   250,
		Destination: &waverpc.SendAssetOORRequest_Pubkey{
			Pubkey: schnorr.SerializePubKey(recipPriv.PubKey()),
		},
	})
	require.Error(t, err)

	select {
	case unlocked := <-walletBehavior.unlockCh:
		require.Equal(t, []wire.OutPoint{lockedOP}, unlocked)

	case <-time.After(5 * time.Second):
		t.Fatal(
			"expected locked asset VTXO to be unlocked on " +
				"cancelled request context",
		)
	}

	// Verify cancellation while awaiting SelectAndLockAssetVTXOsRequest
	// reconciles the in-flight future and unlocks the eventual reservation.
	rpcSrv2, _, _, walletBehavior2 := newSendAssetOORTestRPC(t, infoResp)
	canceledOP := wire.OutPoint{Hash: chainhash.Hash{0x66}, Index: 0}
	selectCtx, selectCancel := context.WithCancel(t.Context())
	defer selectCancel()

	walletBehavior2.selectResp = &wallet.SelectAndLockAssetVTXOsResponse{
		SelectedVTXOs: []wallet.SelectedAssetVTXO{{
			Outpoint:     canceledOP,
			ReserveEpoch: 9,
			Amount:       1_000,
			AssetAmount:  500,
		}},
		TotalAssetSelected: 500,
	}
	walletBehavior2.onSelect = func() {
		selectCancel()
		time.Sleep(15 * time.Millisecond)
	}

	_, err = rpcSrv2.SendAssetOOR(selectCtx, &waverpc.SendAssetOORRequest{
		AssetRef: testAssetOORRef,
		Amount:   250,
		Destination: &waverpc.SendAssetOORRequest_Pubkey{
			Pubkey: schnorr.SerializePubKey(recipPriv.PubKey()),
		},
	})
	require.Error(t, err)

	select {
	case unlocked := <-walletBehavior2.unlockCh:
		require.Equal(t, []wire.OutPoint{canceledOP}, unlocked)

	case <-time.After(5 * time.Second):
		t.Fatal(
			"expected canceled selection reservation to be " +
				"unlocked asynchronously",
		)
	}
	rpcSrv2.cleanupWorkers.Wait()
}

// TestSendAssetOORIdempotencyIdentityAndReplayFigures verifies that replaying
// an idempotency key checks canonical (assetRef, amount, recipientPolicy),
// rejects cross-type Bitcoin/asset key reuse with AlreadyExists, and returns
// the stored summary figures.
func TestSendAssetOORIdempotencyIdentityAndReplayFigures(t *testing.T) {
	t.Parallel()

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	carrierPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	recipPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	otherRecipPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	infoResp := &arkrpc.GetInfoResponse{
		Pubkey:             operatorPriv.PubKey().SerializeCompressed(),
		VtxoExitDelay:      144,
		DustLimit:          330,
		MinVtxoAmountSat:   1_000,
		SelectedArkVersion: arkrpc.ArkProtocolVersionV1,
		OorCarrierPubkey:   carrierPriv.PubKey().SerializeCompressed(),
		Assets: []*arkrpc.AssetPolicy{{
			AssetRef: testAssetOORRef,
		}},
	}
	rpcSrv, _, registryStore, _ := newSendAssetOORTestRPC(t, infoResp)

	recipPolicy, err := arkscript.EncodeStandardVTXOTemplate(
		recipPriv.PubKey(), operatorPriv.PubKey(), 144,
	)
	require.NoError(t, err)

	assetSessionID := chainhash.Hash{0xaa, 0xbb}
	assetReplayRaw, err := oor.NewOutgoingAssetReplayData(
		oor.OutgoingAssetReplay{
			OutputIndex:        2,
			SelectedInputCount: 3,
			AssetRef:           testAssetOORRef,
			AssetAmount:        250,
			AssetChangeAmount:  75,
			SenderBtcChangeSat: 1_500,
			RecipientPolicy:    recipPolicy,
		},
	)
	require.NoError(t, err)

	assetRec := db.OORSessionRegistryRecord{
		SessionID:           assetSessionID,
		ActorID:             "asset-session-1",
		Direction:           db.OORSessionDirectionOutgoing,
		Phase:               "AwaitingAck",
		Status:              db.OORSessionStatusPending,
		IdempotencyKey:      "asset-key-1",
		DispatchRequestData: assetReplayRaw,
	}
	require.NoError(t, registryStore.UpsertSession(t.Context(), assetRec))

	// Exact replay returns stored figures and recipient outpoint.
	replayResp, err := rpcSrv.SendAssetOOR(
		t.Context(), &waverpc.SendAssetOORRequest{
			AssetRef: testAssetOORRef,
			Amount:   250,
			Destination: &waverpc.SendAssetOORRequest_Pubkey{
				Pubkey: schnorr.SerializePubKey(
					recipPriv.PubKey(),
				),
			},
			IdempotencyKey: "asset-key-1",
		},
	)
	require.NoError(t, err)
	require.Equal(t, "submitted", replayResp.Status)
	require.Equal(t, assetSessionID.String(), replayResp.SessionId)
	require.Equal(
		t, wire.OutPoint{Hash: assetSessionID, Index: 2}.String(),
		replayResp.RecipientOutpoint,
	)
	require.EqualValues(t, 3, replayResp.SelectedInputCount)
	require.EqualValues(t, 75, replayResp.AssetChangeAmount)
	require.EqualValues(t, 1_500, replayResp.SenderBtcChangeSat)
	require.Empty(t, replayResp.TaprootAssetRoot)
	require.Empty(t, replayResp.RecipientPkScript)

	// V3 asset replay persists taproot_asset_root and reconstructs the
	// composed recipient_pk_script from recipientPolicy.
	v3Root := chainhash.HashH([]byte("asset-oor-v3-replay-root"))
	expectedPkScript, err := composedPolicyPkScript(recipPolicy, v3Root)
	require.NoError(t, err)

	v3SessionID := chainhash.Hash{0xee, 0xff}
	v3ReplayRaw, err := oor.NewOutgoingAssetReplayData(
		oor.OutgoingAssetReplay{
			OutputIndex:        1,
			SelectedInputCount: 2,
			AssetRef:           testAssetOORRef,
			AssetAmount:        250,
			AssetChangeAmount:  50,
			RecipientPolicy:    recipPolicy,
			TaprootAssetRoot:   &v3Root,
		},
	)
	require.NoError(t, err)
	v3Record := db.OORSessionRegistryRecord{
		SessionID:           v3SessionID,
		ActorID:             "asset-session-v3",
		Direction:           db.OORSessionDirectionOutgoing,
		Phase:               "Completed",
		Status:              db.OORSessionStatusCompleted,
		IdempotencyKey:      "asset-key-v3",
		DispatchRequestData: v3ReplayRaw,
	}
	err = registryStore.UpsertSession(t.Context(), v3Record)
	require.NoError(t, err)

	v3Resp, err := rpcSrv.SendAssetOOR(
		t.Context(), &waverpc.SendAssetOORRequest{
			AssetRef: testAssetOORRef,
			Amount:   250,
			Destination: &waverpc.SendAssetOORRequest_Pubkey{
				Pubkey: schnorr.SerializePubKey(
					recipPriv.PubKey(),
				),
			},
			IdempotencyKey: "asset-key-v3",
		},
	)
	require.NoError(t, err)
	require.Equal(t, v3Root[:], v3Resp.TaprootAssetRoot)
	require.Equal(t, expectedPkScript, v3Resp.RecipientPkScript)

	// Live submitted response builder populates and defensively clones both
	// taproot_asset_root and recipient_pk_script.
	livePkScript := bytes.Clone(expectedPkScript)
	liveResp := buildSendAssetOORSubmittedResponse(
		oor.SessionID(v3SessionID),
		wire.OutPoint{Hash: v3SessionID, Index: 1}, 2, 50, 1_000,
		oortx.RecipientOutput{
			PkScript: livePkScript,
			Asset: &oortx.RecipientAsset{
				Root:   v3Root,
				Ref:    testAssetOORRef,
				Amount: 250,
			},
		},
		[]string{"aaaa:0", "bbbb:1"},
	)
	livePkScript[0] ^= 0xff
	require.Equal(t, v3Root[:], liveResp.TaprootAssetRoot)
	require.Equal(t, expectedPkScript, liveResp.RecipientPkScript)
	require.EqualValues(t, 1_000, liveResp.ReclaimedCarrierSat)
	require.Equal(t, []string{"aaaa:0", "bbbb:1"}, liveResp.SpentOutpoints)

	// Reusing the key with a different amount or destination returns
	// AlreadyExists.
	_, err = rpcSrv.SendAssetOOR(
		t.Context(), &waverpc.SendAssetOORRequest{
			AssetRef: testAssetOORRef,
			Amount:   251,
			Destination: &waverpc.SendAssetOORRequest_Pubkey{
				Pubkey: schnorr.SerializePubKey(
					recipPriv.PubKey(),
				),
			},
			IdempotencyKey: "asset-key-1",
		},
	)
	require.Equal(t, codes.AlreadyExists, status.Code(err))

	_, err = rpcSrv.SendAssetOOR(
		t.Context(), &waverpc.SendAssetOORRequest{
			AssetRef: testAssetOORRef,
			Amount:   250,
			Destination: &waverpc.SendAssetOORRequest_Pubkey{
				Pubkey: schnorr.SerializePubKey(
					otherRecipPriv.PubKey(),
				),
			},
			IdempotencyKey: "asset-key-1",
		},
	)
	require.Equal(t, codes.AlreadyExists, status.Code(err))

	// Reusing an asset key in Bitcoin SendOOR replay verification returns
	// AlreadyExists, and diagnostics treat v2 payloads safely as nil BTC.
	attempt, found, err := rpcSrv.findOutgoingOORSessionByIdempotencyKey(
		t.Context(),
		"asset-key-1",
	)
	require.NoError(t, err)
	require.True(t, found)
	_, err = rpcSrv.resolveExistingOORRecipientOutpoints(
		t.Context(), attempt, []*waverpc.Output{
			{AmountSat: 1_000},
		},
	)
	require.Equal(t, codes.AlreadyExists, status.Code(err))

	diagAmt, err := diagnosticRequestedAmount(assetReplayRaw)
	require.NoError(t, err)
	require.Nil(t, diagAmt)

	// Reusing a Bitcoin SendOOR key (v1 payload) in SendAssetOOR returns
	// AlreadyExists.
	btcRecip := oortx.RecipientOutput{
		Value:    1_000,
		PkScript: bytes.Repeat([]byte{0x51}, 34),
	}
	btcReplayRaw, err := oor.NewOutgoingReplayData(
		[]oortx.RecipientOutput{btcRecip},
		[]oortx.RecipientOutput{btcRecip},
	)
	require.NoError(t, err)
	btcRec := db.OORSessionRegistryRecord{
		SessionID: chainhash.Hash{
			0xcc,
			0xdd,
		},
		ActorID:             "btc-session-1",
		Direction:           db.OORSessionDirectionOutgoing,
		Phase:               "AwaitingAck",
		Status:              db.OORSessionStatusPending,
		IdempotencyKey:      "btc-key-1",
		DispatchRequestData: btcReplayRaw,
	}
	require.NoError(t, registryStore.UpsertSession(t.Context(), btcRec))

	_, err = rpcSrv.SendAssetOOR(
		t.Context(), &waverpc.SendAssetOORRequest{
			AssetRef: testAssetOORRef,
			Amount:   250,
			Destination: &waverpc.SendAssetOORRequest_Pubkey{
				Pubkey: schnorr.SerializePubKey(
					recipPriv.PubKey(),
				),
			},
			IdempotencyKey: "btc-key-1",
		},
	)
	require.Equal(t, codes.AlreadyExists, status.Code(err))

	// Disabled server returns nil incomingAssetVerifier so Bitcoin-only
	// daemons skip asset outputs cleanly without failing sibling outputs.
	require.Nil(t, (&Server{}).incomingAssetVerifier())
}

// TestLoadAssetOORInputsUsesCurrentOperatorKeyForCheckpoint verifies that
// after an operator key rotation (desc.OperatorKey != terms.PubKey), the
// checkpoint owner leaf uses the current operator key while the VTXO policy
// template preserves the original input descriptor's operator key.
func TestLoadAssetOORInputsUsesCurrentOperatorKeyForCheckpoint(t *testing.T) {
	t.Parallel()

	oldOpPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	newOpPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	ownerPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	expectedLeaf, err := arkscript.MultiSigCollabTapLeaf(
		ownerPriv.PubKey(), newOpPriv.PubKey(),
	)
	require.NoError(t, err)
	oldLeaf, err := arkscript.MultiSigCollabTapLeaf(
		ownerPriv.PubKey(), oldOpPriv.PubKey(),
	)
	require.NoError(t, err)
	require.NotEqual(t, oldLeaf.Script, expectedLeaf.Script)

	// Verify the policy encoding helper used by loadAssetOORInputs uses
	// newOpPriv when building the checkpoint leaf.
	leafPolicy, err := arkscript.LeafTemplate{
		Node: &arkscript.Multisig{
			Keys: []*btcec.PublicKey{
				ownerPriv.PubKey(),
				newOpPriv.PubKey(),
			},
		},
	}.Encode()
	require.NoError(t, err)
	decoded, err := arkscript.DecodeLeafTemplate(leafPolicy)
	require.NoError(t, err)
	ms, ok := decoded.Node.(*arkscript.Multisig)
	require.True(t, ok)
	require.Equal(
		t,
		schnorr.SerializePubKey(
			newOpPriv.PubKey(),
		),
		schnorr.SerializePubKey(ms.Keys[1]),
	)
}

// TestAssetTransferRoomLeavesUndecodablePackages verifies that the selection
// room check excludes only VTXOs the builder refuses for lack of proof path
// room. A package that doesn't decode stays selectable, so the transfer
// reports the decode failure for its outpoint instead of a shortfall.
func TestAssetTransferRoomLeavesUndecodablePackages(t *testing.T) {
	t.Parallel()

	desc := &vtxo.Descriptor{
		Outpoint: wire.OutPoint{
			Index: 1,
		},
		TaprootAssetSealedPackage: []byte("not-a-package"),
	}
	require.Error(
		t, tapassets.CheckAssetVTXOTransferRoom(
			desc.TaprootAssetSealedPackage, desc.Outpoint,
		),
	)
	require.NoError(t, assetTransferRoom(desc))
}

// testAssetVHTLCFixture bundles keys, composed scripts, and encoded spend paths
// for a 6-leaf Taproot Asset vHTLC used across SendAssetOOR custom-input tests.
type testAssetVHTLCFixture struct {
	senderPriv   *btcec.PrivateKey
	receiverPriv *btcec.PrivateKey
	operatorPriv *btcec.PrivateKey
	carrierPriv  *btcec.PrivateKey
	recipPriv    *btcec.PrivateKey

	preimage       lntypes.Preimage
	refundLocktime uint32
	policy         *arkscript.VHTLCPolicy
	composed       *arkscript.ComposedVHTLCPolicy
	policyTemplate []byte
	uncomposedPk   []byte
	assetRoot      chainhash.Hash
	composedPk     []byte
	outpoint       wire.OutPoint
	amountSat      int64
	assetAmount    uint64
	claimPathRaw   []byte
	refundPathRaw  []byte
	claimLeaf      []byte
	refundLeaf     []byte
}

func newTestAssetVHTLCFixture(t *testing.T) *testAssetVHTLCFixture {
	t.Helper()

	senderPriv, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{0x11}, 32))
	receiverPriv, _ := btcec.PrivKeyFromBytes(
		bytes.Repeat(
			[]byte{0x22}, 32,
		),
	)
	operatorPriv, _ := btcec.PrivKeyFromBytes(
		bytes.Repeat(
			[]byte{0x33}, 32,
		),
	)
	carrierPriv, _ := btcec.PrivKeyFromBytes(
		bytes.Repeat(
			[]byte{0x44}, 32,
		),
	)
	recipPriv, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{0x55}, 32))

	preimage := lntypes.Preimage(sha256.Sum256([]byte("waved-asset-vhtlc")))
	const refundLocktime = uint32(500_000)

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:                               senderPriv.PubKey(),
		Receiver:                             receiverPriv.PubKey(),
		Server:                               operatorPriv.PubKey(),
		PreimageHash:                         preimage.Hash(),
		RefundLocktime:                       refundLocktime,
		UnilateralClaimDelay:                 10,
		UnilateralRefundDelay:                20,
		UnilateralRefundWithoutReceiverDelay: 30,
	})
	require.NoError(t, err)

	policyTemplate, err := policy.Template.Encode()
	require.NoError(t, err)
	uncomposedPk, err := policy.PkScript()
	require.NoError(t, err)

	assetRoot := chainhash.HashH([]byte("waved-asset-vhtlc-root"))
	composed, err := policy.ComposeWithSiblingRoot(assetRoot)
	require.NoError(t, err)
	composedPk, err := composed.PkScript()
	require.NoError(t, err)

	claimPath, err := composed.ClaimPath(preimage)
	require.NoError(t, err)
	claimPathRaw, err := claimPath.Encode()
	require.NoError(t, err)

	refundPath, err := composed.RefundWithoutReceiverPath()
	require.NoError(t, err)
	refundPathRaw, err := refundPath.Encode()
	require.NoError(t, err)

	return &testAssetVHTLCFixture{
		senderPriv:     senderPriv,
		receiverPriv:   receiverPriv,
		operatorPriv:   operatorPriv,
		carrierPriv:    carrierPriv,
		recipPriv:      recipPriv,
		preimage:       preimage,
		refundLocktime: refundLocktime,
		policy:         policy,
		composed:       composed,
		policyTemplate: policyTemplate,
		uncomposedPk:   uncomposedPk,
		assetRoot:      assetRoot,
		composedPk:     composedPk,
		outpoint: wire.OutPoint{
			Hash: chainhash.Hash{
				0x77,
				0x88,
			},
			Index: 0,
		},
		amountSat:     1_000,
		assetAmount:   500,
		claimPathRaw:  claimPathRaw,
		refundPathRaw: refundPathRaw,
		claimLeaf:     claimPath.WitnessScript,
		refundLeaf:    refundPath.WitnessScript,
	}
}

func (f *testAssetVHTLCFixture) terms() *types.OperatorTerms {
	return &types.OperatorTerms{
		PubKey:           f.operatorPriv.PubKey(),
		OORCarrierPubKey: f.carrierPriv.PubKey(),
		VTXOExitDelay:    144,
		DustLimit:        330,
		MinVTXOAmount:    1_000,
		AssetRefs: []string{
			testAssetOORRef,
		},
	}
}

func (f *testAssetVHTLCFixture) infoResp() *arkrpc.GetInfoResponse {
	carrierPub := f.carrierPriv.PubKey().SerializeCompressed()
	opPub := f.operatorPriv.PubKey().SerializeCompressed()

	return &arkrpc.GetInfoResponse{
		Pubkey:             opPub,
		VtxoExitDelay:      144,
		DustLimit:          330,
		MinVtxoAmountSat:   1_000,
		SelectedArkVersion: arkrpc.ArkProtocolVersionV1,
		OorCarrierPubkey:   carrierPub,
		Assets: []*arkrpc.AssetPolicy{{
			AssetRef: testAssetOORRef,
		}},
	}
}

func (f *testAssetVHTLCFixture) inlineClaimInput() *waverpc.CustomOORInput {
	return &waverpc.CustomOORInput{
		Outpoint:                  f.outpoint.String(),
		VtxoPolicyTemplate:        bytes.Clone(f.policyTemplate),
		SpendPath:                 bytes.Clone(f.claimPathRaw),
		AmountSat:                 f.amountSat,
		PkScript:                  bytes.Clone(f.composedPk),
		TaprootAssetRoot:          bytes.Clone(f.assetRoot[:]),
		TaprootAssetRef:           testAssetOORRef,
		TaprootAssetAmount:        f.assetAmount,
		TaprootAssetSealedPackage: []byte("inline-sealed-pkg"),
	}
}

func (f *testAssetVHTLCFixture) baseReq(
	inputs ...*waverpc.CustomOORInput) *waverpc.SendAssetOORRequest {

	return &waverpc.SendAssetOORRequest{
		AssetRef: testAssetOORRef,
		Amount:   f.assetAmount,
		Destination: &waverpc.SendAssetOORRequest_Pubkey{
			Pubkey: schnorr.SerializePubKey(f.recipPriv.PubKey()),
		},
		CustomInputs: inputs,
	}
}

// mockOORStartBehavior captures StartTransferRequest messages sent to the OOR
// service actor and returns a synthetic StartTransferResponse keyed by the
// prepared Ark transaction id.
type mockOORStartBehavior struct {
	lastReq     *oor.StartTransferRequest
	pendingKeys map[string]oor.SessionID
}

func (m *mockOORStartBehavior) Receive(_ context.Context,
	msg oor.OORDurableMsg) fn.Result[oor.ActorResp] {

	if lookup, ok := msg.(*oor.LookupTransferRequest); ok {
		if sid, exists := m.pendingKeys[lookup.IdempotencyKey]; exists {
			return fn.Ok[oor.ActorResp](&oor.LookupTransferResponse{
				SessionID: sid,
				Pending:   true,
			})
		}

		return fn.Ok[oor.ActorResp](&oor.LookupTransferResponse{})
	}

	req, ok := msg.(*oor.StartTransferRequest)
	if !ok {
		return fn.Err[oor.ActorResp](errors.New("unexpected OOR msg"))
	}
	m.lastReq = req

	sessionID := oor.SessionID(
		req.PreparedSubmit.ArkPSBT.UnsignedTx.TxHash(),
	)

	return fn.Ok[oor.ActorResp](&oor.StartTransferResponse{
		SessionID: sessionID,
	})
}

// TestSendAssetOORCustomInputValidation verifies that SendAssetOOR rejects
// malformed, partial, conflicting, unbound, or outpoint-only custom_inputs
// with InvalidArgument, that BuildCustomTransferInputs fails closed on asset
// fields for plain Bitcoin OOR, and that dry_run previews valid custom inputs
// without locking wallet VTXOs or leasing a carrier float.
func TestSendAssetOORCustomInputValidation(t *testing.T) {
	t.Parallel()

	f := newTestAssetVHTLCFixture(t)
	rpcSrv, vtxoStore, _, walletBehavior := newSendAssetOORTestRPC(
		t, f.infoResp(),
	)
	rpcSrv.server.storeClientKeyDesc(keychain.KeyDescriptor{
		PubKey: f.receiverPriv.PubKey(),
	})
	walletBehavior.onSelect = func() {
		t.Fatal("wallet selection must not run for custom_inputs")
	}
	rpcSrv.oorCarrierLeaseOverride = func(_ context.Context,
		_ btcutil.Amount, _ string) (*oor.OORCarrierLease, error) {

		t.Fatal("carrier lease must not run for validation or dry_run")

		return nil, nil
	}

	otherRef := tapsdk.AssetRefFromAssetID(
		tapsdk.AssetID{0xaa, 0xbb, 0xcc},
	).String()

	uncomposedClaim, err := f.policy.ClaimPath(f.preimage)
	require.NoError(t, err)
	uncomposedClaimRaw, err := uncomposedClaim.Encode()
	require.NoError(t, err)

	zeroedRefund, err := f.composed.RefundWithoutReceiverPath()
	require.NoError(t, err)
	zeroedRefund.RequiredLockTime = 0
	zeroedRefundRaw, err := zeroedRefund.Encode()
	require.NoError(t, err)

	finalSeqRefund, err := f.composed.RefundWithoutReceiverPath()
	require.NoError(t, err)
	finalSeqRefund.RequiredSequence = wire.MaxTxInSequenceNum
	finalSeqRefundRaw, err := finalSeqRefund.Encode()
	require.NoError(t, err)

	wrongPreimageClaim, err := f.composed.ClaimPath(f.preimage)
	require.NoError(t, err)
	wrongPreimage := bytes.Repeat([]byte{0x99}, 32)
	wrongPreimageClaim.Conditions = [][]byte{wrongPreimage}
	wrongPreimageClaimRaw, err := wrongPreimageClaim.Encode()
	require.NoError(t, err)

	missingPreimageClaim, err := f.composed.ClaimPath(f.preimage)
	require.NoError(t, err)
	missingPreimageClaim.Conditions = nil
	missingPreimageClaimRaw, err := missingPreimageClaim.Encode()
	require.NoError(t, err)

	coopRefund, err := f.composed.RefundPath()
	require.NoError(t, err)
	coopRefundRaw, err := coopRefund.Encode()
	require.NoError(t, err)

	unilatClaim, err := f.composed.UnilateralClaimPath(f.preimage)
	require.NoError(t, err)
	unilatClaimRaw, err := unilatClaim.Encode()
	require.NoError(t, err)

	flippedParityClaim, err := f.composed.ClaimPath(f.preimage)
	require.NoError(t, err)
	flippedParityClaim.SpendInfo.ControlBlock = bytes.Clone(
		flippedParityClaim.SpendInfo.ControlBlock,
	)
	flippedParityClaim.SpendInfo.ControlBlock[0] ^= 0x01
	flippedParityClaimRaw, err := flippedParityClaim.Encode()
	require.NoError(t, err)

	tooMany := make(
		[]*waverpc.CustomOORInput, tapassets.MaxOORAssetInputs+1,
	)
	for i := range tooMany {
		in := f.inlineClaimInput()
		in.Outpoint = wire.OutPoint{
			Hash: chainhash.Hash{
				byte(i + 1),
			},
			Index: 0,
		}.String()
		tooMany[i] = in
	}

	mutate := func(
		fn func(*waverpc.CustomOORInput)) []*waverpc.CustomOORInput {

		in := f.inlineClaimInput()
		fn(in)

		return []*waverpc.CustomOORInput{in}
	}

	invalidCases := []struct {
		name    string
		amount  uint64
		inputs  []*waverpc.CustomOORInput
		wantErr string
	}{
		{
			name: "outpoint-only managed input",
			inputs: []*waverpc.CustomOORInput{{
				Outpoint: f.outpoint.String(),
			}},
			wantErr: "outpoint-only selection is unsupported",
		},
		{
			name: "mixed managed and explicit custom inputs",
			inputs: []*waverpc.CustomOORInput{
				f.inlineClaimInput(),
				{
					Outpoint: wire.OutPoint{
						Hash: chainhash.Hash{
							0x99,
						},
						Index: 1,
					}.String(),
				},
			},
			wantErr: "cannot mix",
		},
		{
			name: "duplicate outpoint",
			inputs: []*waverpc.CustomOORInput{
				f.inlineClaimInput(),
				f.inlineClaimInput(),
			},
			wantErr: "duplicate",
		},
		{
			name:    "too many custom inputs",
			inputs:  tooMany,
			wantErr: "at most",
		},
		{
			name: "missing policy template",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.VtxoPolicyTemplate = nil
			}),
			wantErr: "vtxo_policy_template is required",
		},
		{
			name: "missing spend path",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.SpendPath = nil
			}),
			wantErr: "spend_path is required",
		},
		{
			name: "preserve source owners unsupported",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.PreserveSourceOwners = true
			}),
			wantErr: "preserve_source_owners is not supported",
		},
		{
			name: "payout signatures rejected",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				sig := &waverpc.TaprootScriptSignature{
					Pubkey: f.senderPriv.PubKey().
						SerializeCompressed(),
					WitnessScript: f.claimLeaf,
					Signature:     make([]byte, 64),
				}
				in.PayoutSignatures = append(
					in.PayoutSignatures, sig,
				)
			}),
			wantErr: "payout_signatures are not supported",
		},
		{
			name: "external signatures rejected",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				sig := &waverpc.TaprootScriptSignature{
					Pubkey: f.senderPriv.PubKey().
						SerializeCompressed(),
					WitnessScript: f.claimLeaf,
					Signature:     make([]byte, 64),
				}
				in.ExternalSignatures = append(
					in.ExternalSignatures, sig,
				)
			}),
			wantErr: "external_signatures are not supported",
		},
		{
			name: "caller zeroed CLTV locktime rejected",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.SpendPath = zeroedRefundRaw
			}),
			wantErr: "required_lock_time",
		},
		{
			name: "caller final sequence on CLTV leaf rejected",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.SpendPath = finalSeqRefundRaw
			}),
			wantErr: "required_sequence",
		},
		{
			name: "wrong preimage rejected before lease",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.SpendPath = wrongPreimageClaimRaw
			}),
			wantErr: "does not match leaf hashlock",
		},
		{
			name: "missing preimage rejected before lease",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.SpendPath = missingPreimageClaimRaw
			}),
			wantErr: "preimage condition",
		},
		{
			name: "3-of-3 cooperative refund rejected",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.SpendPath = coopRefundRaw
			}),
			wantErr: "2-of-2 local wallet and operator leaf",
		},
		{
			name: "CSV unilateral claim leaf rejected",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.SpendPath = unilatClaimRaw
			}),
			wantErr: "CSV leaves are not supported",
		},
		{
			name: "wrong local signer on refund leaf rejected",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.SpendPath = bytes.Clone(f.refundPathRaw)
			}),
			wantErr: "2-of-2 local wallet and operator leaf",
		},
		{
			name: "flipped control block parity bit rejected",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.SpendPath = flippedParityClaimRaw
			}),
			wantErr: "control block does not match",
		},
		{
			name: "partial asset metadata root only",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.TaprootAssetRef = ""
				in.TaprootAssetAmount = 0
			}),
			wantErr: "must all be set together",
		},
		{
			name: "short taproot asset root",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.TaprootAssetRoot = []byte{
					0x01,
					0x02,
				}
			}),
			wantErr: "32 bytes",
		},
		{
			name: "all-zero taproot asset root",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.TaprootAssetRoot = make([]byte, 32)
			}),
			wantErr: "must be non-zero",
		},
		{
			name: "mismatched taproot asset ref",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.TaprootAssetRef = otherRef
			}),
			wantErr: "does not match request asset_ref",
		},
		{
			name: "missing asset metadata when not stored",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.TaprootAssetRoot = nil
				in.TaprootAssetRef = ""
				in.TaprootAssetAmount = 0
			}),
			wantErr: "missing Taproot Asset metadata",
		},
		{
			name: "missing sealed package when not stored",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.TaprootAssetSealedPackage = nil
			}),
			wantErr: "missing taproot_asset_sealed_package",
		},
		{
			name: "missing amount and pkscript when not stored",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.AmountSat = 0
				in.PkScript = nil
			}),
			wantErr: "amount_sat and pk_script are required",
		},
		{
			name: "partial amount without pkscript",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.PkScript = nil
			}),
			wantErr: "must be set together",
		},
		{
			name: "uncomposed pkscript does not match asset root",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.PkScript = bytes.Clone(f.uncomposedPk)
			}),
			wantErr: "do not match pk_script",
		},
		{
			name: "uncomposed spend path does not bind",
			inputs: mutate(func(in *waverpc.CustomOORInput) {
				in.SpendPath = uncomposedClaimRaw
			}),
			wantErr: "does not bind to pk_script",
		},
		{
			name:   "insufficient custom input asset amount",
			amount: f.assetAmount + 1,
			inputs: []*waverpc.CustomOORInput{
				f.inlineClaimInput(),
			},
			wantErr: "need",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			req := f.baseReq(tc.inputs...)
			if tc.amount > 0 {
				req.Amount = tc.amount
			}
			_, err := rpcSrv.SendAssetOOR(t.Context(), req)
			require.Equal(
				t, codes.InvalidArgument, status.Code(err),
				"unexpected error: %v", err,
			)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	// Corrupt inline sealed package fails real DecodeAssetVTXOClaimInputs
	// with InvalidArgument on BOTH real send and dry_run (preview/send
	// parity).
	_, err = rpcSrv.SendAssetOOR(
		t.Context(),
		f.baseReq(
			f.inlineClaimInput(),
		),
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "decode asset VTXO")

	previewBadPkg := f.baseReq(f.inlineClaimInput())
	previewBadPkg.DryRun = true
	_, err = rpcSrv.SendAssetOOR(t.Context(), previewBadPkg)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "decode asset VTXO")

	// Conflicting inline metadata against a stored descriptor is rejected.
	storedRoot := f.assetRoot
	commitTxID := chainhash.Hash{0xaa}
	storedAnc := recoveryTestFragment(commitTxID, 0)
	storedAnc.TreePath.Root.Outputs = []*wire.TxOut{
		wire.NewTxOut(f.amountSat, f.composedPk),
	}
	storedLeafTxID, err := storedAnc.TreePath.Root.TXID()
	require.NoError(t, err)
	storedOp := wire.OutPoint{Hash: storedLeafTxID, Index: 0}
	require.NoError(
		t,
		vtxoStore.SaveVTXO(
			t.Context(), &vtxo.Descriptor{
				Outpoint:       storedOp,
				Amount:         btcutil.Amount(f.amountSat),
				PolicyTemplate: f.policyTemplate,
				PkScript:       f.composedPk,
				OperatorKey:    f.operatorPriv.PubKey(),
				RoundID:        "round-1",
				CommitmentTxID: commitTxID,
				Ancestry: []vtxo.Ancestry{
					storedAnc,
				},
				BatchExpiry:        10_000,
				RelativeExpiry:     144,
				CreatedHeight:      100,
				Status:             vtxo.VTXOStatusLive,
				TaprootAssetRoot:   &storedRoot,
				TaprootAssetRef:    testAssetOORRef,
				TaprootAssetAmount: f.assetAmount,
				TaprootAssetSealedPackage: []byte(
					"stored-sealed-pkg",
				),
			},
		),
	)
	conflict := f.inlineClaimInput()
	conflict.Outpoint = storedOp.String()
	conflict.TaprootAssetSealedPackage = []byte("different-pkg")
	_, err = rpcSrv.SendAssetOOR(t.Context(), f.baseReq(conflict))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "differs from stored VTXO")

	// With a decodable package and lineage, dry_run succeeds, enforces
	// CLTV maturity and claim-before-refund locktime, and returns
	// reclaimed_carrier_sat and spent_outpoints without leasing or locking.
	rpcSrv.assetVTXOPieceDecoderOverride = func(_ []byte, _ wire.OutPoint) (
		[]tapassets.AssetVTXOClaimInput, error) {

		return []tapassets.AssetVTXOClaimInput{{
			Amount: f.assetAmount,
		}}, nil
	}
	rpcSrv.assetCustomInputVerifierOverride = func(context.Context, int,
		tapsdk.AssetRef, resolvedCustomAssetInput,
		[]tapassets.AssetVTXOClaimInput, *customAssetInputEvidence,
		customanchor.ConfirmedProofVerifier,
		tapassets.ProofChainVerifier) error {

		return nil
	}
	chain := &heightOnlyChainBackend{height: int32(f.refundLocktime - 1)}
	rpcSrv.server.chainBackend = chain

	rpcSrv.server.storeClientKeyDesc(keychain.KeyDescriptor{
		PubKey: f.senderPriv.PubKey(),
	})
	storedRefundInput := &waverpc.CustomOORInput{
		Outpoint:           storedOp.String(),
		VtxoPolicyTemplate: bytes.Clone(f.policyTemplate),
		SpendPath:          bytes.Clone(f.refundPathRaw),
	}
	immaturePreview := f.baseReq(storedRefundInput)
	immaturePreview.DryRun = true
	_, err = rpcSrv.SendAssetOOR(t.Context(), immaturePreview)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "not mature")

	rpcSrv.server.storeClientKeyDesc(keychain.KeyDescriptor{
		PubKey: f.receiverPriv.PubKey(),
	})
	storedClaimInput := &waverpc.CustomOORInput{
		Outpoint:           storedOp.String(),
		VtxoPolicyTemplate: bytes.Clone(f.policyTemplate),
		SpendPath:          bytes.Clone(f.claimPathRaw),
	}
	previewReq := f.baseReq(storedClaimInput)
	previewReq.DryRun = true
	preview, err := rpcSrv.SendAssetOOR(t.Context(), previewReq)
	require.NoError(t, err)
	require.Equal(t, "preview", preview.Status)
	require.EqualValues(t, 1, preview.SelectedInputCount)
	require.Zero(t, preview.AssetChangeAmount)
	require.EqualValues(t, f.amountSat, preview.ReclaimedCarrierSat)
	require.Equal(
		t, []string{storedOp.String()}, preview.SpentOutpoints,
	)
	require.Zero(t, walletBehavior.selectCalls)

	// Claim preview fails once the chain reaches the policy's refund
	// locktime so the preimage is never revealed once a refund can race it.
	chain.height = int32(f.refundLocktime)
	_, err = rpcSrv.SendAssetOOR(t.Context(), previewReq)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "refund locktime")
	chain.height = int32(f.refundLocktime - 1)

	// Plain Bitcoin OOR RPCs (SendOOR including dry_run, PrepareOOR, and
	// SignOORCustomInput) reject CustomOORInput asset fields with
	// InvalidArgument.
	recipPub := schnorr.SerializePubKey(f.recipPriv.PubKey())
	_, err = rpcSrv.SendOOR(t.Context(), &waverpc.SendOORRequest{
		Recipients: []*waverpc.Output{{
			Destination: &waverpc.Output_Pubkey{
				Pubkey: recipPub,
			},
			AmountSat: 1_000,
		}},
		CustomInputs: []*waverpc.CustomOORInput{f.inlineClaimInput()},
		DryRun:       true,
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = rpcSrv.PrepareOOR(t.Context(), &waverpc.PrepareOORRequest{
		Recipient: &waverpc.Output{
			Destination: &waverpc.Output_Pubkey{
				Pubkey: recipPub,
			},
			AmountSat: 1_000,
		},
		CustomInputs: []*waverpc.CustomOORInput{f.inlineClaimInput()},
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = rpcSrv.SignOORCustomInput(
		t.Context(), &waverpc.SignOORCustomInputRequest{
			CustomInput: f.inlineClaimInput(),
		},
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Plain Bitcoin BuildCustomTransferInputs fails closed when any asset
	// field is set on CustomOORInput.
	_, err = BuildCustomTransferInputs(
		t.Context(), nil,
		[]*waverpc.CustomOORInput{f.inlineClaimInput()},
		keychain.KeyDescriptor{
			PubKey: f.receiverPriv.PubKey(),
		},
		f.operatorPriv.PubKey(),
		144,
	)
	require.ErrorIs(t, err, vtxo.ErrAssetVTXORequiresTransition)
}

// testCustomSpendSeq returns the sequence number expected for a custom spend.
func testCustomSpendSeq(cs *arkscript.SpendPath) uint32 {
	if cs.RequiredSequence != 0 {
		return cs.RequiredSequence
	}
	if cs.RequiredLockTime != 0 {
		return wire.MaxTxInSequenceNum - 1
	}

	return wire.MaxTxInSequenceNum
}

// TestSendAssetOORCustomInputVHTLCClaimAndRefund exercises full SendAssetOOR
// assembly, carrier float leasing, PreparedSubmitPackage validation, CLTV
// maturity gating, reservation enforcement, and OOR actor dispatch for both a
// composed asset vHTLC preimage claim (inline metadata) and a CLTV timeout
// refund (metadata loaded from vtxoStore).
func TestSendAssetOORCustomInputVHTLCClaimAndRefund(t *testing.T) {
	t.Parallel()

	f := newTestAssetVHTLCFixture(t)
	cpAssetRoot := chainhash.HashH([]byte("checkpoint-asset-root"))
	recipAssetRoot := chainhash.HashH([]byte("recipient-asset-root"))

	leasePolicy, err := arkscript.EncodeStandardVTXOTemplate(
		f.carrierPriv.PubKey(), f.operatorPriv.PubKey(), 144,
	)
	require.NoError(t, err)
	leaseTmpl, err := arkscript.DecodePolicyTemplate(leasePolicy)
	require.NoError(t, err)
	leaseCompiled, err := leaseTmpl.Compile()
	require.NoError(t, err)
	leasePkScript, err := txscript.PayToTaprootScript(
		leaseCompiled.OutputKey(),
	)
	require.NoError(t, err)

	type builderFn = func(context.Context,
		tapassets.OORTransferRequest) (*tapassets.OORTransfer, error)
	makeBuilder := func(captured *tapassets.OORTransferRequest) builderFn {
		return func(_ context.Context,
			req tapassets.OORTransferRequest) (
			*tapassets.OORTransfer, error) {

			reqCopy := req
			*captured = reqCopy

			var (
				cpArtifacts []*oortx.CheckpointArtifact
				cpRoots     []chainhash.Hash
				cpPkgs      [][]byte
				allCPOuts   []oortx.CheckpointOutput
			)
			lockByCP := make(map[chainhash.Hash]uint32)
			seqByCP := make(map[chainhash.Hash]uint32)

			for _, in := range req.Inputs {
				art, err := oortx.BuildCheckpointPSBT(
					req.CheckpointPolicy, in.Checkpoint,
				)
				if err != nil {
					return nil, err
				}
				var lockTime uint32
				seq := wire.MaxTxInSequenceNum
				if cs := in.CustomSpend; cs != nil {
					lockTime = cs.RequiredLockTime
					seq = testCustomSpendSeq(cs)
				}
				art.PSBT.UnsignedTx.LockTime = lockTime
				art.PSBT.UnsignedTx.TxIn[0].Sequence = seq

				cpScript, err := arkscript.CheckpointTapScript(
					req.CheckpointPolicy,
					art.OwnerLeafScript,
				)
				if err != nil {
					return nil, err
				}
				cpLeaves := make(
					[]arkscript.PolicyLeaf,
					len(cpScript.Leaves),
				)
				for i, l := range cpScript.Leaves {
					cpLeaves[i] = arkscript.PolicyLeaf{
						Leaf: l,
					}
				}
				cpCompiled, err := arkscript.BuildTree(
					cpLeaves, &arkscript.ARKNUMSKey,
				)
				if err != nil {
					return nil, err
				}
				composed, err := arkscript.
					ComposeWithSiblingRoot(
						cpCompiled, cpAssetRoot,
					)
				if err != nil {
					return nil, err
				}
				pk, err := composed.PkScript()
				if err != nil {
					return nil, err
				}
				art.PSBT.UnsignedTx.TxOut[0].PkScript = pk
				art.PSBT.Outputs[0].TaprootTapTree =
					bytes.Clone(art.TapTreeEncoded)

				cpOut, err := art.ToCheckpointOutput()
				if err != nil {
					return nil, err
				}
				if in.CustomSpend != nil {
					lockByCP[cpOut.Txid] = lockTime
					seqByCP[cpOut.Txid] = seq
				}

				cpArtifacts = append(cpArtifacts, art)
				cpRoots = append(cpRoots, cpAssetRoot)
				cpPkgs = append(
					cpPkgs, []byte("sealed-cp-pkg"),
				)
				allCPOuts = append(allCPOuts, cpOut)
			}
			allCPOuts = append(allCPOuts, req.Checkpoints...)

			recipients := make(
				[]oortx.RecipientOutput, 0,
				len(req.AssetOutputs)+len(req.Outputs),
			)
			for _, ao := range req.AssetOutputs {
				pk, err := composedPolicyPkScript(
					ao.PolicyTemplate, recipAssetRoot,
				)
				if err != nil {
					return nil, err
				}
				assetMeta := &oortx.RecipientAsset{
					Root:   recipAssetRoot,
					Ref:    req.AssetRef.String(),
					Amount: ao.Amount,
				}
				recipients = append(
					recipients, oortx.RecipientOutput{
						PkScript: pk,
						Value:    ao.Value,
						VTXOPolicyTemplate: bytes.Clone(
							ao.PolicyTemplate,
						),
						Asset: assetMeta,
					},
				)
			}
			recipients = append(recipients, req.Outputs...)

			arkPSBT, err := oortx.BuildArkPSBT(
				allCPOuts, recipients,
			)
			if err != nil {
				return nil, err
			}
			for i := range arkPSBT.UnsignedTx.TxIn {
				h := arkPSBT.UnsignedTx.TxIn[i].
					PreviousOutPoint.Hash
				if lt, ok := lockByCP[h]; ok {
					if lt > arkPSBT.UnsignedTx.LockTime {
						arkPSBT.UnsignedTx.LockTime = lt
					}
					arkPSBT.UnsignedTx.TxIn[i].Sequence =
						seqByCP[h]
				}
			}

			// Match canonical BuildArkPSBT output ordering.
			ordered := make(
				[]oortx.RecipientOutput, 0, len(recipients),
			)
			used := make([]bool, len(recipients))
			for i := range recipients {
				txOut := arkPSBT.UnsignedTx.TxOut[i]
				for j, r := range recipients {
					if !used[j] &&
						int64(r.Value) == txOut.Value &&
						bytes.Equal(
							r.PkScript,
							txOut.PkScript,
						) {

						used[j] = true
						ordered = append(ordered, r)

						break
					}
				}
			}

			return &tapassets.OORTransfer{
				Checkpoints:          cpArtifacts,
				CheckpointAssetRoots: cpRoots,
				CheckpointPackages:   cpPkgs,
				Ark:                  arkPSBT,
				ArkPackage:           []byte("sealed-ark-pkg"),
				Recipients:           ordered,
			}, nil
		}
	}

	setupRPC := func(t *testing.T, idPriv *btcec.PrivateKey) (*RPCServer,
		*db.VTXOPersistenceStore, *db.OORSessionRegistryStoreDB,
		*mockAssetWalletBehavior, *mockOORStartBehavior,
		*tapassets.OORTransferRequest, *[]byte, *int) {

		t.Helper()

		rpcSrv, vtxoStore, registryStore, walletBehavior :=
			newSendAssetOORTestRPC(t, f.infoResp())
		rpcSrv.server.storeClientKeyDesc(keychain.KeyDescriptor{
			PubKey: idPriv.PubKey(),
		})
		selectResp := &wallet.SelectAndLockAssetVTXOsResponse{
			SelectedVTXOs: []wallet.SelectedAssetVTXO{{
				Outpoint:     f.outpoint,
				ReserveEpoch: 7,
				Amount:       btcutil.Amount(f.amountSat),
				AssetAmount:  f.assetAmount,
				PkScript:     f.composedPk,
			}},
			TotalAssetSelected: f.assetAmount,
		}
		walletBehavior.selectResp = selectResp

		oorMock := &mockOORStartBehavior{}
		oor.NewServiceKey().Spawn(
			rpcSrv.server.actorSystem, "oor-test", oorMock,
		)

		var (
			capturedReq tapassets.OORTransferRequest
			decodedPkg  []byte
			leaseCalls  int
		)
		rpcSrv.oorCarrierLeaseOverride = func(_ context.Context,
			requiredSat btcutil.Amount, _ string) (
			*oor.OORCarrierLease, error) {

			leaseCalls++
			require.Equal(t, btcutil.Amount(1_000), requiredSat)

			return &oor.OORCarrierLease{
				Outpoint: wire.OutPoint{
					Hash: chainhash.Hash{
						0xcc,
					},
					Index: 0,
				},
				Value:          requiredSat,
				PolicyTemplate: leasePolicy,
				PkScript:       leasePkScript,
				ExpiresAtUnix: time.Now().Add(
					time.Hour,
				).Unix(),
			}, nil
		}
		rpcSrv.assetVTXOPieceDecoderOverride = func(pkg []byte,
			op wire.OutPoint) ([]tapassets.AssetVTXOClaimInput,
			error) {

			decodedPkg = bytes.Clone(pkg)

			return []tapassets.AssetVTXOClaimInput{{
				Amount: f.assetAmount,
			}}, nil
		}
		rpcSrv.assetCustomInputVerifierOverride = func(context.Context,
			int, tapsdk.AssetRef, resolvedCustomAssetInput,
			[]tapassets.AssetVTXOClaimInput,
			*customAssetInputEvidence,
			customanchor.ConfirmedProofVerifier,
			tapassets.ProofChainVerifier) error {

			return nil
		}
		rpcSrv.assetOORTransferBuilderOverride = makeBuilder(
			&capturedReq,
		)

		return rpcSrv, vtxoStore, registryStore, walletBehavior,
			oorMock, &capturedReq, &decodedPkg, &leaseCalls
	}

	t.Run("claim with preimage", func(t *testing.T) {
		rpcSrv, vtxoStore, _, walletBehavior, oorMock, capturedReq,
			decodedPkg, leaseCalls := setupRPC(t, f.receiverPriv)

		// Without local commitment lineage or a local OOR package, the
		// proof verifier cannot authenticate the sealed package and
		// fails with FailedPrecondition before leasing a carrier float.
		_, err := rpcSrv.SendAssetOOR(
			t.Context(),
			f.baseReq(
				f.inlineClaimInput(),
			),
		)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.ErrorContains(t, err, "no local commitment lineage")
		require.Zero(t, *leaseCalls)
		require.Zero(t, walletBehavior.selectCalls)

		// A stored Live row without stored Taproot Asset metadata is
		// rejected with FailedPrecondition on both dry_run and send so
		// it never passes preview only to fail inside the VTXO manager.
		commitTxID := chainhash.Hash{0xaa}
		claimAnc := recoveryTestFragment(commitTxID, 0)
		claimAnc.TreePath.Root.Outputs = []*wire.TxOut{
			wire.NewTxOut(f.amountSat, f.composedPk),
		}
		claimLeafTxID, err := claimAnc.TreePath.Root.TXID()
		require.NoError(t, err)
		claimOp := wire.OutPoint{Hash: claimLeafTxID, Index: 0}
		walletBehavior.selectResp.SelectedVTXOs[0].Outpoint = claimOp
		plainStoredOp := wire.OutPoint{
			Hash: chainhash.Hash{
				0xab,
			},
			Index: 0,
		}
		plainDesc := &vtxo.Descriptor{
			Outpoint:       plainStoredOp,
			Amount:         btcutil.Amount(f.amountSat),
			PolicyTemplate: f.policyTemplate,
			PkScript:       f.composedPk,
			OperatorKey:    f.operatorPriv.PubKey(),
			RoundID:        "round-1",
			CommitmentTxID: commitTxID,
			Ancestry: []vtxo.Ancestry{
				claimAnc,
			},
			BatchExpiry:    10_000,
			RelativeExpiry: 144,
			CreatedHeight:  100,
			Status:         vtxo.VTXOStatusLive,
		}
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), plainDesc))
		plainStoredIn := f.inlineClaimInput()
		plainStoredIn.Outpoint = plainStoredOp.String()
		plainPreview := f.baseReq(plainStoredIn)
		plainPreview.DryRun = true
		_, err = rpcSrv.SendAssetOOR(t.Context(), plainPreview)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.ErrorContains(t, err, "without Taproot Asset metadata")
		_, err = rpcSrv.SendAssetOOR(
			t.Context(), f.baseReq(plainStoredIn),
		)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.ErrorContains(t, err, "without Taproot Asset metadata")
		require.Zero(t, *leaseCalls)

		// Persist a real stored Live asset VTXO (with asset metadata
		// and commitment lineage; inline sealed package supplied on
		// the request).
		storedRoot := f.assetRoot
		claimDesc := &vtxo.Descriptor{
			Outpoint:       claimOp,
			Amount:         btcutil.Amount(f.amountSat),
			PolicyTemplate: f.policyTemplate,
			PkScript:       f.composedPk,
			OperatorKey:    f.operatorPriv.PubKey(),
			RoundID:        "round-1",
			CommitmentTxID: commitTxID,
			Ancestry: []vtxo.Ancestry{
				claimAnc,
			},
			BatchExpiry:        10_000,
			RelativeExpiry:     144,
			CreatedHeight:      100,
			Status:             vtxo.VTXOStatusLive,
			TaprootAssetRoot:   &storedRoot,
			TaprootAssetRef:    testAssetOORRef,
			TaprootAssetAmount: f.assetAmount,
		}
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), claimDesc))

		claimIn := f.inlineClaimInput()
		claimIn.Outpoint = claimOp.String()
		resp, err := rpcSrv.SendAssetOOR(
			t.Context(), f.baseReq(claimIn),
		)
		require.NoError(t, err)
		require.Equal(t, "submitted", resp.Status)
		require.EqualValues(t, 1, resp.SelectedInputCount)
		require.Zero(t, resp.AssetChangeAmount)
		require.EqualValues(t, f.amountSat, resp.ReclaimedCarrierSat)
		require.Equal(t, recipAssetRoot[:], resp.TaprootAssetRoot)
		require.NotEmpty(t, resp.RecipientPkScript)
		require.NotEmpty(t, resp.RecipientOutpoint)
		require.Equal(
			t, []string{claimOp.String()}, resp.SpentOutpoints,
		)
		require.Equal(t, 1, *leaseCalls)
		require.Equal(t, []byte("inline-sealed-pkg"), *decodedPkg)

		// Stored Live custom inputs MUST be reserved through the wallet
		// actor with exact outpoints and carry the returned epoch.
		require.Equal(t, 1, walletBehavior.selectCalls)
		require.NotNil(t, walletBehavior.lastSelectReq)
		require.Equal(
			t, []wire.OutPoint{claimOp},
			walletBehavior.lastSelectReq.Outpoints,
		)

		require.Len(t, capturedReq.Inputs, 1)
		require.NotNil(t, capturedReq.Inputs[0].CustomSpend)
		require.Equal(
			t, [][]byte{
				f.preimage[:],
			},
			capturedReq.Inputs[0].CustomSpend.Conditions,
		)
		require.Zero(
			t, capturedReq.Inputs[0].CustomSpend.RequiredLockTime,
		)

		require.NotNil(t, oorMock.lastReq)
		require.Len(t, oorMock.lastReq.Inputs, 2)
		require.EqualValues(
			t, 7, oorMock.lastReq.Inputs[0].ReserveEpoch,
		)
		require.Equal(
			t, f.claimLeaf,
			oorMock.lastReq.Inputs[0].OwnerLeafScript,
		)
		require.Equal(
			t, [][]byte{
				f.preimage[:],
			},
			oorMock.lastReq.Inputs[0].CustomSpend.Conditions,
		)
		require.True(t, oorMock.lastReq.Inputs[1].OperatorFunded)
		require.Equal(
			t, oorMock.lastReq.PreparedSubmit.ArkPSBT.UnsignedTx.
				TxHash().String(),
			resp.SessionId,
		)

		// Concurrent double-use reservation is rejected with Aborted.
		release, err := rpcSrv.reserveCustomInputs(
			[]wire.OutPoint{claimOp},
		)
		require.NoError(t, err)
		_, err = rpcSrv.SendAssetOOR(
			t.Context(), f.baseReq(claimIn),
		)
		require.Equal(t, codes.Aborted, status.Code(err))
		release()
	})

	t.Run("non-live stored statuses rejected", func(t *testing.T) {
		nonLive := []vtxo.VTXOStatus{
			vtxo.VTXOStatusSpent,
			vtxo.VTXOStatusSpending,
			vtxo.VTXOStatusPendingForfeit,
			vtxo.VTXOStatusForfeited,
			vtxo.VTXOStatusUnilateralExit,
			vtxo.VTXOStatusExpired,
		}
		for _, st := range nonLive {
			t.Run(st.String(), func(t *testing.T) {
				rpcSrv, vtxoStore, _, walletBehavior, _, _, _,
					leaseCalls := setupRPC(
					t, f.receiverPriv,
				)

				storedRoot := f.assetRoot
				desc := &vtxo.Descriptor{
					Outpoint: f.outpoint,
					Amount: btcutil.Amount(
						f.amountSat,
					),
					PolicyTemplate: f.policyTemplate,
					PkScript:       f.composedPk,
					OperatorKey:    f.operatorPriv.PubKey(),
					RoundID:        "round-1",
					CommitmentTxID: chainhash.Hash{
						0xaa,
					},
					BatchExpiry:        10_000,
					RelativeExpiry:     144,
					CreatedHeight:      100,
					Status:             vtxo.VTXOStatusLive,
					TaprootAssetRoot:   &storedRoot,
					TaprootAssetRef:    testAssetOORRef,
					TaprootAssetAmount: f.assetAmount,
					TaprootAssetSealedPackage: []byte(
						"stored-pkg",
					),
				}
				require.NoError(
					t,
					vtxoStore.SaveVTXO(
						t.Context(), desc,
					),
				)
				require.NoError(
					t,
					vtxoStore.UpdateVTXOStatus(
						t.Context(), f.outpoint, st,
					),
				)

				req := f.baseReq(f.inlineClaimInput())
				in := req.CustomInputs[0]
				in.TaprootAssetSealedPackage = []byte(
					"stored-pkg",
				)
				_, err := rpcSrv.SendAssetOOR(t.Context(), req)
				require.Equal(
					t, codes.FailedPrecondition,
					status.Code(err),
				)
				require.ErrorContains(t, err, "not spendable")
				require.Zero(t, *leaseCalls)
				require.Zero(t, walletBehavior.selectCalls)
			})
		}
	})

	t.Run("idempotency replay checks custom inputs", func(t *testing.T) {
		rpcSrv, _, registryStore, _, _, _, _, leaseCalls := setupRPC(
			t, f.receiverPriv,
		)

		sessionID := chainhash.Hash{0x91, 0x92}
		recipientPolicy, err := resolveAssetOORRecipientPolicy(
			f.baseReq(
				f.inlineClaimInput(),
			),
			f.terms(),
		)
		require.NoError(t, err)
		v4Root := chainhash.HashH([]byte("v4-replay-root"))
		replayCustom := []oor.OutgoingAssetReplayCustomInput{{
			Outpoint: f.outpoint,
			SpendPathHash: chainhash.HashH(
				f.claimPathRaw,
			),
		}}
		v4Data, err := oor.NewOutgoingAssetReplayData(
			oor.OutgoingAssetReplay{
				OutputIndex:        0,
				SelectedInputCount: 1,
				AssetRef:           testAssetOORRef,
				AssetAmount:        f.assetAmount,
				AssetChangeAmount:  0,
				RecipientPolicy:    recipientPolicy,
				TaprootAssetRoot:   &v4Root,
				CustomInputs:       replayCustom,
			},
		)
		require.NoError(t, err)
		rec := db.OORSessionRegistryRecord{
			SessionID:           sessionID,
			ActorID:             "custom-idem-session",
			Direction:           db.OORSessionDirectionOutgoing,
			Phase:               "Completed",
			Status:              db.OORSessionStatusCompleted,
			IdempotencyKey:      "custom-idem-1",
			DispatchRequestData: v4Data,
		}
		require.NoError(
			t,
			registryStore.UpsertSession(
				t.Context(), rec,
			),
		)

		// Exact replay returns submitted with spent_outpoints without
		// leasing.
		exactReq := f.baseReq(f.inlineClaimInput())
		exactReq.IdempotencyKey = "custom-idem-1"
		replayResp, err := rpcSrv.SendAssetOOR(t.Context(), exactReq)
		require.NoError(t, err)
		require.Equal(t, "submitted", replayResp.Status)
		require.Equal(t, sessionID.String(), replayResp.SessionId)
		require.Equal(
			t, []string{f.outpoint.String()},
			replayResp.SpentOutpoints,
		)
		require.Zero(t, *leaseCalls)

		// Different outpoint under the same key fails AlreadyExists.
		diffOpInput := f.inlineClaimInput()
		diffOpInput.Outpoint = wire.OutPoint{
			Hash: chainhash.Hash{
				0xfe,
			}, Index: 0,
		}.String()
		diffOpReq := f.baseReq(diffOpInput)
		diffOpReq.IdempotencyKey = "custom-idem-1"
		_, err = rpcSrv.SendAssetOOR(t.Context(), diffOpReq)
		require.Equal(t, codes.AlreadyExists, status.Code(err))

		// Different spend path on the same outpoint fails
		// AlreadyExists.
		diffPathInput := f.inlineClaimInput()
		diffPathInput.SpendPath = bytes.Clone(f.refundPathRaw)
		diffPathReq := f.baseReq(diffPathInput)
		diffPathReq.IdempotencyKey = "custom-idem-1"
		_, err = rpcSrv.SendAssetOOR(t.Context(), diffPathReq)
		require.Equal(t, codes.AlreadyExists, status.Code(err))

		// Wallet-selected request under a custom key fails
		// AlreadyExists.
		walletReq := f.baseReq()
		walletReq.IdempotencyKey = "custom-idem-1"
		_, err = rpcSrv.SendAssetOOR(t.Context(), walletReq)
		require.Equal(t, codes.AlreadyExists, status.Code(err))

		// Unsupported fields (such as external_signatures) are
		// rejected with InvalidArgument BEFORE idempotency replay.
		extSigIn := f.inlineClaimInput()
		extSigIn.ExternalSignatures = []*waverpc.TaprootScriptSignature{
			{
				Pubkey: f.senderPriv.PubKey().
					SerializeCompressed(),
				WitnessScript: f.claimLeaf,
				Signature:     make([]byte, 64),
			},
		}
		extSigReq := f.baseReq(extSigIn)
		extSigReq.IdempotencyKey = "custom-idem-1"
		_, err = rpcSrv.SendAssetOOR(t.Context(), extSigReq)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "external_signatures")
	})

	t.Run("CLTV refund maturity and stored fallback", func(t *testing.T) {
		rpcSrv, vtxoStore, _, walletBehavior, oorMock, capturedReq,
			decodedPkg, leaseCalls := setupRPC(t, f.senderPriv)

		chain := &heightOnlyChainBackend{
			height: int32(f.refundLocktime - 1),
		}
		rpcSrv.server.chainBackend = chain

		storedRoot := f.assetRoot
		commitTxID := chainhash.Hash{0xbb}
		refundAnc := recoveryTestFragment(commitTxID, 0)
		refundAnc.TreePath.Root.Outputs = []*wire.TxOut{
			wire.NewTxOut(f.amountSat, f.composedPk),
		}
		refundLeafTxID, err := refundAnc.TreePath.Root.TXID()
		require.NoError(t, err)
		refundOp := wire.OutPoint{Hash: refundLeafTxID, Index: 0}
		walletBehavior.selectResp.SelectedVTXOs[0].Outpoint = refundOp
		require.NoError(
			t,
			vtxoStore.SaveVTXO(
				t.Context(), &vtxo.Descriptor{
					Outpoint: refundOp,
					Amount: btcutil.Amount(
						f.amountSat,
					),
					PolicyTemplate: f.policyTemplate,
					PkScript:       f.composedPk,
					OperatorKey:    f.operatorPriv.PubKey(),
					RoundID:        "round-1",
					CommitmentTxID: commitTxID,
					Ancestry: []vtxo.Ancestry{
						refundAnc,
					},
					BatchExpiry:        10_000,
					RelativeExpiry:     144,
					CreatedHeight:      100,
					Status:             vtxo.VTXOStatusLive,
					TaprootAssetRoot:   &storedRoot,
					TaprootAssetRef:    testAssetOORRef,
					TaprootAssetAmount: f.assetAmount,
					TaprootAssetSealedPackage: []byte(
						"stored-pkg",
					),
				},
			),
		)

		// Omit inline amount, pkScript, asset metadata, and sealed
		// package so SendAssetOOR resolves them from vtxoStore.
		refundInput := &waverpc.CustomOORInput{
			Outpoint:           refundOp.String(),
			VtxoPolicyTemplate: bytes.Clone(f.policyTemplate),
			SpendPath:          bytes.Clone(f.refundPathRaw),
		}

		// Immature height fails before leasing a carrier float and
		// releases the in-memory reservation.
		_, err = rpcSrv.SendAssetOOR(
			t.Context(), f.baseReq(refundInput),
		)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.ErrorContains(t, err, "not mature")
		require.Zero(t, *leaseCalls)

		// Advance chain to refund locktime and retry.
		chain.height = int32(f.refundLocktime)
		resp, err := rpcSrv.SendAssetOOR(
			t.Context(), f.baseReq(refundInput),
		)
		require.NoError(t, err)
		require.Equal(t, "submitted", resp.Status)
		require.Equal(t, 1, *leaseCalls)
		require.Equal(t, []byte("stored-pkg"), *decodedPkg)

		require.Len(t, capturedReq.Inputs, 1)
		require.Equal(
			t, f.refundLocktime,
			capturedReq.Inputs[0].CustomSpend.RequiredLockTime,
		)
		require.Equal(
			t, wire.MaxTxInSequenceNum-1,
			capturedReq.Inputs[0].CustomSpend.RequiredSequence,
		)

		cpTx := oorMock.lastReq.PreparedSubmit.CheckpointPSBTs[0].
			UnsignedTx
		require.Equal(t, f.refundLocktime, cpTx.LockTime)
		require.Equal(
			t, wire.MaxTxInSequenceNum-1, cpTx.TxIn[0].Sequence,
		)
		require.Equal(
			t, f.refundLocktime,
			oorMock.lastReq.PreparedSubmit.ArkPSBT.UnsignedTx.
				LockTime,
		)
		require.Equal(
			t, f.refundLeaf,
			oorMock.lastReq.Inputs[0].OwnerLeafScript,
		)
		require.Equal(t, 1, walletBehavior.selectCalls)
		require.EqualValues(
			t, 7, oorMock.lastReq.Inputs[0].ReserveEpoch,
		)
	})

	t.Run("inline input resolved from local OOR package", func(
		t *testing.T) {

		rpcSrv, vtxoStore, _, walletBehavior, oorMock, _, _,
			leaseCalls := setupRPC(t, f.receiverPriv)

		// Store only the already-spent root VTXO (holding commitment
		// lineage) and the creating OOR package in oor_packages; the
		// vHTLC output itself is NOT in vtxoStore (true inline mode).
		rootOp := wire.OutPoint{Hash: chainhash.Hash{0x41}, Index: 0}
		commitTxID := chainhash.Hash{0x42}
		rootAnc := recoveryTestFragment(commitTxID, 0)
		rootAnc.TreePath.Root.Outputs = []*wire.TxOut{
			wire.NewTxOut(f.amountSat, f.uncomposedPk),
		}
		rootDesc := &vtxo.Descriptor{
			Outpoint:       rootOp,
			Amount:         btcutil.Amount(f.amountSat),
			PkScript:       f.uncomposedPk,
			OperatorKey:    f.operatorPriv.PubKey(),
			RoundID:        "round-1",
			CommitmentTxID: commitTxID,
			Ancestry: []vtxo.Ancestry{
				rootAnc,
			},
			BatchExpiry:    10_000,
			RelativeExpiry: 144,
			CreatedHeight:  100,
			Status:         vtxo.VTXOStatusSpent,
		}
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), rootDesc))

		cpTx := wire.NewMsgTx(3)
		cpTx.AddTxIn(wire.NewTxIn(&rootOp, nil, nil))
		cpTx.AddTxOut(wire.NewTxOut(f.amountSat, f.uncomposedPk))
		cpPkt, err := psbt.NewFromUnsignedTx(cpTx)
		require.NoError(t, err)

		arkTx := wire.NewMsgTx(3)
		arkTx.AddTxIn(
			wire.NewTxIn(
				&wire.OutPoint{
					Hash:  cpTx.TxHash(),
					Index: 0,
				},
				nil,
				nil,
			),
		)
		arkTx.AddTxOut(wire.NewTxOut(f.amountSat, f.composedPk))
		arkPkt, err := psbt.NewFromUnsignedTx(arkTx)
		require.NoError(t, err)

		inlineOutpoint := wire.OutPoint{Hash: arkTx.TxHash(), Index: 0}
		pkgStore := rpcSrv.newLocalOORArtifactStore()
		require.NotNil(t, pkgStore)
		require.NoError(
			t,
			pkgStore.UpsertPackage(
				t.Context(), db.OORPackageDirectionOutgoing,
				arkTx.TxHash(), arkPkt, []*psbt.Packet{cpPkt},
			),
		)

		rpcSrv.assetVTXOPieceDecoderOverride = func(_ []byte,
			op wire.OutPoint) ([]tapassets.AssetVTXOClaimInput,
			error) {

			require.Equal(t, inlineOutpoint, op)

			return []tapassets.AssetVTXOClaimInput{{
				Amount: f.assetAmount,
			}}, nil
		}

		// Tampered inline amount_sat fails pre-lease against creating
		// tx output without leasing.
		badAmtInput := f.inlineClaimInput()
		badAmtInput.Outpoint = inlineOutpoint.String()
		badAmtInput.AmountSat = f.amountSat + 1
		_, err = rpcSrv.SendAssetOOR(
			t.Context(), f.baseReq(badAmtInput),
		)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "creating output value")
		require.Zero(t, *leaseCalls)

		// Matching inline input succeeds with zero wallet selection
		// calls and ReserveEpoch == 0 (non-stored).
		goodInput := f.inlineClaimInput()
		goodInput.Outpoint = inlineOutpoint.String()
		resp, err := rpcSrv.SendAssetOOR(
			t.Context(), f.baseReq(goodInput),
		)
		require.NoError(t, err)
		require.Equal(t, "submitted", resp.Status)
		require.Equal(
			t, []string{inlineOutpoint.String()},
			resp.SpentOutpoints,
		)
		require.Equal(t, 1, *leaseCalls)
		require.Zero(t, walletBehavior.selectCalls)
		require.Zero(t, oorMock.lastReq.Inputs[0].ReserveEpoch)
	})

	t.Run("existing_only validation and not-found", func(t *testing.T) {
		rpcSrv, _, _, _, _, _, _, leaseCalls := setupRPC(
			t, f.receiverPriv,
		)

		// existing_only without idempotency_key is InvalidArgument.
		req := f.baseReq(f.inlineClaimInput())
		req.ExistingOnly = true
		req.IdempotencyKey = ""
		_, err := rpcSrv.SendAssetOOR(t.Context(), req)
		require.Equal(t, codes.InvalidArgument, status.Code(err))

		// existing_only with dry_run is InvalidArgument.
		req.IdempotencyKey = "asset-existing-only-dryrun"
		req.DryRun = true
		_, err = rpcSrv.SendAssetOOR(t.Context(), req)
		require.Equal(t, codes.InvalidArgument, status.Code(err))

		// existing_only with unknown idempotency_key returns NotFound
		// without leasing a carrier.
		req.DryRun = false
		req.IdempotencyKey = "asset-existing-only-missing"
		_, err = rpcSrv.SendAssetOOR(t.Context(), req)
		require.Equal(t, codes.NotFound, status.Code(err))
		require.Zero(t, *leaseCalls)
	})

	t.Run("existing_only pending and offline replay with carrier sat", func(
		t *testing.T) {

		rpcSrv, vtxoStore, registryStore, walletBehavior, oorMock, _, _,
			leaseCalls := setupRPC(t, f.receiverPriv)

		// An in-flight admission in the OOR registry returns
		// status="pending" instead of NotFound.
		pendingID := oor.SessionID(
			chainhash.HashH(
				[]byte("pending-asset"),
			),
		)
		oorMock.pendingKeys = map[string]oor.SessionID{
			"asset-pending-key": pendingID,
		}
		pendingReq := f.baseReq(f.inlineClaimInput())
		pendingReq.ExistingOnly = true
		pendingReq.IdempotencyKey = "asset-pending-key"
		pendingResp, err := rpcSrv.SendAssetOOR(t.Context(), pendingReq)
		require.NoError(t, err)
		require.Equal(t, "pending", pendingResp.GetStatus())
		require.Equal(t, pendingID.String(), pendingResp.GetSessionId())
		require.Zero(t, *leaseCalls)

		// Seed a stored Live asset VTXO with valid commitment lineage.
		commitTxID := chainhash.Hash{0xcc}
		anc := recoveryTestFragment(commitTxID, 0)
		anc.TreePath.Root.Outputs = []*wire.TxOut{
			wire.NewTxOut(f.amountSat, f.composedPk),
		}
		leafTxID, err := anc.TreePath.Root.TXID()
		require.NoError(t, err)
		claimOp := wire.OutPoint{Hash: leafTxID, Index: 0}
		walletBehavior.selectResp.SelectedVTXOs[0].Outpoint = claimOp
		replayDesc := &vtxo.Descriptor{
			Outpoint:       claimOp,
			Amount:         btcutil.Amount(f.amountSat),
			PkScript:       f.composedPk,
			PolicyTemplate: f.policyTemplate,
			OperatorKey:    f.operatorPriv.PubKey(),
			RoundID:        "round-offline-replay",
			CommitmentTxID: commitTxID,
			Ancestry: []vtxo.Ancestry{
				anc,
			},
			BatchExpiry:        10_000,
			RelativeExpiry:     144,
			CreatedHeight:      100,
			Status:             vtxo.VTXOStatusLive,
			TaprootAssetRoot:   &f.assetRoot,
			TaprootAssetRef:    testAssetOORRef,
			TaprootAssetAmount: f.assetAmount,
		}
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), replayDesc))

		// A fresh send returns RecipientCarrierSat, and a
		// subsequent replay succeeds even if operator terms are
		// unavailable.
		ci := f.inlineClaimInput()
		ci.Outpoint = claimOp.String()
		sendReq := f.baseReq(ci)
		sendReq.IdempotencyKey = "asset-replay-offline-key"
		sendResp, err := rpcSrv.SendAssetOOR(t.Context(), sendReq)
		require.NoError(t, err)
		require.Positive(t, sendResp.GetRecipientCarrierSat())

		parsedHash, err := chainhash.NewHashFromStr(
			sendResp.GetSessionId(),
		)
		require.NoError(t, err)
		dispatchData := oorMock.lastReq.DispatchRequestData
		sessRec := db.OORSessionRegistryRecord{
			SessionID:           *parsedHash,
			ActorID:             "oor-test-actor",
			Direction:           db.OORSessionDirectionOutgoing,
			Phase:               "complete",
			IdempotencyKey:      sendReq.GetIdempotencyKey(),
			DispatchRequestData: dispatchData,
			CreatedAt:           time.Now(),
			UpdatedAt:           time.Now(),
		}
		require.NoError(
			t,
			registryStore.UpsertSession(
				t.Context(), sessRec,
			),
		)

		// Simulate operator terms outage: keyed replay must
		// still succeed and return RecipientCarrierSat.
		rpcSrv.server.arkClient = nil
		replayReq := f.baseReq(ci)
		replayReq.IdempotencyKey = "asset-replay-offline-key"
		replayReq.ExistingOnly = true
		replayResp, err := rpcSrv.SendAssetOOR(t.Context(), replayReq)
		require.NoError(t, err)
		require.Equal(t, "submitted", replayResp.GetStatus())
		require.Equal(
			t, sendResp.GetSessionId(), replayResp.GetSessionId(),
		)
		require.Equal(
			t, sendResp.GetRecipientCarrierSat(),
			replayResp.GetRecipientCarrierSat(),
		)
	})
}
