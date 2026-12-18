package waved

import (
	"context"
	"errors"
	"net/url"
	"os"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/tapassets"
	"github.com/lightninglabs/wavelength/unroll"
	"github.com/lightninglabs/wavelength/vhtlcrecovery"
	"github.com/lightninglabs/wavelength/vhtlcrecovery/unrollpolicy"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestNewAssetBoardingAddress checks that NewBoardingAddress validates
// admission and courier configuration, passes ARKNUMSKey and the boarding
// policy sibling to NewAddr, and reuses the stored address across calls.
func TestNewAssetBoardingAddress(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)

	// Invalid asset ref is rejected.
	_, err := f.service.NewBoardingAddress(ctx, "not-an-asset")
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Unadmitted asset is rejected.
	otherRef := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0x99}).String()
	_, err = f.service.NewBoardingAddress(ctx, otherRef)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// Missing courier is rejected.
	origCourier := f.service.courierAddr
	f.service.courierAddr = func() (*url.URL, error) { return nil, nil }
	_, err = f.service.NewBoardingAddress(ctx, f.assetRef)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	f.service.courierAddr = origCourier

	// Creating the boarding address passes ARKNUMSKey and the 2-leaf
	// boarding sibling to the backend and persists the record.
	addr1, err := f.service.NewBoardingAddress(ctx, f.assetRef)
	require.NoError(t, err)
	require.Equal(t, testBoardingAddr, addr1.Address)
	require.Equal(t, f.assetRef, addr1.AssetRef)
	require.Equal(t, testCourierAddr, addr1.ProofCourierAddr)
	require.EqualValues(t, 144, addr1.ExitDelay)
	require.Len(t, f.backend.newAddrReqs, 1)
	require.NotNil(t, f.backend.newAddrReqs[0].InternalKey)
	require.Equal(
		t, arkscript.ARKNUMSKey.SerializeCompressed(),
		f.backend.newAddrReqs[0].InternalKey.RawKeyBytes[:],
	)
	require.NotEmpty(t, f.backend.newAddrReqs[0].TapscriptSibling)

	// Calling again for the same asset & terms reuses the address without
	// calling NewAddr a second time.
	addr2, err := f.service.NewBoardingAddress(ctx, f.assetRef)
	require.NoError(t, err)
	require.Equal(t, addr1, addr2)
	require.Len(t, f.backend.newAddrReqs, 1)

	listed, err := f.service.ListBoardingAddresses(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, addr1, listed[0])
}

// TestLoadBoardingAddressesPropagatesStoreError verifies that a transient
// journal read error is returned rather than treated as an empty list (which
// would overwrite stored boarding addresses on the next create).
func TestLoadBoardingAddressesPropagatesStoreError(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("sqlite busy")
	_, err := loadBoardingAddressesFromStore(
		t.Context(), failingAssetStore{
			loadErr: wantErr,
		},
	)
	require.ErrorIs(t, err, wantErr)
}

// TestValidateExternalV2Destination checks courier validation (scheme,
// host:port) and own-boarding-address rejection.
func TestValidateExternalV2Destination(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)
	ref, err := tapsdk.ParseAssetRef(f.assetRef)
	require.NoError(t, err)

	// Rejects missing courier.
	noCourier := "taprt1qnocourier"
	f.backend.decoded[noCourier] = &tapsdk.Address{
		Encoded:        noCourier,
		AssetRef:       ref,
		AddressVersion: tapsdk.AddressVersionV2,
	}
	err = validateExternalV2Destination(
		ctx, f.backend, noCourier, f.assetRef, 600,
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "proof courier")

	// Rejects non-authmailbox courier scheme.
	badScheme := "taprt1quniverserpc"
	f.backend.decoded[badScheme] = &tapsdk.Address{
		Encoded:          badScheme,
		AssetRef:         ref,
		ProofCourierAddr: "universerpc://tapd:10029",
		AddressVersion:   tapsdk.AddressVersionV2,
	}
	err = validateExternalV2Destination(
		ctx, f.backend, badScheme, f.assetRef, 600,
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, assetCourierScheme)

	// Rejects courier missing an explicit numeric port.
	noPort := "taprt1qnoport"
	f.backend.decoded[noPort] = &tapsdk.Address{
		Encoded:          noPort,
		AssetRef:         ref,
		ProofCourierAddr: "authmailbox+universerpc://tapd",
		AddressVersion:   tapsdk.AddressVersionV2,
	}
	err = validateExternalV2Destination(
		ctx, f.backend, noPort, f.assetRef, 600,
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "host:port")

	// Rejects claiming back into one of our own boarding addresses.
	err = validateExternalV2Destination(
		ctx, f.backend, testExternalV2Dest, f.assetRef, 600,
		testExternalV2Dest,
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "own boarding")

	// Valid external V2 address with authmailbox+universerpc courier
	// passes.
	require.NoError(
		t, validateExternalV2Destination(
			ctx, f.backend, testExternalV2Dest, f.assetRef, 600,
			testBoardingAddr,
		),
	)
}

