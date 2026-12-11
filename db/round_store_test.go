package db

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"sort"
	"testing"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/google/uuid"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/db/sqlc"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/tree"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/round"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightningnetwork/lnd/clock"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// testRoundIDDB creates a deterministic RoundID from a string seed for tests.
func testRoundIDDB(seed string) round.RoundID {
	h := chainhash.HashH([]byte(seed))
	id, _ := uuid.FromBytes(h[:16])

	return round.RoundID(id)
}

// newRoundStoreForTest creates a new RoundPersistenceStore for testing.
func newRoundStoreForTest(t *testing.T) (*RoundPersistenceStore, *BaseDB) {
	db := NewTestDB(t)

	roundDB := NewTransactionExecutor(
		db.BaseDB,
		func(tx *sql.Tx) RoundStore {
			return db.WithTx(tx)
		},
		btclog.Disabled,
	)

	store := NewRoundPersistenceStore(
		roundDB, &chaincfg.RegressionNetParams, clock.NewDefaultClock(),
	)

	return store, db.BaseDB
}

// TestHasForfeitRoundCheckpoint verifies the read-only restart fence used by
// the VTXO manager. A missing round is an explicit safe-to-release result,
// while malformed IDs fail closed and a CommitState row proves signature
// handoff may have occurred.
func TestHasForfeitRoundCheckpoint(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	missingID := testRoundIDDB("missing-forfeit-checkpoint")
	exists, err := store.HasForfeitRoundCheckpoint(
		ctx, missingID.String(),
	)
	require.NoError(t, err)
	require.False(t, exists)

	_, err = store.HasForfeitRoundCheckpoint(ctx, "not-a-round-id")
	require.Error(t, err)

	roundID := testRoundIDDB("present-forfeit-checkpoint")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	require.NoError(t, store.CommitState(ctx, testRound, state))

	exists, err = store.HasForfeitRoundCheckpoint(ctx, roundID.String())
	require.NoError(t, err)
	require.True(t, exists)
}

// TestHasForfeitRoundCheckpointIgnoresFailedRound verifies that a checkpoint
// retired as failed no longer holds its forfeit signatures, while a confirmed
// one still does.
func TestHasForfeitRoundCheckpointIgnoresFailedRound(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	failed := commitInputSigSentRound(t, store, "failed-forfeit-checkpoint")
	require.NoError(t, store.FailRound(ctx, failed))
	exists, err := store.HasForfeitRoundCheckpoint(ctx, failed.String())
	require.NoError(t, err)
	require.False(t, exists, "failed round still holds its forfeits")

	confirmed := commitInputSigSentRound(
		t, store, "confirmed-forfeit-checkpoint",
	)
	require.NoError(
		t,
		store.FinalizeRound(
			ctx, confirmed, chainhash.Hash{1}, round.ConfInfo{
				Height:    123,
				BlockHash: chainhash.Hash{2},
			},
			nil,
		),
	)
	exists, err = store.HasForfeitRoundCheckpoint(ctx, confirmed.String())
	require.NoError(t, err)
	require.True(t, exists, "confirmed round must keep its forfeits")
}

// commitInputSigSentRound checkpoints a minimal round at InputSigSent, the
// point at which its forfeit signatures may reach the operator.
func commitInputSigSentRound(t *testing.T, store *RoundPersistenceStore,
	label string) round.RoundID {

	t.Helper()

	id := testRoundIDDB(label)
	state := &round.InputSigSentState{
		RoundID:     id,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	require.NoError(
		t,
		store.CommitState(
			t.Context(), createTestRound(t, id), state,
		),
	)

	return id
}

// createTestRound creates a test round with minimal data.
func createTestRound(t *testing.T, roundID round.RoundID) *round.Round {
	// Create a simple commitment transaction as a PSBT.
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{0x01},
			Index: 0,
		},
	})
	tx.AddTxOut(&wire.TxOut{
		Value:    1000000,
		PkScript: []byte{0x51, 0x20, 0xab, 0xcd},
	})

	commitTx, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)

	// Create a simple tree.
	pubKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	vtxtTree := &tree.Tree{
		BatchOutpoint: wire.OutPoint{
			Hash: chainhash.Hash{
				0x02,
			},
			Index: 0,
		},
		BatchOutput: &wire.TxOut{
			Value: 1000000,
			PkScript: []byte{
				0x51,
				0x20,
			},
		},
		Root: &tree.Node{
			Input: wire.OutPoint{
				Hash: chainhash.Hash{
					0x03,
				},
				Index: 0,
			},
			Outputs: []*wire.TxOut{
				{
					Value: 500000,
					PkScript: []byte{
						0x00,
						0x14,
					},
				},
			},
			CoSigners: []*btcec.PublicKey{
				pubKey.PubKey(),
			},
			Children: make(map[uint32]*tree.Node),
		},
	}

	return &round.Round{
		RoundID:       roundID,
		StartHeight:   100, // Test starting block height.
		CommitmentTx:  fn.Some(commitTx),
		VTXOTreePaths: fn.Some(map[int]*tree.Tree{0: vtxtTree}),
	}
}

// createTestClientVTXO creates a test ClientVTXO.
func createTestClientVTXO(
	t *testing.T, roundID round.RoundID, idx int,
) *round.ClientVTXO {

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	var hash chainhash.Hash
	hash[0] = byte(idx)

	return &round.ClientVTXO{
		Outpoint: wire.OutPoint{
			Hash:  hash,
			Index: uint32(idx),
		},
		Amount: btcutil.Amount(100000 * (idx + 1)),
		PolicyTemplate: func() []byte {
			policy, err := arkscript.EncodeStandardVTXOTemplate(
				privKey.PubKey(), operatorKey.PubKey(), 144,
			)
			require.NoError(t, err)

			return policy
		}(),
		PkScript: []byte{
			0x51,
			0x20,
			byte(idx),
		},
		Expiry: 144,
		OwnerKey: keychain.KeyDescriptor{
			PubKey: privKey.PubKey(),
			KeyLocator: keychain.KeyLocator{
				Family: keychain.KeyFamily(0),
				Index:  uint32(idx),
			},
		},
		OperatorKey: operatorKey.PubKey(),
		Ancestry: []types.Ancestry{{
			TreePath: &tree.Tree{
				BatchOutpoint: wire.OutPoint{
					Hash: hash, Index: 0,
				},
				Root: &tree.Node{
					Input: wire.OutPoint{
						Hash: hash, Index: 0,
					},
					Outputs:   []*wire.TxOut{},
					CoSigners: []*btcec.PublicKey{},
					Children:  make(map[uint32]*tree.Node),
				},
			},
		}},
		RoundID: fn.Some[round.RoundID](roundID),
	}
}

// TestRoundStoreCommitAndFetch tests the basic commit and fetch flow.
func TestRoundStoreCommitAndFetch(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	// Create a test round.
	testRound := createTestRound(t, testRoundIDDB("test-round-1"))

	// Create a test FSM state.
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	testRound.CommitmentTx.WhenSome(func(packet *psbt.Packet) {
		state.CommitmentTx = packet
	})
	testRound.VTXOTreePaths.WhenSome(func(treePaths map[int]*tree.Tree) {
		state.VTXOTreePaths = treePaths
	})

	// Commit the state.
	err := store.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Fetch the state.
	fetchedRound, fetchedState, err := store.FetchState(
		ctx, testRound.RoundID,
	)
	require.NoError(t, err)
	require.NotNil(t, fetchedRound)
	require.NotNil(t, fetchedState)

	// Verify round fields.
	require.Equal(t, testRound.RoundID, fetchedRound.RoundID)

	// Verify StartHeight is persisted and restored.
	require.Equal(t, testRound.StartHeight, fetchedRound.StartHeight)

	// ConfInfo is None at commit time (not yet confirmed).
	require.True(t, fetchedRound.ConfInfo.IsNone())

	// Verify commitment tx.
	require.True(t, fetchedRound.CommitmentTx.IsSome())
	fetchedRound.CommitmentTx.WhenSome(func(packet *psbt.Packet) {
		testRound.CommitmentTx.WhenSome(
			func(expectedPacket *psbt.Packet) {
				require.Equal(
					t, expectedPacket.UnsignedTx.TxHash(),
					packet.UnsignedTx.TxHash(),
				)
			},
		)
	})

	// Verify FSM state type.
	inputSigState, ok := fetchedState.(*round.InputSigSentState)
	require.True(t, ok)
	require.Equal(t, testRound.RoundID, inputSigState.RoundID)
}

// TestRoundStoreSweepDelayRoundTrip asserts the per-round sweep delay
// survives the checkpoint/restore cycle on both the round record and the
// restored FSM state.
//
// A round is checkpointed at input_sig_sent and can confirm after a daemon
// restart. The confirmation handler derives every new VTXO's absolute batch
// expiry as confirmation_height + sweep_delay, so losing the delay makes the
// resumed round stamp BatchExpiry == CreatedHeight, which the wallet reads
// back as already expired.
func TestRoundStoreSweepDelayRoundTrip(t *testing.T) {
	t.Parallel()

	const sweepDelay = uint32(1008)

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	testRound := createTestRound(t, testRoundIDDB("sweep-delay-round"))
	testRound.SweepDelay = sweepDelay

	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		SweepDelay:  sweepDelay,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	testRound.CommitmentTx.WhenSome(func(packet *psbt.Packet) {
		state.CommitmentTx = packet
	})
	testRound.VTXOTreePaths.WhenSome(func(paths map[int]*tree.Tree) {
		state.VTXOTreePaths = paths
	})

	require.NoError(t, store.CommitState(ctx, testRound, state))

	fetchedRound, fetchedState, err := store.FetchState(
		ctx, testRound.RoundID,
	)
	require.NoError(t, err)

	require.Equal(t, sweepDelay, fetchedRound.SweepDelay)

	inputSigState, ok := fetchedState.(*round.InputSigSentState)
	require.True(t, ok)
	require.Equal(t, sweepDelay, inputSigState.SweepDelay)

	// A later checkpoint that carries no delay must not erase the
	// recorded one: the value is fixed for the life of the round.
	testRound.SweepDelay = 0
	state.SweepDelay = 0
	require.NoError(t, store.CommitState(ctx, testRound, state))

	fetchedRound, fetchedState, err = store.FetchState(
		ctx, testRound.RoundID,
	)
	require.NoError(t, err)
	require.Equal(t, sweepDelay, fetchedRound.SweepDelay)

	inputSigState, ok = fetchedState.(*round.InputSigSentState)
	require.True(t, ok)
	require.Equal(t, sweepDelay, inputSigState.SweepDelay)
}

