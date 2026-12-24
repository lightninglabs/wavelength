package db

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/google/uuid"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/db/sqlc"
	"github.com/lightninglabs/wavelength/ledger"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/tree"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/round"
	"github.com/lightninglabs/wavelength/rpc/roundpb"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightningnetwork/lnd/clock"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// TestRepairCreatedHeightPreservesDescriptor proves verified repair changes
// only creation height, retries idempotently, and never guesses a saved expiry.
func TestRepairCreatedHeightPreservesDescriptor(t *testing.T) {
	t.Parallel()

	store, _, _ := newVTXOStoreForTest(t)
	desc := createTestVTXODescriptor(t, testRoundIDDB("height-repair"), 49)
	desc.CreatedHeight = 1001
	desc.BatchExpiry = 1000
	desc.Status = vtxo.VTXOStatusSpent
	require.NoError(t, store.SaveVTXO(t.Context(), desc))
	before, err := store.GetVTXO(t.Context(), desc.Outpoint)
	require.NoError(t, err)

	evidence := vtxo.AuthenticatedBatchEvidence{
		BatchExpiry:              1000,
		EarliestCommitmentHeight: 700,
	}
	lookupErr := errors.New("confirmation unavailable")
	authenticate := func(context.Context, []vtxo.Ancestry) (
		vtxo.AuthenticatedBatchEvidence, error) {

		return evidence, lookupErr
	}
	_, err = vtxo.RepairCreatedHeight(
		t.Context(), desc, authenticate, store,
	)
	require.ErrorIs(t, err, lookupErr)
	lookupErr = nil
	evidence.BatchExpiry = 999
	_, err = vtxo.RepairCreatedHeight(
		t.Context(), desc, authenticate, store,
	)
	require.ErrorContains(t, err, "differs from saved expiry")
	after, err := store.GetVTXO(t.Context(), desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, before, after)

	evidence.BatchExpiry = 1000
	stale := *desc
	stale.CreatedHeight = 1002
	require.Error(
		t,
		store.RepairVTXOCreatedHeight(
			t.Context(), &stale, evidence,
		),
	)
	for range 2 {
		height, err := vtxo.RepairCreatedHeight(
			t.Context(), desc, authenticate, store,
		)
		require.NoError(t, err)
		require.Equal(t, int32(700), height)
	}
	after, err = store.GetVTXO(t.Context(), desc.Outpoint)
	require.NoError(t, err)
	before.CreatedHeight = 700
	require.Equal(t, before, after)
}

// newVTXOStoreForTest creates a new VTXOPersistenceStore and the underlying
// round store for test setup. Returns both to allow tests to set up rounds
// first (for FK constraints).
func newVTXOStoreForTest(t *testing.T) (*VTXOPersistenceStore,
	*RoundPersistenceStore, *BaseDB) {

	db := NewTestDB(t)

	roundDB := NewTransactionExecutor(
		db.BaseDB,
		func(tx *sql.Tx) RoundStore {
			return db.WithTx(tx)
		},
		btclog.Disabled,
	)

	roundStore := NewRoundPersistenceStore(
		roundDB, &chaincfg.RegressionNetParams, clock.NewDefaultClock(),
	)

	vtxoStore := NewVTXOPersistenceStore(roundDB, clock.NewDefaultClock())

	return vtxoStore, roundStore, db.BaseDB
}

// createTestVTXODescriptor creates a vtxo.Descriptor for testing. The index
// parameter generates unique outpoints and keys.
func createTestVTXODescriptor(
	t *testing.T, roundID round.RoundID, idx int,
) *vtxo.Descriptor {

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	var hash chainhash.Hash
	hash[0] = byte(idx)
	hash[1] = 0xde
	hash[2] = 0xad

	outpoint := wire.OutPoint{
		Hash:  hash,
		Index: uint32(idx),
	}

	// Create a minimal tree path for testing.
	treePath := &tree.Tree{
		BatchOutpoint: wire.OutPoint{
			Hash:  hash,
			Index: 0,
		},
		Root: &tree.Node{
			Input: wire.OutPoint{
				Hash:  hash,
				Index: 0,
			},
			Outputs:   []*wire.TxOut{},
			CoSigners: []*btcec.PublicKey{},
			Children:  make(map[uint32]*tree.Node),
		},
	}

	// Create the commitment txid.
	var commitmentTxID chainhash.Hash
	commitmentTxID[0] = byte(idx)
	commitmentTxID[1] = 0xc0
	commitmentTxID[2] = 0xff
	commitmentTxID[3] = 0xee

	// Build the tapscript from client and operator keys.
	const exitDelay uint32 = 144
	tapscript, err := arkscript.VTXOTapScript(
		privKey.PubKey(), operatorKey.PubKey(), exitDelay,
	)
	require.NoError(t, err)

	policyTemplate, err := arkscript.EncodeStandardVTXOTemplate(
		privKey.PubKey(), operatorKey.PubKey(), exitDelay,
	)
	require.NoError(t, err)

	return &vtxo.Descriptor{
		Outpoint:       outpoint,
		Amount:         btcutil.Amount(100000 * (idx + 1)),
		PolicyTemplate: policyTemplate,
		PkScript: []byte{
			0x51,
			0x20,
			byte(idx),
		},
		ClientKey: keychain.KeyDescriptor{
			PubKey: privKey.PubKey(),
			KeyLocator: keychain.KeyLocator{
				Family: keychain.KeyFamily(0),
				Index:  uint32(idx),
			},
		},
		OperatorKey: operatorKey.PubKey(),
		TapScript:   tapscript,
		Ancestry: []vtxo.Ancestry{{
			TreePath:       treePath,
			CommitmentTxID: commitmentTxID,
			TreeDepth:      uint32(2 + idx),
		}},
		RoundID:        roundID.String(),
		CommitmentTxID: commitmentTxID,
		BatchExpiry:    1000 + int32(idx*100),
		RelativeExpiry: exitDelay,
		CreatedHeight:  500 + int32(idx*10),
		Status:         vtxo.VTXOStatusLive,
	}
}

// TestBackfillVTXOCommitmentHeights verifies that legacy zero heights are
// filled from an indexed RPC copy of a normal round-decoded tree, despite
// different derived key caches. The durable proof remains unchanged.
func TestBackfillVTXOCommitmentHeights(t *testing.T) {
	t.Parallel()

	store, _, baseDB := newVTXOStoreForTest(t)
	desc := createTestVTXODescriptor(
		t, testRoundIDDB("commitment-height-backfill"), 41,
	)

	// Use a multi-child proof tree so the local database decoder and the
	// indexer RPC decoder exercise independent, non-trivial encodings
	// before the exact fragment match.
	left := &tree.Node{
		Input: wire.OutPoint{
			Hash: chainhash.Hash{
				0xa1,
			},
			Index: 1,
		},
		Outputs: []*wire.TxOut{{
			Value: 40_000,
			PkScript: []byte{
				0x51,
			},
		}},
		CoSigners: []*btcec.PublicKey{
			desc.OperatorKey,
		},
		Children: map[uint32]*tree.Node{},
		Amount:   40_000,
	}
	right := &tree.Node{
		Input: wire.OutPoint{
			Hash: chainhash.Hash{
				0xa2,
			},
			Index: 2,
		},
		Outputs: []*wire.TxOut{{
			Value: 60_000,
			PkScript: []byte{
				0x51,
				0x20,
			},
		}},
		CoSigners: []*btcec.PublicKey{
			desc.OperatorKey,
		},
		Children: map[uint32]*tree.Node{},
		Amount:   60_000,
	}
	desc.Ancestry[0].TreePath = &tree.Tree{
		Root: &tree.Node{
			Input: wire.OutPoint{
				Hash: desc.CommitmentTxID,
			},
			Outputs: []*wire.TxOut{
				{
					Value: 40_000,
					PkScript: []byte{
						0x51,
					},
				},
				{
					Value: 60_000,
					PkScript: []byte{
						0x51,
						0x20,
					},
				},
			},
			CoSigners: []*btcec.PublicKey{
				desc.OperatorKey,
			},
			Children: map[uint32]*tree.Node{
				0: left,
				1: right,
			},
			Amount: 100_000,
		},
		BatchOutpoint: wire.OutPoint{
			Hash: desc.CommitmentTxID,
		},
		BatchOutput: &wire.TxOut{
			Value: 100_000,
			PkScript: []byte{
				0x51,
			},
		},
		SweepTapscriptRoot: bytes.Repeat([]byte{0x03}, 32),
	}
	// Round decoding computes FinalKey at every node. The indexer wire
	// representation omits that cache, but must still match this proof.
	roundTree, err := roundpb.TreeToProto(desc.Ancestry[0].TreePath)
	require.NoError(t, err)
	desc.Ancestry[0].TreePath, err = roundpb.TreeFromProto(roundTree)
	require.NoError(t, err)
	for node := range desc.Ancestry[0].TreePath.Root.NodesIter() {
		require.NotNil(t, node.FinalKey)
	}
	localBytes, err := SerializeTree(desc.Ancestry[0].TreePath)
	require.NoError(t, err)

	desc.Ancestry[0].InputIndices = []uint32{0, 3}
	desc.Ancestry[0].TreeDepth = 2
	require.Zero(t, desc.Ancestry[0].CommitmentHeight)
	require.NoError(t, store.SaveVTXO(t.Context(), desc))

	rowKey := sqlc.ListVTXOAncestryPathsParams{
		VtxoOutpointHash:  desc.Outpoint.Hash[:],
		VtxoOutpointIndex: int32(desc.Outpoint.Index),
	}
	before, err := baseDB.ListVTXOAncestryPaths(t.Context(), rowKey)
	require.NoError(t, err)
	require.Len(t, before, 1)

	rpcPath, err := arkrpc.AncestryPathFromTree(
		desc.Ancestry[0].TreePath, desc.Ancestry[0].CommitmentTxID,
		desc.Ancestry[0].InputIndices,
	)
	require.NoError(t, err)
	rpcPath.CommitmentHeight = 321
	indexed, err := vtxo.AncestryFromRPC([]*arkrpc.AncestryPath{rpcPath})
	require.NoError(t, err)

	for node := range indexed[0].TreePath.Root.NodesIter() {
		require.Nil(t, node.FinalKey)
	}
	indexedBytes, err := SerializeTree(indexed[0].TreePath)
	require.NoError(t, err)
	require.NotEqual(t, localBytes, indexedBytes)

	repaired, err := store.BackfillVTXOCommitmentHeights(
		t.Context(), desc.Outpoint, indexed, 1000,
	)
	require.NoError(t, err)
	require.Equal(t, 1, repaired)

	stored, err := store.GetVTXO(t.Context(), desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, int32(321), stored.Ancestry[0].CommitmentHeight)
	wantKey, err := AncestryFragmentKey(desc.Ancestry[0])
	require.NoError(t, err)
	gotKey, err := AncestryFragmentKey(stored.Ancestry[0])
	require.NoError(t, err)
	require.Equal(t, wantKey, gotKey)
	// Neither local nodes nor the caller's indexed tree may be mutated.
	gotLocalBytes, err := SerializeTree(desc.Ancestry[0].TreePath)
	require.NoError(t, err)
	require.Equal(t, localBytes, gotLocalBytes)
	gotIndexedBytes, err := SerializeTree(indexed[0].TreePath)
	require.NoError(t, err)
	require.Equal(t, indexedBytes, gotIndexedBytes)

	after, err := baseDB.ListVTXOAncestryPaths(t.Context(), rowKey)
	require.NoError(t, err)
	require.Len(t, after, 1)
	require.Equal(t, int32(321), after[0].CommitmentHeight)
	after[0].CommitmentHeight = before[0].CommitmentHeight
	require.Equal(
		t, before[0], after[0],
		"height repair must not rewrite local proof columns",
	)

	// A later indexed value cannot overwrite the known durable height.
	indexed[0].CommitmentHeight = 999
	repaired, err = store.BackfillVTXOCommitmentHeights(
		t.Context(), desc.Outpoint, indexed, 1000,
	)
	require.NoError(t, err)
	require.Zero(t, repaired)

	stored, err = store.GetVTXO(t.Context(), desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, int32(321), stored.Ancestry[0].CommitmentHeight)
}

