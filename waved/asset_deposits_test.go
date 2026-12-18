package waved

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/embedded"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/db/sqlc"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/round"
	"github.com/lightninglabs/wavelength/tapassets"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	testExternalV2Dest = "taprt1qexternalv2claimdestination"
	testBoardingAddr   = "taprt1qdirectboardingv2address"
)

// fakeDepositBackend serves wallet UTXOs, transfers, addresses, and chain tip
// for deposit service unit tests.
type fakeDepositBackend struct {
	utxos     map[string]*tapsdk.ManagedUtxo
	transfers []*tapsdk.AssetTransfer
	receives  []*tapsdk.AddressEvent
	height    uint32

	// decoded maps encoded Taproot Assets V2 addresses to decoded structs.
	decoded map[string]*tapsdk.Address

	// createdAddr overrides the address returned by NewAddr.
	createdAddr *tapsdk.Address
	newAddrReqs []*tapsdk.NewAddressRequest

	// proof replaces the proof file ExportProof returns.
	proof []byte

	// proofsByIssuance maps each issuance ID to the proof bytes ExportProof
	// returns for that issuance.
	proofsByIssuance map[tapsdk.AssetID][]byte
}

func (f *fakeDepositBackend) GetInfo(context.Context) (*tapsdk.Info, error) {
	return &tapsdk.Info{BlockHeight: f.height}, nil
}

func (f *fakeDepositBackend) NewAddr(_ context.Context,
	req *tapsdk.NewAddressRequest) (*tapsdk.Address, error) {

	f.newAddrReqs = append(f.newAddrReqs, req)
	if f.createdAddr != nil {
		return f.createdAddr, nil
	}

	return &tapsdk.Address{
		Encoded:          testBoardingAddr,
		AssetRef:         req.AssetRef,
		ProofCourierAddr: req.ProofCourierAddr,
		AddressVersion:   tapsdk.AddressVersionV2,
	}, nil
}

func (f *fakeDepositBackend) DecodeAddr(_ context.Context, encoded string) (
	*tapsdk.Address, error) {

	if addr, ok := f.decoded[encoded]; ok {
		return addr, nil
	}

	return nil, errors.New("unknown address")
}

func (f *fakeDepositBackend) AddrReceives(context.Context,
	*tapsdk.AddressReceivesQuery) ([]*tapsdk.AddressEvent, error) {

	return f.receives, nil
}

func (f *fakeDepositBackend) ListUtxos(context.Context,
	*tapsdk.ListUtxosRequest) (map[string]*tapsdk.ManagedUtxo, error) {

	return f.utxos, nil
}

func (f *fakeDepositBackend) ListTransfers(context.Context,
	*tapsdk.ListTransfersRequest) ([]*tapsdk.AssetTransfer, error) {

	return f.transfers, nil
}

func (f *fakeDepositBackend) ExportProof(_ context.Context, ref tapsdk.AssetRef,
	_ tapsdk.PubKey, outpoint *tapsdk.Outpoint) (*tapsdk.ProofFile, error) {

	if f.proofsByIssuance != nil {
		if id, ok := ref.AssetID(); ok {
			if raw, exists := f.proofsByIssuance[id]; exists {
				return &tapsdk.ProofFile{RawProofFile: raw}, nil
			}
		}
	}
	if f.proof != nil {
		return &tapsdk.ProofFile{RawProofFile: f.proof}, nil
	}

	return &tapsdk.ProofFile{RawProofFile: outpoint.Txid[:]}, nil
}

// depositFixture wires a deposit service to fakes and a real store.
type depositFixture struct {
	service     *assetDepositService
	store       *db.AssetDepositStore
	journal     tapassets.Store
	backend     *fakeDepositBackend
	terms       *types.OperatorTerms
	roundFee    btcutil.Amount
	assetRef    string
	output      wire.OutPoint
	ownerKey    keychain.KeyDescriptor
	operatorKey *btcec.PublicKey
	template    []byte
	pkScript    []byte
	leafHash    chainhash.Hash
	scriptKey   tapsdk.PubKey

	// boardings records the deposits handed to the round actor, and
	// boardErr is returned for each.
	boardings []*round.RegisterAssetBoardingRequest
	boardErr  error
}