// TestRoundStoreLookupByTxid tests looking up a round by commitment txid.
func TestRoundStoreLookupByTxid(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	// Create and commit a test round.
	testRound := createTestRound(t, testRoundIDDB("test-round-txid"))
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}

	err := store.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Get the commitment txid.
	var txid chainhash.Hash
	testRound.CommitmentTx.WhenSome(func(packet *psbt.Packet) {
		txid = packet.UnsignedTx.TxHash()
	})

	// Lookup by txid.
	foundRound, err := store.LookupRoundByCommitmentTx(ctx, txid)
	require.NoError(t, err)
	require.NotNil(t, foundRound)
	require.Equal(t, testRound.RoundID, foundRound.RoundID)
}

// TestRoundStoreListActiveRounds tests listing active rounds.
func TestRoundStoreListActiveRounds(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	// Create and commit multiple rounds.
	for i := 0; i < 3; i++ {
		roundID := testRoundIDDB("test-round-" + string(rune('a'+i)))
		testRound := createTestRound(t, roundID)
		state := &round.InputSigSentState{
			RoundID:     testRound.RoundID,
			ClientTrees: make(map[round.SignerKey]*tree.Tree),
		}

		err := store.CommitState(ctx, testRound, state)
		require.NoError(t, err)
	}

	// List active rounds.
	activeRounds, err := store.ListActiveRounds(ctx)
	require.NoError(t, err)
	require.Len(t, activeRounds, 3)
}

// TestRoundStoreReloadRebuildsForfeitSet pins the restart half of the
// wavelength#844 fix: a forfeit-bearing round reloaded from the database must
// carry a forfeit set rebuilt from the Forfeiting VTXO rows bound to it via
// forfeit_round_id. Without the rebuild, the reloaded round looks
// boarding-only, so the actor never re-arms the status-reconcile timeout
// after a restart and a dead verdict would release an empty set, silently
// reopening the strand across every restart.
func TestRoundStoreReloadRebuildsForfeitSet(t *testing.T) {
	t.Parallel()

	vtxoStore, roundStore, _ := newVTXOStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("forfeit-reload-round")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     roundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	require.NoError(t, roundStore.CommitState(ctx, testRound, state))

	// Bind two wallet VTXOs to the round as in-flight forfeits, exactly
	// as the forfeit flow does when the signatures leave the box. A third
	// VTXO stays Live to prove the rebuild only picks up Forfeiting rows
	// for this round.
	descA := createTestVTXODescriptor(t, roundID, 1)
	descB := createTestVTXODescriptor(t, roundID, 2)
	descLive := createTestVTXODescriptor(t, roundID, 3)
	for _, desc := range []*vtxo.Descriptor{descA, descB, descLive} {
		require.NoError(t, vtxoStore.SaveVTXO(ctx, desc))
	}

	for _, desc := range []*vtxo.Descriptor{descA, descB} {
		require.NoError(
			t,
			vtxoStore.MarkForfeiting(
				ctx, desc.Outpoint, roundID.String(), nil,
			),
		)
	}

	wantOutpoints := map[wire.OutPoint]btcutil.Amount{
		descA.Outpoint: descA.Amount,
		descB.Outpoint: descB.Amount,
	}

	// assertForfeitSet checks a rebuilt forfeit set covers exactly the
	// two Forfeiting outpoints with their amounts.
	assertForfeitSet := func(forfeits []types.ForfeitRequest) {
		t.Helper()

		require.Len(t, forfeits, 2)
		for _, req := range forfeits {
			require.NotNil(t, req.VTXOOutpoint)

			amount, ok := wantOutpoints[*req.VTXOOutpoint]
			require.True(t, ok)
			require.Equal(t, amount, req.Amount)

			// The rebuilt requests are standard wallet forfeits:
			// no custom spend paths survive a restart, so the
			// release path must classify them as standard.
			require.Nil(t, req.AuthSpend)
			require.Nil(t, req.ForfeitSpend)
		}
	}

	// The restart reload path (ListActiveRounds) must surface the
	// forfeit set on the domain round.
	activeRounds, err := roundStore.ListActiveRounds(ctx)
	require.NoError(t, err)
	require.Len(t, activeRounds, 1)
	assertForfeitSet(activeRounds[0].Intents.Forfeits)

	// The reconstructed FSM state must carry the same set, since every
	// status-reconcile decision gates on its forfeit count.
	_, fsmState, err := roundStore.FetchState(ctx, roundID)
	require.NoError(t, err)

	inputSigState, ok := fsmState.(*round.InputSigSentState)
	require.True(t, ok)
	assertForfeitSet(inputSigState.Intents.Forfeits)
}

// TestRoundStoreFinalizeRound tests finalizing a round.
func TestRoundStoreFinalizeRound(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	// Create and commit a test round.
	testRound := createTestRound(t, testRoundIDDB("test-round-finalize"))
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}

	err := store.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Finalize the round with confirmation info.
	var txid chainhash.Hash
	testRound.CommitmentTx.WhenSome(func(packet *psbt.Packet) {
		txid = packet.UnsignedTx.TxHash()
	})

	confInfo := round.ConfInfo{
		Height: 12345,
		BlockHash: chainhash.Hash{
			0xab,
			0xcd,
			0xef,
		},
	}
	err = store.FinalizeRound(
		ctx, testRound.RoundID, txid, confInfo, nil,
	)
	require.NoError(t, err)

	// List active rounds - should be empty now.
	activeRounds, err := store.ListActiveRounds(ctx)
	require.NoError(t, err)
	require.Len(t, activeRounds, 0)

	// Fetch the round and verify ConfInfo was persisted.
	fetchedRound, _, err := store.FetchState(ctx, testRound.RoundID)
	require.NoError(t, err)
	require.NotNil(t, fetchedRound)

	// After finalization, ConfInfo should be populated.
	require.True(t, fetchedRound.ConfInfo.IsSome())
	fetchedRound.ConfInfo.WhenSome(func(ci round.ConfInfo) {
		require.Equal(t, confInfo.Height, ci.Height)
		require.Equal(t, confInfo.BlockHash, ci.BlockHash)
	})
}

// TestRoundStoreListConfirmedRounds tests listing confirmed rounds. This
// verifies that only rounds marked as "confirmed" (via FinalizeRound) are
// returned, while active rounds are excluded.
func TestRoundStoreListConfirmedRounds(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	// Create and commit three rounds.
	rounds := make([]*round.Round, 3)
	for i := 0; i < 3; i++ {
		seed := "confirmed-test-" + string(rune('a'+i))
		roundID := testRoundIDDB(seed)
		rounds[i] = createTestRound(t, roundID)
		state := &round.InputSigSentState{
			RoundID:     rounds[i].RoundID,
			ClientTrees: make(map[round.SignerKey]*tree.Tree),
		}

		err := store.CommitState(ctx, rounds[i], state)
		require.NoError(t, err)
	}

	// Initially, no rounds should be confirmed.
	confirmedRounds, err := store.ListConfirmedRounds(ctx)
	require.NoError(t, err)
	require.Len(t, confirmedRounds, 0)

	// Finalize two of the three rounds.
	for i := 0; i < 2; i++ {
		var txid chainhash.Hash
		rounds[i].CommitmentTx.WhenSome(func(packet *psbt.Packet) {
			txid = packet.UnsignedTx.TxHash()
		})

		confInfo := round.ConfInfo{
			Height: int32(1000 + i),
			BlockHash: chainhash.Hash{
				byte(i),
				0xab,
				0xcd,
			},
		}
		err = store.FinalizeRound(
			ctx, rounds[i].RoundID, txid, confInfo, nil,
		)
		require.NoError(t, err)
	}

	// Now list confirmed rounds - should return exactly 2.
	confirmedRounds, err = store.ListConfirmedRounds(ctx)
	require.NoError(t, err)
	require.Len(t, confirmedRounds, 2)

	// Verify the confirmed rounds have correct ConfInfo populated.
	for _, r := range confirmedRounds {
		require.True(
			t, r.ConfInfo.IsSome(),
			"confirmed round should have ConfInfo",
		)
	}

	// Verify the active (non-confirmed) round is still in active list.
	activeRounds, err := store.ListActiveRounds(ctx)
	require.NoError(t, err)
	require.Len(t, activeRounds, 1)
	require.Equal(t, rounds[2].RoundID, activeRounds[0].RoundID)
}

// TestVTXOStoreSaveAndList tests saving and listing VTXOs.
func TestVTXOStoreSaveAndList(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	// First, create a round to satisfy foreign key constraint.
	roundID := testRoundIDDB("test-round-vtxo")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := store.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Create test VTXOs.
	vtxos := make([]*round.ClientVTXO, 3)
	for i := 0; i < 3; i++ {
		vtxos[i] = createTestClientVTXO(t, roundID, i)
	}

	// Save VTXOs.
	err = store.SaveVTXOs(ctx, vtxos)
	require.NoError(t, err)

	// List VTXOs.
	listedVTXOs, err := store.ListVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, listedVTXOs, 3)

	// Verify amounts.
	for _, vtxo := range listedVTXOs {
		require.NotZero(t, vtxo.Amount)
		require.NotNil(t, vtxo.OwnerKey.PubKey)
		require.NotNil(t, vtxo.OperatorKey)
	}
}

// TestVTXOStoreGetVTXO tests getting a specific VTXO by outpoint.
func TestVTXOStoreGetVTXO(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	// First, create a round to satisfy foreign key constraint.
	roundID := testRoundIDDB("test-round-get")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := store.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Create and save a test VTXO.
	vtxo := createTestClientVTXO(t, roundID, 42)
	err = store.SaveVTXOs(ctx, []*round.ClientVTXO{vtxo})
	require.NoError(t, err)

	// Get the VTXO.
	fetchedVTXO, err := store.GetVTXO(ctx, vtxo.Outpoint)
	require.NoError(t, err)
	require.NotNil(t, fetchedVTXO)
	require.Equal(t, vtxo.Outpoint, fetchedVTXO.Outpoint)
	require.Equal(t, vtxo.Amount, fetchedVTXO.Amount)
}

// TestVTXOStoreRoundMetadataRoundTrip verifies that CommitmentTxID,
// BatchExpiry, and CreatedHeight persisted by SaveVTXOs are mapped back
// onto ClientVTXO by the round-store readback path. Regression guard for
// the metadata race where the write side populated these fields but the
// conversion back to the domain type dropped them.
func TestVTXOStoreRoundMetadataRoundTrip(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-metadata")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	require.NoError(t, store.CommitState(ctx, testRound, state))

	vtxo := createTestClientVTXO(t, roundID, 13)
	var commitmentTxID chainhash.Hash
	for i := range commitmentTxID {
		commitmentTxID[i] = byte(i + 1)
	}
	vtxo.CommitmentTxID = commitmentTxID
	vtxo.BatchExpiry = 987654
	vtxo.CreatedHeight = 123456

	require.NoError(t, store.SaveVTXOs(ctx, []*round.ClientVTXO{vtxo}))

	fetched, err := store.GetVTXO(ctx, vtxo.Outpoint)
	require.NoError(t, err)
	require.NotNil(t, fetched)
	require.Equal(t, commitmentTxID, fetched.CommitmentTxID)
	require.Equal(t, int32(987654), fetched.BatchExpiry)
	require.Equal(t, int32(123456), fetched.CreatedHeight)
}