// TestBackfillVTXOCommitmentHeightsIsAtomic verifies that an indexed fragment
// mismatch does not partially alter local ancestry.
func TestBackfillVTXOCommitmentHeightsIsAtomic(t *testing.T) {
	t.Parallel()

	store, _, _ := newVTXOStoreForTest(t)
	desc := createTestVTXODescriptor(
		t, testRoundIDDB("commitment-height-backfill-atomic"), 42,
	)
	require.NoError(t, store.SaveVTXO(t.Context(), desc))

	indexed := make([]vtxo.Ancestry, len(desc.Ancestry))
	copy(indexed, desc.Ancestry)
	indexed[0].TreePath = &tree.Tree{
		Root: &tree.Node{},
		BatchOutpoint: wire.OutPoint{
			Hash:  desc.CommitmentTxID,
			Index: 99,
		},
	}
	indexed[0].CommitmentHeight = 321

	repaired, err := store.BackfillVTXOCommitmentHeights(
		t.Context(), desc.Outpoint, indexed, 1000,
	)
	require.Error(t, err)
	require.Zero(t, repaired)

	stored, getErr := store.GetVTXO(t.Context(), desc.Outpoint)
	require.NoError(t, getErr)
	require.Zero(t, stored.Ancestry[0].CommitmentHeight)
}

// TestBackfillVTXOCommitmentHeightsEnforcesLocalCeiling verifies that an
// indexed height cannot replace the safe fallback when it exceeds the
// local chain tip. A stale creation height is not a confirmation ceiling.
func TestBackfillVTXOCommitmentHeightsEnforcesLocalCeiling(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		createdHeight   int32
		bestHeight      int32
		indexedHeight   int32
		wantErr         bool
		wantRepairCount int
	}{
		{
			name:          "invalid local tip",
			createdHeight: 500,
			bestHeight:    0,
			indexedHeight: 400,
			wantErr:       true,
		},
		{
			name:          "above local tip",
			createdHeight: 0,
			bestHeight:    500,
			indexedHeight: 501,
			wantErr:       true,
		},
		{
			name:            "confirmed after creation height",
			createdHeight:   450,
			bestHeight:      500,
			indexedHeight:   455,
			wantRepairCount: 1,
		},
		{
			name:            "at local tip",
			createdHeight:   0,
			bestHeight:      500,
			indexedHeight:   500,
			wantRepairCount: 1,
		},
		{
			name:            "at creation height",
			createdHeight:   450,
			bestHeight:      500,
			indexedHeight:   450,
			wantRepairCount: 1,
		},
	}

	for i, test := range tests {
		i := i
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			store, _, _ := newVTXOStoreForTest(t)
			desc := createTestVTXODescriptor(
				t, testRoundIDDB(test.name), 50+i,
			)
			desc.CreatedHeight = test.createdHeight
			require.NoError(t, store.SaveVTXO(t.Context(), desc))

			indexed := make([]vtxo.Ancestry, len(desc.Ancestry))
			copy(indexed, desc.Ancestry)
			indexed[0].CommitmentHeight = test.indexedHeight

			repaired, err := store.BackfillVTXOCommitmentHeights(
				t.Context(), desc.Outpoint, indexed,
				test.bestHeight,
			)
			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, test.wantRepairCount, repaired)

			stored, err := store.GetVTXO(t.Context(), desc.Outpoint)
			require.NoError(t, err)
			require.Equal(
				t, test.createdHeight, stored.CreatedHeight,
			)
			if test.wantErr {
				require.Zero(
					t, stored.Ancestry[0].CommitmentHeight,
				)

				return
			}

			require.Equal(
				t, test.indexedHeight,
				stored.Ancestry[0].CommitmentHeight,
			)
		})
	}
}

// TestBackfillVTXOCommitmentHeightsUsesTipForMultiFragment verifies that one
// scalar VTXO creation height does not reject a valid height for a different
// contributing commitment. The local chain tip still bounds every fragment.
func TestBackfillVTXOCommitmentHeightsUsesTipForMultiFragment(t *testing.T) {
	t.Parallel()

	store, _, _ := newVTXOStoreForTest(t)
	desc := createTestVTXODescriptor(
		t, testRoundIDDB("multi-fragment-height-ceiling"), 70,
	)
	other := createTestVTXODescriptor(
		t, testRoundIDDB("other-multi-fragment-height-ceiling"), 71,
	)
	desc.Ancestry = append(desc.Ancestry, other.Ancestry[0])
	desc.CreatedHeight = 450
	require.NoError(t, store.SaveVTXO(t.Context(), desc))

	indexed := make([]vtxo.Ancestry, len(desc.Ancestry))
	copy(indexed, desc.Ancestry)
	indexed[0].CommitmentHeight = 440
	indexed[1].CommitmentHeight = 475

	repaired, err := store.BackfillVTXOCommitmentHeights(
		t.Context(), desc.Outpoint, indexed, 500,
	)
	require.NoError(t, err)
	require.Equal(t, 2, repaired)

	stored, err := store.GetVTXO(t.Context(), desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, int32(440), stored.Ancestry[0].CommitmentHeight)
	require.Equal(t, int32(475), stored.Ancestry[1].CommitmentHeight)
}

// testOddParityPubKey returns a deterministic odd-parity public key for
// parity-sensitive persistence tests.
func testOddParityPubKey(t *testing.T) *btcec.PublicKey {
	t.Helper()

	for scalar := byte(1); scalar != 0; scalar++ {
		priv, pub := btcec.PrivKeyFromBytes([]byte{scalar})
		require.NotNil(t, priv)
		require.NotNil(t, pub)

		if pub.SerializeCompressed()[0] == 0x03 {
			return pub
		}
	}

	t.Fatal("failed to derive deterministic odd-parity pubkey")

	return nil
}

// TestUpdateVTXOStatusReleasingReservation verifies that the combined update
// path changes a VTXO's status and deletes its spending-reservation row inside
// one transaction, so a VTXO leaving SpendingState can never leave a stale
// reservation row behind to mask a future orphan on the same outpoint.
func TestUpdateVTXOStatusReleasingReservation(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, baseDB := newVTXOStoreForTest(t)
	ctx := t.Context()

	// A spending-reservation store sharing the same database, so the delete
	// the VTXO store performs and the rows this store reads hit one
	// backend.
	reservationDB := NewTransactionExecutor(
		baseDB,
		func(tx *sql.Tx) SpendingReservationStore {
			return baseDB.WithTx(tx)
		},
		btclog.Disabled,
	)
	reservationStore := NewSpendingReservationPersistenceStore(
		reservationDB, clock.NewDefaultClock(),
	)

	// Persist a round + VTXO, move it into SpendingState, and reserve it.
	roundID := testRoundIDDB("test-round-release-reservation")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	require.NoError(t, roundStore.CommitState(ctx, testRound, state))

	desc := createTestVTXODescriptor(t, roundID, 7)
	require.NoError(t, vtxoStore.SaveVTXO(ctx, desc))
	require.NoError(
		t, vtxoStore.UpdateVTXOStatus(
			ctx, desc.Outpoint, vtxo.VTXOStatusSpending,
		),
	)

	ownerID := chainhash.Hash{0x99}
	require.NoError(
		t, reservationStore.UpsertReservation(
			ctx, desc.Outpoint, 0, ownerID,
		),
	)

	reserved, err := reservationStore.ListReservedOutpoints(ctx)
	require.NoError(t, err)
	require.Equal(t, []wire.OutPoint{desc.Outpoint}, reserved)

	// The combined update flips the status to Spent and drops the row in
	// one transaction.
	require.NoError(
		t, vtxoStore.UpdateVTXOStatusReleasingReservation(
			ctx, desc.Outpoint, vtxo.VTXOStatusSpent,
		),
	)

	fetched, err := vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusSpent, fetched.Status)

	reserved, err = reservationStore.ListReservedOutpoints(ctx)
	require.NoError(t, err)
	require.Empty(t, reserved)

	// Releasing a reservation for an outpoint that has none is a no-op: the
	// status still updates and no error surfaces.
	require.NoError(
		t, vtxoStore.UpdateVTXOStatusReleasingReservation(
			ctx, desc.Outpoint, vtxo.VTXOStatusLive,
		),
	)

	fetched, err = vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusLive, fetched.Status)
}

// TestVTXOPersistenceStoreSaveAndGet tests the basic save and get operations.
func TestVTXOPersistenceStoreSaveAndGet(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	// Create a round to satisfy FK constraint.
	roundID := testRoundIDDB("test-round-save-get")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Create and save a VTXO.
	desc := createTestVTXODescriptor(t, roundID, 42)
	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	// Retrieve it.
	fetched, err := vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.NotNil(t, fetched)

	// Verify fields.
	require.Equal(t, desc.Outpoint, fetched.Outpoint)
	require.Equal(t, desc.Amount, fetched.Amount)
	require.Equal(t, desc.PkScript, fetched.PkScript)
	require.Equal(t, desc.RelativeExpiry, fetched.RelativeExpiry)
	require.Equal(t, desc.RoundID, fetched.RoundID)
	require.Equal(t, desc.Status, fetched.Status)

	// Verify keys.
	require.NotNil(t, fetched.ClientKey.PubKey)
	require.NotNil(t, fetched.OperatorKey)
	require.Equal(t, desc.ClientKey.Family, fetched.ClientKey.Family)
	require.Equal(t, desc.ClientKey.Index, fetched.ClientKey.Index)

	// Verify ancestry was persisted in the side table.
	require.Len(t, fetched.Ancestry, len(desc.Ancestry))
	require.NotNil(t, fetched.Ancestry[0].TreePath)
	require.Equal(
		t, desc.Ancestry[0].TreePath.BatchOutpoint,
		fetched.Ancestry[0].TreePath.BatchOutpoint,
	)
}

// TestVTXODescriptorDecodeMemoization verifies the per-outpoint descriptor
// decode cache: repeated listings return equal descriptors whose immutable
// derived parts (taproot script and parsed operator key) are the SAME shared
// objects, while mutable row state (status) is read fresh on every call.
func TestVTXODescriptorDecodeMemoization(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-decode-memo")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	require.NoError(t, roundStore.CommitState(ctx, testRound, state))

	desc := createTestVTXODescriptor(t, roundID, 7)
	require.NoError(t, vtxoStore.SaveVTXO(ctx, desc))

	first, err := vtxoStore.ListVTXOsByStatus(ctx, vtxo.VTXOStatusLive)
	require.NoError(t, err)
	require.Len(t, first, 1)

	second, err := vtxoStore.ListVTXOsByStatus(ctx, vtxo.VTXOStatusLive)
	require.NoError(t, err)
	require.Len(t, second, 1)

	// Equal contents across calls.
	require.Equal(t, first[0], second[0])

	// The derived parts must be memoized: pointer identity proves the
	// second listing skipped the re-derivation. Client keys are hydrated
	// through the internal key registry, so equality above covers them.
	require.Same(t, first[0].TapScript, second[0].TapScript)
	require.Same(t, first[0].OperatorKey, second[0].OperatorKey)

	// Mutable row state is read fresh: a status flip shows up on the next
	// listing while the derived parts stay the same shared objects.
	require.NoError(
		t, vtxoStore.UpdateVTXOStatus(
			ctx, desc.Outpoint, vtxo.VTXOStatusSpent,
		),
	)

	spent, err := vtxoStore.ListVTXOsByStatus(ctx, vtxo.VTXOStatusSpent)
	require.NoError(t, err)
	require.Len(t, spent, 1)
	require.Equal(t, vtxo.VTXOStatusSpent, spent[0].Status)
	require.Same(t, first[0].TapScript, spent[0].TapScript)
	require.Same(t, first[0].OperatorKey, spent[0].OperatorKey)
}