// TestValidateDefaultAssetExitAddresses checks startup validation of
// assets.defaultexitaddress entries.
func TestValidateDefaultAssetExitAddresses(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)
	ref, err := tapsdk.ParseAssetRef(f.assetRef)
	require.NoError(t, err)

	makeServer := func(addrs ...string) *Server {
		return &Server{
			cfg: &Config{
				Assets: &AssetsConfig{
					Enabled:              true,
					DefaultExitAddresses: addrs,
				},
			},
			assetClient: &fakeV2AddrDecoder{
				backend: f.backend,
			},
			assetJournal: f.journal,
		}
	}

	validDefault := "taprt1qvaliddefaultv2"
	f.backend.decoded[validDefault] = &tapsdk.Address{
		Encoded:          validDefault,
		AssetRef:         ref,
		Amount:           0,
		ProofCourierAddr: testCourierAddr,
		AddressVersion:   tapsdk.AddressVersionV2,
	}
	require.NoError(
		t,
		makeServer(validDefault).validateDefaultAssetExitAddresses(ctx),
	)

	// Rejects non-zero fixed amount default address.
	fixedAmt := "taprt1qfixedamtdefault"
	f.backend.decoded[fixedAmt] = &tapsdk.Address{
		Encoded:          fixedAmt,
		AssetRef:         ref,
		Amount:           500,
		ProofCourierAddr: testCourierAddr,
		AddressVersion:   tapsdk.AddressVersionV2,
	}
	require.ErrorContains(
		t, makeServer(fixedAmt).validateDefaultAssetExitAddresses(ctx),
		"amount=0",
	)

	// Rejects missing-port courier on default address.
	noPort := "taprt1qdefaultnoport"
	f.backend.decoded[noPort] = &tapsdk.Address{
		Encoded:          noPort,
		AssetRef:         ref,
		Amount:           0,
		ProofCourierAddr: "authmailbox+universerpc://tapd",
		AddressVersion:   tapsdk.AddressVersionV2,
	}
	require.ErrorContains(
		t, makeServer(noPort).validateDefaultAssetExitAddresses(ctx),
		"host:port",
	)

	// Rejects duplicate default addresses for the same asset.
	dupDefault := "taprt1qdupdefaultv2"
	f.backend.decoded[dupDefault] = f.backend.decoded[validDefault]
	require.ErrorContains(
		t, makeServer(
			validDefault, dupDefault,
		).validateDefaultAssetExitAddresses(ctx),
		"duplicate",
	)
}