// TestVTXOStoreGetVTXOPreservesStoredPubKeyParity ensures that loading a VTXO
// through the round store keeps the exact stored owner pubkey instead of
// replacing it with the even-y x-only lift reconstructed from the policy
// template. Join-auth and other signing flows depend on preserving the
// wallet-owned key descriptor exactly as it was persisted.
func TestVTXOStoreGetVTXOPreservesStoredPubKeyParity(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-parity")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := store.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	vtxo := createTestClientVTXO(t, roundID, 77)
	for vtxo.OwnerKey.PubKey.SerializeCompressed()[0] != 0x03 {
		vtxo = createTestClientVTXO(t, roundID, 77)
	}

	err = store.SaveVTXOs(ctx, []*round.ClientVTXO{vtxo})
	require.NoError(t, err)

	fetchedVTXO, err := store.GetVTXO(ctx, vtxo.Outpoint)
	require.NoError(t, err)
	require.NotNil(t, fetchedVTXO)
	require.NotNil(t, fetchedVTXO.OwnerKey.PubKey)

	require.Equal(
		t, vtxo.OwnerKey.PubKey.SerializeCompressed(),
		fetchedVTXO.OwnerKey.PubKey.SerializeCompressed(),
	)
	require.Equal(
		t, vtxo.OperatorKey.SerializeCompressed(),
		fetchedVTXO.OperatorKey.SerializeCompressed(),
	)
}

// TestVTXOStoreSaveVTXOsHealsZeroLocatorOwner ensures that a healed VTXO can
// update a placeholder NULL client_key_id to a valid local 0/0 derivation
// path. Derivation path 0/0 is legitimate and must not be treated as
// "missing" during the conflict update.
func TestVTXOStoreSaveVTXOsHealsZeroLocatorOwner(t *testing.T) {
	t.Parallel()

	store, baseDB := newRoundStoreForTest(t)
	ctx := t.Context()

	roundID := testRoundIDDB("test-round-heal-zero-locator")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := store.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	vtxo := createTestClientVTXO(t, roundID, 123)
	vtxo.OwnerKey.KeyLocator = keychain.KeyLocator{}

	params, err := store.domainVTXOToInsertParams(ctx, baseDB.Queries, vtxo)
	require.NoError(t, err)

	// Simulate a minimal round-created row that has not yet had its owner
	// key registered: the client_key_id FK is NULL until SaveVTXOs heals
	// it.
	placeholder := params
	placeholder.ClientKeyID = sql.NullInt64{}

	err = baseDB.Queries.InsertVTXO(ctx, placeholder)
	require.NoError(t, err)

	err = store.SaveVTXOs(ctx, []*round.ClientVTXO{vtxo})
	require.NoError(t, err)

	fetchedVTXO, err := store.GetVTXO(ctx, vtxo.Outpoint)
	require.NoError(t, err)
	require.NotNil(t, fetchedVTXO)
	require.NotNil(t, fetchedVTXO.OwnerKey.PubKey)
	require.True(
		t, fetchedVTXO.OwnerKey.PubKey.IsEqual(vtxo.OwnerKey.PubKey),
	)
	require.Equal(t, vtxo.OwnerKey.Family, fetchedVTXO.OwnerKey.Family)
	require.Equal(t, vtxo.OwnerKey.Index, fetchedVTXO.OwnerKey.Index)
}

// TestVTXOStoreMarkSpent tests marking a VTXO as spent.
func TestVTXOStoreMarkSpent(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	// First, create a round to satisfy foreign key constraint.
	roundID := testRoundIDDB("test-round-spent")
	testRound := createTestRound(t, roundID)
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	err := store.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Create and save a test VTXO.
	vtxo := createTestClientVTXO(t, roundID, 99)
	err = store.SaveVTXOs(ctx, []*round.ClientVTXO{vtxo})
	require.NoError(t, err)

	// Verify it's in the list.
	listedVTXOs, err := store.ListVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, listedVTXOs, 1)

	// Mark as spent.
	err = store.MarkVTXOSpent(ctx, vtxo.Outpoint)
	require.NoError(t, err)

	// Verify it's no longer in the unspent list.
	listedVTXOs, err = store.ListVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, listedVTXOs, 0)
}

// boardingIntentFixture holds all the data needed for a single boarding
// intent in tests, including the wallet-layer objects needed to satisfy
// FK constraints.
type boardingIntentFixture struct {
	clientPubKey  *btcec.PublicKey
	operatorKey   *btcec.PublicKey
	boardingAddr  *wallet.BoardingAddress
	walletIntent  wallet.BoardingIntent
	roundIntent   round.BoardingIntent
	vtxoTemplates []types.VTXORequest
	outpoint      wire.OutPoint
	pkScript      []byte
	inputSig      *types.BoardingInputSignature
	clientTreeKey round.SignerKey
	clientTree    *tree.Tree
}

// createBoardingIntentFixture creates a complete boarding intent fixture with
// all wallet-layer dependencies. The index parameter is used to generate unique
// keys and outpoints for each fixture.
func createBoardingIntentFixture(
	t *testing.T, roundID round.RoundID, idx int,
) *boardingIntentFixture {

	// Create unique keys for this intent.
	clientPrivKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	clientPubKey := clientPrivKey.PubKey()

	operatorPrivKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPubKey := operatorPrivKey.PubKey()

	exitDelay := uint32(144)

	// Build the tapscript.
	tapscript, err := arkscript.VTXOTapScript(
		clientPubKey, operatorPubKey, exitDelay,
	)
	require.NoError(t, err)

	// Create the taproot address.
	taprootKey := txscript.ComputeTaprootOutputKey(
		&arkscript.ARKNUMSKey, tapscript.RootHash,
	)
	address, err := btcaddr.NewAddressTaproot(
		taprootKey.SerializeCompressed()[1:],
		&chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)

	pkScript, err := txscript.PayToAddrScript(address)
	require.NoError(t, err)

	keyDesc := keychain.KeyDescriptor{
		PubKey: clientPubKey,
		KeyLocator: keychain.KeyLocator{
			Family: keychain.KeyFamily(42),
			Index:  uint32(idx),
		},
	}

	boardingAddr := &wallet.BoardingAddress{
		Address:     address,
		Tapscript:   tapscript,
		KeyDesc:     keyDesc,
		OperatorKey: operatorPubKey,
		ExitDelay:   exitDelay,
	}

	// Create unique outpoint for this intent.
	intentOutpoint := wire.OutPoint{
		Hash: chainhash.Hash{
			0xaa,
			0xbb,
			byte(idx),
		},
		Index: uint32(idx),
	}

	// Create confirmation tx.
	confHash := chainhash.Hash{0xdd, 0xee, byte(idx)}
	confTx := wire.NewMsgTx(2)
	confTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{0x11, byte(idx)},
			Index: 0,
		},
	})
	confTx.AddTxOut(&wire.TxOut{
		Value:    int64(100000 * (idx + 1)),
		PkScript: pkScript,
	})

	walletIntent := wallet.BoardingIntent{
		Address:  *boardingAddr,
		Outpoint: intentOutpoint,
		ChainInfo: wallet.BoardingChainInfo{
			ConfHeight: int32(100 + idx),
			ConfHash:   confHash,
			ConfTx:     confTx,
			OutPoint:   intentOutpoint,
			Amount:     btcutil.Amount(100000 * (idx + 1)),
		},
		Status: wallet.BoardingStatusConfirmed,
	}

	// Create VTXO template for this intent (1:1 coupling at DB level for
	// now). TODO: Support multiple VTXOs per intent when we decouple
	// storage.
	signingKey := keychain.KeyDescriptor{
		PubKey: clientPubKey,
		KeyLocator: keychain.KeyLocator{
			Family: keychain.KeyFamily(43),
			Index:  uint32(idx * 10),
		},
	}
	ownerKey := keychain.KeyDescriptor{
		PubKey: clientPubKey,
		KeyLocator: keychain.KeyLocator{
			Family: types.VTXOOwnerKeyFamily,
			Index:  uint32(idx*10 + 1),
		},
	}
	vtxoTemplates := []types.VTXORequest{{
		Amount: btcutil.Amount(90000),
		PolicyTemplate: func() []byte {
			policy, err := arkscript.EncodeStandardVTXOTemplate(
				clientPubKey, operatorPubKey, exitDelay,
			)
			require.NoError(t, err)

			return policy
		}(),
		PkScript:    pkScript,
		Expiry:      exitDelay,
		ClientKey:   clientPubKey,
		OwnerKey:    ownerKey,
		OperatorKey: operatorPubKey,
		SigningKey:  signingKey,
	}}

	boardingRequest := types.BoardingRequest{
		Outpoint: &intentOutpoint,
		PolicyTemplate: func() []byte {
			policy, err := arkscript.EncodeStandardVTXOTemplate(
				clientPubKey, operatorPubKey, exitDelay,
			)
			require.NoError(t, err)

			return policy
		}(),
	}

	roundIntent := round.BoardingIntent{
		BoardingIntent: walletIntent,
		Request:        boardingRequest,
	}

	// Create input signature as a BoardingInputSignature.
	var sigBytes [64]byte
	copy(sigBytes[:], bytes.Repeat([]byte{byte(0xab + idx)}, 64))
	sig, err := schnorr.ParseSignature(sigBytes[:])
	require.NoError(t, err)

	inputSig := &types.BoardingInputSignature{
		InputIndex:      idx,
		Outpoint:        intentOutpoint,
		ClientSignature: sig,
	}

	// Create client tree using the actual tree builder (1 leaf per intent
	// to match 1:1 VTXO coupling).
	clientTreeKey := round.NewSignerKey(clientPubKey)
	rootOutpoint := wire.OutPoint{
		Hash: chainhash.Hash{
			0xc1,
			0x1e,
			byte(idx),
		},
		Index: uint32(idx),
	}
	rootOutput := &wire.TxOut{
		Value:    int64(90000 * (idx + 1)),
		PkScript: pkScript,
	}
	leaves := []tree.LeafDescriptor{
		{
			PkScript:    pkScript,
			Amount:      btcutil.Amount(90000 * (idx + 1)),
			CoSignerKey: clientPubKey,
		},
	}
	clientTree, err := tree.NewTree(
		rootOutpoint, rootOutput, leaves, operatorPubKey, nil, 2,
	)
	require.NoError(t, err)

	return &boardingIntentFixture{
		clientPubKey:  clientPubKey,
		operatorKey:   operatorPubKey,
		boardingAddr:  boardingAddr,
		walletIntent:  walletIntent,
		roundIntent:   roundIntent,
		vtxoTemplates: vtxoTemplates,
		outpoint:      intentOutpoint,
		pkScript:      pkScript,
		inputSig:      inputSig,
		clientTreeKey: clientTreeKey,
		clientTree:    clientTree,
	}
}