func newDepositFixture(t *testing.T) *depositFixture {
	t.Helper()

	issuance := tapsdk.AssetID{0x11}
	ref := tapsdk.AssetRefFromAssetID(issuance)
	_, operatorKey := btcec.PrivKeyFromBytes([]byte{0x05})
	_, ownerPub := btcec.PrivKeyFromBytes([]byte{0x06})
	scriptKey, err := tapsdk.ParsePubKey(ownerPub.SerializeCompressed())
	require.NoError(t, err)

	output := wire.OutPoint{Hash: chainhash.Hash{0x22}, Index: 0}
	leafHash := chainhash.Hash{0x44}
	template, err := arkscript.EncodeStandardVTXOTemplate(
		ownerPub, operatorKey, 144,
	)
	require.NoError(t, err)
	pkScript, _, _, err := arkscript.ComposedBoardingScript(
		template, leafHash,
	)
	require.NoError(t, err)

	backend := &fakeDepositBackend{
		decoded: map[string]*tapsdk.Address{
			testExternalV2Dest: {
				Encoded:          testExternalV2Dest,
				AssetRef:         ref,
				ProofCourierAddr: testCourierAddr,
				AddressVersion:   tapsdk.AddressVersionV2,
			},
		},
		utxos: map[string]*tapsdk.ManagedUtxo{
			output.String(): {
				OutPoint: tapsdk.Outpoint{
					Txid:  tapsdk.Hash(output.Hash),
					Index: output.Index,
				},
				AmtSat: 10_000,
				Assets: []*tapsdk.AssetRecord{{
					AssetRef: ref,
					Genesis: tapsdk.IssuanceGenesis{
						IssuanceID: issuance,
					},
					ScriptKey: tapsdk.ScriptKey{
						PubKey: scriptKey,
					},
					Amount: 600,
				}},
			},
		},
		transfers: []*tapsdk.AssetTransfer{{
			AnchorTxid: output.Hash.String(),
			Outputs: []tapsdk.TransferOutput{{
				AnchorOutpoint: tapsdk.Outpoint{
					Txid:  tapsdk.Hash(output.Hash),
					Index: output.Index,
				},
				IssuanceID: issuance,
				ScriptKey:  scriptKey,
			}},
		}},
	}

	sqlDB := db.NewTestDB(t)
	baseStore := db.NewStore(
		sqlDB.DB, sqlDB.Queries, sqlDB.Backend(), btclog.Disabled,
	)
	store := db.NewAssetDepositStore(baseStore)
	journal := &assetJournal{store: db.NewAssetEngineStore(baseStore)}
	courierURL, err := url.Parse(testCourierAddr)
	require.NoError(t, err)

	ownerDesc := keychain.KeyDescriptor{
		KeyLocator: keychain.KeyLocator{
			Family: 42,
			Index:  3,
		},
		PubKey: ownerPub,
	}

	fixture := &depositFixture{
		store:       store,
		journal:     journal,
		backend:     backend,
		ownerKey:    ownerDesc,
		operatorKey: operatorKey,
		template:    template,
		pkScript:    pkScript,
		leafHash:    leafHash,
		scriptKey:   scriptKey,
		terms: &types.OperatorTerms{
			PubKey:            operatorKey,
			BoardingExitDelay: 144,
			MinVTXOAmount:     1_000,
			AssetRefs: []string{
				ref.String(),
			},
		},
		roundFee: 300,
		assetRef: ref.String(),
		output:   output,
	}
	fixture.service = newAssetDepositService(&assetDepositConfig{
		log:              btclog.Disabled,
		store:            store,
		claims:           store,
		backend:          backend,
		journal:          journal,
		addressesEnabled: true,
		courierAddr: func() (*url.URL, error) {
			return courierURL, nil
		},
		deriveOwnerKey: func(context.Context) (*keychain.KeyDescriptor,
			error) {

			return &ownerDesc, nil
		},
		terms: func() *types.OperatorTerms {
			return fixture.terms
		},
		quoteBoardingFee: func(context.Context, btcutil.Amount) (
			btcutil.Amount, error) {

			return fixture.roundFee, nil
		},
		chainParams: &chaincfg.RegressionNetParams,
		registerBoarding: func(_ context.Context,
			req *round.RegisterAssetBoardingRequest) error {

			fixture.boardings = append(fixture.boardings, req)

			return fixture.boardErr
		},
	})

	return fixture
}

// seedPublishedDeposit inserts a published deposit row directly into the store
// for confirmation, boarding, and claim lifecycle tests.
func (f *depositFixture) seedPublishedDeposit(t *testing.T, requestID string,
	assetAmount uint64, valueSat int64,
	leaves ...db.AssetDepositLeaf) *db.AssetDeposit {

	t.Helper()
	ctx := t.Context()

	if len(leaves) == 0 {
		leaves = []db.AssetDepositLeaf{{
			IssuanceID: [32]byte{
				0x11,
			},
			Amount:    assetAmount,
			ScriptKey: f.scriptKey[:],
			OPTrueWitness: [][]byte{
				{
					0x51,
				},
			},
		}}
	}
	_, err := f.store.CreateAssetDeposit(ctx, &db.AssetDepositRequest{
		RequestID:       requestID,
		AssetRef:        f.assetRef,
		AssetAmount:     assetAmount,
		CarrierValueSat: uint64(valueSat),
		OperatorKey:     f.operatorKey,
		ExitDelay:       144,
		FundingProofs:   [][]byte{[]byte("seed-proof")},
	})
	require.NoError(t, err)

	err = f.store.MarkAssetDepositPublished(ctx, requestID,
		&db.AssetDepositOutput{
			Outpoint:         f.output,
			ValueSat:         valueSat,
			PkScript:         f.pkScript,
			PolicyTemplate:   f.template,
			OwnerKey:         f.ownerKey,
			Digest:           [32]byte{0x33},
			ScriptKey:        leaves[0].ScriptKey,
			TaprootAssetRoot: f.leafHash,
			OPTrueWitness:    leaves[0].OPTrueWitness,
			Leaves:           leaves,
		})
	require.NoError(t, err)

	dep, err := f.store.GetAssetDeposit(ctx, requestID)
	require.NoError(t, err)

	return dep
}

// TestBoardingAmounts checks both two-output boarding (with BTC change) and
// single-output direct boarding (e.g., 1,000-sat V2 deposit whose carrier
// absorbs the round fee down to the 330-sat asset carrier floor).
func TestBoardingAmounts(t *testing.T) {
	t.Parallel()

	terms := &types.OperatorTerms{
		DustLimit:         1_000,
		MinVTXOAmount:     1_000,
		AssetCarrierFloor: 330,
	}

	// Plenty of BTC: 330-sat asset VTXO + 1,370-sat BTC change VTXO.
	assetSat, changeSat, ok := boardingAmounts(terms, 2_000, 300)
	require.True(t, ok)
	require.EqualValues(t, 330, assetSat)
	require.EqualValues(t, 1_370, changeSat)

	// Stock tapd 1,000-sat V2 deposit with 300-sat round fee: single
	// 700-sat asset VTXO (IsChange=true), zero BTC change VTXO!
	assetSat, changeSat, ok = boardingAmounts(terms, 1_000, 300)
	require.True(t, ok)
	require.EqualValues(t, 700, assetSat)
	require.Zero(t, changeSat)

	// Exact boundary: 1,000-sat deposit with 670-sat round fee leaves
	// 330 sats == AssetCarrierFloor.
	assetSat, changeSat, ok = boardingAmounts(terms, 1_000, 670)
	require.True(t, ok)
	require.EqualValues(t, 330, assetSat)
	require.Zero(t, changeSat)

	// Below carrier floor after fee: refused!
	_, _, ok = boardingAmounts(terms, 1_000, 671)
	require.False(t, ok)

	// Terms with no dust limit, VTXO minimum, or asset floor give a zero
	// effective carrier floor. Boarding must refuse rather than board a
	// 0-sat asset VTXO and 10 sat of change, as the out-of-round path
	// refuses that floor.
	_, _, ok = boardingAmounts(&types.OperatorTerms{}, 1_010, 1_000)
	require.False(t, ok)
}