// TestAssetVTXOUnrollDestinationLifecycle covers default exit address
// resolution, waiting-for-destination status, attaching a destination to an
// already-exiting VTXO, and journal-gated destination locking through the
// production groupTrustingClaimer wrapper.
func TestAssetVTXOUnrollDestinationLifecycle(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)
	ref, err := tapsdk.ParseAssetRef(f.assetRef)
	require.NoError(t, err)

	vtxoStore, _, _, _, _ := newSendOORTestStores(t)
	assetOp := wire.OutPoint{Hash: chainhash.Hash{0xaa}, Index: 0}
	root := f.leafHash
	assetDesc := &vtxo.Descriptor{
		Outpoint:       assetOp,
		Amount:         btcutil.Amount(330),
		PolicyTemplate: f.template,
		PkScript:       f.pkScript,
		ClientKey:      f.ownerKey,
		OperatorKey:    f.operatorKey,
		RoundID:        "round-1",
		CommitmentTxID: chainhash.Hash{
			0x99,
		},
		BatchExpiry:               10_000,
		RelativeExpiry:            144,
		CreatedHeight:             100,
		Status:                    vtxo.VTXOStatusLive,
		TaprootAssetRoot:          &root,
		TaprootAssetRef:           f.assetRef,
		TaprootAssetAmount:        600,
		TaprootAssetSealedPackage: []byte("sealed-pkg"),
	}
	require.NoError(t, vtxoStore.SaveVTXO(ctx, assetDesc))

	innerClaimer := &fakeAssetClaimer{}
	rpcServer := &RPCServer{
		server: &Server{
			cfg: &Config{
				Assets: &AssetsConfig{
					Enabled: true,
				},
			},
			vtxoStore: vtxoStore,
			assetClient: &fakeV2AddrDecoder{
				backend: f.backend,
			},
			assetJournal: f.journal,
			assetClaimer: &groupTrustingClaimer{
				claimer: innerClaimer,
			},
		},
	}

	// Without explicit destination or default exit address, unroll refuses.
	_, err = rpcServer.validateAssetVTXOUnrollDestination(
		ctx, assetOp, assetDesc, "",
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Standard exit without a destination parks with
	// ErrAssetDestinationRequired before performing any block lookups.
	resolveDefault := rpcServer.server.resolveDefaultAssetExitAddress
	claimer := &assetVTXOClaimer{
		destStore:       f.journal,
		defaultExitAddr: resolveDefault,
	}
	_, err = claimer.claimRequest(ctx, unroll.AssetClaimRequest{
		VTXO: assetDesc,
	})
	require.ErrorIs(t, err, unroll.ErrAssetDestinationRequired)
	require.NotErrorIs(t, err, unroll.ErrAssetClaimPermanent)

	// Arming a vHTLC recovery on an asset VTXO without a destination fails
	// up front.
	err = rpcServer.requireAssetVHTLCExitDestination(
		ctx, assetDesc.Outpoint, assetDesc.TaprootAssetRef,
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	detail := unrollPhaseDetail(
		waverpc.UnrollJobStatus_UNROLL_JOB_STATUS_SWEEPING,
		&unroll.ExitProgress{
			AwaitingAssetDestination: true,
		},
	)
	require.Contains(t, detail, "waiting for Taproot Assets V2 exit")

	// Configuring a reusable (amount=0) default exit address resolves it
	// automatically for validation, vHTLC arming, and claimer fallback.
	defaultDest := "taprt1qdefaultreusablev2dest"
	f.backend.decoded[defaultDest] = &tapsdk.Address{
		Encoded:          defaultDest,
		AssetRef:         ref,
		Amount:           0,
		ProofCourierAddr: testCourierAddr,
		AddressVersion:   tapsdk.AddressVersionV2,
	}
	rpcServer.server.cfg.Assets.DefaultExitAddresses = []string{defaultDest}
	require.NoError(
		t, rpcServer.requireAssetVHTLCExitDestination(
			ctx, assetDesc.Outpoint, assetDesc.TaprootAssetRef,
		),
	)
	resolved, err := rpcServer.validateAssetVTXOUnrollDestination(
		ctx, assetOp, assetDesc, "",
	)
	require.NoError(t, err)
	require.Equal(t, defaultDest, resolved)
	claimerDest, err := claimer.resolveDestinationAddress(
		ctx, assetOp, f.assetRef,
	)
	require.NoError(t, err)
	require.Equal(t, defaultDest, claimerDest)

	// Per-VTXO destination overrides the default and can still be changed
	// before a claim is journaled.
	require.NoError(
		t, rpcServer.persistAssetVTXOUnrollDestination(
			ctx, assetOp, testExternalV2Dest,
		),
	)
	otherValidDest := "taprt1qothervalidv2dest"
	baseDecoded := f.backend.decoded[testExternalV2Dest]
	f.backend.decoded[otherValidDest] = baseDecoded
	require.NoError(
		t, rpcServer.persistAssetVTXOUnrollDestination(
			ctx, assetOp, otherValidDest,
		),
	)
	claimerDest, err = claimer.resolveDestinationAddress(
		ctx, assetOp, f.assetRef,
	)
	require.NoError(t, err)
	require.Equal(t, otherValidDest, claimerDest)

	// Once the claimer journals a claim transaction, changing to a
	// different destination is refused with AlreadyExists through
	// groupTrustingClaimer.HasJournal.
	innerClaimer.journaled = true
	_, err = rpcServer.validateAssetVTXOUnrollDestination(
		ctx, assetOp, assetDesc, testExternalV2Dest,
	)
	require.Equal(t, codes.AlreadyExists, status.Code(err))

	// Re-submitting the same destination remains idempotent.
	resolved, err = rpcServer.validateAssetVTXOUnrollDestination(
		ctx, assetOp, assetDesc, otherValidDest,
	)
	require.NoError(t, err)
	require.Equal(t, otherValidDest, resolved)
}

// TestAssetVTXOClaimerPinsDefaultDestination checks that the default exit
// address a claim falls back to is pinned to the VTXO. The claim journal binds
// the first attempt's destination, so a config change must not reach a later
// attempt, and an Unroll naming another address must be refused once the
// claim is journaled.
func TestAssetVTXOClaimerPinsDefaultDestination(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)
	op := wire.OutPoint{Hash: chainhash.Hash{0xab}, Index: 1}

	defaultAddr := "taprt1qfirstdefault"
	claimer := &assetVTXOClaimer{
		destStore: f.journal,
		defaultExitAddr: func(context.Context, string) (string, error) {
			return defaultAddr, nil
		},
	}

	dest, err := claimer.resolveDestinationAddress(ctx, op, f.assetRef)
	require.NoError(t, err)
	require.Equal(t, "taprt1qfirstdefault", dest)

	// The operator changes the configured default. The next attempt of
	// the same claim still resolves the pinned address.
	defaultAddr = "taprt1qseconddefault"
	dest, err = claimer.resolveDestinationAddress(ctx, op, f.assetRef)
	require.NoError(t, err)
	require.Equal(t, "taprt1qfirstdefault", dest)

	// Once the claim is journaled, an Unroll naming another address is
	// refused against the pinned destination.
	rpcServer := &RPCServer{server: &Server{
		assetJournal: f.journal,
		assetClaimer: &groupTrustingClaimer{
			claimer: &fakeAssetClaimer{
				journaled: true,
			},
		},
	}}
	err = rpcServer.persistAssetVTXOUnrollDestination(
		ctx, op, testExternalV2Dest,
	)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	require.NoError(
		t, rpcServer.persistAssetVTXOUnrollDestination(
			ctx, op, "taprt1qfirstdefault",
		),
	)
}