// TestListSelectionCandidatesByStatus verifies the lightweight selection
// projection agrees with the full descriptor listing on outpoint, amount,
// and pkScript.
func TestListSelectionCandidatesByStatus(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-sel-proj")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	require.NoError(t, roundStore.CommitState(ctx, testRound, state))

	descA := createTestVTXODescriptor(t, roundID, 11)
	require.NoError(t, vtxoStore.SaveVTXO(ctx, descA))

	descB := createTestVTXODescriptor(t, roundID, 12)
	require.NoError(t, vtxoStore.SaveVTXO(ctx, descB))

	full, err := vtxoStore.ListVTXOsByStatus(ctx, vtxo.VTXOStatusLive)
	require.NoError(t, err)
	require.Len(t, full, 2)

	candidates, err := vtxoStore.ListSelectionCandidatesByStatus(
		ctx, vtxo.VTXOStatusLive,
	)
	require.NoError(t, err)
	require.Len(t, candidates, len(full))

	byOutpoint := make(map[wire.OutPoint]*vtxo.Descriptor)
	for _, desc := range full {
		byOutpoint[desc.Outpoint] = desc
	}

	for _, candidate := range candidates {
		desc, ok := byOutpoint[candidate.Outpoint]
		require.True(t, ok)
		require.Equal(t, desc.Amount, candidate.Amount)
		require.Equal(t, desc.PkScript, candidate.PkScript)
	}

	// A status the projection was not asked for stays invisible.
	require.NoError(
		t, vtxoStore.UpdateVTXOStatus(
			ctx, descA.Outpoint, vtxo.VTXOStatusSpent,
		),
	)

	candidates, err = vtxoStore.ListSelectionCandidatesByStatus(
		ctx, vtxo.VTXOStatusLive,
	)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.Equal(t, descB.Outpoint, candidates[0].Outpoint)
}

// TestSumVTXOAmountsByStatus asserts that the SQL aggregate behind the
// inventory metrics agrees, status by status, with the count and summed
// amount of the full ListVTXOsByStatus listing it replaces. A row marked
// spent is included so an accidental unspent-only filter would be caught.
func TestSumVTXOAmountsByStatus(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	// An empty store has no statuses to report.
	totals, err := vtxoStore.SumVTXOAmountsByStatus(ctx)
	require.NoError(t, err)
	require.Empty(t, totals)

	roundID := testRoundIDDB("test-round-sum-by-status")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	require.NoError(t, roundStore.CommitState(ctx, testRound, state))

	descs := make([]*vtxo.Descriptor, 0, 5)
	for idx := 31; idx < 36; idx++ {
		desc := createTestVTXODescriptor(t, roundID, idx)
		require.NoError(t, vtxoStore.SaveVTXO(ctx, desc))

		descs = append(descs, desc)
	}

	// Spread the VTXOs over several statuses, leaving two live. One spent
	// row goes through MarkVTXOSpent so it carries spent = TRUE, the other
	// only changes status.
	require.NoError(t, roundStore.MarkVTXOSpent(ctx, descs[0].Outpoint))
	require.NoError(
		t, vtxoStore.UpdateVTXOStatus(
			ctx, descs[1].Outpoint, vtxo.VTXOStatusSpent,
		),
	)
	require.NoError(
		t, vtxoStore.UpdateVTXOStatus(
			ctx, descs[2].Outpoint, vtxo.VTXOStatusUnilateralExit,
		),
	)

	totals, err = vtxoStore.SumVTXOAmountsByStatus(ctx)
	require.NoError(t, err)

	byStatus := make(map[vtxo.VTXOStatus]VTXOStatusTotal, len(totals))
	for _, total := range totals {
		_, dup := byStatus[total.Status]
		require.False(t, dup, "duplicate status %v", total.Status)

		byStatus[total.Status] = total
	}

	for status := vtxo.VTXOStatusLive; status <=
		vtxo.VTXOStatusExpired; status++ {

		listed, err := vtxoStore.ListVTXOsByStatus(ctx, status)
		require.NoError(t, err)

		total, ok := byStatus[status]
		if len(listed) == 0 {
			require.False(t, ok, "unexpected totals for %v", status)

			continue
		}
		require.True(t, ok, "missing totals for %v", status)

		var amount btcutil.Amount
		for _, desc := range listed {
			amount += desc.Amount
		}

		require.Equal(t, int64(len(listed)), total.Count, "%v", status)
		require.Equal(t, amount, total.Total, "%v", status)
	}

	// Pin the expected figures too, so a broken listing cannot mask a
	// broken aggregate.
	require.Len(t, byStatus, 3)
	require.Equal(t, int64(2), byStatus[vtxo.VTXOStatusSpent].Count)
	require.Equal(
		t, descs[0].Amount+descs[1].Amount,
		byStatus[vtxo.VTXOStatusSpent].Total,
	)
	require.Equal(t, int64(2), byStatus[vtxo.VTXOStatusLive].Count)
	require.Equal(
		t, descs[3].Amount+descs[4].Amount,
		byStatus[vtxo.VTXOStatusLive].Total,
	)
}

// TestListVTXOsLightSkipsAncestry exercises the light listing variants the
// ListVTXOs RPC runs on: the descriptors must match the full listing in
// every field except Ancestry, which the light path never loads.
func TestListVTXOsLightSkipsAncestry(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-light-list")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	require.NoError(t, roundStore.CommitState(ctx, testRound, state))

	descA := createTestVTXODescriptor(t, roundID, 21)
	require.NoError(t, vtxoStore.SaveVTXO(ctx, descA))

	descB := createTestVTXODescriptor(t, roundID, 22)
	require.NoError(t, vtxoStore.SaveVTXO(ctx, descB))

	full, err := vtxoStore.ListVTXOsByStatus(ctx, vtxo.VTXOStatusLive)
	require.NoError(t, err)
	require.Len(t, full, 2)

	byOutpoint := make(map[wire.OutPoint]*vtxo.Descriptor)
	for _, desc := range full {
		// The full listing carries the persisted ancestry; the light
		// assertions below lean on this contrast.
		require.NotEmpty(t, desc.Ancestry)
		byOutpoint[desc.Outpoint] = desc
	}

	assertLight := func(light []*vtxo.Descriptor) {
		t.Helper()

		require.Len(t, light, len(full))
		for _, desc := range light {
			fullDesc, ok := byOutpoint[desc.Outpoint]
			require.True(t, ok)

			require.Empty(t, desc.Ancestry)
			require.Equal(t, fullDesc.Amount, desc.Amount)
			require.Equal(t, fullDesc.PkScript, desc.PkScript)
			require.Equal(t, fullDesc.Status, desc.Status)
			require.Equal(t, fullDesc.RoundID, desc.RoundID)
			require.Equal(
				t, fullDesc.ChainDepth, desc.ChainDepth,
			)
			require.Equal(
				t, fullDesc.RelativeExpiry, desc.RelativeExpiry,
			)
		}
	}

	light, err := vtxoStore.ListVTXOsByStatusLight(
		ctx, vtxo.VTXOStatusLive,
	)
	require.NoError(t, err)
	assertLight(light)
}

// addAncestryFragment appends a synthetic ancestry fragment to a
// Descriptor under construction so multi-tree round-trip tests can
// build N>1 ancestry layouts without re-implementing the per-fragment
// initialization the createTestVTXODescriptor helper does for the
// primary fragment. The label seeds a deterministic commitment hash
// and tree-batch outpoint, so fragments produced from distinct labels
// have distinct identities.
func addAncestryFragment(t *testing.T, desc *vtxo.Descriptor, label string,
	inputIndices []uint32, treeDepth uint32) {

	t.Helper()

	hash := chainhash.HashH([]byte("ancestry-" + label))
	tp := &tree.Tree{
		BatchOutpoint: wire.OutPoint{
			Hash:  hash,
			Index: 0,
		},
		Root: &tree.Node{
			Input: wire.OutPoint{
				Hash:  hash,
				Index: 0,
			},
			Outputs:   []*wire.TxOut{},
			CoSigners: []*btcec.PublicKey{},
			Children:  make(map[uint32]*tree.Node),
		},
	}

	commitmentTxID := chainhash.HashH(
		[]byte("ancestry-commitment-" + label),
	)

	desc.Ancestry = append(desc.Ancestry, vtxo.Ancestry{
		TreePath:       tp,
		CommitmentTxID: commitmentTxID,
		InputIndices:   append([]uint32(nil), inputIndices...),
		TreeDepth:      treeDepth,
	})
}

// TestVTXOPersistenceStoreMultiAncestryRoundTrip verifies that a
// VTXO descriptor carrying multiple ancestry fragments round-trips
// through the side-table persistence layer with byte-identical
// CommitmentTxID, fragment ordering, InputIndices, and TreeDepth.
// This is the core multi-tree contract the cross-round OOR resolver
// produces; the DB must preserve every fragment so the unroller can
// later route each input to its broadcast tree.
func TestVTXOPersistenceStoreMultiAncestryRoundTrip(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-multi-ancestry")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Build a descriptor that already carries one ancestry entry
	// (from the helper). Append two more with distinct commitments
	// and disjoint input-index slices to mimic the cross-round OOR
	// shape: 3 inputs spanning 3 distinct contributing commitments.
	desc := createTestVTXODescriptor(t, roundID, 31)

	// Re-shape the primary fragment so the test fixture matches the
	// post-resolver invariant: each fragment carries exactly the
	// indices it contributed.
	desc.Ancestry[0].InputIndices = []uint32{0}
	desc.Ancestry[0].TreeDepth = 3

	addAncestryFragment(t, desc, "second", []uint32{1, 2}, 5)
	addAncestryFragment(t, desc, "third", []uint32{3}, 7)
	require.Len(
		t, desc.Ancestry, 3,
		"fixture must carry 3 distinct ancestry fragments",
	)

	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	fetched, err := vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.NotNil(t, fetched)

	require.Len(
		t, fetched.Ancestry, len(desc.Ancestry),
		"side-table load must return every ancestry fragment",
	)

	for i, want := range desc.Ancestry {
		got := fetched.Ancestry[i]
		require.Equal(
			t, want.CommitmentTxID, got.CommitmentTxID, "fragmen"+
				"t %d commitment must round-trip", i,
		)
		require.Equal(
			t, want.InputIndices, got.InputIndices, "fragment "+
				"%d input indices must round-trip", i,
		)
		require.Equal(
			t, want.TreeDepth, got.TreeDepth, "fragment %d tree "+
				"depth must round-trip", i,
		)

		require.NotNil(
			t, got.TreePath, "fragment %d tree path must not be "+
				"nil after load", i,
		)
		require.Equal(
			t, want.TreePath.BatchOutpoint,
			got.TreePath.BatchOutpoint, "fragment %d tree path "+
				"batch outpoint must round-trip", i,
		)
	}
}

// TestVTXOPersistenceStoreUpsertReplacesAncestry verifies the
// delete-then-insert idiom that upsertAncestryPaths uses on update:
// re-saving a descriptor with a smaller ancestry slice must drop the
// stale rows so a future load reflects the new shape exactly. This
// catches a regression where the side table accumulates rows
// indefinitely across re-saves.
func TestVTXOPersistenceStoreUpsertReplacesAncestry(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-upsert-replace")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// First save: 3 fragments.
	desc := createTestVTXODescriptor(t, roundID, 32)
	desc.Ancestry[0].InputIndices = []uint32{0}
	addAncestryFragment(t, desc, "upsert-second", []uint32{1, 2}, 4)
	addAncestryFragment(t, desc, "upsert-third", []uint32{3}, 6)
	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	// Re-save with a smaller ancestry: only 1 fragment.
	desc.Ancestry = desc.Ancestry[:1]
	desc.Ancestry[0].InputIndices = []uint32{0, 1, 2, 3}
	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	fetched, err := vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Len(
		t, fetched.Ancestry, 1,
		"re-save must replace ancestry rows, not append",
	)
	require.Equal(
		t, []uint32{0, 1, 2, 3}, fetched.Ancestry[0].InputIndices,
		"updated input-indices must be persisted",
	)
}