// TestRoundStoreDecoupledVTXOStorage verifies that VTXO requests are stored
// independently from boarding intents. This allows fan-out (1 input creating
// multiple outputs) and fan-in (multiple inputs funding 1 output) scenarios.
// The test creates 2 boarding intents but 3 VTXO requests to verify the counts
// are independent.
func TestRoundStoreDecoupledVTXOStorage(t *testing.T) {
	t.Parallel()

	const numIntents = 2
	const numVTXORequests = 3

	roundID := testRoundIDDB("test-round-decoupled-vtxo")

	ctx := t.Context()
	roundStore, db := newRoundStoreForTest(t)

	// Set up boarding store for FK constraints.
	boardingDB := NewTransactionExecutor(
		db,
		func(tx *sql.Tx) BoardingStore {
			return db.WithTx(tx)
		},
		btclog.Disabled,
	)
	intentDB := NewTransactionExecutor(
		db,
		func(tx *sql.Tx) PendingIntentStore {
			return db.WithTx(tx)
		},
		btclog.Disabled,
	)
	boardingStore := NewBoardingWalletStore(
		boardingDB, intentDB, &chaincfg.RegressionNetParams,
		clock.NewDefaultClock(),
	)

	// Create 2 boarding intent fixtures.
	fixtures := make([]*boardingIntentFixture, numIntents)
	for i := 0; i < numIntents; i++ {
		fixtures[i] = createBoardingIntentFixture(t, roundID, i)

		err := boardingStore.InsertBoardingAddress(
			ctx, fixtures[i].boardingAddr,
		)
		require.NoError(t, err)

		err = boardingStore.InsertBoardingIntents(
			ctx, nil, fixtures[i].walletIntent,
		)
		require.NoError(t, err)
	}

	// Build boarding intents from fixtures.
	roundIntents := make([]round.BoardingIntent, numIntents)
	inputSigs := make([]*types.BoardingInputSignature, numIntents)
	clientTrees := make(map[round.SignerKey]*tree.Tree)
	for i, f := range fixtures {
		roundIntents[i] = f.roundIntent
		inputSigs[i] = f.inputSig
		clientTrees[f.clientTreeKey] = f.clientTree
	}

	// Create 3 VTXO requests (more than boarding intents) to test
	// decoupled storage.
	allVtxos := make([]types.VTXORequest, numVTXORequests)
	for i := 0; i < numVTXORequests; i++ {
		privKey, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		operatorKey, err := btcec.NewPrivateKey()
		require.NoError(t, err)

		signingKey := keychain.KeyDescriptor{
			PubKey: privKey.PubKey(),
			KeyLocator: keychain.KeyLocator{
				Family: keychain.KeyFamily(50),
				Index:  uint32(i),
			},
		}
		ownerKey := keychain.KeyDescriptor{
			PubKey: privKey.PubKey(),
			KeyLocator: keychain.KeyLocator{
				Family: types.VTXOOwnerKeyFamily,
				Index:  uint32(100 + i),
			},
		}

		allVtxos[i] = types.VTXORequest{
			Amount: btcutil.Amount(30000 * (i + 1)),
			PolicyTemplate: func() []byte {
				policy, err := arkscript.
					EncodeStandardVTXOTemplate(
						privKey.PubKey(),
						operatorKey.PubKey(), 144,
					)
				require.NoError(t, err)

				return policy
			}(),
			PkScript:    fixtures[0].pkScript,
			Expiry:      144,
			ClientKey:   privKey.PubKey(),
			OwnerKey:    ownerKey,
			OperatorKey: operatorKey.PubKey(),
			SigningKey:  signingKey,
		}
	}

	// Create commitment tx with inputs from all boarding intents.
	tx := wire.NewMsgTx(2)
	for _, f := range fixtures {
		tx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: f.outpoint,
		})
	}
	tx.AddTxOut(&wire.TxOut{
		Value:    180000,
		PkScript: fixtures[0].pkScript,
	})
	commitTx, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)

	// Create VTXT tree. The output value must equal sum of leaf amounts
	// (30000 + 60000 + 90000 = 180000).
	vtxtTreeOutpoint := wire.OutPoint{
		Hash: chainhash.Hash{
			0x02,
		},
		Index: 0,
	}
	vtxtTreeOutput := &wire.TxOut{
		Value:    180000,
		PkScript: fixtures[0].pkScript,
	}
	vtxtLeaves := make([]tree.LeafDescriptor, numVTXORequests)
	for i := 0; i < numVTXORequests; i++ {
		vtxtLeaves[i] = tree.LeafDescriptor{
			PkScript:    fixtures[0].pkScript,
			Amount:      btcutil.Amount(30000 * (i + 1)),
			CoSignerKey: allVtxos[i].ClientKey,
		}
	}
	vtxtTree, err := tree.NewTree(
		vtxtTreeOutpoint, vtxtTreeOutput, vtxtLeaves,
		fixtures[0].operatorKey, nil, 2,
	)
	require.NoError(t, err)

	testRound := &round.Round{
		RoundID:       roundID,
		CommitmentTx:  fn.Some(commitTx),
		VTXOTreePaths: fn.Some(map[int]*tree.Tree{0: vtxtTree}),
		Intents: round.Intents{
			Boarding: roundIntents,
			VTXOs:    allVtxos,
		},
	}

	state := &round.InputSigSentState{
		RoundID:      roundID,
		CommitmentTx: commitTx,
		VTXOTreePaths: map[int]*tree.Tree{
			0: vtxtTree,
		},
		Intents: round.Intents{
			Boarding: roundIntents,
			VTXOs:    allVtxos,
		},
		ClientTrees: clientTrees,
		InputSigs:   inputSigs,
	}

	// Commit state.
	err = roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Fetch and verify.
	fetchedRound, fetchedState, err := roundStore.FetchState(ctx, roundID)
	require.NoError(t, err)

	// Verify boarding intents count.
	require.Len(
		t, fetchedRound.Intents.Boarding, numIntents, "expected %d "+
			"boarding intents", numIntents,
	)

	// Verify VTXO requests count is different from intents.
	inputSigState, ok := fetchedState.(*round.InputSigSentState)
	require.True(t, ok)
	require.Len(
		t, inputSigState.Intents.VTXOs, numVTXORequests, "expected "+
			"%d VTXO requests (decoupled from %d intents)",
		numVTXORequests, numIntents,
	)

	// Verify VTXO amounts were preserved correctly.
	for i, vtxo := range inputSigState.Intents.VTXOs {
		expectedAmount := btcutil.Amount(30000 * (i + 1))
		require.Equal(
			t, expectedAmount, vtxo.Amount, "VTXO %d amount "+
				"mismatch", i,
		)
		require.NotNil(t, vtxo.OwnerKey.PubKey)
		require.True(t, vtxo.OwnerKey.PubKey.IsEqual(vtxo.ClientKey))
		require.Equal(t, types.VTXOOwnerKeyFamily, vtxo.OwnerKey.Family)
		require.Equal(t, uint32(100+i), vtxo.OwnerKey.Index)
	}
}

func TestRoundVTXORequestParamsAcceptCustomPolicy(t *testing.T) {
	t.Parallel()

	sender, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiver, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	server, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:                               sender.PubKey(),
		Receiver:                             receiver.PubKey(),
		Server:                               server.PubKey(),
		PreimageHash:                         lntypes.Hash{1, 2, 3},
		RefundLocktime:                       144,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                18,
		UnilateralRefundWithoutReceiverDelay: 24,
	})
	require.NoError(t, err)

	policyTemplate, err := policy.Template.Encode()
	require.NoError(t, err)
	pkScript, err := policy.PkScript()
	require.NoError(t, err)

	req := &types.VTXORequest{
		Amount:         42_000,
		PolicyTemplate: policyTemplate,
		PkScript:       pkScript,
		Expiry:         24,
	}
	_, err = req.DecodeStandardPolicyTemplate()
	require.Error(t, err)

	db := NewTestDB(t)
	params, err := vtxoRequestToRoundParams(
		t.Context(), db, 1, "round-id", 0, req,
	)
	require.NoError(t, err)
	require.Equal(t, int64(42_000), params.Amount)
	require.Equal(t, pkScript, params.PkScript)
	require.Equal(t, int32(24), params.Expiry)
	require.Equal(t, policyTemplate, params.PolicyTemplate)
	require.Empty(t, params.ClientPubkey)
	require.Empty(t, params.OperatorPubkey)
	require.False(t, params.OwnerKeyID.Valid)
	require.False(t, params.SigningKeyID.Valid)
}

// TestListRoundsPaginated verifies cursor-based pagination of persisted
// rounds, including VTXO details returned per round.
func TestListRoundsPaginated(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	// Empty database returns empty results.
	summaries, err := store.ListRoundsPaginated(ctx, ListRoundsQuery{
		Limit: 10,
	})
	require.NoError(t, err)
	require.Empty(t, summaries)

	// Insert 5 rounds with deterministic IDs so we know their
	// lexicographic order.
	const numRounds = 5
	roundIDs := make([]round.RoundID, numRounds)
	for i := 0; i < numRounds; i++ {
		seed := "paginated-test-" + string(rune('a'+i))
		roundIDs[i] = testRoundIDDB(seed)

		testRound := createTestRound(t, roundIDs[i])
		state := &round.InputSigSentState{
			RoundID:     testRound.RoundID,
			ClientTrees: make(map[round.SignerKey]*tree.Tree),
		}

		err := store.CommitState(ctx, testRound, state)
		require.NoError(t, err)
	}

	// Save VTXOs for the first two rounds to test VTXO inclusion.
	for i := 0; i < 2; i++ {
		vtxos := make([]*round.ClientVTXO, 2)
		for j := 0; j < 2; j++ {
			vtxos[j] = createTestClientVTXO(
				t, roundIDs[i], i*10+j,
			)
		}
		err := store.SaveVTXOs(ctx, vtxos)
		require.NoError(t, err)
	}

	// Fetch all rounds (limit > numRounds).
	all, err := store.ListRoundsPaginated(ctx, ListRoundsQuery{
		Limit: 100,
	})
	require.NoError(t, err)
	require.Len(t, all, numRounds)

	// All should be input_sig_sent status.
	for _, s := range all {
		require.Equal(t, "input_sig_sent", s.Status)
	}

	// Verify ascending round_id order.
	for i := 1; i < len(all); i++ {
		require.True(
			t, all[i-1].RoundID.String() < all[i].RoundID.String(),
			"rounds not in ascending order",
		)
	}

	// Verify VTXOs are attached to the right rounds. The first
	// two rounds should each have 2 VTXOs; the rest have none.
	vtxoRoundIDs := make(map[string]int)
	for _, s := range all {
		vtxoRoundIDs[s.RoundID.String()] = len(s.VTXOs)
	}
	for i := 0; i < 2; i++ {
		cnt, ok := vtxoRoundIDs[roundIDs[i].String()]
		require.True(t, ok)
		require.Equal(t, 2, cnt,
			"round %d should have 2 VTXOs", i)
	}

	// Test page_size limiting: request first 2 rounds.
	page1, err := store.ListRoundsPaginated(ctx, ListRoundsQuery{
		Limit: 2,
	})
	require.NoError(t, err)
	require.Len(t, page1, 2)

	// Use last round_id as cursor for next page.
	cursor := page1[len(page1)-1].RoundID.String()
	page2, err := store.ListRoundsPaginated(ctx, ListRoundsQuery{
		Cursor: cursor,
		Limit:  2,
	})
	require.NoError(t, err)
	require.Len(t, page2, 2)

	// Third page should have 1 remaining round.
	cursor = page2[len(page2)-1].RoundID.String()
	page3, err := store.ListRoundsPaginated(ctx, ListRoundsQuery{
		Cursor: cursor,
		Limit:  2,
	})
	require.NoError(t, err)
	require.Len(t, page3, 1)

	// Fourth page should be empty.
	cursor = page3[0].RoundID.String()
	page4, err := store.ListRoundsPaginated(ctx, ListRoundsQuery{
		Cursor: cursor,
		Limit:  2,
	})
	require.NoError(t, err)
	require.Empty(t, page4)

	// Finalize one round and verify status changes.
	var txid chainhash.Hash
	txid[0] = 0xff
	confInfo := round.ConfInfo{
		Height: 999,
		BlockHash: chainhash.Hash{
			0xab,
		},
	}
	err = store.FinalizeRound(ctx, roundIDs[0], txid, confInfo, nil)
	require.NoError(t, err)

	// Re-fetch all — the finalized round should show "confirmed".
	all, err = store.ListRoundsPaginated(ctx, ListRoundsQuery{
		Limit: 100,
	})
	require.NoError(t, err)
	for _, s := range all {
		if s.RoundID == roundIDs[0] {
			require.Equal(t, "confirmed", s.Status)
		} else {
			require.Equal(t, "input_sig_sent", s.Status)
		}
	}
}