// TestAssetVTXOClaimerVHTLCFailsPermanentlyWithoutDestination verifies that a
// non-standard racing vHTLC recovery exit without a destination fails
// permanently instead of parking while the counterparty's refund matures.
func TestAssetVTXOClaimerVHTLCFailsPermanentlyWithoutDestination(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	claimJob, preimage, claimScript, _ := newTestAssetVHTLCRecoveryJob(
		t, vhtlcrecovery.ActionClaim,
	)
	resolver := unrollpolicy.ExitSpendPolicyResolver{
		Jobs: &staticRecoveryJobLoader{
			jobs: map[string]*vhtlcrecovery.RecoveryJob{
				claimJob.ID: &claimJob,
			},
		},
		Preimage: staticPreimageResolver{
			preimage: preimage,
		},
	}
	claimDesc := &vtxo.Descriptor{
		Outpoint:                  claimJob.VTXOOutpoint,
		Amount:                    1_000,
		PkScript:                  claimScript,
		TaprootAssetRoot:          claimJob.TaprootAssetRoot,
		TaprootAssetRef:           claimJob.TaprootAssetRef,
		TaprootAssetAmount:        claimJob.TaprootAssetAmount,
		TaprootAssetSealedPackage: []byte("sealed-pkg"),
	}

	claimer := &assetVTXOClaimer{
		exitPolicyResolver: resolver,
	}
	_, err := claimer.claimRequest(ctx, unroll.AssetClaimRequest{
		VTXO:          claimDesc,
		CurrentHeight: 100,
		ExitPolicyKind: unroll.ExitPolicyKind(
			vhtlcrecovery.ExitPolicyKindClaim,
		),
		ExitPolicyRef: claimJob.ID,
	})
	require.ErrorIs(t, err, unroll.ErrAssetClaimPermanent)
	require.ErrorIs(t, err, unroll.ErrAssetDestinationRequired)
}