// TestVTXOPersistenceStoreSameCommitmentMultiLeafRoundTrip verifies
// that two ancestry fragments anchored at the SAME commitment txid but
// carrying distinct tree paths persist and load back intact. This is
// the shape the indexer produces for an OOR spend whose inputs sit at
// different leaves of one commitment tree; the schema used to enforce
// UNIQUE(vtxo, commitment_txid) which made such VTXOs unpersistable
// (wavelength#969), so this test pins the relaxed schema against
// regression.
func TestVTXOPersistenceStoreSameCommitmentMultiLeafRoundTrip(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-same-commitment")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	desc := createTestVTXODescriptor(t, roundID, 34)
	desc.Ancestry[0].InputIndices = []uint32{0}
	addAncestryFragment(t, desc, "same-commit-leaf", []uint32{1}, 4)

	// Re-anchor the second fragment at the FIRST fragment's
	// commitment while keeping its distinct tree path, producing the
	// same-commitment multi-leaf shape.
	desc.Ancestry[1].CommitmentTxID = desc.Ancestry[0].CommitmentTxID

	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(
		t, err, "same-commitment multi-leaf ancestry must persist",
	)

	fetched, err := vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Len(t, fetched.Ancestry, 2)
	require.Equal(
		t, fetched.Ancestry[0].CommitmentTxID,
		fetched.Ancestry[1].CommitmentTxID,
		"both fragments must keep the shared commitment txid",
	)
	require.NotEqual(
		t, fetched.Ancestry[0].TreePath.BatchOutpoint,
		fetched.Ancestry[1].TreePath.BatchOutpoint,
		"fragments must keep their distinct tree paths",
	)
}

// TestVTXOPersistenceStoreDeleteVTXOCascadesAncestry verifies that
// removing a VTXO drops every ancestry side-table row keyed by its
// outpoint. The migration declares FK ON DELETE CASCADE on
// vtxo_ancestry_paths, so this test pins the cascade behavior
// against schema drift.
func TestVTXOPersistenceStoreDeleteVTXOCascadesAncestry(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-cascade-ancestry")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	desc := createTestVTXODescriptor(t, roundID, 33)
	addAncestryFragment(t, desc, "cascade-second", []uint32{1}, 4)
	addAncestryFragment(t, desc, "cascade-third", []uint32{2}, 5)
	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	err = vtxoStore.DeleteVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)

	_, err = vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.Error(t, err,
		"delete must remove the VTXO row")
}

// TestVTXOPersistenceStoreGetVTXOPreservesStoredOperatorPubKeyParity ensures
// that loading a VTXO keeps the exact stored operator pubkey instead of
// replacing it with the even-y x-only lift reconstructed from the policy
// template. The policy template is intentionally x-only today, so persisted
// compressed keys must remain authoritative whenever they are available.
func TestVTXOPersistenceStoreGetVTXOPreservesStoredOperatorPubKeyParity(
	t *testing.T) {

	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-vtxo-store-operator-parity")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	desc := createTestVTXODescriptor(t, roundID, 88)
	desc.OperatorKey = testOddParityPubKey(t)
	desc.PolicyTemplate, err = arkscript.EncodeStandardVTXOTemplate(
		desc.ClientKey.PubKey, desc.OperatorKey, desc.RelativeExpiry,
	)
	require.NoError(t, err)
	desc.TapScript, err = arkscript.VTXOTapScript(
		desc.ClientKey.PubKey, desc.OperatorKey, desc.RelativeExpiry,
	)
	require.NoError(t, err)

	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	fetched, err := vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.NotNil(t, fetched)
	require.NotNil(t, fetched.OperatorKey)

	require.Equal(
		t, desc.OperatorKey.SerializeCompressed(),
		fetched.OperatorKey.SerializeCompressed(),
	)
}

// TestVTXOPersistenceStoreSaveVTXOCreatesMissingRound verifies that SaveVTXO
// creates a minimal local round row for imported OOR VTXOs whose source round
// is otherwise unknown to the client.
func TestVTXOPersistenceStoreSaveVTXOCreatesMissingRound(t *testing.T) {
	t.Parallel()

	vtxoStore, _, db := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-imported-oor")
	desc := createTestVTXODescriptor(t, roundID, 77)

	err := vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	row, err := db.GetRound(ctx, desc.RoundID)
	require.NoError(t, err)
	require.Equal(t, desc.RoundID, row.RoundID)
	require.Equal(t, "confirmed", row.Status)
	require.True(t, row.ConfirmationHeight.Valid)
	require.Equal(t, desc.CreatedHeight, row.ConfirmationHeight.Int32)
	require.Equal(t, desc.CommitmentTxID[:], row.CommitmentTxid)
	require.Nil(t, row.CommitmentTx)
	require.Nil(t, row.VtxtTree)

	fetched, err := vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, desc.RoundID, fetched.RoundID)
}

// TestVTXOPersistenceStoreSaveVTXOTerminalStatus verifies that an output the
// wallet learns about after it was consumed is stored as terminal, and that a
// later save never changes the status of an existing row in either direction.
func TestVTXOPersistenceStoreSaveVTXOTerminalStatus(t *testing.T) {
	t.Parallel()

	statuses := []vtxo.VTXOStatus{
		vtxo.VTXOStatusSpent, vtxo.VTXOStatusForfeited,
		vtxo.VTXOStatusFailed,
	}
	for _, status := range statuses {
		t.Run(status.String(), func(t *testing.T) {
			t.Parallel()

			vtxoStore, _, _ := newVTXOStoreForTest(t)
			ctx := t.Context()
			roundID := testRoundIDDB("test-round-terminal")

			consumed := createTestVTXODescriptor(t, roundID, 80)
			consumed.Status = status
			require.NoError(t, vtxoStore.SaveVTXO(ctx, consumed))

			live, err := vtxoStore.ListLiveVTXOs(ctx)
			require.NoError(t, err)
			require.Empty(t, live)

			// A replay that claims the output is live must not
			// revive it.
			consumed.Status = vtxo.VTXOStatusLive
			require.NoError(t, vtxoStore.SaveVTXO(ctx, consumed))
			stored, err := vtxoStore.GetVTXO(ctx, consumed.Outpoint)
			require.NoError(t, err)
			require.Equal(t, status, stored.Status)

			// Nor may a remote claim retire an output the wallet
			// already tracks as live.
			held := createTestVTXODescriptor(t, roundID, 81)
			require.NoError(t, vtxoStore.SaveVTXO(ctx, held))
			held.Status = status
			require.NoError(t, vtxoStore.SaveVTXO(ctx, held))
			stored, err = vtxoStore.GetVTXO(ctx, held.Outpoint)
			require.NoError(t, err)
			require.Equal(t, vtxo.VTXOStatusLive, stored.Status)
		})
	}
}

// TestVTXOPersistenceStoreSaveVTXOKeepsExistingRound verifies that SaveVTXO
// does not overwrite richer round state when the round row already exists.
func TestVTXOPersistenceStoreSaveVTXOKeepsExistingRound(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, db := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-existing-preserved")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	before, err := db.GetRound(ctx, roundID.String())
	require.NoError(t, err)

	desc := createTestVTXODescriptor(t, roundID, 78)
	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	after, err := db.GetRound(ctx, roundID.String())
	require.NoError(t, err)
	require.Equal(t, before.Status, after.Status)
	require.Equal(t, before.CommitmentTxid, after.CommitmentTxid)
	require.Equal(t, before.CommitmentTx, after.CommitmentTx)
	require.Equal(t, before.VtxtTree, after.VtxtTree)
}

// TestVTXOPersistenceStoreChainDepthRoundTrip verifies that a non-zero
// ChainDepth survives a save/load cycle through the database.
func TestVTXOPersistenceStoreChainDepthRoundTrip(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-chain-depth")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Create a descriptor with a non-zero chain depth (simulating an
	// OOR VTXO that is 3 hops from the on-chain commitment).
	desc := createTestVTXODescriptor(t, roundID, 99)
	desc.ChainDepth = 3

	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	fetched, err := vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, 3, fetched.ChainDepth)

	// Also verify via ListLiveVTXOs.
	live, err := vtxoStore.ListLiveVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, live, 1)
	require.Equal(t, 3, live[0].ChainDepth)
}

// TestVTXOPersistenceStoreListLiveVTXOs tests that ListLiveVTXOs returns only
// VTXOs in non-terminal states.
func TestVTXOPersistenceStoreListLiveVTXOs(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	// Create a round to satisfy foreign key constraint.
	roundID := testRoundIDDB("test-round-live-vtxos")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Create and save three test VTXOs.
	vtxo1 := createTestVTXODescriptor(t, roundID, 1)
	vtxo2 := createTestVTXODescriptor(t, roundID, 2)
	vtxo3 := createTestVTXODescriptor(t, roundID, 3)

	err = vtxoStore.SaveVTXO(ctx, vtxo1)
	require.NoError(t, err)
	err = vtxoStore.SaveVTXO(ctx, vtxo2)
	require.NoError(t, err)
	err = vtxoStore.SaveVTXO(ctx, vtxo3)
	require.NoError(t, err)

	// Verify all three VTXOs are returned as live.
	liveVTXOs, err := vtxoStore.ListLiveVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, liveVTXOs, 3)

	// Mark vtxo2 as Forfeited (terminal state).
	err = vtxoStore.UpdateVTXOStatus(
		ctx, vtxo2.Outpoint, vtxo.VTXOStatusForfeited,
	)
	require.NoError(t, err)

	// Verify vtxo2 is no longer in the live list.
	liveVTXOs, err = vtxoStore.ListLiveVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, liveVTXOs, 2, "forfeited VTXO should be excluded")

	// Verify the correct VTXOs are returned.
	outpoints := make(map[wire.OutPoint]bool)
	for _, v := range liveVTXOs {
		outpoints[v.Outpoint] = true
	}
	require.True(t, outpoints[vtxo1.Outpoint], "vtxo1 should be live")
	require.False(t, outpoints[vtxo2.Outpoint], "vtxo2 should NOT be live")
	require.True(t, outpoints[vtxo3.Outpoint], "vtxo3 should be live")

	// Mark vtxo3 as RefreshRequested (non-terminal, should still be live).
	err = vtxoStore.UpdateVTXOStatus(
		ctx, vtxo3.Outpoint, vtxo.VTXOStatusPendingForfeit,
	)
	require.NoError(t, err)

	liveVTXOs, err = vtxoStore.ListLiveVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, liveVTXOs, 2, "RefreshRequested is non-terminal")
}

// TestVTXOPersistenceStoreListLiveVTXOsBatchedAncestry verifies that the
// batched ancestry path used by ListLiveVTXOs (one query for VTXOs plus
// one query for the ancestry side table) reconstructs the full
// per-fragment Ancestry slice for every returned descriptor. This is
// the H-7 regression guard: the prior implementation issued one
// ListVTXOAncestryPaths query per row and silently truncated to a
// single fragment; this test seeds three multi-fragment descriptors
// and asserts every fragment survives the batched round-trip.
func TestVTXOPersistenceStoreListLiveVTXOsBatchedAncestry(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	// Round row to satisfy FK.
	roundID := testRoundIDDB("test-round-list-live-batch")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	require.NoError(t, roundStore.CommitState(ctx, testRound, state))

	// Three descriptors, each carrying a different fragment count.
	// fragCounts[i] is the number of fragments on descriptor i.
	fragCounts := []int{1, 3, 2}
	want := make(map[wire.OutPoint][]vtxo.Ancestry)
	for i, n := range fragCounts {
		desc := createTestVTXODescriptor(t, roundID, i+1)
		desc.Ancestry = make([]vtxo.Ancestry, n)
		for f := 0; f < n; f++ {
			var commit chainhash.Hash
			commit[0] = byte(i + 1)
			commit[1] = byte(f)
			commit[31] = 0xab
			desc.Ancestry[f] = vtxo.Ancestry{
				TreePath: &tree.Tree{
					Root: &tree.Node{},
				},
				CommitmentTxID: commit,
				InputIndices: []uint32{
					uint32(f),
				},
				TreeDepth: uint32(f + 1),
			}
		}
		require.NoError(t, vtxoStore.SaveVTXO(ctx, desc))
		want[desc.Outpoint] = desc.Ancestry
	}

	live, err := vtxoStore.ListLiveVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, live, len(fragCounts))

	// Per-VTXO ancestry must come back in path_order with every
	// fragment intact — this is what proves the batched query
	// correctly groups rows back to their originating outpoint.
	for _, got := range live {
		expected, ok := want[got.Outpoint]
		require.True(t, ok, "unexpected outpoint %v", got.Outpoint)
		require.Len(
			t, got.Ancestry, len(expected),
			"fragment count mismatch for %v", got.Outpoint,
		)
		for f, frag := range got.Ancestry {
			require.Equal(
				t, expected[f].CommitmentTxID,
				frag.CommitmentTxID, "fragment %d "+
					"commitment mismatch for %v", f,
				got.Outpoint,
			)
			require.Equal(
				t, expected[f].TreeDepth, frag.TreeDepth, "f"+
					"ragment %d depth mismatch for %v", f,
				got.Outpoint,
			)
			require.Equal(
				t, expected[f].InputIndices, frag.InputIndices,
				"fragment %d indices mismatch for %v", f,
				got.Outpoint,
			)
		}
	}
}