// confirmSeededDeposit marks a seeded published deposit as confirmed at height
// and records the matching receive event on the fake backend.
func (f *depositFixture) confirmSeededDeposit(t *testing.T, requestID string,
	height uint32) {

	t.Helper()
	ctx := t.Context()

	dep, err := f.store.GetAssetDeposit(ctx, requestID)
	require.NoError(t, err)
	leaves := dep.EffectiveLeaves()
	for idx := range leaves {
		if len(leaves[idx].ProofFile) == 0 {
			leaves[idx].ProofFile = f.output.Hash[:]
		}
	}
	require.NoError(
		t, f.store.MarkAssetDepositConfirmedLeaves(
			ctx, requestID, leaves, height,
		),
	)
	f.backend.receives = []*tapsdk.AddressEvent{{
		Outpoint:           f.output.String(),
		ConfirmationHeight: height,
		Status:             tapsdk.AddressEventStatusCompleted,
	}}
}

// TestAssetDepositBoard checks both two-output boarding (surplus BTC change)
// and single-output direct boarding (1,000-sat deposit -> 1 asset VTXO).
func TestAssetDepositBoard(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)

	_, err := f.service.Board(ctx, "alice-1")
	require.Equal(t, codes.NotFound, status.Code(err))

	f.seedPublishedDeposit(t, "alice-1", 600, 10_000)
	_, err = f.service.Board(ctx, "alice-1")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	f.backend.height = 210
	f.confirmSeededDeposit(t, "alice-1", 210)

	_, err = f.service.Board(ctx, "alice-1")
	require.NoError(t, err)
	require.Len(t, f.boardings, 1)

	req := f.boardings[0]
	require.EqualValues(t, 1_000, req.AssetVTXOAmount)
	require.EqualValues(t, 10_000-1_000-300, req.ChangeAmount)
	require.Equal(t, f.output, req.Boarding.Outpoint)
	require.Equal(t, f.assetRef, req.Boarding.Request.AssetRef)
	require.EqualValues(t, 600, req.Boarding.Request.AssetAmount)
	require.NotNil(t, req.Boarding.AuthSpend)

	// A deposit already in a round is refused.
	f.boardErr = round.ErrBoardingInFlight
	_, err = f.service.Board(ctx, "alice-1")
	require.Equal(t, codes.AlreadyExists, status.Code(err))

	// A round fee that leaves less than the asset carrier floor is refused
	// before the round actor sees the deposit.
	f.boardErr = nil
	f.roundFee = 9_500
	_, err = f.service.Board(ctx, "alice-1")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Len(t, f.boardings, 2)

	// Single-output direct boarding: 1,000-sat deposit with 330-sat
	// carrier floor and 200-sat round fee boards as 1 asset VTXO (800 sat,
	// ChangeAmount == 0).
	f.terms.AssetCarrierFloor = 330
	f.roundFee = 200
	f.output = wire.OutPoint{Hash: chainhash.Hash{0x23}, Index: 0}
	sigNone := make([]byte, 65)
	sigNone[64] = 0x02 // SIGHASH_NONE
	directLeaf := db.AssetDepositLeaf{
		IssuanceID: [32]byte{
			0x11,
		},
		Amount:    600,
		ScriptKey: f.scriptKey[:],
		OPTrueWitness: [][]byte{
			sigNone,
		},
		ProofFile: []byte("direct-proof"),
	}
	f.seedPublishedDeposit(
		t, directAssetDepositPrefix+f.output.String(), 600, 1_000,
		directLeaf,
	)
	require.NoError(
		t,
		f.store.MarkAssetDepositConfirmedLeaves(
			ctx, directAssetDepositPrefix+f.output.String(),
			[]db.AssetDepositLeaf{directLeaf}, 220,
		),
	)
	_, err = f.service.Board(
		ctx, directAssetDepositPrefix+f.output.String(),
	)
	require.NoError(t, err)
	require.Len(t, f.boardings, 3)
	require.EqualValues(t, 800, f.boardings[2].AssetVTXOAmount)
	require.Zero(t, f.boardings[2].ChangeAmount)
}

// TestAssetDepositBoardCurrentProof checks that boarding hands the operator
// the proof from the block that confirms the deposit now, not the one stored
// at confirmation, and stores it so a restored round rebuilds its intent from
// the same proof.
func TestAssetDepositBoardCurrentProof(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)

	f.seedPublishedDeposit(t, "alice-1", 600, 10_000)
	f.backend.height = 210
	f.confirmSeededDeposit(t, "alice-1", 210)

	// A reorganization moves the deposit three blocks higher, with
	// another proof.
	f.backend.receives[0].ConfirmationHeight = 213
	f.backend.proof = []byte("proof at 213")
	f.backend.height = 215

	_, err := f.service.Board(ctx, "alice-1")
	require.NoError(t, err)
	require.Len(t, f.boardings, 1)
	require.Equal(
		t, []byte("proof at 213"),
		f.boardings[0].Boarding.Request.AssetProof,
	)
	require.EqualValues(
		t, 213, f.boardings[0].Boarding.ChainInfo.ConfHeight,
	)

	stored, err := f.store.GetAssetDeposit(ctx, "alice-1")
	require.NoError(t, err)
	require.EqualValues(t, 213, stored.ConfirmedHeight)
	leaves := stored.EffectiveLeaves()
	require.Equal(t, []byte("proof at 213"), leaves[0].ProofFile)
	boarding, err := stored.RoundBoarding()
	require.NoError(t, err)
	require.Equal(t, []byte("proof at 213"), boarding.AssetProof)
}