// TestClaimAssetDepositSerializesConcurrentDestinations verifies that
// concurrent Claim calls with different destination addresses are serialized
// so the stored destination and signed claim never diverge.
func TestClaimAssetDepositSerializesConcurrentDestinations(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)
	ref, err := tapsdk.ParseAssetRef(f.assetRef)
	require.NoError(t, err)

	destA := testExternalV2Dest
	destB := "taprt1qsecondexternalv2dest"
	f.backend.decoded[destB] = &tapsdk.Address{
		Encoded:          destB,
		AssetRef:         ref,
		ProofCourierAddr: testCourierAddr,
		AddressVersion:   tapsdk.AddressVersionV2,
	}

	requestID := directAssetDepositPrefix + f.output.String()
	_, err = f.store.CreateAssetDeposit(ctx, &db.AssetDepositRequest{
		RequestID:       requestID,
		AssetRef:        f.assetRef,
		AssetAmount:     600,
		CarrierValueSat: 1_000,
		OperatorKey:     f.operatorKey,
		ExitDelay:       144,
		FundingProofs:   [][]byte{[]byte("proof")},
	})
	require.NoError(t, err)
	sigNone := make([]byte, 65)
	sigNone[64] = 0x02
	leaf := db.AssetDepositLeaf{
		IssuanceID: [32]byte{
			0x11,
		},
		Amount:    600,
		ScriptKey: f.scriptKey[:],
		OPTrueWitness: [][]byte{
			sigNone,
		},
		ProofFile: []byte("proof"),
	}
	require.NoError(
		t,
		f.store.MarkAssetDepositPublished(
			ctx, requestID, &db.AssetDepositOutput{
				Outpoint:       f.output,
				ValueSat:       1_000,
				PkScript:       f.pkScript,
				PolicyTemplate: f.template,
				OwnerKey:       f.ownerKey,
				Digest: tapassets.DirectBoardingAddressDigest(
					f.output,
				),
				ScriptKey:        leaf.ScriptKey,
				TaprootAssetRoot: f.leafHash,
				OPTrueWitness:    leaf.OPTrueWitness,
				Leaves:           []db.AssetDepositLeaf{leaf},
			},
		),
	)
	require.NoError(
		t,
		f.store.MarkAssetDepositConfirmedLeaves(
			ctx, requestID, []db.AssetDepositLeaf{leaf}, 100,
		),
	)
	f.backend.height = 250

	claimTx := wire.NewMsgTx(3)
	claimTx.AddTxIn(&wire.TxIn{PreviousOutPoint: f.output})
	claimTx.AddTxOut(wire.NewTxOut(1_000, []byte{0x51}))

	var claimDests []string
	var mu sync.Mutex
	claimer := &fakeAssetClaimer{tx: claimTx}
	claimer.onClaim = func() {
		mu.Lock()
		defer mu.Unlock()
		claimDests = append(
			claimDests, claimer.request.DestinationAddress,
		)
	}
	f.service.claimer = claimer
	f.service.broadcastClaim = func(context.Context, *wire.MsgTx,
		uint32) error {

		return nil
	}
	f.service.reserveClaim = func(context.Context, wire.OutPoint) error {
		return nil
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, dest := range []string{destA, destB} {
		wg.Add(1)
		go func(idx int, addr string) {
			defer wg.Done()
			_, errs[idx] = f.service.Claim(ctx, requestID, addr)
		}(i,
			dest,
		)
	}
	wg.Wait()

	var okCount, conflictCount int
	for _, err := range errs {
		switch status.Code(err) {
		case codes.OK:
			okCount++

		case codes.AlreadyExists:
			conflictCount++

		default:
			require.Failf(t, "unexpected error", "%v", err)
		}
	}
	require.Equal(t, 1, okCount)
	require.Equal(t, 1, conflictCount)
	require.Len(t, claimDests, 1)

	storedDest, err := f.service.loadDepositClaimDestination(ctx, requestID)
	require.NoError(t, err)
	require.Equal(t, claimDests[0], storedDest)
}