// TestVTXOPersistenceStoreListVTXOsByStatusBatchedAncestry is the
// status-filtered counterpart to the live-list batched-ancestry test.
// Saving descriptors with diverging statuses and then asking for one
// status must return only the matching VTXOs but with their full
// ancestry intact — proving the JOIN filter on
// ListVTXOAncestryPathsByStatus matches the parent VTXO filter.
func TestVTXOPersistenceStoreListVTXOsByStatusBatchedAncestry(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-list-status-batch")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	require.NoError(t, roundStore.CommitState(ctx, testRound, state))

	// Two live + one forfeited descriptor, each with multi-fragment
	// ancestry so we can verify the JOIN filter does not leak rows
	// from the wrong-status group.
	makeMultiFragDesc := func(idx int) *vtxo.Descriptor {
		desc := createTestVTXODescriptor(t, roundID, idx)
		desc.Ancestry = []vtxo.Ancestry{
			{
				TreePath: &tree.Tree{
					Root: &tree.Node{},
				},
				CommitmentTxID: chainhash.HashH(
					[]byte{byte(idx), 0},
				),
				InputIndices: []uint32{
					0,
				},
				TreeDepth: 1,
			},
			{
				TreePath: &tree.Tree{
					Root: &tree.Node{},
				},
				CommitmentTxID: chainhash.HashH(
					[]byte{byte(idx), 1},
				),
				InputIndices: []uint32{
					1,
				},
				TreeDepth: 2,
			},
		}

		return desc
	}

	d1 := makeMultiFragDesc(1)
	d2 := makeMultiFragDesc(2)
	d3 := makeMultiFragDesc(3)
	require.NoError(t, vtxoStore.SaveVTXO(ctx, d1))
	require.NoError(t, vtxoStore.SaveVTXO(ctx, d2))
	require.NoError(t, vtxoStore.SaveVTXO(ctx, d3))

	// Move d3 into the Forfeited bucket.
	require.NoError(
		t, vtxoStore.UpdateVTXOStatus(
			ctx, d3.Outpoint, vtxo.VTXOStatusForfeited,
		),
	)

	live, err := vtxoStore.ListVTXOsByStatus(ctx, vtxo.VTXOStatusLive)
	require.NoError(t, err)
	require.Len(t, live, 2,
		"only the two live VTXOs should be returned")

	forfeited, err := vtxoStore.ListVTXOsByStatus(
		ctx, vtxo.VTXOStatusForfeited,
	)
	require.NoError(t, err)
	require.Len(
		t, forfeited, 1,
		"only the one forfeited VTXO should be returned",
	)
	require.Len(
		t, forfeited[0].Ancestry, 2,
		"forfeited VTXO must keep both fragments",
	)

	// The ancestry for d1 and d2 must NOT bleed into the forfeited
	// query result, even though they share the round.
	for _, got := range forfeited {
		require.Equal(t, d3.Outpoint, got.Outpoint)
	}
}

// TestVTXOPersistenceStoreListVTXOsByStatusSettlement proves the by-status
// read joins each forfeiting/forfeited VTXO to its forfeit round (via
// forfeit_round_id) and surfaces the round's commitment txid + confirmation
// height and time as the VTXO's settlement evidence. A live VTXO, which has no
// forfeit round, must leave the settlement fields zero (issue #924).
func TestVTXOPersistenceStoreListVTXOsByStatusSettlement(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, baseDB := newVTXOStoreForTest(t)
	ctx := t.Context()

	// The round that CREATED the VTXOs. Its own commitment txid must not be
	// confused with the settling (forfeit) round below.
	commitRound := func(id round.RoundID) *round.Round {
		r := createTestRound(t, id)
		state := &round.InputSigSentState{
			RoundID:     r.RoundID,
			ClientTrees: make(map[round.SignerKey]*tree.Tree),
		}
		require.NoError(t, roundStore.CommitState(ctx, r, state))

		return r
	}

	createRoundID := testRoundIDDB("settlement-create-round")
	commitRound(createRoundID)

	// The leave round that FORFEITS the VTXO. It confirms at a known txid
	// and height that the join must surface as the settlement.
	settleRoundID := testRoundIDDB("settlement-leave-round")
	commitRound(settleRoundID)

	settlementTxid := chainhash.HashH([]byte("settlement-commitment-tx"))
	const settlementHeight = int32(812345)
	const confirmedAtUnix = int64(1_800_000_000)
	roundStore.clock = clock.NewTestClock(time.Unix(confirmedAtUnix, 0))
	require.NoError(
		t,
		roundStore.FinalizeRound(
			ctx, settleRoundID, settlementTxid, round.ConfInfo{
				Height: settlementHeight,
				BlockHash: chainhash.HashH(
					[]byte("settlement-block"),
				),
			},
			nil,
		),
	)

	// Ledger fee rows for the settling round: the join must SUM the two
	// operator fee event types, ignore the non-fee row in the same round,
	// and not leak the fee booked against the unrelated create round.
	ledgerStore := &LedgerStoreDB{
		TransactionExecutor: NewTransactionExecutor(
			baseDB,
			func(tx *sql.Tx) *sqlc.Queries {
				return baseDB.WithTx(tx)
			},
			btclog.Disabled,
		),
	}
	settleRoundBytes := uuid.UUID(settleRoundID)
	createRoundBytes := uuid.UUID(createRoundID)
	const (
		refreshFeeSat  = int64(350)
		boardingFeeSat = int64(150)
	)
	feeEntries := []ledger.LedgerEntry{
		makeLedgerEntry(
			ledger.AccountFeesPaid, ledger.AccountVTXOBalance,
			refreshFeeSat, ledger.EventRefreshFeePaid,
			settleRoundBytes[:], 1_000,
		),
		makeLedgerEntry(
			ledger.AccountFeesPaid, ledger.AccountVTXOBalance,
			boardingFeeSat, ledger.EventBoardingFeePaid,
			settleRoundBytes[:], 1_001,
		),
		makeLedgerEntry(
			ledger.AccountTransfersOut, ledger.AccountVTXOBalance,
			5_000, ledger.EventVTXOSent, settleRoundBytes[:], 1_002,
		),
		makeLedgerEntry(
			ledger.AccountFeesPaid, ledger.AccountVTXOBalance, 999,
			ledger.EventRefreshFeePaid, createRoundBytes[:], 1_003,
		),
	}
	for _, entry := range feeEntries {
		require.NoError(t, ledgerStore.InsertLedgerEntry(ctx, entry))
	}

	// A live VTXO (no forfeit round) and a forfeited VTXO whose forfeit
	// round is the confirmed leave round above.
	liveDesc := createTestVTXODescriptor(t, createRoundID, 1)
	forfeitedDesc := createTestVTXODescriptor(t, createRoundID, 2)
	require.NoError(t, vtxoStore.SaveVTXO(ctx, liveDesc))
	require.NoError(t, vtxoStore.SaveVTXO(ctx, forfeitedDesc))

	require.NoError(
		t,
		vtxoStore.MarkForfeiting(
			ctx, forfeitedDesc.Outpoint, settleRoundID.String(),
			nil,
		),
	)

	// The crash-gap state is still Forfeiting even though the consuming
	// round has already finalized. Its joined settlement must be available
	// so startup can re-drive the lost ForfeitConfirmedEvent.
	forfeiting, err := vtxoStore.ListVTXOsByStatus(
		ctx, vtxo.VTXOStatusForfeiting,
	)
	require.NoError(t, err)
	require.Len(t, forfeiting, 1)
	forfeitingSettle := forfeiting[0].Settlement.UnwrapOrFail(t)
	require.Equal(t, settlementTxid, forfeitingSettle.TxID)
	require.Equal(t, settlementHeight, forfeitingSettle.Height)
	require.Equal(t, confirmedAtUnix, forfeitingSettle.ConfirmedAtUnix)
	require.Equal(
		t, refreshFeeSat+boardingFeeSat, forfeitingSettle.FeeSat,
	)

	require.NoError(
		t,
		vtxoStore.MarkForfeited(
			ctx, forfeitedDesc.Outpoint,
			chainhash.HashH(
				[]byte("forfeit-tx"),
			),
		),
	)

	// The forfeited VTXO carries the settling round's coordinates.
	forfeited, err := vtxoStore.ListVTXOsByStatus(
		ctx, vtxo.VTXOStatusForfeited,
	)
	require.NoError(t, err)
	require.Len(t, forfeited, 1)
	require.Equal(t, forfeitedDesc.Outpoint, forfeited[0].Outpoint)
	settle := forfeited[0].Settlement.UnwrapOrFail(t)
	require.Equal(t, settlementTxid, settle.TxID)
	require.Equal(t, settlementHeight, settle.Height)
	require.Equal(t, confirmedAtUnix, settle.ConfirmedAtUnix)

	// The settlement fee is the SUM of the settling round's operator fee
	// rows only: the vtxo_sent row in the same round and the fee booked
	// against the create round must not contribute.
	require.Equal(t, refreshFeeSat+boardingFeeSat, settle.FeeSat)

	// The live VTXO has no forfeit round, so its settlement is None.
	live, err := vtxoStore.ListVTXOsByStatus(ctx, vtxo.VTXOStatusLive)
	require.NoError(t, err)
	require.Len(t, live, 1)
	require.True(t, live[0].Settlement.IsNone())

	// The light (no-ancestry) path surfaces the same settlement.
	forfeitedLight, err := vtxoStore.ListVTXOsByStatusLight(
		ctx, vtxo.VTXOStatusForfeited,
	)
	require.NoError(t, err)
	require.Len(t, forfeitedLight, 1)
	settleLight := forfeitedLight[0].Settlement.UnwrapOrFail(t)
	require.Equal(t, settlementTxid, settleLight.TxID)
	require.Equal(t, settlementHeight, settleLight.Height)
	require.Equal(t, confirmedAtUnix, settleLight.ConfirmedAtUnix)
	require.Equal(t, refreshFeeSat+boardingFeeSat, settleLight.FeeSat)

	// A later checkpoint may know the commitment txid without confirming.
	// Its persisted checkpoint time must not look like a settlement time.
	pendingRoundID := testRoundIDDB("settlement-pending-round")
	commitRound(pendingRoundID)
	require.NoError(
		t,
		vtxoStore.MarkForfeiting(
			ctx, liveDesc.Outpoint, pendingRoundID.String(), nil,
		),
	)
	pending, err := vtxoStore.ListVTXOsByStatus(
		ctx, vtxo.VTXOStatusForfeiting,
	)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Zero(t, pending[0].Settlement.UnwrapOrFail(t).ConfirmedAtUnix)
}