// TestListRoundsPaginatedFiltersBeforeLimit verifies persisted round filters
// are applied before cursor pagination and LIMIT.
func TestListRoundsPaginatedFiltersBeforeLimit(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	const numRounds = 4
	roundIDs := make([]round.RoundID, 0, numRounds)
	for i := 0; i < numRounds; i++ {
		roundID := testRoundIDDB(
			"filtered-paginated-test-" + string(rune('a'+i)),
		)
		testRound := createTestRound(t, roundID)
		state := &round.InputSigSentState{
			RoundID:     testRound.RoundID,
			ClientTrees: make(map[round.SignerKey]*tree.Tree),
		}

		err := store.CommitState(ctx, testRound, state)
		require.NoError(t, err)

		roundIDs = append(roundIDs, roundID)
	}

	sort.Slice(roundIDs, func(i, j int) bool {
		return roundIDs[i].String() < roundIDs[j].String()
	})

	var txid chainhash.Hash
	txid[0] = 0xaa
	err := store.FinalizeRound(ctx, roundIDs[len(roundIDs)-1], txid,
		round.ConfInfo{
			Height:    999,
			BlockHash: chainhash.Hash{0xbb},
		}, nil,
	)
	require.NoError(t, err)

	confirmed, err := store.ListRoundsPaginated(ctx, ListRoundsQuery{
		Limit:  1,
		Status: "confirmed",
	})
	require.NoError(t, err)
	require.Len(t, confirmed, 1)
	require.Equal(t, roundIDs[len(roundIDs)-1], confirmed[0].RoundID)
	require.Equal(t, "confirmed", confirmed[0].Status)

	inputSigSent, err := store.ListRoundsPaginated(ctx, ListRoundsQuery{
		Limit:  2,
		Status: "input_sig_sent",
	})
	require.NoError(t, err)
	require.Len(t, inputSigSent, 2)
	for _, summary := range inputSigSent {
		require.Equal(t, "input_sig_sent", summary.Status)
	}
}

// TestRoundStoreWithBoardingGroup verifies that rounds with boarding intents
// can be persisted and recovered correctly. This is critical because boarding
// intents link on-chain UTXOs to virtual transaction outputs - losing this
// mapping after a checkpoint would leave the client unable to prove ownership
// of VTXOs created from their boarding funds.
func TestRoundStoreWithBoardingGroup(t *testing.T) {
	t.Parallel()

	const numIntents = 2
	roundID := testRoundIDDB("test-round-boarding")

	ctx := t.Context()
	roundStore, db := newRoundStoreForTest(t)

	// The round store queries the base boarding tables (boarding_addresses,
	// boarding_intents) when reconstructing rounds, so we need to populate
	// those first to satisfy foreign key constraints.
	boardingDB := NewTransactionExecutor(
		db,
		func(tx *sql.Tx) BoardingStore {
			return db.WithTx(tx)
		},
		btclog.Disabled,
	)
	intentDB := NewTransactionExecutor(
		db,
		func(tx *sql.Tx) PendingIntentStore {
			return db.WithTx(tx)
		},
		btclog.Disabled,
	)
	boardingStore := NewBoardingWalletStore(
		boardingDB, intentDB, &chaincfg.RegressionNetParams,
		clock.NewDefaultClock(),
	)

	// Create multiple boarding intent fixtures with their wallet-layer
	// dependencies.
	fixtures := make([]*boardingIntentFixture, numIntents)
	for i := 0; i < numIntents; i++ {
		fixtures[i] = createBoardingIntentFixture(t, roundID, i)

		// Insert wallet-layer objects to satisfy FK constraints.
		err := boardingStore.InsertBoardingAddress(
			ctx, fixtures[i].boardingAddr,
		)
		require.NoError(t, err)

		err = boardingStore.InsertBoardingIntents(
			ctx, nil, fixtures[i].walletIntent,
		)
		require.NoError(t, err)
	}
	// The commitment transaction can order inputs differently from the
	// client's boarding intent list. Recovery must preserve the actual
	// commitment input index stored in the signature, not the intent's
	// position in the local slice.
	fixtures[0].inputSig.InputIndex = 1
	fixtures[1].inputSig.InputIndex = 0

	// Build the round's boarding group from the fixtures.
	roundIntents := make([]round.BoardingIntent, numIntents)
	allVtxos := make([]types.VTXORequest, 0, numIntents)
	inputSigs := make([]*types.BoardingInputSignature, numIntents)
	clientTrees := make(map[round.SignerKey]*tree.Tree)
	for i, f := range fixtures {
		roundIntents[i] = f.roundIntent
		allVtxos = append(allVtxos, f.vtxoTemplates...)
		inputSigs[i] = f.inputSig
		clientTrees[f.clientTreeKey] = f.clientTree
	}

	// Create the commitment tx with inputs from all boarding intents.
	tx := wire.NewMsgTx(2)
	for i := len(fixtures) - 1; i >= 0; i-- {
		f := fixtures[i]
		tx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: f.outpoint,
		})
	}
	tx.AddTxOut(&wire.TxOut{
		Value:    190000,
		PkScript: fixtures[0].pkScript,
	})
	commitTx, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)

	// Create the VTXT tree using the actual tree builder.
	vtxtTreeOutpoint := wire.OutPoint{
		Hash: chainhash.Hash{
			0x02,
		},
		Index: 0,
	}
	vtxtTreeOutput := &wire.TxOut{
		Value:    90000,
		PkScript: fixtures[0].pkScript,
	}
	vtxtLeaves := make([]tree.LeafDescriptor, 0, numIntents)
	for _, f := range fixtures {
		for range f.vtxoTemplates {
			vtxtLeaves = append(vtxtLeaves, tree.LeafDescriptor{
				PkScript:    f.pkScript,
				Amount:      45000,
				CoSignerKey: f.clientPubKey,
			})
		}
	}
	vtxtTree, err := tree.NewTree(
		vtxtTreeOutpoint, vtxtTreeOutput, vtxtLeaves,
		fixtures[0].operatorKey, nil, 2,
	)
	require.NoError(t, err)

	testRound := &round.Round{
		RoundID:       roundID,
		CommitmentTx:  fn.Some(commitTx),
		VTXOTreePaths: fn.Some(map[int]*tree.Tree{0: vtxtTree}),
		Intents: round.Intents{
			Boarding: roundIntents,
			VTXOs:    allVtxos,
		},
	}

	// Create the FSM state with all intents, signatures, and client trees.
	state := &round.InputSigSentState{
		RoundID:      roundID,
		CommitmentTx: commitTx,
		VTXOTreePaths: map[int]*tree.Tree{
			0: vtxtTree,
		},
		Intents: round.Intents{
			Boarding: roundIntents,
			VTXOs:    allVtxos,
		},
		ClientTrees: clientTrees,
		InputSigs:   inputSigs,
	}

	// Commit the state.
	err = roundStore.CommitState(ctx, testRound, state)
	require.NoError(t, err)

	// Fetch the state back.
	fetchedRound, fetchedState, err := roundStore.FetchState(ctx, roundID)
	require.NoError(t, err)
	require.NotNil(t, fetchedRound)
	require.NotNil(t, fetchedState)

	// Verify round fields.
	require.Equal(t, roundID, fetchedRound.RoundID)

	// ConfInfo is None at commit time (not yet confirmed).
	require.True(t, fetchedRound.ConfInfo.IsNone())

	// Verify boarding intents were persisted with all intents.
	require.Len(t, fetchedRound.Intents.Boarding, numIntents)
	for i, f := range fixtures {
		fetchedIntent := fetchedRound.Intents.Boarding[i]
		require.Equal(t, f.outpoint, fetchedIntent.Outpoint)
	}

	// Verify FSM state type.
	inputSigState, ok := fetchedState.(*round.InputSigSentState)
	require.True(t, ok)
	require.Equal(t, roundID, inputSigState.RoundID)

	// Verify VTXO templates were persisted (1 per intent for now).
	require.Len(t, inputSigState.Intents.VTXOs, numIntents)

	// Verify all input signatures were persisted and recovered.
	require.Len(t, inputSigState.InputSigs, numIntents)
	for i, f := range fixtures {
		require.Equal(t, f.inputSig, inputSigState.InputSigs[i])
	}

	// Verify all client trees were persisted and recovered.
	require.Len(t, inputSigState.ClientTrees, numIntents)
	for _, f := range fixtures {
		fetchedTree, ok := inputSigState.ClientTrees[f.clientTreeKey]
		require.True(t, ok, "client tree not found for key")
		require.Equal(
			t, f.clientTree.BatchOutpoint,
			fetchedTree.BatchOutpoint,
		)
		require.Equal(
			t, f.clientTree.Root.Input, fetchedTree.Root.Input,
		)

		// Verify tree structure was preserved. The number of outputs
		// should match: one per leaf group + 1 anchor output (P2A).
		// Each fixture creates 1 leaf (1:1 coupling).
		numLeaves := 1
		expectedOutputs := numLeaves + 1
		require.Len(t, fetchedTree.Root.Outputs, expectedOutputs)
	}

	// Verify client tree txids were populated in the index table.
	for _, f := range fixtures {
		// Extract expected txids from the original client tree.
		expectedTxids, err := f.clientTree.ExtractTxids()
		require.NoError(t, err)
		require.NotEmpty(t, expectedTxids)

		// Query the stored txids from the database.
		storedTxids, err := db.GetClientTreeTxids(
			ctx, sqlc.GetClientTreeTxidsParams{
				RoundID:   roundID.String(),
				ClientKey: f.clientTreeKey[:],
			},
		)
		require.NoError(t, err)

		// Verify the count matches.
		require.Len(
			t, storedTxids, len(expectedTxids),
			"txid count mismatch for client tree",
		)

		// Sort both lists by txid for deterministic comparison. The
		// order within a level may differ due to map iteration order.
		sort.Slice(expectedTxids, func(i, j int) bool {
			return bytes.Compare(
				expectedTxids[i].Txid[:],
				expectedTxids[j].Txid[:],
			) < 0
		})
		sort.Slice(storedTxids, func(i, j int) bool {
			return bytes.Compare(
				storedTxids[i].Txid, storedTxids[j].Txid,
			) < 0
		})

		// Verify each txid was stored with correct level.
		for i, expected := range expectedTxids {
			stored := storedTxids[i]
			require.Equal(
				t, expected.Txid[:], stored.Txid, "txid "+
					"mismatch at index %d", i,
			)

			expLevel := int32(expected.TreeLevel)
			require.Equal(
				t, expLevel, stored.TreeLevel,
				"tree level mismatch for txid",
			)
		}

		// Verify we can lookup the client tree by any of its txids.
		for _, expected := range expectedTxids {
			treeByTxid, err := db.GetClientTreeByTxid(
				ctx, expected.Txid[:],
			)
			require.NoError(t, err)
			require.Equal(t, roundID.String(), treeByTxid.RoundID)
			require.Equal(
				t, f.clientTreeKey[:], treeByTxid.ClientKey,
			)
		}
	}
}

