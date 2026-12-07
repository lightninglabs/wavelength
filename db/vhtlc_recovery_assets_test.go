package db

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btclog/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/db/sqlc"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/stretchr/testify/require"
)

// TestVHTLCRecoveryStoreAssetMetadata verifies that Taproot Asset metadata on
// vHTLC recovery jobs persists cleanly through migration 36 (including full
// uint64 amounts and canonical asset refs), participates in idempotency
// comparison, rejects partial/malformed metadata, and enforces DB CHECK
// constraints.
func TestVHTLCRecoveryStoreAssetMetadata(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0)
	testDB := NewTestDB(t)
	baseStore := NewStore(
		testDB.DB, testDB.Queries, testDB.Backend(), btclog.Disabled,
	)
	store := NewVHTLCRecoveryStore(baseStore, clock.NewTestClock(now))

	assetRef := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0x11, 0x22})
	canonicalRef := assetRef.String()
	// Uppercase hex variant parses to the same canonical asset ref.
	upperRef := strings.ToUpper(canonicalRef)

	root := chainhash.HashH([]byte("vhtlc-recovery-asset-root"))
	job := sampleVHTLCRecoveryJob("recovery-asset-1", "request-asset-1")
	job.TaprootAssetRoot = &root
	job.TaprootAssetRef = upperRef
	job.TaprootAssetAmount = math.MaxUint64

	stored, created, err := store.ArmRecovery(ctx, job)
	require.NoError(t, err)
	require.True(t, created)
	require.NotNil(t, stored.TaprootAssetRoot)
	require.Equal(t, root, *stored.TaprootAssetRoot)
	require.Equal(t, canonicalRef, stored.TaprootAssetRef)
	require.Equal(t, uint64(math.MaxUint64), stored.TaprootAssetAmount)

	loaded, err := store.GetRecovery(ctx, stored.ID)
	require.NoError(t, err)
	require.NotNil(t, loaded.TaprootAssetRoot)
	require.Equal(t, root, *loaded.TaprootAssetRoot)
	require.Equal(t, canonicalRef, loaded.TaprootAssetRef)
	require.Equal(t, uint64(math.MaxUint64), loaded.TaprootAssetAmount)

	// Exact replay (and canonical equivalent) is idempotent.
	replayed, created, err := store.ArmRecovery(ctx, job)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, stored.ID, replayed.ID)

	canonicalReplay := job
	canonicalReplay.TaprootAssetRef = canonicalRef
	replayed, created, err = store.ArmRecovery(ctx, canonicalReplay)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, stored.ID, replayed.ID)

	// Changing any asset field triggers idempotency conflict.
	otherRoot := chainhash.HashH([]byte("other-root"))
	conflictRoot := job
	conflictRoot.TaprootAssetRoot = &otherRoot
	_, _, err = store.ArmRecovery(ctx, conflictRoot)
	require.ErrorIs(t, err, ErrVHTLCRecoveryIdempotencyConflict)

	conflictAmount := job
	conflictAmount.TaprootAssetAmount = math.MaxUint64 - 1
	_, _, err = store.ArmRecovery(ctx, conflictAmount)
	require.ErrorIs(t, err, ErrVHTLCRecoveryIdempotencyConflict)

	// Partial, zero-root, or malformed asset metadata must fail closed
	// with their specific validation errors (distinct outpoints ensure no
	// accidental unique-key collision masks the check).
	partial := sampleVHTLCRecoveryJob("recovery-bad-1", "request-bad-1")
	partial.VTXOOutpoint.Hash = chainhash.Hash{0x21}
	partial.TaprootAssetRoot = &root
	_, _, err = store.ArmRecovery(ctx, partial)
	require.ErrorContains(t, err, "requires asset ref and positive amount")

	zeroRoot := chainhash.Hash{}
	badZero := sampleVHTLCRecoveryJob("recovery-bad-2", "request-bad-2")
	badZero.VTXOOutpoint.Hash = chainhash.Hash{0x22}
	badZero.TaprootAssetRoot = &zeroRoot
	badZero.TaprootAssetRef = canonicalRef
	badZero.TaprootAssetAmount = 400
	_, _, err = store.ArmRecovery(ctx, badZero)
	require.ErrorContains(t, err, "must be non-zero")

	badRef := sampleVHTLCRecoveryJob("recovery-bad-3", "request-bad-3")
	badRef.VTXOOutpoint.Hash = chainhash.Hash{0x23}
	badRef.TaprootAssetRoot = &root
	badRef.TaprootAssetRef = "not-a-valid-asset-ref"
	badRef.TaprootAssetAmount = 400
	_, _, err = store.ArmRecovery(ctx, badRef)
	require.ErrorContains(t, err, "invalid vhtlc recovery asset ref")

	// Direct SQL UPDATE violating the migration 36 CHECK constraints must
	// be rejected by both SQLite and PostgreSQL backends.
	var (
		placeholder = "?"
		shortBlob   = "X'0102'"
	)
	if testDB.Backend() == sqlc.BackendTypePostgres {
		placeholder = "$1"
		shortBlob = "decode('0102', 'hex')"
	}
	assertCheckRejected := func(err error) {
		t.Helper()
		require.Error(t, err)
		lower := strings.ToLower(err.Error())
		require.True(
			t, strings.Contains(lower, "constraint") ||
				strings.Contains(lower, "check"), "expected "+
				"CHECK constraint error, got: %v",
			err,
		)
	}

	_, err = testDB.DB.ExecContext(ctx,
		`UPDATE vhtlc_recovery_jobs SET taproot_asset_ref = NULL `+
			`WHERE id = `+placeholder, stored.ID)
	assertCheckRejected(err)

	_, err = testDB.DB.ExecContext(ctx,
		`UPDATE vhtlc_recovery_jobs SET taproot_asset_amount = `+
			shortBlob+` WHERE id = `+placeholder, stored.ID)
	assertCheckRejected(err)

	_, err = testDB.DB.ExecContext(ctx,
		`UPDATE vhtlc_recovery_jobs SET taproot_asset_root = `+
			shortBlob+` WHERE id = `+placeholder, stored.ID)
	assertCheckRejected(err)
}