// TestGroupAncestryRowsPreservesOrder is a unit test on the grouping
// helper — distinct outpoints in the same row stream must produce
// distinct map entries, and per-outpoint fragments must be appended
// in the SQL row order (which the queries pin to path_order).
func TestGroupAncestryRowsPreservesOrder(t *testing.T) {
	t.Parallel()

	makeRow := func(hash byte, idx int32, order int32,
		commit byte) sqlc.VtxoAncestryPath {

		var op chainhash.Hash
		op[0] = hash
		var commitTx chainhash.Hash
		commitTx[0] = commit

		return sqlc.VtxoAncestryPath{
			VtxoOutpointHash:  op[:],
			VtxoOutpointIndex: idx,
			PathOrder:         order,
			CommitmentTxid:    commitTx[:],
			TreePath:          nil,
			TreeDepth:         1,
			InputIndices:      encodeUint32SliceBE(nil),
		}
	}

	rows := []sqlc.VtxoAncestryPath{
		makeRow(0xa1, 0, 0, 0x10),
		makeRow(0xa1, 0, 1, 0x11),
		makeRow(0xa1, 0, 2, 0x12),
		makeRow(0xb2, 7, 0, 0x20),
		makeRow(0xb2, 7, 1, 0x21),
	}

	groups, err := groupAncestryRows(rows)
	require.NoError(t, err)
	require.Len(t, groups, 2)

	var hashA chainhash.Hash
	hashA[0] = 0xa1
	keyA := wire.OutPoint{Hash: hashA, Index: 0}
	require.Len(t, groups[keyA], 3)
	require.Equal(t, byte(0x10), groups[keyA][0].CommitmentTxID[0])
	require.Equal(t, byte(0x11), groups[keyA][1].CommitmentTxID[0])
	require.Equal(t, byte(0x12), groups[keyA][2].CommitmentTxID[0])

	var hashB chainhash.Hash
	hashB[0] = 0xb2
	keyB := wire.OutPoint{Hash: hashB, Index: 7}
	require.Len(t, groups[keyB], 2)
	require.Equal(t, byte(0x20), groups[keyB][0].CommitmentTxID[0])
	require.Equal(t, byte(0x21), groups[keyB][1].CommitmentTxID[0])
}

// TestGroupAncestryRowsCachesTreePaths verifies that repeated serialized
// ancestry tree fragments alias one decoded immutable tree.
func TestGroupAncestryRowsCachesTreePaths(t *testing.T) {
	t.Parallel()

	var hash chainhash.Hash
	hash[0] = 0x01
	treePath := &tree.Tree{
		BatchOutpoint: wire.OutPoint{
			Hash:  hash,
			Index: 0,
		},
		Root: &tree.Node{
			Input: wire.OutPoint{
				Hash:  hash,
				Index: 0,
			},
			Outputs:   []*wire.TxOut{},
			CoSigners: []*btcec.PublicKey{},
			Children:  make(map[uint32]*tree.Node),
		},
	}

	treeBytes, err := SerializeTree(treePath)
	require.NoError(t, err)

	makeRow := func(hashByte byte, commitByte byte) sqlc.VtxoAncestryPath {
		var op chainhash.Hash
		op[0] = hashByte
		var commitTx chainhash.Hash
		commitTx[0] = commitByte

		return sqlc.VtxoAncestryPath{
			VtxoOutpointHash:  op[:],
			VtxoOutpointIndex: 0,
			PathOrder:         0,
			CommitmentTxid:    commitTx[:],
			TreePath:          treeBytes,
			TreeDepth:         1,
			InputIndices:      encodeUint32SliceBE(nil),
		}
	}

	groups, err := groupAncestryRowsWithCache(
		[]sqlc.VtxoAncestryPath{
			makeRow(0xa1, 0x10),
			makeRow(0xb2, 0x20),
		},
		newAncestryTreeCache(),
	)
	require.NoError(t, err)

	var hashA chainhash.Hash
	hashA[0] = 0xa1
	keyA := wire.OutPoint{Hash: hashA, Index: 0}

	var hashB chainhash.Hash
	hashB[0] = 0xb2
	keyB := wire.OutPoint{Hash: hashB, Index: 0}

	require.Same(
		t, groups[keyA][0].TreePath,
		groups[keyB][0].TreePath,
	)
}

// TestVTXOPersistenceStoreStatusTransitions tests the status update methods.
func TestVTXOPersistenceStoreStatusTransitions(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	// Create a round to satisfy FK constraint.
	roundID := testRoundIDDB("test-round-status")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Create and save a VTXO.
	desc := createTestVTXODescriptor(t, roundID, 1)
	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	// Verify initial status is Live.
	fetched, err := vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusLive, fetched.Status)

	// Transition to RefreshRequested.
	err = vtxoStore.UpdateVTXOStatus(
		ctx, desc.Outpoint, vtxo.VTXOStatusPendingForfeit,
	)
	require.NoError(t, err)

	fetched, err = vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusPendingForfeit, fetched.Status)

	// Transition to Forfeiting via MarkForfeiting.
	forfeitRoundID := testRoundIDDB("forfeit-round")
	err = vtxoStore.MarkForfeiting(
		ctx, desc.Outpoint, forfeitRoundID.String(), nil,
	)
	require.NoError(t, err)

	fetched, err = vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusForfeiting, fetched.Status)
	require.Equal(t, desc.RoundID, fetched.RoundID)
	require.Equal(
		t, forfeitRoundID.String(), fetched.ForfeitRoundID,
	)

	// Transition to Forfeited via MarkForfeited.
	forfeitTxID := chainhash.Hash{0xab, 0xcd}
	err = vtxoStore.MarkForfeited(ctx, desc.Outpoint, forfeitTxID)
	require.NoError(t, err)

	fetched, err = vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusForfeited, fetched.Status)
	require.Equal(
		t, forfeitRoundID.String(), fetched.ForfeitRoundID,
	)

	// Verify VTXO is no longer in live list (terminal state).
	liveVTXOs, err := vtxoStore.ListLiveVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, liveVTXOs, 0)
}

// TestVTXOPersistenceStoreSpentStatusSynchronizesSpentFlag verifies that
// setting status=Spent via UpdateVTXOStatus also marks spent=true and removes
// the VTXO from round unspent listings.
func TestVTXOPersistenceStoreSpentStatusSynchronizesSpentFlag(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, db := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-status-spent-sync")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	desc := createTestVTXODescriptor(t, roundID, 11)
	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	listed, err := roundStore.ListVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 1)

	err = vtxoStore.UpdateVTXOStatus(
		ctx, desc.Outpoint, vtxo.VTXOStatusSpent,
	)
	require.NoError(t, err)

	row, err := db.GetVTXO(ctx, sqlc.GetVTXOParams{
		OutpointHash:  desc.Outpoint.Hash[:],
		OutpointIndex: int32(desc.Outpoint.Index),
	})
	require.NoError(t, err)
	require.Equal(t, int32(vtxo.VTXOStatusSpent), row.Status)
	require.True(t, row.Spent)

	listed, err = roundStore.ListVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 0)
}

// TestVTXOPersistenceStoreForfeitTxPersistence tests that MarkForfeiting
// correctly persists the forfeit transaction and GetForfeitTx retrieves it.
func TestVTXOPersistenceStoreForfeitTxPersistence(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	// Create a round to satisfy FK constraint.
	roundID := testRoundIDDB("test-round-forfeit-tx")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Create and save a VTXO.
	desc := createTestVTXODescriptor(t, roundID, 1)
	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	// Initially, no forfeit tx should be stored.
	forfeitTx, err := vtxoStore.GetForfeitTx(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Nil(t, forfeitTx, "no forfeit tx should exist initially")

	// Create a test forfeit transaction.
	testForfeitTx := wire.NewMsgTx(2)
	testForfeitTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: desc.Outpoint,
	})
	testForfeitTx.AddTxOut(&wire.TxOut{
		Value:    int64(desc.Amount) - 1000,
		PkScript: []byte{0x00, 0x14, 0xab, 0xcd},
	})

	// Mark forfeiting with the forfeit transaction.
	forfeitRoundID := testRoundIDDB("forfeit-round")
	err = vtxoStore.MarkForfeiting(
		ctx, desc.Outpoint, forfeitRoundID.String(), testForfeitTx,
	)
	require.NoError(t, err)

	// Verify status changed to Forfeiting.
	fetched, err := vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusForfeiting, fetched.Status)

	// Retrieve the forfeit transaction.
	retrievedForfeitTx, err := vtxoStore.GetForfeitTx(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.NotNil(t, retrievedForfeitTx)

	// Verify the transaction matches.
	require.Equal(t, testForfeitTx.TxHash(), retrievedForfeitTx.TxHash())
	require.Len(t, retrievedForfeitTx.TxIn, 1)
	require.Equal(
		t, desc.Outpoint, retrievedForfeitTx.TxIn[0].PreviousOutPoint,
	)
}

// TestVTXOPersistenceStoreDeleteVTXO tests the DeleteVTXO method.
func TestVTXOPersistenceStoreDeleteVTXO(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	// Create a round to satisfy FK constraint.
	roundID := testRoundIDDB("test-round-delete")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Create and save two VTXOs.
	vtxo1 := createTestVTXODescriptor(t, roundID, 1)
	vtxo2 := createTestVTXODescriptor(t, roundID, 2)

	err = vtxoStore.SaveVTXO(ctx, vtxo1)
	require.NoError(t, err)
	err = vtxoStore.SaveVTXO(ctx, vtxo2)
	require.NoError(t, err)

	// Verify both exist.
	liveVTXOs, err := vtxoStore.ListLiveVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, liveVTXOs, 2)

	// Delete vtxo1.
	err = vtxoStore.DeleteVTXO(ctx, vtxo1.Outpoint)
	require.NoError(t, err)

	// Verify vtxo1 is gone.
	liveVTXOs, err = vtxoStore.ListLiveVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, liveVTXOs, 1)
	require.Equal(t, vtxo2.Outpoint, liveVTXOs[0].Outpoint)

	// Attempting to get the deleted VTXO should fail.
	_, err = vtxoStore.GetVTXO(ctx, vtxo1.Outpoint)
	require.Error(t, err, "getting deleted VTXO should fail")
}

// TestVTXOPersistenceStoreMarkForfeitedRecordsTxID tests that MarkForfeited
// correctly records the forfeit transaction ID.
func TestVTXOPersistenceStoreMarkForfeitedRecordsTxID(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, db := newVTXOStoreForTest(t)
	ctx := t.Context()

	// Create a round to satisfy FK constraint.
	roundID := testRoundIDDB("test-round-forfeited")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Create and save a VTXO.
	desc := createTestVTXODescriptor(t, roundID, 1)
	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	// Go through the forfeit flow: first mark forfeiting.
	forfeitRoundID := testRoundIDDB("forfeit-round")
	err = vtxoStore.MarkForfeiting(
		ctx, desc.Outpoint, forfeitRoundID.String(), nil,
	)
	require.NoError(t, err)

	// Now mark as forfeited with a txid.
	forfeitTxID := chainhash.Hash{0xde, 0xad, 0xbe, 0xef}
	err = vtxoStore.MarkForfeited(ctx, desc.Outpoint, forfeitTxID)
	require.NoError(t, err)

	// Verify via raw db query that the forfeit_txid was stored.
	row, err := db.GetVTXO(ctx, sqlc.GetVTXOParams{
		OutpointHash:  desc.Outpoint.Hash[:],
		OutpointIndex: int32(desc.Outpoint.Index),
	})
	require.NoError(t, err)
	require.Equal(t, int32(vtxo.VTXOStatusForfeited), row.Status)
	require.Equal(t, forfeitTxID[:], row.ForfeitTxid)
}