// TestCommitStateClearsSendIntentAnchors verifies the adoption-side half of
// the pending-intents outbox contract for onchain sends: committing a round
// whose forfeit set covers a persisted send_onchain intent's anchors deletes
// those anchors — and the orphaned parent row — inside the same transaction,
// while an unrelated intent's anchors survive untouched.
func TestCommitStateClearsSendIntentAnchors(t *testing.T) {
	t.Parallel()

	store, baseDB := newRoundStoreForTest(t)
	ctx := t.Context()

	// Build a pending-intent store over the same database so the test
	// observes exactly what the wallet's replay pass would see.
	intentDB := NewTransactionExecutor(
		baseDB,
		func(tx *sql.Tx) PendingIntentStore {
			return baseDB.WithTx(tx)
		},
		btclog.Disabled,
	)
	intentStore := NewPendingIntentPersistenceStore(intentDB)

	opA := wire.OutPoint{Hash: chainhash.Hash{0xa1}, Index: 0}
	opB := wire.OutPoint{Hash: chainhash.Hash{0xa2}, Index: 1}
	opOther := wire.OutPoint{Hash: chainhash.Hash{0xa3}, Index: 0}

	adoptedPayload := &wallet.SendOnChainIntentPayload{
		DestinationPkScript: append(
			[]byte{0x51, 0x20}, make([]byte, 32)...,
		),
		TargetAmountSat: 30_000,
	}
	adopted := wallet.PendingIntent{
		ID: wallet.NewPendingIntentID(
			adoptedPayload, []wire.OutPoint{opA, opB},
		),
		Payload:     adoptedPayload,
		RequestedAt: 1_700_000_000,
		Anchors: []wire.OutPoint{
			opA,
			opB,
		},
	}
	survivorPayload := &wallet.SendOnChainIntentPayload{
		DestinationPkScript: append(
			[]byte{0x51, 0x20}, make([]byte, 32)...,
		),
		TargetAmountSat: 45_000,
	}
	survivor := wallet.PendingIntent{
		ID: wallet.NewPendingIntentID(
			survivorPayload, []wire.OutPoint{opOther},
		),
		Payload:     survivorPayload,
		RequestedAt: 1_700_000_001,
		Anchors: []wire.OutPoint{
			opOther,
		},
	}
	require.NoError(t, intentStore.UpsertPendingIntent(ctx, adopted))
	require.NoError(t, intentStore.UpsertPendingIntent(ctx, survivor))

	// Commit a round whose forfeit set consumes exactly the adopted
	// intent's anchors.
	testRound := createTestRound(
		t, testRoundIDDB("send-anchor-clear-round"),
	)
	testRound.Intents.Forfeits = []types.ForfeitRequest{
		{
			VTXOOutpoint: &opA,
		},
		{
			VTXOOutpoint: &opB,
		},
	}

	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	testRound.CommitmentTx.WhenSome(func(packet *psbt.Packet) {
		state.CommitmentTx = packet
	})

	require.NoError(t, store.CommitState(ctx, testRound, state))

	// The adopted intent must be gone (anchors cleared, orphaned parent
	// swept); the unrelated intent must survive with its anchor intact.
	remaining, err := intentStore.ListPendingIntents(
		ctx, wallet.PendingIntentKindSendOnChain,
	)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Equal(t, survivor.ID, remaining[0].ID)
	require.ElementsMatch(
		t, []wire.OutPoint{opOther}, remaining[0].Anchors,
	)
}

// TestFailForfeitIntentsMarksSendFailed verifies the terminal-failure half of
// the send-intent lifecycle: FailForfeitIntents marks the send intent anchored
// to the failed round's forfeit set as failed (recording reason and code) so it
// is excluded from replay, retains its anchors and header so the record is
// durable and still correlatable, and leaves an unrelated intent untouched.
func TestFailForfeitIntentsMarksSendFailed(t *testing.T) {
	t.Parallel()

	store, baseDB := newRoundStoreForTest(t)
	ctx := t.Context()

	intentDB := NewTransactionExecutor(
		baseDB,
		func(tx *sql.Tx) PendingIntentStore {
			return baseDB.WithTx(tx)
		},
		btclog.Disabled,
	)
	intentStore := NewPendingIntentPersistenceStore(intentDB)

	opA := wire.OutPoint{Hash: chainhash.Hash{0xb1}, Index: 0}
	opB := wire.OutPoint{Hash: chainhash.Hash{0xb2}, Index: 1}
	opOther := wire.OutPoint{Hash: chainhash.Hash{0xb3}, Index: 0}

	failingPayload := &wallet.SendOnChainIntentPayload{
		DestinationPkScript: append(
			[]byte{0x51, 0x20}, make([]byte, 32)...,
		),
		TargetAmountSat: 30_000,
	}
	failing := wallet.PendingIntent{
		ID: wallet.NewPendingIntentID(
			failingPayload, []wire.OutPoint{opA, opB},
		),
		Payload:     failingPayload,
		RequestedAt: 1_700_000_000,
		Anchors: []wire.OutPoint{
			opA,
			opB,
		},
	}
	survivorPayload := &wallet.SendOnChainIntentPayload{
		DestinationPkScript: append(
			[]byte{0x51, 0x20}, make([]byte, 32)...,
		),
		TargetAmountSat: 45_000,
	}
	survivor := wallet.PendingIntent{
		ID: wallet.NewPendingIntentID(
			survivorPayload, []wire.OutPoint{opOther},
		),
		Payload:     survivorPayload,
		RequestedAt: 1_700_000_001,
		Anchors: []wire.OutPoint{
			opOther,
		},
	}
	require.NoError(t, intentStore.UpsertPendingIntent(ctx, failing))
	require.NoError(t, intentStore.UpsertPendingIntent(ctx, survivor))

	const reason = "build commitment tx: fund psbt: insufficient funds"

	// Fail the send intent anchored to the round's forfeit set.
	require.NoError(
		t,
		store.FailForfeitIntents(
			ctx, []wire.OutPoint{opA, opB}, reason,
			round.RoundFailureInsufficientOperatorFunds,
		),
	)

	// The failed intent must be excluded from the replay list (it must not
	// re-submit into the same wall); the survivor still replays.
	remaining, err := intentStore.ListPendingIntents(
		ctx, wallet.PendingIntentKindSendOnChain,
	)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Equal(t, survivor.ID, remaining[0].ID)

	// The failed intent's header is retained (not deleted) with the reason
	// and typed code, so the failure is a durable, correlatable record.
	failed, err := baseDB.Queries.GetPendingIntentByID(ctx, failing.ID[:])
	require.NoError(t, err)
	require.Equal(t, "failed", failed.Status)
	require.True(t, failed.FailureReason.Valid)
	require.Equal(t, reason, failed.FailureReason.String)
	require.Equal(
		t, int32(round.RoundFailureInsufficientOperatorFunds),
		failed.FailureCode,
	)

	// The failed intent's anchors are retained so the record stays
	// correlatable by its consumed outpoints.
	anchorCount, err := baseDB.Queries.CountPendingIntentAnchorsByIntentID(
		ctx, failing.ID[:],
	)
	require.NoError(t, err)
	require.EqualValues(t, 2, anchorCount)

	// Idempotent: re-failing the same outpoints is a no-op (status guard).
	require.NoError(
		t,
		store.FailForfeitIntents(
			ctx, []wire.OutPoint{opA}, "second call",
			round.RoundFailureUnknown,
		),
	)
	failed, err = baseDB.Queries.GetPendingIntentByID(ctx, failing.ID[:])
	require.NoError(t, err)
	require.Equal(
		t, reason, failed.FailureReason.String,
		"a repeat fail must not overwrite the original reason",
	)
}