// fakeAssetClaimer returns a fixed claim and records the last request.
type fakeAssetClaimer struct {
	prepares  int
	calls     int
	journaled bool
	tx        *wire.MsgTx
	request   *tapassets.ClaimRequest

	// onClaim runs before a claim is recorded in the asset backend.
	onClaim func()
}

func (f *fakeAssetClaimer) Prepare(_ context.Context,
	request *tapassets.ClaimRequest) (*tapassets.ClaimResult, error) {

	f.prepares++
	f.request = request

	return &tapassets.ClaimResult{Tx: f.tx}, nil
}

func (f *fakeAssetClaimer) Claim(_ context.Context,
	request *tapassets.ClaimRequest) (*tapassets.ClaimResult, error) {

	f.calls++
	f.request = request
	if f.onClaim != nil {
		f.onClaim()
	}

	return &tapassets.ClaimResult{Tx: f.tx}, nil
}

func (f *fakeAssetClaimer) HasJournal(context.Context, string) (bool, error) {
	return f.journaled, nil
}

// TestAssetDepositClaim checks that a confirmed deposit is claimed only once
// its exit leaf opens, requires a valid external V2 destination address, is
// recorded before the asset backend learns of it, is handed to txconfirm again
// after a restart, and is final only at the finality depth.
func TestAssetDepositClaim(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)

	claimTx := wire.NewMsgTx(3)
	claimTx.AddTxIn(&wire.TxIn{PreviousOutPoint: f.output})
	claimTx.AddTxOut(wire.NewTxOut(10_000, []byte{0x51}))
	claimer := &fakeAssetClaimer{tx: claimTx}
	var (
		broadcasts   int
		reservations []wire.OutPoint
		reserveErr   error
	)
	f.service.claimer = claimer
	f.service.broadcastClaim = func(context.Context, *wire.MsgTx,
		uint32) error {

		broadcasts++

		return nil
	}
	f.service.reserveClaim = func(_ context.Context,
		outpoint wire.OutPoint) error {

		reservations = append(reservations, outpoint)

		return reserveErr
	}
	claimer.onClaim = func() {
		claim, err := f.service.ClaimOf(ctx, "alice-1")
		require.NoError(t, err)
		require.NotNil(t, claim)
	}

	// Missing destination_address is rejected.
	_, err := f.service.Claim(ctx, "alice-1", "")
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.Equal(t, codes.NotFound, status.Code(err))

	f.seedPublishedDeposit(t, "alice-1", 600, 10_000)
	_, err = f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	f.backend.height = 210
	f.confirmSeededDeposit(t, "alice-1", 210)

	// Invalid destination address is rejected.
	_, err = f.service.Claim(ctx, "alice-1", "invalid-addr")
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// The exit leaf opens 144 blocks after the deposit confirmed. A
	// refused early claim must NOT prematurely pin the destination address.
	earlyDest := "taprt1qearlyrejectedv2dest"
	f.backend.decoded[earlyDest] = f.backend.decoded[testExternalV2Dest]
	f.backend.height = 210 + 142
	_, err = f.service.Claim(ctx, "alice-1", earlyDest)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// A deposit a round holds is not claimed.
	f.backend.height = 210 + 143
	reserveErr = round.ErrBoardingInFlight
	_, err = f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Zero(t, claimer.calls)
	claim, err := f.service.ClaimOf(ctx, "alice-1")
	require.NoError(t, err)
	require.Nil(t, claim)

	reserveErr = nil
	_, err = f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.NoError(t, err)
	require.Equal(t, 1, claimer.calls)
	require.Equal(t, 1, broadcasts)
	require.Equal(t, []wire.OutPoint{f.output, f.output}, reservations)

	request := claimer.request
	require.Equal(t, "deposit/alice-1", request.RequestID)
	require.Equal(t, f.output, request.Outpoint)
	require.Equal(t, testExternalV2Dest, request.DestinationAddress)
	require.Len(t, request.Inputs, 1)
	require.EqualValues(t, 600, request.Inputs[0].Amount)
	require.EqualValues(t, 144, request.ExitSpend.RequiredSequence)
	require.NoError(
		t, request.ExitSpend.VerifyBindsToPkScript(
			request.Output.PkScript,
		),
	)

	claim, err = f.service.ClaimOf(ctx, "alice-1")
	require.NoError(t, err)
	require.Equal(t, claimTx.TxHash(), claim.ClaimTxid)
	require.Equal(t, db.AssetDepositClaiming, claim.Status)

	_, err = f.service.Board(ctx, "alice-1")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// A tracked claim is not handed to txconfirm again, but after a
	// restart it is, from the claim journal with its persisted destination.
	f.service.confirmClaims(ctx)
	require.Equal(t, 1, broadcasts)
	f.service.trackedClaims = make(map[chainhash.Hash]struct{})
	f.service.confirmClaims(ctx)
	require.Equal(t, 2, broadcasts)
	require.Equal(t, 2, claimer.calls)
	require.Equal(t, testExternalV2Dest, claimer.request.DestinationAddress)

	// A confirmed claim stays pending until it is buried at the finality
	// depth, and is handed to txconfirm again after a restart so a reorg
	// is still followed.
	claimHeight := f.backend.height + 1
	f.backend.transfers = append(f.backend.transfers, &tapsdk.AssetTransfer{
		TransferTxid:        claimTx.TxHash(),
		AnchorTxBlockHash:   [32]byte{2},
		AnchorTxBlockHeight: claimHeight,
	})
	f.backend.height = claimHeight + claimFinalityDepth - 2
	f.service.trackedClaims = make(map[chainhash.Hash]struct{})
	f.service.confirmClaims(ctx)
	claim, err = f.service.ClaimOf(ctx, "alice-1")
	require.NoError(t, err)
	require.Equal(t, db.AssetDepositClaiming, claim.Status)
	require.Equal(t, 3, broadcasts)

	f.backend.height = claimHeight + claimFinalityDepth - 1
	f.service.confirmClaims(ctx)
	claim, err = f.service.ClaimOf(ctx, "alice-1")
	require.NoError(t, err)
	require.Equal(t, db.AssetDepositClaimed, claim.Status)

	_, err = f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.NoError(t, err)
	require.Equal(t, 3, claimer.calls)
	require.Equal(t, 3, broadcasts)
	require.Equal(t, 2, claimer.prepares)
}