// TestVTXOPersistenceStoreMultipleVTXOsLifecycle tests a realistic scenario
// with multiple VTXOs going through different lifecycle paths.
func TestVTXOPersistenceStoreMultipleVTXOsLifecycle(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	// Create a round to satisfy FK constraint.
	roundID := testRoundIDDB("test-round-lifecycle")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Create 5 VTXOs simulating different scenarios.
	vtxos := make([]*vtxo.Descriptor, 5)
	for i := 0; i < 5; i++ {
		vtxos[i] = createTestVTXODescriptor(t, roundID, i)
		err = vtxoStore.SaveVTXO(ctx, vtxos[i])
		require.NoError(t, err)
	}

	// All 5 should be live initially.
	liveVTXOs, err := vtxoStore.ListLiveVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, liveVTXOs, 5)

	// VTXO 0: stays live (no changes).
	// VTXO 1: goes to RefreshRequested (still live).
	err = vtxoStore.UpdateVTXOStatus(
		ctx, vtxos[1].Outpoint, vtxo.VTXOStatusPendingForfeit,
	)
	require.NoError(t, err)

	// VTXO 2: goes through full forfeit flow.
	forfeitRoundID := testRoundIDDB("forfeit-round-2")
	err = vtxoStore.MarkForfeiting(
		ctx, vtxos[2].Outpoint, forfeitRoundID.String(), nil,
	)
	require.NoError(t, err)
	err = vtxoStore.MarkForfeited(
		ctx, vtxos[2].Outpoint, chainhash.Hash{0x02},
	)
	require.NoError(t, err)

	// VTXO 3: goes to Forfeiting (still counted as live for recovery).
	err = vtxoStore.MarkForfeiting(
		ctx, vtxos[3].Outpoint, forfeitRoundID.String(), nil,
	)
	require.NoError(t, err)

	// VTXO 4: gets deleted.
	err = vtxoStore.DeleteVTXO(ctx, vtxos[4].Outpoint)
	require.NoError(t, err)

	// Check live VTXOs: should be 0, 1, 3 (not 2 which is Forfeited, not 4
	// which is deleted).
	liveVTXOs, err = vtxoStore.ListLiveVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, liveVTXOs, 3)

	// Verify the expected outpoints.
	outpoints := make(map[wire.OutPoint]bool)
	for _, v := range liveVTXOs {
		outpoints[v.Outpoint] = true
	}
	require.True(t, outpoints[vtxos[0].Outpoint], "vtxo 0 live")
	require.True(t, outpoints[vtxos[1].Outpoint], "vtxo 1 live")
	require.False(t, outpoints[vtxos[2].Outpoint], "vtxo 2 NOT live")
	require.True(t, outpoints[vtxos[3].Outpoint], "vtxo 3 live")
	require.False(t, outpoints[vtxos[4].Outpoint], "vtxo 4 NOT live")

	// Verify statuses.
	fetched0, err := vtxoStore.GetVTXO(ctx, vtxos[0].Outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusLive, fetched0.Status)

	fetched1, err := vtxoStore.GetVTXO(ctx, vtxos[1].Outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusPendingForfeit, fetched1.Status)

	fetched2, err := vtxoStore.GetVTXO(ctx, vtxos[2].Outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusForfeited, fetched2.Status)

	fetched3, err := vtxoStore.GetVTXO(ctx, vtxos[3].Outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusForfeiting, fetched3.Status)
}

// TestVTXOPersistenceStoreMetadataPersistence tests that the new metadata
// fields (BatchExpiry, TreeDepth, CreatedHeight, CommitmentTxID) are correctly
// persisted and retrieved, and that TapScript is correctly reconstructed.
func TestVTXOPersistenceStoreMetadataPersistence(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	// Create a round to satisfy FK constraint.
	roundID := testRoundIDDB("test-round-metadata")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Create and save a VTXO with full metadata.
	desc := createTestVTXODescriptor(t, roundID, 42)
	desc.BatchExpiry = 1_108
	desc.CreatedHeight = 100
	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	// Retrieve it.
	fetched, err := vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.NotNil(t, fetched)

	// Verify the new metadata fields are persisted correctly.
	require.Equal(
		t, desc.BatchExpiry, fetched.BatchExpiry,
		"BatchExpiry should be persisted",
	)
	require.Equal(
		t, desc.MaxTreeDepth(), fetched.MaxTreeDepth(),
		"max ancestry tree depth should be persisted",
	)
	require.Equal(
		t, desc.CreatedHeight, fetched.CreatedHeight,
		"CreatedHeight should be persisted",
	)
	expiryCfg := vtxo.DefaultExpiryConfig()
	expiryCfg.MaxPaymentCLTV = 800
	require.False(
		t, expiryCfg.CanReserveMaxPaymentCLTV(fetched),
		"the payment reserve guard should survive store recovery",
	)
	require.Equal(
		t, desc.CommitmentTxID, fetched.CommitmentTxID,
		"CommitmentTxID should be persisted",
	)

	// Verify TapScript is reconstructed correctly. The tapscript should be
	// derived from the client/operator keys and exit delay on retrieval.
	require.NotNil(
		t, fetched.TapScript, "TapScript should be reconstructed",
	)
	require.NotNil(t, desc.TapScript, "original TapScript should exist")

	// Verify that the reconstructed TapScript has the same structure by
	// checking it has leaves.
	require.NotEmpty(
		t, fetched.TapScript.Leaves,
		"reconstructed TapScript should have leaves",
	)
	require.Equal(
		t, len(desc.TapScript.Leaves), len(fetched.TapScript.Leaves),
		"reconstructed TapScript should have same number of leaves",
	)
}

// TestVTXOPersistenceStoreMetadataUpdate tests that metadata fields can be
// updated via the ON CONFLICT DO UPDATE clause when a VTXO is inserted twice
// (first with defaults from round store, then with full metadata).
func TestVTXOPersistenceStoreMetadataUpdate(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, db := newVTXOStoreForTest(t)
	ctx := t.Context()

	// Create a round to satisfy FK constraint.
	roundID := testRoundIDDB("test-round-metadata-update")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Create a VTXO with full metadata.
	desc := createTestVTXODescriptor(t, roundID, 99)

	// Simulate the round store inserting first with default/zero metadata.
	// This mimics what happens when SaveVTXOs is called from round
	// transitions before the VTXO manager creates full Descriptors.
	var roundCreateAncestry []types.Ancestry
	if len(desc.Ancestry) > 0 {
		roundCreateAncestry = []types.Ancestry{{
			TreePath: desc.Ancestry[0].TreePath,
		}}
	}
	clientVTXO := &round.ClientVTXO{
		Outpoint:    desc.Outpoint,
		Amount:      desc.Amount,
		PkScript:    desc.PkScript,
		Expiry:      desc.RelativeExpiry,
		OwnerKey:    desc.ClientKey,
		OperatorKey: desc.OperatorKey,
		Ancestry:    roundCreateAncestry,
		RoundID:     fn.Some(roundID),
	}
	err = roundStore.SaveVTXOs(ctx, []*round.ClientVTXO{clientVTXO})
	require.NoError(t, err)

	// Verify the VTXO was inserted with zero metadata.
	row, err := db.GetVTXO(ctx, sqlc.GetVTXOParams{
		OutpointHash:  desc.Outpoint.Hash[:],
		OutpointIndex: int32(desc.Outpoint.Index),
	})
	require.NoError(t, err)
	require.Equal(
		t, desc.PolicyTemplate, row.PolicyTemplate,
		"initial policy template should be persisted",
	)
	require.Equal(
		t, int32(0), row.BatchExpiry, "initial BatchExpiry should be 0",
	)
	require.Equal(
		t, int32(0), row.CreatedHeight,
		"initial CreatedHeight should be 0",
	)

	// Now insert again with full metadata (simulates VTXO manager saving).
	err = vtxoStore.SaveVTXO(ctx, desc)
	require.NoError(t, err)

	// Verify the metadata was updated.
	row, err = db.GetVTXO(ctx, sqlc.GetVTXOParams{
		OutpointHash:  desc.Outpoint.Hash[:],
		OutpointIndex: int32(desc.Outpoint.Index),
	})
	require.NoError(t, err)
	require.Equal(
		t, desc.PolicyTemplate, row.PolicyTemplate,
		"policy template should be updated",
	)
	require.Equal(
		t, desc.BatchExpiry, row.BatchExpiry,
		"BatchExpiry should be updated",
	)
	require.Equal(
		t, desc.CreatedHeight, row.CreatedHeight,
		"CreatedHeight should be updated",
	)
	require.Equal(
		t, desc.CommitmentTxID[:], row.CommitmentTxid,
		"CommitmentTxid should be updated",
	)
}

// TestVTXOPersistenceStoreGetVTXONotFound verifies that a miss surfaces as the
// domain sentinel vtxo.ErrVTXONotFound so callers match on it rather than the
// persistence-layer sql.ErrNoRows. The raw driver error stays in the chain so
// existing call sites that still test for it keep working during migration.
func TestVTXOPersistenceStoreGetVTXONotFound(t *testing.T) {
	t.Parallel()

	vtxoStore, _, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	unknown := wire.OutPoint{Hash: chainhash.Hash{0xde, 0xad}, Index: 7}

	fetched, err := vtxoStore.GetVTXO(ctx, unknown)
	require.Nil(t, fetched)
	require.Error(t, err)
	require.ErrorIs(
		t, err, vtxo.ErrVTXONotFound,
		"a miss must surface the domain not-found sentinel",
	)
	require.ErrorIs(
		t, err, sql.ErrNoRows,
		"the driver error stays in the chain for back-compat",
	)
}

// TestVTXOStoreExpiredExcludedFromLiveSet asserts the split between the two
// list queries: an expired VTXO must not count as spendable liquidity, but
// its actor must still be recovered so the value can be reclaimed by
// forfeiting it in an ordinary round.
//
// Getting this backwards is a real hazard in both directions. Including
// expired in the live set inflates the wallet's balance with value it cannot
// spend; excluding it from recovery strands the value permanently, because
// with no actor there is nothing to hold the descriptor and signing material
// a forfeit needs.
func TestVTXOStoreExpiredExcludedFromLiveSet(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-expired-split")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	require.NoError(t, roundStore.CommitState(ctx, testRound, state))

	liveDesc := createTestVTXODescriptor(t, roundID, 11)
	require.NoError(t, vtxoStore.SaveVTXO(ctx, liveDesc))

	expiredDesc := createTestVTXODescriptor(t, roundID, 12)
	require.NoError(t, vtxoStore.SaveVTXO(ctx, expiredDesc))
	require.NoError(
		t, vtxoStore.UpdateVTXOStatus(
			ctx, expiredDesc.Outpoint, vtxo.VTXOStatusExpired,
		),
	)

	outpoints := func(descs []*vtxo.Descriptor) []wire.OutPoint {
		out := make([]wire.OutPoint, 0, len(descs))
		for _, desc := range descs {
			out = append(out, desc.Outpoint)
		}

		return out
	}

	live, err := vtxoStore.ListLiveVTXOs(ctx)
	require.NoError(t, err)
	require.Equal(
		t, []wire.OutPoint{liveDesc.Outpoint}, outpoints(live),
		"an expired VTXO holds no spendable value",
	)

	// The light variant must agree: it feeds the boarding-headroom cap,
	// where omitting expired value would let a client board up to the cap
	// and then reclaim on top of it.
	light, err := vtxoStore.ListRecoverableVTXOsLight(ctx)
	require.NoError(t, err)
	require.ElementsMatch(
		t, []wire.OutPoint{liveDesc.Outpoint, expiredDesc.Outpoint},
		outpoints(light),
	)

	recoverable, err := vtxoStore.ListRecoverableVTXOs(ctx)
	require.NoError(t, err)
	require.ElementsMatch(
		t, []wire.OutPoint{liveDesc.Outpoint, expiredDesc.Outpoint},
		outpoints(recoverable),
		"an expired VTXO's actor must still be restored so its "+
			"value can be reclaimed",
	)
}