// TestRepersistFailedSendIntentRearmsReplay verifies that re-persisting a
// terminally failed send intent re-arms it as pending. NewPendingIntentID is
// deterministic, so a user retrying the same send (same inputs, same payload)
// reuses the same intent_id and upserts onto the retained 'failed' row; the
// upsert must reset the status back to pending so the retry is replayable
// again. Without the reset, a retry that crashes before the round adopts it
// would be silently dropped by the pending-only replay filter.
func TestRepersistFailedSendIntentRearmsReplay(t *testing.T) {
	t.Parallel()

	store, baseDB := newRoundStoreForTest(t)
	ctx := t.Context()

	intentDB := NewTransactionExecutor(
		baseDB,
		func(tx *sql.Tx) PendingIntentStore {
			return baseDB.WithTx(tx)
		},
		btclog.Disabled,
	)
	intentStore := NewPendingIntentPersistenceStore(intentDB)

	opA := wire.OutPoint{Hash: chainhash.Hash{0xc1}, Index: 0}

	payload := &wallet.SendOnChainIntentPayload{
		DestinationPkScript: append(
			[]byte{0x51, 0x20}, make([]byte, 32)...,
		),
		TargetAmountSat: 30_000,
	}
	intent := wallet.PendingIntent{
		ID: wallet.NewPendingIntentID(
			payload, []wire.OutPoint{opA},
		),
		Payload:     payload,
		RequestedAt: 1_700_000_000,
		Anchors: []wire.OutPoint{
			opA,
		},
	}
	require.NoError(t, intentStore.UpsertPendingIntent(ctx, intent))

	// Terminally fail the intent, then confirm it drops out of the replay
	// list.
	require.NoError(
		t,
		store.FailForfeitIntents(
			ctx, []wire.OutPoint{opA}, "build commitment tx: "+
				"insufficient funds",
			round.RoundFailureInsufficientOperatorFunds,
		),
	)
	remaining, err := intentStore.ListPendingIntents(
		ctx, wallet.PendingIntentKindSendOnChain,
	)
	require.NoError(t, err)
	require.Empty(t, remaining, "failed intent must not replay")

	// Re-persist the identical intent, as a retry of the same send would.
	// The deterministic ID collides with the retained failed row, so the
	// upsert must re-arm it as pending.
	require.NoError(t, intentStore.UpsertPendingIntent(ctx, intent))

	remaining, err = intentStore.ListPendingIntents(
		ctx, wallet.PendingIntentKindSendOnChain,
	)
	require.NoError(t, err)
	require.Len(t, remaining, 1, "re-persisted intent must replay again")
	require.Equal(t, intent.ID, remaining[0].ID)

	// The status and failure fields must be cleared so no stale failure
	// leaks onto the re-armed record.
	armed, err := baseDB.Queries.GetPendingIntentByID(ctx, intent.ID[:])
	require.NoError(t, err)
	require.Equal(t, "pending", armed.Status)
	require.False(
		t, armed.FailureReason.Valid, "failure reason must be cleared",
	)
	require.Equal(
		t, int32(0), armed.FailureCode, "failure code must be cleared",
	)
}

// TestOrphanSweepKeepsFailedSendRecord verifies that the durable failed record
// survives the orphan sweep even after its consumed coin is reused by a later
// send. When the released VTXO is respent, persisting the new intent rebinds
// the shared anchor away from the failed intent, orphaning it, and the sweep
// that runs on every upsert would delete the header and detail of a plain
// pending orphan. A 'failed' intent must be spared so its reason and typed code
// stay a durable, intent_id-correlated record for the activity projection.
func TestOrphanSweepKeepsFailedSendRecord(t *testing.T) {
	t.Parallel()

	store, baseDB := newRoundStoreForTest(t)
	ctx := t.Context()

	intentDB := NewTransactionExecutor(
		baseDB,
		func(tx *sql.Tx) PendingIntentStore {
			return baseDB.WithTx(tx)
		},
		btclog.Disabled,
	)
	intentStore := NewPendingIntentPersistenceStore(intentDB)

	opShared := wire.OutPoint{Hash: chainhash.Hash{0xd1}, Index: 0}

	// A single-anchor send intent, terminally failed. Its lone anchor is
	// the coin that returns to LIVE and can be respent.
	failingPayload := &wallet.SendOnChainIntentPayload{
		DestinationPkScript: append(
			[]byte{0x51, 0x20}, make([]byte, 32)...,
		),
		TargetAmountSat: 30_000,
	}
	failing := wallet.PendingIntent{
		ID: wallet.NewPendingIntentID(
			failingPayload, []wire.OutPoint{opShared},
		),
		Payload:     failingPayload,
		RequestedAt: 1_700_000_000,
		Anchors: []wire.OutPoint{
			opShared,
		},
	}
	require.NoError(t, intentStore.UpsertPendingIntent(ctx, failing))

	const reason = "build commitment tx: insufficient funds"
	require.NoError(
		t,
		store.FailForfeitIntents(
			ctx, []wire.OutPoint{opShared}, reason,
			round.RoundFailureInsufficientOperatorFunds,
		),
	)

	// A later send reuses the released coin. Its distinct payload yields a
	// distinct intent_id, so persisting it rebinds the shared anchor away
	// from the failed intent, orphaning it, then runs the sweep.
	retryPayload := &wallet.SendOnChainIntentPayload{
		DestinationPkScript: append(
			[]byte{0x51, 0x20}, make([]byte, 32)...,
		),
		TargetAmountSat: 55_000,
	}
	retry := wallet.PendingIntent{
		ID: wallet.NewPendingIntentID(
			retryPayload, []wire.OutPoint{opShared},
		),
		Payload:     retryPayload,
		RequestedAt: 1_700_000_100,
		Anchors: []wire.OutPoint{
			opShared,
		},
	}
	require.NoError(t, intentStore.UpsertPendingIntent(ctx, retry))

	// The failed record must survive the sweep: both its header (status and
	// reason) and its send detail are retained.
	failed, err := baseDB.Queries.GetPendingIntentByID(ctx, failing.ID[:])
	require.NoError(t, err)
	require.Equal(
		t, "failed", failed.Status,
		"failed header must survive the sweep",
	)
	require.Equal(t, reason, failed.FailureReason.String)

	detailCount, err := baseDB.Queries.CountPendingSendIntentsByIntentID(
		ctx, failing.ID[:],
	)
	require.NoError(t, err)
	require.EqualValues(
		t, 1, detailCount, "failed send detail must survive the sweep",
	)

	// The retry is the sole live pending intent; the failed one does not
	// replay.
	remaining, err := intentStore.ListPendingIntents(
		ctx, wallet.PendingIntentKindSendOnChain,
	)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Equal(t, retry.ID, remaining[0].ID)
}

// newRoundAndBoardingStoresForTest builds a round store and a boarding wallet
// store over one database. FailRound spans both domains, since it retires the
// round row and returns the deposits that row adopted, so a test that reads
// the deposit back has to see the same rows the round store wrote.
func newRoundAndBoardingStoresForTest(t *testing.T) (*RoundPersistenceStore,
	*BoardingWalletStore, *BaseDB) {

	t.Helper()

	db := NewTestDB(t)
	testClock := clock.NewDefaultClock()

	roundDB := NewTransactionExecutor(
		db.BaseDB,
		func(tx *sql.Tx) RoundStore {
			return db.WithTx(tx)
		},
		btclog.Disabled,
	)
	boardingDB := NewTransactionExecutor(
		db.BaseDB,
		func(tx *sql.Tx) BoardingStore {
			return db.WithTx(tx)
		},
		btclog.Disabled,
	)
	intentDB := NewTransactionExecutor(
		db.BaseDB,
		func(tx *sql.Tx) PendingIntentStore {
			return db.WithTx(tx)
		},
		btclog.Disabled,
	)

	roundStore := NewRoundPersistenceStore(
		roundDB, &chaincfg.RegressionNetParams, testClock,
	)
	boardingStore := NewBoardingWalletStore(
		boardingDB, intentDB, &chaincfg.RegressionNetParams, testClock,
	)

	return roundStore, boardingStore, db.BaseDB
}

// TestRoundStoreFailRoundReleasesDeposit is the money half of
// wavelength#1051. Arming the reconcile clock un-parks the client FSM, but a
// dead round still has to give the deposit back, and until FailRound existed
// nothing did: the checkpoint row stayed in ListActiveRounds and the intent
// stayed adopted, which keeps it out of both the sweep and the boardable pool
// permanently, with or without its CSV expiring.
//
// The recovery machinery was already built. ListBoardingIntentsByStatus and
// ListBoardingIntentsBySweepableStatuses both re-admit a confirmed intent
// exactly when its linked round reads 'failed'; nothing ever wrote that
// status, so the path was unreachable.
func TestRoundStoreFailRoundReleasesDeposit(t *testing.T) {
	t.Parallel()

	roundStore, boardingStore, db := newRoundAndBoardingStoresForTest(t)
	ctx := t.Context()

	// A confirmed deposit, adopted by a round that reached the checkpoint
	// and then died.
	intent := createSweepStoreIntent(t, boardingStore)
	deadRound := testRoundIDDB("dead-deposit")
	insertRoundBoardingIntentForTest(
		t, db, deadRound.String(),
		"input_sig_sent", intent,
	)
	require.NoError(
		t, boardingStore.UpdateBoardingIntentStatus(
			ctx, intent.Outpoint, wallet.BoardingStatusAdopted,
		),
	)

	// While the round is live the deposit is correctly invisible: it is
	// committed to a round, so it is neither boardable nor sweepable.
	assertDepositRecoverable(t, boardingStore, intent, false)

	require.NoError(t, roundStore.FailRound(ctx, deadRound))

	// The round no longer re-hydrates on startup.
	active, err := roundStore.ListActiveRounds(ctx)
	require.NoError(t, err)
	require.Empty(t, active, "dead round still reloads on every start")

	// And the deposit is back: boardable for a retry, sweepable for an
	// on-chain exit, and no longer pinned against the board limit.
	assertDepositRecoverable(t, boardingStore, intent, true)

	adopted, err := boardingStore.FetchBoardingIntentsByStatus(
		ctx, wallet.BoardingStatusAdopted,
	)
	require.NoError(t, err)
	require.Empty(
		t, adopted, "deposit still counted against the board limit "+
			"after its round died",
	)
}

// assertDepositRecoverable checks both recovery routes for a deposit at once:
// whether it can be boarded again, and whether it can be swept back on-chain.
func assertDepositRecoverable(t *testing.T, store *BoardingWalletStore,
	intent wallet.BoardingIntent, want bool) {

	t.Helper()

	ctx := t.Context()

	confirmed, err := store.FetchBoardingIntentsByStatus(
		ctx, wallet.BoardingStatusConfirmed,
	)
	require.NoError(t, err)

	sweepable, err := store.FetchBoardingIntentsBySweepableStatuses(
		ctx, []wallet.BoardingStatus{
			wallet.BoardingStatusConfirmed,
			wallet.BoardingStatusFailed,
			wallet.BoardingStatusExpired,
		},
	)
	require.NoError(t, err)

	require.Lenf(
		t, confirmed, boolToLen(want),
		"boardable = %v, want %v", len(confirmed) > 0, want,
	)
	require.Lenf(
		t, sweepable, boolToLen(want),
		"sweepable = %v, want %v", len(sweepable) > 0, want,
	)

	if want {
		require.Equal(t, intent.Outpoint, confirmed[0].Outpoint)
		require.Equal(t, intent.Outpoint, sweepable[0].Outpoint)
	}
}

// boolToLen maps an expectation about presence onto the expected slice length.
func boolToLen(present bool) int {
	if present {
		return 1
	}

	return 0
}