// TestAssetDepositClaimRetryKeepsPreparedDestination checks that a claim
// prepared but not recorded, because a round held the deposit, holds a retry
// to its destination. The claim journal binds it, so another destination is
// refused up front rather than failing in Prepare as a journal conflict.
func TestAssetDepositClaimRetryKeepsPreparedDestination(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)

	claimTx := wire.NewMsgTx(3)
	claimTx.AddTxIn(&wire.TxIn{PreviousOutPoint: f.output})
	claimTx.AddTxOut(wire.NewTxOut(10_000, []byte{0x51}))
	claimer := &fakeAssetClaimer{tx: claimTx}
	reserveErr := round.ErrBoardingInFlight
	f.service.claimer = claimer
	f.service.broadcastClaim = func(context.Context, *wire.MsgTx,
		uint32) error {

		return nil
	}
	f.service.reserveClaim = func(context.Context, wire.OutPoint) error {
		return reserveErr
	}

	f.seedPublishedDeposit(t, "alice-1", 600, 10_000)
	f.backend.height = 210
	f.confirmSeededDeposit(t, "alice-1", 210)
	f.backend.height = 210 + 143

	// The first attempt prepares, which journals its destination, and
	// then finds the deposit in a round.
	_, err := f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, 1, claimer.prepares)
	claimer.journaled = true

	// Once the round lets go, a retry naming another destination is
	// refused before Prepare.
	reserveErr = nil
	otherDest := "taprt1qotherclaimdestination"
	f.backend.decoded[otherDest] = f.backend.decoded[testExternalV2Dest]
	_, err = f.service.Claim(ctx, "alice-1", otherDest)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	require.Equal(t, 1, claimer.prepares)

	// The prepared destination claims.
	_, err = f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.NoError(t, err)
	require.Equal(t, testExternalV2Dest, claimer.request.DestinationAddress)
}

// heldDepositStore reports every deposit as spent by one round with a fixed
// status.
type heldDepositStore struct {
	assetDepositStore

	roundID     string
	roundStatus string
	roundHeight uint32
}

func (s *heldDepositStore) AssetDepositRoundHeight(context.Context, string) (
	uint32, error) {

	return s.roundHeight, nil
}

func (s *heldDepositStore) AssetDepositRoundStatus(context.Context, string) (
	string, string, error) {

	return s.roundID, s.roundStatus, nil
}

// TestAssetDepositClaimPastSignedRound checks that a round the client signed
// but has not seen confirm does not hold a matured deposit back from a claim,
// since its operator may never broadcast or answer, while a confirmed round
// that spent the deposit does.
func TestAssetDepositClaimPastSignedRound(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)

	claimTx := wire.NewMsgTx(3)
	claimTx.AddTxIn(&wire.TxIn{PreviousOutPoint: f.output})
	claimTx.AddTxOut(wire.NewTxOut(10_000, []byte{0x51}))
	claimer := &fakeAssetClaimer{tx: claimTx}
	f.service.claimer = claimer
	f.service.broadcastClaim = func(context.Context, *wire.MsgTx,
		uint32) error {

		return nil
	}
	f.service.reserveClaim = func(context.Context, wire.OutPoint) error {
		return nil
	}

	f.seedPublishedDeposit(t, "alice-1", 600, 10_000)
	f.backend.height = 210
	f.confirmSeededDeposit(t, "alice-1", 210)
	held := &heldDepositStore{
		assetDepositStore: f.store,
		roundID:           "round-1",
		roundStatus:       "confirmed",
	}
	f.service.store = held

	// A confirmed round spent the deposit.
	f.backend.height = 210 + 143
	_, err := f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "held by round round-1")
	require.Zero(t, claimer.prepares)

	// A signed round still waits on the exit leaf like any deposit.
	held.roundStatus = db.RoundStatusInputSigSent
	f.backend.height = 210 + 142
	_, err = f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "can be claimed from height")
	require.Zero(t, claimer.prepares)

	// Once the exit leaf opens the claim goes ahead.
	f.backend.height = 210 + 143
	claimed, err := f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.NoError(t, err)
	require.Equal(t, "alice-1", claimed.Request.RequestID)
	require.Equal(t, 1, claimer.calls)
}