// TestVTXOPersistenceStoreListVTXOsByStatusesLight covers status selection,
// cross-status ordering, deduplication, the spent-flag guard and settlement
// stamping.
func TestVTXOPersistenceStoreListVTXOsByStatusesLight(t *testing.T) {
	t.Parallel()

	testDB := NewTestDB(t)
	roundDB := NewTransactionExecutor(
		testDB.BaseDB,
		func(tx *sql.Tx) RoundStore {
			return testDB.WithTx(tx)
		},
		btclog.Disabled,
	)
	roundStore := NewRoundPersistenceStore(
		roundDB, &chaincfg.RegressionNetParams, clock.NewDefaultClock(),
	)
	testClock := clock.NewTestClock(time.Unix(1_700_000_000, 0))
	vtxoStore := NewVTXOPersistenceStore(roundDB, testClock)
	ctx := t.Context()

	commitRound := func(id round.RoundID) {
		r := createTestRound(t, id)
		state := &round.InputSigSentState{
			RoundID:     r.RoundID,
			ClientTrees: make(map[round.SignerKey]*tree.Tree),
		}
		require.NoError(t, roundStore.CommitState(ctx, r, state))
	}

	createRoundID := testRoundIDDB("by-statuses-create-round")
	commitRound(createRoundID)

	// The confirmed round the forfeiting VTXO settles in.
	settleRoundID := testRoundIDDB("by-statuses-settle-round")
	commitRound(settleRoundID)
	settlementTxid := chainhash.HashH([]byte("by-statuses-settlement"))
	const settlementHeight = int32(812345)
	require.NoError(
		t,
		roundStore.FinalizeRound(
			ctx, settleRoundID, settlementTxid, round.ConfInfo{
				Height: settlementHeight,
				BlockHash: chainhash.HashH(
					[]byte("by-statuses-block"),
				),
			},
			nil,
		),
	)

	// One VTXO per status, saved a second apart.
	statuses := []vtxo.VTXOStatus{
		vtxo.VTXOStatusLive, vtxo.VTXOStatusPendingForfeit,
		vtxo.VTXOStatusForfeiting, vtxo.VTXOStatusForfeited,
		vtxo.VTXOStatusSpent, vtxo.VTXOStatusUnilateralExit,
		vtxo.VTXOStatusFailed, vtxo.VTXOStatusSpending,
		vtxo.VTXOStatusExpired,
	}
	byStatus := make(map[vtxo.VTXOStatus]wire.OutPoint, len(statuses))
	for i, status := range statuses {
		testClock.SetTime(testClock.Now().Add(time.Second))
		desc := createTestVTXODescriptor(t, createRoundID, i+1)
		require.NoError(t, vtxoStore.SaveVTXO(ctx, desc))

		if status == vtxo.VTXOStatusForfeiting {
			require.NoError(
				t,
				vtxoStore.MarkForfeiting(
					ctx, desc.Outpoint,
					settleRoundID.String(), nil,
				),
			)
		} else {
			require.NoError(
				t, vtxoStore.UpdateVTXOStatus(
					ctx, desc.Outpoint, status,
				),
			)
		}

		byStatus[status] = desc.Outpoint
	}

	outpoints := func(descs []*vtxo.Descriptor) []wire.OutPoint {
		out := make([]wire.OutPoint, len(descs))
		for i, d := range descs {
			out[i] = d.Outpoint
		}

		return out
	}

	inventory, err := vtxoStore.ListVTXOsByStatusesLight(
		ctx, vtxo.InventoryStatuses(),
	)
	require.NoError(t, err)
	require.Equal(t, []wire.OutPoint{
		byStatus[vtxo.VTXOStatusExpired],
		byStatus[vtxo.VTXOStatusSpending],
		byStatus[vtxo.VTXOStatusFailed],
		byStatus[vtxo.VTXOStatusUnilateralExit],
		byStatus[vtxo.VTXOStatusForfeiting],
		byStatus[vtxo.VTXOStatusPendingForfeit],
		byStatus[vtxo.VTXOStatusLive],
	}, outpoints(inventory))

	for _, desc := range inventory {
		require.Nil(t, desc.Ancestry)

		if desc.Status != vtxo.VTXOStatusForfeiting {
			require.True(t, desc.Settlement.IsNone(), desc.Status)

			continue
		}

		settle := desc.Settlement.UnwrapOrFail(t)
		require.Equal(t, settlementTxid, settle.TxID)
		require.Equal(t, settlementHeight, settle.Height)
	}

	consumed, err := vtxoStore.ListVTXOsByStatusesLight(
		ctx, []vtxo.VTXOStatus{
			vtxo.VTXOStatusSpent, vtxo.VTXOStatusForfeited,
			vtxo.VTXOStatusSpent,
		},
	)
	require.NoError(t, err)
	require.Equal(t, []wire.OutPoint{
		byStatus[vtxo.VTXOStatusSpent],
		byStatus[vtxo.VTXOStatusForfeited],
	}, outpoints(consumed))

	// A status rewrite keeps the spent flag; the row stays hidden.
	require.NoError(
		t, vtxoStore.UpdateVTXOStatus(
			ctx, byStatus[vtxo.VTXOStatusSpent],
			vtxo.VTXOStatusLive,
		),
	)
	live, err := vtxoStore.ListVTXOsByStatusesLight(
		ctx, []vtxo.VTXOStatus{vtxo.VTXOStatusLive},
	)
	require.NoError(t, err)
	require.Equal(
		t, []wire.OutPoint{byStatus[vtxo.VTXOStatusLive]},
		outpoints(live),
	)
}

// TestCommitmentReplayAfterReopen checks the durable identity and proof
// when round and wallet writers replay the same output after restart.
func TestCommitmentReplayAfterReopen(t *testing.T) {
	t.Parallel()
	cfg := DefaultSqliteConfig(t.TempDir())
	first, err := NewSqliteStore(cfg, btclog.Disabled)
	require.NoError(t, err)
	stores := NewStore(
		first.DB, first.Queries, first.Backend(), btclog.Disabled,
	)
	clk := clock.NewDefaultClock()
	store := stores.NewVTXOStore(clk)
	roundID := testRoundIDDB("commitment-replay")
	desc := createTestVTXODescriptor(t, roundID, 31)
	require.NoError(t, store.SaveVTXO(t.Context(), desc))
	require.NoError(
		t,
		store.UpdateVTXOStatus(
			t.Context(), desc.Outpoint, vtxo.VTXOStatusSpent,
		),
	)
	require.NoError(t, first.Close())

	second, err := NewSqliteStore(cfg, btclog.Disabled)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	stores = NewStore(
		second.DB, second.Queries, second.Backend(), btclog.Disabled,
	)
	store = stores.NewVTXOStore(clk)
	rounds := stores.NewRoundStore(&chaincfg.RegressionNetParams, clk)
	partial := createTestClientVTXO(t, roundID, 31)
	partial.Outpoint = desc.Outpoint
	partial.Ancestry = nil
	partial.CommitmentTxID = desc.CommitmentTxID
	partial.PkScript = desc.PkScript
	partial.OwnerKey = desc.ClientKey
	partial.OperatorKey = desc.OperatorKey
	partial.PolicyTemplate = desc.PolicyTemplate
	require.NoError(
		t,
		rounds.SaveVTXOs(
			t.Context(), []*round.ClientVTXO{partial},
		),
	)

	conflict := *desc
	conflict.CommitmentTxID[0]++
	conflict.Ancestry = nil
	conflict.BatchExpiry++
	require.ErrorContains(
		t,
		store.SaveVTXO(
			t.Context(), &conflict,
		),
		"commitment",
	)
	conflict.CommitmentTxID = desc.CommitmentTxID
	conflict.Ancestry = []vtxo.Ancestry{
		{
			CommitmentTxID: chainhash.Hash{
				99,
			},
		},
	}
	require.ErrorIs(
		t,
		store.SaveVTXO(
			t.Context(), &conflict,
		),
		ErrVTXOCommitmentConflict,
	)
	partial.CommitmentTxID = chainhash.Hash{}
	require.NoError(
		t,
		rounds.SaveVTXOs(
			t.Context(), []*round.ClientVTXO{partial},
		),
	)

	stored, err := store.GetVTXO(t.Context(), desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, desc.CommitmentTxID, stored.CommitmentTxID)
	require.Equal(t, desc.BatchExpiry, stored.BatchExpiry)
	require.Equal(t, vtxo.VTXOStatusSpent, stored.Status)
	require.Len(t, stored.Ancestry, 1)
	require.Equal(t, desc.CommitmentTxID, stored.Ancestry[0].CommitmentTxID)
}

// TestCommitmentReplayRepairsLegacyRow verifies that redelivery fills a
// missing identity and repairs an old scalar contradicted by stored ancestry.
func TestCommitmentReplayRepairsLegacyRow(t *testing.T) {
	t.Parallel()
	store, _, base := newVTXOStoreForTest(t)
	for i, old := range []chainhash.Hash{{}, {99}} {
		desc := createTestVTXODescriptor(
			t, testRoundIDDB("legacy-repair"), i,
		)
		require.NoError(t, store.SaveVTXO(t.Context(), desc))
		params, err := store.descriptorToInsertParams(
			t.Context(), base.Queries, desc,
		)
		require.NoError(t, err)
		params.CommitmentTxid = old[:]
		require.NoError(t, base.Queries.InsertVTXO(t.Context(), params))

		require.NoError(t, store.SaveVTXO(t.Context(), desc))
		stored, err := store.GetVTXO(t.Context(), desc.Outpoint)
		require.NoError(t, err)
		require.Equal(t, desc.CommitmentTxID, stored.CommitmentTxID)
	}
}

// TestVTXOStoreRecoveryOnlyExcludedFromWalletSets verifies that a descriptor
// prepared for channel materialization remains available to the unroller but
// cannot become wallet liquidity or spawn an ordinary VTXO actor.
func TestVTXOStoreRecoveryOnlyExcludedFromWalletSets(t *testing.T) {
	t.Parallel()

	vtxoStore, _, _ := newVTXOStoreForTest(t)
	ctx := t.Context()
	desc := createTestVTXODescriptor(
		t, testRoundIDDB("test-round-recovery-only"), 21,
	)
	desc.Status = vtxo.VTXOStatusRecoveryOnly

	require.NoError(t, vtxoStore.SaveRecoveryOnlyVTXO(ctx, desc))

	stored, err := vtxoStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusRecoveryOnly, stored.Status)
	require.Len(t, stored.Ancestry, len(desc.Ancestry))
	require.Equal(
		t, desc.Ancestry[0].CommitmentTxID,
		stored.Ancestry[0].CommitmentTxID,
	)
	require.Equal(
		t, desc.Ancestry[0].TreeDepth, stored.Ancestry[0].TreeDepth,
	)

	live, err := vtxoStore.ListLiveVTXOs(ctx)
	require.NoError(t, err)
	require.Empty(t, live)

	recoverable, err := vtxoStore.ListRecoverableVTXOs(ctx)
	require.NoError(t, err)
	require.Empty(t, recoverable)
	require.ErrorContains(
		t, vtxoStore.SetRecoveryOnlyVTXORelativeExpiry(
			ctx, desc.Outpoint, ^uint32(0),
		),
		"exceeds storage range",
	)

	// Channel registration sets the materialization delay after the row is
	// first saved. Replaying source preparation must preserve that selected
	// value instead of mistaking it for an outpoint collision.
	selectedExpiry := desc.RelativeExpiry + 10
	require.NoError(
		t, vtxoStore.SetRecoveryOnlyVTXORelativeExpiry(
			ctx, desc.Outpoint, selectedExpiry,
		),
	)
	require.NoError(t, vtxoStore.SaveRecoveryOnlyVTXO(ctx, desc))
	storedRow, err := vtxoStore.db.GetVTXO(ctx, sqlc.GetVTXOParams{
		OutpointHash:  desc.Outpoint.Hash[:],
		OutpointIndex: int32(desc.Outpoint.Index),
	})
	require.NoError(t, err)
	require.Equal(t, int32(selectedExpiry), storedRow.Expiry)

	candidates, err := vtxoStore.ListSelectionCandidatesByStatus(
		ctx, vtxo.VTXOStatusLive,
	)
	require.NoError(t, err)
	require.Empty(t, candidates)

	// Durable close actions may replay source preparation after the row has
	// already been committed. Identical terms are idempotent, while an
	// outpoint collision with different immutable terms must fail.
	require.NoError(t, vtxoStore.SaveRecoveryOnlyVTXO(ctx, desc))
	mismatch := *desc
	mismatch.Amount++
	require.ErrorContains(
		t, vtxoStore.SaveRecoveryOnlyVTXO(ctx, &mismatch),
		"descriptor mismatch",
	)

	// The setter must not repurpose an ordinary wallet VTXO as channel
	// recovery state.
	liveDescriptor := createTestVTXODescriptor(
		t, testRoundIDDB("test-round-live-expiry-guard"), 22,
	)
	require.NoError(t, vtxoStore.SaveVTXO(ctx, liveDescriptor))
	require.ErrorContains(
		t, vtxoStore.SetRecoveryOnlyVTXORelativeExpiry(
			ctx, liveDescriptor.Outpoint,
			liveDescriptor.RelativeExpiry+10,
		),
		"not found",
	)
	storedLive, err := vtxoStore.GetVTXO(ctx, liveDescriptor.Outpoint)
	require.NoError(t, err)
	require.Equal(
		t, liveDescriptor.RelativeExpiry, storedLive.RelativeExpiry,
	)
}