// TestRoundStoreFailRoundLeavesSweptDepositAlone pins the guard on the
// revert: the SQL only moves an intent that is still 'adopted', so a deposit
// a sweep has already claimed is not dragged back into the boardable pool by
// a late round retirement.
func TestRoundStoreFailRoundLeavesSweptDepositAlone(t *testing.T) {
	t.Parallel()

	roundStore, boardingStore, db := newRoundAndBoardingStoresForTest(t)
	ctx := t.Context()

	intent := createSweepStoreIntent(t, boardingStore)
	sweptRound := testRoundIDDB("already-swept")
	insertRoundBoardingIntentForTest(
		t, db, sweptRound.String(),
		"input_sig_sent", intent,
	)
	require.NoError(
		t, boardingStore.UpdateBoardingIntentStatus(
			ctx, intent.Outpoint, wallet.BoardingStatusSweepPending,
		),
	)

	require.NoError(t, roundStore.FailRound(ctx, sweptRound))

	got, err := boardingStore.GetIntent(ctx, intent.Outpoint)
	require.NoError(t, err)
	require.Equal(
		t, wallet.BoardingStatusSweepPending, got.Status,
		"round retirement clobbered an in-flight sweep",
	)
}

// TestRoundStoreFailRoundLeavesConfirmedRoundAlone pins the guard that makes
// FailRound safe to call on any round. A confirmed round's intents are still
// literally 'adopted' in the table (the listing queries hide them by joining
// on round status rather than by rewriting them), so an unguarded revert would
// hand back a deposit the commitment already spent. The round update matches
// only a row still at the checkpoint, and the deposits move only if it did.
func TestRoundStoreFailRoundLeavesConfirmedRoundAlone(t *testing.T) {
	t.Parallel()

	roundStore, boardingStore, db := newRoundAndBoardingStoresForTest(t)
	ctx := t.Context()

	intent := createSweepStoreIntent(t, boardingStore)
	confirmedRound := testRoundIDDB("already-confirmed")
	insertRoundBoardingIntentForTest(
		t, db, confirmedRound.String(),
		"confirmed", intent,
	)
	require.NoError(
		t, boardingStore.UpdateBoardingIntentStatus(
			ctx, intent.Outpoint, wallet.BoardingStatusAdopted,
		),
	)

	require.NoError(t, roundStore.FailRound(ctx, confirmedRound))

	got, err := boardingStore.GetIntent(ctx, intent.Outpoint)
	require.NoError(t, err)
	require.Equal(
		t, wallet.BoardingStatusAdopted, got.Status,
		"retirement resurrected a deposit spent by a confirmed round",
	)
}

// TestRoundStoreFinalizeRoundCallbackSharesTransaction proves the finalize
// callback runs inside the round row's transaction: it sees the open
// transaction on its context, and its failure rolls the round row back.
func TestRoundStoreFinalizeRoundCallbackSharesTransaction(t *testing.T) {
	t.Parallel()

	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()

	testRound := createTestRound(t, testRoundIDDB("test-round-callback"))
	state := &round.InputSigSentState{
		RoundID:     testRound.RoundID,
		ClientTrees: make(map[round.SignerKey]*tree.Tree),
	}
	require.NoError(t, store.CommitState(ctx, testRound, state))

	var txid chainhash.Hash
	testRound.CommitmentTx.WhenSome(func(packet *psbt.Packet) {
		txid = packet.UnsignedTx.TxHash()
	})
	confInfo := round.ConfInfo{Height: 12345}

	// A failing callback must leave the round active.
	callbackErr := errors.New("ledger enqueue refused")
	err := store.FinalizeRound(
		ctx, testRound.RoundID, txid, confInfo,
		func(context.Context) error { return callbackErr },
	)
	require.ErrorIs(t, err, callbackErr)
	activeRounds, err := store.ListActiveRounds(ctx)
	require.NoError(t, err)
	require.Len(t, activeRounds, 1)

	// A succeeding callback observes the transaction on its context and
	// the round finalizes with it.
	var sawTx bool
	err = store.FinalizeRound(
		ctx, testRound.RoundID, txid, confInfo,
		func(txCtx context.Context) error {
			_, sawTx = actor.TxFromContext(txCtx)

			return nil
		},
	)
	require.NoError(t, err)
	require.True(t, sawTx, "callback must run with the open transaction")
	activeRounds, err = store.ListActiveRounds(ctx)
	require.NoError(t, err)
	require.Empty(t, activeRounds)
}

// TestLookupForfeitSettlement proves the local round store supplies no proof
// before confirmation and preserves the consuming coordinates after it.
func TestLookupForfeitSettlement(t *testing.T) {
	t.Parallel()
	store, _ := newRoundStoreForTest(t)
	ctx := t.Context()
	id := testRoundIDDB("consumed-vtxo-settlement")
	proof, err := store.LookupForfeitSettlement(ctx, id.String())
	require.NoError(t, err)
	require.True(t, proof.IsNone())
	r := createTestRound(t, id)
	trees := make(map[round.SignerKey]*tree.Tree)
	require.NoError(
		t,
		store.CommitState(
			ctx, r, &round.InputSigSentState{
				RoundID:     id,
				ClientTrees: trees,
			},
		),
	)
	proof, err = store.LookupForfeitSettlement(ctx, id.String())
	require.NoError(t, err)
	require.True(t, proof.IsNone())
	txid := chainhash.Hash{0xab}
	require.NoError(
		t,
		store.FinalizeRound(
			ctx, id, txid, round.ConfInfo{
				Height:    123,
				BlockHash: chainhash.Hash{2},
			},
			nil,
		),
	)
	proof, err = store.LookupForfeitSettlement(ctx, id.String())
	require.NoError(t, err)
	require.True(t, proof.IsSome())
	require.Equal(t, txid, proof.UnsafeFromSome().TxID)
	require.EqualValues(t, 123, proof.UnsafeFromSome().Height)
	proof, err = store.LookupForfeitSettlement(ctx, "malformed")
	require.NoError(t, err)
	require.True(t, proof.IsNone())
}

// TestConsumedExpiredVTXORestart uses the real store to retain a consuming
// round across an exit/expired status overwrite. Startup retires the old
// output before creating any actor and repeats safely on the next restart.
func TestConsumedExpiredVTXORestart(t *testing.T) {
	t.Parallel()
	vs, rs, base := newVTXOStoreForTest(t)
	ctx := t.Context()
	commit := func(label string) round.RoundID {
		id := testRoundIDDB(label)
		r := createTestRound(t, id)
		trees := make(map[round.SignerKey]*tree.Tree)
		require.NoError(
			t,
			rs.CommitState(
				ctx, r, &round.InputSigSentState{
					RoundID:     id,
					ClientTrees: trees,
				},
			),
		)

		return id
	}
	created := commit("consumed-input-created")
	consuming := commit("consumed-input-consumed")
	desc := createTestVTXODescriptor(t, created, 1)
	require.NoError(t, vs.SaveVTXO(ctx, desc))
	require.NoError(
		t,
		vs.MarkForfeiting(
			ctx, desc.Outpoint, consuming.String(), nil,
		),
	)
	require.NoError(
		t,
		rs.FinalizeRound(
			ctx, consuming, chainhash.Hash{1}, round.ConfInfo{
				Height:    123,
				BlockHash: chainhash.Hash{2},
			},
			nil,
		),
	)
	require.NoError(
		t, vs.UpdateVTXOStatus(
			ctx, desc.Outpoint, vtxo.VTXOStatusUnilateralExit,
		),
	)
	require.NoError(
		t,
		vs.UpdateVTXOStatus(ctx, desc.Outpoint, vtxo.VTXOStatusExpired),
	)
	// A stale reservation must disappear in the same terminal write.
	owner := chainhash.Hash{1}
	require.NoError(
		t,
		base.UpsertSpendingReservation(
			ctx, sqlc.UpsertSpendingReservationParams{
				OutpointHash:  desc.Outpoint.Hash[:],
				OutpointIndex: int32(desc.Outpoint.Index),
				OwnerID:       owner[:],
			},
		),
	)
	lookup := rs.LookupForfeitSettlement
	for range 2 {
		mgr := vtxo.NewManager(
			&vtxo.ManagerConfig{
				Store:                   vs,
				LookupForfeitSettlement: lookup,
			},
		)
		require.NoError(t, mgr.Start(ctx, nil))
		restored, err := vs.GetVTXO(ctx, desc.Outpoint)
		require.NoError(t, err)
		require.Equal(t, vtxo.VTXOStatusForfeited, restored.Status)
		require.Equal(t, consuming.String(), restored.ForfeitRoundID)
		reserved, err := base.ListSpendingReservationOutpoints(ctx)
		require.NoError(t, err)
		require.Empty(t, reserved)
	}
}

// TestStartupReleasesForfeitOfFailedRound drives the VTXO manager's startup
// sweep against the real round store. A Forfeiting VTXO bound to a round
// retired as failed returns to Live; one bound to a live checkpoint is kept.
func TestStartupReleasesForfeitOfFailedRound(t *testing.T) {
	t.Parallel()

	vs, rs, _ := newVTXOStoreForTest(t)
	ctx := t.Context()
	created := commitInputSigSentRound(t, rs, "startup-forfeit-created")
	retired := commitInputSigSentRound(t, rs, "startup-forfeit-retired")
	live := commitInputSigSentRound(t, rs, "startup-forfeit-live")
	require.NoError(t, rs.FailRound(ctx, retired))

	stranded := createTestVTXODescriptor(t, created, 1)
	retained := createTestVTXODescriptor(t, created, 2)
	for desc, owner := range map[*vtxo.Descriptor]round.RoundID{
		stranded: retired,
		retained: live,
	} {
		require.NoError(t, vs.SaveVTXO(ctx, desc))
		require.NoError(
			t,
			vs.MarkForfeiting(
				ctx, desc.Outpoint, owner.String(), nil,
			),
		)
	}

	// Recovered actors only subscribe to block epochs before the sweep.
	type (
		chainMsg  = chainsource.ChainSourceMsg
		chainResp = chainsource.ChainSourceResp
	)
	subscribeOnly := func(_ context.Context,
		msg chainMsg) fn.Result[chainResp] {

		if _, ok := msg.(*chainsource.SubscribeBlocksRequest); !ok {
			return fn.Err[chainResp](errors.New("unsupported"))
		}

		return fn.Ok[chainResp](&chainsource.SubscribeBlocksResponse{})
	}
	system := actor.NewActorSystem()
	t.Cleanup(func() {
		require.NoError(t, system.Shutdown(context.Background()))
	})
	chain := actor.NewServiceKey[chainMsg, chainResp]("chain").Spawn(
		system, "chain", actor.NewFunctionBehavior(subscribeOnly),
	)
	mgr := vtxo.NewManager(&vtxo.ManagerConfig{
		Store:                     vs,
		ActorSystem:               system,
		ChainSource:               chain,
		ChainParams:               &chaincfg.RegressionNetParams,
		ExpiryConfig:              vtxo.DefaultExpiryConfig(),
		HasForfeitRoundCheckpoint: rs.HasForfeitRoundCheckpoint,
	})
	require.NoError(t, mgr.Start(ctx, nil))

	got, err := vs.GetVTXO(ctx, stranded.Outpoint)
	require.NoError(t, err)
	require.Equal(
		t, vtxo.VTXOStatusLive, got.Status,
		"coin bound to a failed round stays locked",
	)

	got, err = vs.GetVTXO(ctx, retained.Outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusForfeiting, got.Status)
}