// TestAssetDepositClaimSupersededByRound checks that a claim made past a
// signed round is retired once the round confirms and spends the deposit:
// the claim row goes, txconfirm stops tracking the claim, and a restart does
// not hand it to txconfirm again. The asset engine's pending transfer for
// the claim is dropped as well, because the engine cannot cancel it.
func TestAssetDepositClaimSupersededByRound(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)

	claimTx := wire.NewMsgTx(3)
	claimTx.AddTxIn(&wire.TxIn{PreviousOutPoint: f.output})
	claimTx.AddTxOut(wire.NewTxOut(10_000, []byte{0x51}))
	claimer := &fakeAssetClaimer{tx: claimTx}
	var broadcasts int
	f.service.claimer = claimer
	f.service.broadcastClaim = func(context.Context, *wire.MsgTx,
		uint32) error {

		broadcasts++

		return nil
	}
	f.service.reserveClaim = func(context.Context, wire.OutPoint) error {
		return nil
	}
	var untracked []chainhash.Hash
	f.service.untrackClaim = func(_ context.Context,
		txid chainhash.Hash) error {

		untracked = append(untracked, txid)

		return nil
	}
	var (
		dropped  []chainhash.Hash
		attempts int
		dropFail = true
	)
	f.service.dropClaimTransfer = func(_ context.Context,
		txid chainhash.Hash) error {

		attempts++
		if dropFail {
			return errors.New("engine store unavailable")
		}
		dropped = append(dropped, txid)

		return nil
	}

	f.seedPublishedDeposit(t, "alice-1", 600, 10_000)
	f.backend.height = 210
	f.confirmSeededDeposit(t, "alice-1", 210)
	held := &heldDepositStore{
		assetDepositStore: f.store,
		roundID:           "round-1",
		roundStatus:       db.RoundStatusInputSigSent,
	}
	f.service.store = held

	// The claim goes ahead past the signed round.
	f.backend.height = 210 + 143
	_, err := f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.NoError(t, err)
	require.Equal(t, 1, broadcasts)

	// While the round is unconfirmed the claim stays pending.
	f.service.confirmClaims(ctx)
	claim, err := f.service.ClaimOf(ctx, "alice-1")
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Zero(t, attempts)

	// The round's commitment confirms, but not deep enough to rule out a
	// reorganization that mines the claim instead. The claim and its
	// engine transfer stay.
	tip := f.backend.height
	held.roundStatus = "confirmed"
	held.roundHeight = tip
	f.service.confirmClaims(ctx)
	claim, err = f.service.ClaimOf(ctx, "alice-1")
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Zero(t, attempts)

	// Once the confirmation is final the claim can never confirm, so it
	// is retired. A failure to drop the engine's transfer keeps the claim
	// row, so the next poll retires it again.
	held.roundHeight = tip - claimFinalityDepth + 1
	f.service.confirmClaims(ctx)
	claim, err = f.service.ClaimOf(ctx, "alice-1")
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Equal(t, 1, attempts)
	require.Empty(t, dropped)

	dropFail = false
	f.service.confirmClaims(ctx)
	claim, err = f.service.ClaimOf(ctx, "alice-1")
	require.NoError(t, err)
	require.Nil(t, claim)
	require.Empty(t, f.service.trackedClaims)

	// The failed first attempt untracked the claim as well; untracking
	// twice is harmless.
	require.NotEmpty(t, untracked)
	for _, txid := range untracked {
		require.Equal(t, claimTx.TxHash(), txid)
	}

	// The asset engine's pending transfer for the claim is dropped too.
	require.Equal(t, []chainhash.Hash{claimTx.TxHash()}, dropped)
	require.Equal(t, 2, attempts)

	// A restart does not hand the claim to txconfirm again.
	f.service.trackedClaims = make(map[chainhash.Hash]struct{})
	f.service.confirmClaims(ctx)
	require.Equal(t, 1, broadcasts)
}

// TestAssetDepositClaimKeptWhenTransferAdvanced checks that a claim whose
// engine transfer has already confirmed is not retired, even when its round's
// record says the deposit is spent: the claim's transaction did confirm, so the
// transfer row and the claim stay for the watcher to settle. The engine store
// is the real one, so the test fails if retiring ignores the transfer's state.
func TestAssetDepositClaimKeptWhenTransferAdvanced(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)

	claimTx := wire.NewMsgTx(3)
	claimTx.AddTxIn(&wire.TxIn{PreviousOutPoint: f.output})
	claimTx.AddTxOut(wire.NewTxOut(10_000, []byte{0x51}))
	f.service.claimer = &fakeAssetClaimer{tx: claimTx}
	f.service.broadcastClaim = func(context.Context, *wire.MsgTx,
		uint32) error {

		return nil
	}
	f.service.reserveClaim = func(context.Context, wire.OutPoint) error {
		return nil
	}

	engineDB := db.NewTestDB(t)
	engineStore := &db.AssetEngineStore{
		TransactionExecutor: db.NewTransactionExecutor(
			engineDB.BaseDB,
			func(tx *sql.Tx) *sqlc.Queries {
				return engineDB.WithTx(tx)
			},
			btclog.Disabled,
		),
	}
	f.service.dropClaimTransfer = engineStore.DeletePendingTransfer

	f.seedPublishedDeposit(t, "alice-1", 600, 10_000)
	f.backend.height = 210
	f.confirmSeededDeposit(t, "alice-1", 210)
	held := &heldDepositStore{
		assetDepositStore: f.store,
		roundID:           "round-1",
		roundStatus:       db.RoundStatusInputSigSent,
	}
	f.service.store = held

	f.backend.height = 210 + 143
	_, err := f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.NoError(t, err)

	// The claim's transfer confirmed in the engine, one block deep.
	confirmed := embedded.Transfer{
		AnchorTxid: claimTx.TxHash(),
		State:      embedded.TransferConfirmed,
		BlockHash: chainhash.Hash{
			0xaa,
		},
		BlockHeight: f.backend.height,
		CreatedAt:   time.Unix(1_700_000_000, 0),
		Payload:     []byte("confirmed"),
	}
	require.NoError(t, engineStore.InsertTransfer(ctx, confirmed, nil))

	// The round's record also reads confirmed and buried.
	held.roundStatus = "confirmed"
	held.roundHeight = f.backend.height - claimFinalityDepth + 1
	f.service.confirmClaims(ctx)

	claim, err := f.service.ClaimOf(ctx, "alice-1")
	require.NoError(t, err)
	require.NotNil(t, claim)
	transfers, err := engineStore.ListTransfers(ctx, &confirmed.AnchorTxid)
	require.NoError(t, err)
	require.Equal(t, []embedded.Transfer{confirmed}, transfers)
}