// TestUpsertDirectDepositResumesFundingRow verifies that if a direct deposit
// row was created in funding status and stopped before
// MarkAssetDepositPublished ran, upsertDirectDeposit resumes publication and
// promotes the row to confirmed once the depth threshold is met.
func TestUpsertDirectDepositResumesFundingRow(t *testing.T) {
	t.Parallel()

	proof0, err := os.ReadFile(
		"../tapassets/testdata/boarded-multi-0.proof",
	)
	require.NoError(t, err)
	proof1, err := os.ReadFile(
		"../tapassets/testdata/boarded-multi-1.proof",
	)
	require.NoError(t, err)

	ctx := t.Context()
	f := newDepositFixture(t)
	ref, err := tapsdk.ParseAssetRef(f.assetRef)
	require.NoError(t, err)

	// Create a funding-only deposit row (simulating a crash right after
	// CreateAssetDeposit and before MarkAssetDepositPublished).
	requestID := directAssetDepositPrefix + f.output.String()
	_, err = f.store.CreateAssetDeposit(ctx, &db.AssetDepositRequest{
		RequestID:       requestID,
		AssetRef:        f.assetRef,
		AssetAmount:     900,
		CarrierValueSat: 1_000,
		OperatorKey:     f.operatorKey,
		ExitDelay:       144,
		FundingProofs:   [][]byte{proof0, proof1},
	})
	require.NoError(t, err)

	existing, err := f.store.GetAssetDeposit(ctx, requestID)
	require.NoError(t, err)
	require.Equal(t, db.AssetDepositFunding, existing.Status)
	require.Nil(t, existing.Output)

	// Wire upsertDirectDeposit inputs: matching ARKNUMSKey, composed
	// merkle root, complete two-leaf anchor proofs, and SIGHASH_NONE
	// signer.
	_, _, combinedRoot, err := arkscript.ComposedBoardingScript(
		f.template, f.leafHash,
	)
	require.NoError(t, err)
	numsKey, err := tapsdk.ParsePubKey(
		arkscript.ARKNUMSKey.SerializeCompressed(),
	)
	require.NoError(t, err)

	id0 := tapsdk.AssetID{0x11}
	id1 := tapsdk.AssetID{0x22}
	utxo := &tapsdk.ManagedUtxo{
		OutPoint: tapsdk.Outpoint{
			Txid:  f.output.Hash,
			Index: f.output.Index,
		},
		AmtSat:           1_000,
		InternalKey:      numsKey,
		MerkleRoot:       tapsdk.Hash(combinedRoot),
		TaprootAssetRoot: tapsdk.Hash(f.leafHash),
		Assets: []*tapsdk.AssetRecord{
			{
				AssetRef: ref,
				Amount:   400,
				Genesis: tapsdk.IssuanceGenesis{
					IssuanceID: id0,
				},
				ScriptKey: tapsdk.ScriptKey{
					PubKey: f.scriptKey,
				},
			},
			{
				AssetRef: ref,
				Amount:   500,
				Genesis: tapsdk.IssuanceGenesis{
					IssuanceID: id1,
				},
				ScriptKey: tapsdk.ScriptKey{
					PubKey: f.scriptKey,
				},
			},
		},
	}
	f.backend.proofsByIssuance = map[tapsdk.AssetID][]byte{
		id0: proof0,
		id1: proof1,
	}
	sigNone := make([]byte, 65)
	sigNone[64] = 0x02
	f.service.signSigHashNone = func(context.Context, []byte) ([][]byte,
		error) {

		return [][]byte{sigNone}, nil
	}

	record := &directBoardingAddrRecord{
		Address:          testBoardingAddr,
		AssetRef:         f.assetRef,
		PolicyTemplate:   f.template,
		OwnerKeyFamily:   int32(f.ownerKey.Family),
		OwnerKeyIndex:    f.ownerKey.Index,
		OwnerPubKey:      f.ownerKey.PubKey.SerializeCompressed(),
		OperatorPubKey:   f.operatorKey.SerializeCompressed(),
		ExitDelay:        144,
		ProofCourierAddr: testCourierAddr,
	}

	require.NoError(
		t, f.service.upsertDirectDeposit(
			ctx, requestID, f.output, 250, 260, 6, record, utxo,
			existing,
		),
	)

	promoted, err := f.store.GetAssetDeposit(ctx, requestID)
	require.NoError(t, err)
	require.Equal(t, db.AssetDepositConfirmed, promoted.Status)
	require.EqualValues(t, 250, promoted.ConfirmedHeight)
	require.NotNil(t, promoted.Output)
	require.Len(t, promoted.Output.Leaves, 2)
	require.Equal(t, sigNone, promoted.Output.Leaves[0].OPTrueWitness[0])
	require.Equal(t, sigNone, promoted.Output.Leaves[1].OPTrueWitness[0])
}

type fakeV2AddrDecoder struct {
	tapsdk.Client
	backend *fakeDepositBackend
}

func (d *fakeV2AddrDecoder) DecodeAddr(ctx context.Context, addr string) (
	*tapsdk.Address, error) {

	return d.backend.DecodeAddr(ctx, addr)
}

type failingAssetStore struct {
	loadErr error
}

func (s failingAssetStore) Load(context.Context, string) ([]byte, error) {
	return nil, s.loadErr
}

func (s failingAssetStore) Store(context.Context, string, []byte) error {
	return nil
}