// TestAssetDepositClaimCurrentProof checks that a claim proves the asset
// from the block that confirms the deposit now, not from the one its row
// recorded, and that it waits for a deposit that left the chain.
func TestAssetDepositClaimCurrentProof(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)

	claimTx := wire.NewMsgTx(3)
	claimTx.AddTxIn(&wire.TxIn{PreviousOutPoint: f.output})
	claimTx.AddTxOut(wire.NewTxOut(10_000, []byte{0x51}))
	claimer := &fakeAssetClaimer{tx: claimTx}
	var heightHints []uint32
	f.service.claimer = claimer
	f.service.broadcastClaim = func(_ context.Context, _ *wire.MsgTx,
		heightHint uint32) error {

		heightHints = append(heightHints, heightHint)

		return nil
	}
	f.service.reserveClaim = func(context.Context, wire.OutPoint) error {
		return nil
	}

	f.seedPublishedDeposit(t, "alice-1", 600, 10_000)
	f.backend.height = 210
	f.confirmSeededDeposit(t, "alice-1", 210)

	// A reorganization moves the deposit three blocks higher, with another
	// proof. The exit leaf opens 144 blocks after that new block height.
	f.backend.receives[0].ConfirmationHeight = 213
	f.backend.proof = []byte("proof at 213")
	f.backend.height = 210 + 143
	_, err := f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "can be claimed from height 357")
	require.Zero(t, claimer.prepares)

	f.backend.height = 213 + 143
	claimed, err := f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.NoError(t, err)
	require.EqualValues(t, 213, claimed.ConfirmedHeight)
	require.Equal(
		t, []byte("proof at 213"), claimer.request.Inputs[0].ProofFile,
	)
	require.Equal(t, []uint32{213}, heightHints)

	// A restart hands the claim to txconfirm with the current proof and
	// height too.
	f.backend.proof = []byte("proof at 214")
	f.backend.receives[0].ConfirmationHeight = 214
	f.service.trackedClaims = make(map[chainhash.Hash]struct{})
	f.service.confirmClaims(ctx)
	require.Equal(
		t, []byte("proof at 214"), claimer.request.Inputs[0].ProofFile,
	)
	require.Equal(t, []uint32{213, 214}, heightHints)
}

// TestAssetDepositClaimFinalOnBestChain checks that a claim is final only
// while the block the backend recorded for it is on the best chain.
func TestAssetDepositClaimFinalOnBestChain(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)

	claimTx := wire.NewMsgTx(3)
	claimTx.AddTxIn(&wire.TxIn{PreviousOutPoint: f.output})
	claimTx.AddTxOut(wire.NewTxOut(10_000, []byte{0x51}))
	f.service.claimer = &fakeAssetClaimer{tx: claimTx}
	var broadcasts int
	f.service.broadcastClaim = func(context.Context, *wire.MsgTx,
		uint32) error {

		broadcasts++

		return nil
	}
	f.service.reserveClaim = func(context.Context, wire.OutPoint) error {
		return nil
	}
	bestBlocks := make(map[uint32]chainhash.Hash)
	f.service.bestBlockHash = func(_ context.Context, height uint32) (
		chainhash.Hash, error) {

		hash, ok := bestBlocks[height]
		if !ok {
			return chainhash.Hash{}, errors.New("no header")
		}

		return hash, nil
	}

	f.seedPublishedDeposit(t, "alice-1", 600, 10_000)
	f.backend.height = 210
	f.confirmSeededDeposit(t, "alice-1", 210)
	f.backend.height = 210 + 143
	_, err := f.service.Claim(ctx, "alice-1", testExternalV2Dest)
	require.NoError(t, err)
	require.Equal(t, 1, broadcasts)

	// The backend recorded the claim in a block that left the chain
	// while the daemon was down. However deep that height is, the claim
	// stays pending and goes to txconfirm again.
	claimHeight := f.backend.height + 1
	f.backend.transfers = append(f.backend.transfers, &tapsdk.AssetTransfer{
		TransferTxid:        claimTx.TxHash(),
		AnchorTxBlockHash:   [32]byte{2},
		AnchorTxBlockHeight: claimHeight,
	})
	f.backend.height = claimHeight + claimFinalityDepth
	bestBlocks[claimHeight] = chainhash.Hash{9}
	f.service.trackedClaims = make(map[chainhash.Hash]struct{})
	f.service.confirmClaims(ctx)
	claim, err := f.service.ClaimOf(ctx, "alice-1")
	require.NoError(t, err)
	require.Equal(t, db.AssetDepositClaiming, claim.Status)
	require.Equal(t, 2, broadcasts)

	// A height the chain backend has no header for decides nothing.
	delete(bestBlocks, claimHeight)
	f.service.confirmClaims(ctx)
	claim, err = f.service.ClaimOf(ctx, "alice-1")
	require.NoError(t, err)
	require.Equal(t, db.AssetDepositClaiming, claim.Status)

	// The claim confirms again, and the backend records its new block.
	f.backend.transfers[1].AnchorTxBlockHash = [32]byte{4}
	f.backend.transfers[1].AnchorTxBlockHeight = claimHeight + 2
	bestBlocks[claimHeight+2] = chainhash.Hash{4}
	f.service.confirmClaims(ctx)
	claim, err = f.service.ClaimOf(ctx, "alice-1")
	require.NoError(t, err)
	require.Equal(t, db.AssetDepositClaiming, claim.Status)

	f.backend.height = claimHeight + 2 + claimFinalityDepth - 1
	f.service.confirmClaims(ctx)
	claim, err = f.service.ClaimOf(ctx, "alice-1")
	require.NoError(t, err)
	require.Equal(t, db.AssetDepositClaimed, claim.Status)
}

// TestAssetDepositMultiIssuanceLifecycle walks a grouped-asset deposit holding
// three issuances through confirmation, boarding, and external V2 claiming.
func TestAssetDepositMultiIssuanceLifecycle(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)

	_, groupPub := btcec.PrivKeyFromBytes([]byte{0x77})
	groupKey, err := tapsdk.ParsePubKey(groupPub.SerializeCompressed())
	require.NoError(t, err)
	groupRef := tapsdk.AssetRefFromGroupKey(groupKey)
	f.assetRef = groupRef.String()
	f.terms.AssetRefs = []string{f.assetRef}
	f.backend.decoded[testExternalV2Dest] = &tapsdk.Address{
		Encoded:          testExternalV2Dest,
		AssetRef:         groupRef,
		ProofCourierAddr: testCourierAddr,
		AddressVersion:   tapsdk.AddressVersionV2,
	}

	issuances := []tapsdk.AssetID{{0x21}, {0x22}, {0x23}}
	amounts := []uint64{1_500, 1_200, 1_300}
	scriptKeys := make([]tapsdk.PubKey, 3)
	for i := range 3 {
		_, k := btcec.PrivKeyFromBytes([]byte{byte(0x31 + i)})
		scriptKeys[i], err = tapsdk.ParsePubKey(k.SerializeCompressed())
		require.NoError(t, err)
	}

	f.backend.proofsByIssuance = map[tapsdk.AssetID][]byte{
		issuances[0]: []byte("confirmed-proof-0"),
		issuances[1]: []byte("confirmed-proof-1"),
		issuances[2]: []byte("confirmed-proof-2"),
	}
	f.backend.transfers = []*tapsdk.AssetTransfer{{
		AnchorTxid: f.output.Hash.String(),
		Outputs: []tapsdk.TransferOutput{
			{
				AnchorOutpoint: tapsdk.Outpoint{
					Txid:  tapsdk.Hash(f.output.Hash),
					Index: f.output.Index,
				},
				IssuanceID: issuances[2],
				ScriptKey:  scriptKeys[2],
				Amount:     amounts[2],
			},
			{
				AnchorOutpoint: tapsdk.Outpoint{
					Txid:  tapsdk.Hash(f.output.Hash),
					Index: f.output.Index,
				},
				IssuanceID: issuances[0],
				ScriptKey:  scriptKeys[0],
				Amount:     amounts[0],
			},
			{
				AnchorOutpoint: tapsdk.Outpoint{
					Txid:  tapsdk.Hash(f.output.Hash),
					Index: f.output.Index,
				},
				IssuanceID: issuances[1],
				ScriptKey:  scriptKeys[1],
				Amount:     amounts[1],
			},
		},
	}}

	sigNone := make([]byte, 65)
	sigNone[64] = 0x02 // SIGHASH_NONE
	leaves := make([]db.AssetDepositLeaf, 3)
	for i := range 3 {
		leaves[i] = db.AssetDepositLeaf{
			IssuanceID: issuances[i],
			Amount:     amounts[i],
			ScriptKey:  scriptKeys[i][:],
			OPTrueWitness: [][]byte{
				sigNone,
			},
		}
	}
	published := f.seedPublishedDeposit(
		t, "multi-1", 4_000, 10_000, leaves...,
	)
	require.Equal(t, db.AssetDepositPublished, published.Status)
	require.Len(t, published.EffectiveLeaves(), 3)

	// Confirm the multi-issuance deposit and verify every leaf's proof is
	// matched and persisted.
	f.backend.utxos = map[string]*tapsdk.ManagedUtxo{
		f.output.String(): {
			OutPoint: tapsdk.Outpoint{
				Txid:  tapsdk.Hash(f.output.Hash),
				Index: f.output.Index,
			},
			AmtSat: 10_000,
			Assets: []*tapsdk.AssetRecord{
				{
					AssetRef: groupRef,
					Genesis: tapsdk.IssuanceGenesis{
						IssuanceID: issuances[0],
					},
					ScriptKey: tapsdk.ScriptKey{
						PubKey: scriptKeys[0],
					},
					Amount: amounts[0],
				},
				{
					AssetRef: groupRef,
					Genesis: tapsdk.IssuanceGenesis{
						IssuanceID: issuances[1],
					},
					ScriptKey: tapsdk.ScriptKey{
						PubKey: scriptKeys[1],
					},
					Amount: amounts[1],
				},
				{
					AssetRef: groupRef,
					Genesis: tapsdk.IssuanceGenesis{
						IssuanceID: issuances[2],
					},
					ScriptKey: tapsdk.ScriptKey{
						PubKey: scriptKeys[2],
					},
					Amount: amounts[2],
				},
			},
		},
	}
	confirmedLeaves := make([]db.AssetDepositLeaf, 3)
	for i := range 3 {
		confirmedLeaves[i] = leaves[i]
		confirmedLeaves[i].ProofFile =
			f.backend.proofsByIssuance[issuances[i]]
	}
	require.NoError(
		t, f.store.MarkAssetDepositConfirmedLeaves(
			ctx, "multi-1", confirmedLeaves, 300,
		),
	)

	// Boarding passes all 3 issuance leaves with SIGHASH_NONE witnesses.
	_, err = f.service.Board(ctx, "multi-1")
	require.NoError(t, err)
	require.Len(t, f.boardings, 1)
	boardReq := f.boardings[0].Boarding.Request
	require.Equal(t, f.assetRef, boardReq.AssetRef)
	require.EqualValues(t, 4_000, boardReq.AssetAmount)
	require.Len(t, boardReq.AssetLeaves, 3)
	require.Empty(t, boardReq.AssetProof)
	for i := range 3 {
		require.Equal(
			t, f.backend.proofsByIssuance[issuances[i]],
			boardReq.AssetLeaves[i].Proof,
		)
		require.Equal(
			t, leaves[i].OPTrueWitness,
			boardReq.AssetLeaves[i].Witness,
		)
	}

	// Unilateral claim spends all 3 direct-boarding issuance leaves via
	// the backend signer directly to testExternalV2Dest.
	claimTx := wire.NewMsgTx(3)
	claimTx.AddTxIn(&wire.TxIn{PreviousOutPoint: f.output})
	claimTx.AddTxOut(wire.NewTxOut(10_000, []byte{0x51}))
	claimer := &fakeAssetClaimer{tx: claimTx}
	f.service.claimer = claimer
	f.service.broadcastClaim = func(context.Context, *wire.MsgTx,
		uint32) error {

		return nil
	}
	f.service.reserveClaim = func(context.Context, wire.OutPoint) error {
		return nil
	}
	f.backend.height = 300 + 143
	_, err = f.service.Claim(ctx, "multi-1", testExternalV2Dest)
	require.NoError(t, err)
	require.Equal(t, testExternalV2Dest, claimer.request.DestinationAddress)
	require.Len(t, claimer.request.Inputs, 3)
	for i := range 3 {
		require.Equal(t, amounts[i], claimer.request.Inputs[i].Amount)
		require.True(t, claimer.request.Inputs[i].UseBackendSigner)
		require.Empty(t, claimer.request.Inputs[i].OPTrueWitness)
		require.Equal(
			t, f.backend.proofsByIssuance[issuances[i]],
			claimer.request.Inputs[i].ProofFile,
		)
	}
}
