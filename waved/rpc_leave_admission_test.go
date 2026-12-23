package waved

import (
	"database/sql"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newLeaveAdmissionServer wires only the SQL VTXO store, which is all the
// leave admission filter reads. Nothing wallet-related is needed: the filter
// and the dry-run preview both run before the wallet-ready gate.
func newLeaveAdmissionServer(t *testing.T) (*RPCServer,
	*db.VTXOPersistenceStore) {

	t.Helper()

	sqlDB := db.NewTestDB(t)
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

	return &RPCServer{server: &Server{
		log:       btclog.Disabled,
		vtxoStore: vtxoStore,
	}}, vtxoStore
}

// saveVTXOWithStatus persists a descriptor in the given lifecycle status so
// the admission filter has a realistic row to read back.
func saveVTXOWithStatus(t *testing.T, store *db.VTXOPersistenceStore,
	hashByte byte, status vtxo.VTXOStatus) *vtxo.Descriptor {

	t.Helper()

	desc := newRefreshEstimateVTXO(t, hashByte, 50_000, 900)
	require.NoError(t, store.SaveVTXO(t.Context(), desc))

	// SaveVTXO inserts at a fixed status and ignores desc.Status, so the
	// lifecycle state under test has to be applied as an update.
	desc.Status = status
	require.NoError(
		t,
		store.UpdateVTXOStatus(
			t.Context(), desc.Outpoint, status,
		),
	)

	return desc
}

// saveAssetVTXOWithStatus persists an asset VTXO in the given status. Only
// the asset root matters to the leave callers; the remaining asset fields are
// filled so the row reads back as a well-formed asset descriptor.
func saveAssetVTXOWithStatus(t *testing.T, store *db.VTXOPersistenceStore,
	hashByte byte, status vtxo.VTXOStatus) *vtxo.Descriptor {

	t.Helper()

	desc := newRefreshEstimateVTXO(t, hashByte, 50_000, 900)
	desc.TaprootAssetRoot = &chainhash.Hash{0x01}
	desc.TaprootAssetRef = "asset"
	desc.TaprootAssetAmount = 10
	desc.TaprootAssetSealedPackage = []byte{0x01}

	var err error
	desc.PkScript, err = desc.EffectivePkScript()
	require.NoError(t, err)
	require.NoError(t, store.SaveVTXO(t.Context(), desc))

	desc.Status = status
	require.NoError(
		t,
		store.UpdateVTXOStatus(
			t.Context(), desc.Outpoint, status,
		),
	)

	return desc
}

// TestLeaveCallersSkipAssetVTXOs asserts the leave callers refuse an asset
// VTXO up front. Both reserve without AllowAssetTransition, so the FSM refuses
// the asset VTXO; admitting it made a leave of every VTXO, or a sweep-all,
// fail whole as soon as one asset VTXO was live.
func TestLeaveCallersSkipAssetVTXOs(t *testing.T) {
	t.Parallel()

	r, store := newLeaveAdmissionServer(t)

	plain := saveVTXOWithStatus(t, store, 0x61, vtxo.VTXOStatusLive)
	asset := saveAssetVTXOWithStatus(t, store, 0x62, vtxo.VTXOStatusLive)
	expired := saveAssetVTXOWithStatus(
		t, store, 0x63, vtxo.VTXOStatusExpired,
	)
	all := []wire.OutPoint{
		plain.Outpoint, asset.Outpoint, expired.Outpoint,
	}

	// A leave of every VTXO keeps the Bitcoin VTXO and counts both asset
	// VTXOs as skipped.
	admitted, skipped, err := r.admitLeaveTargets(t.Context(), all, false)
	require.NoError(t, err)
	require.Equal(t, []wire.OutPoint{plain.Outpoint}, admitted)
	require.Equal(t, 2, skipped)

	// A leave naming an asset VTXO is told why it can't be served.
	for _, desc := range []*vtxo.Descriptor{asset, expired} {
		_, _, err = r.admitLeaveTargets(
			t.Context(), []wire.OutPoint{desc.Outpoint}, true,
		)
		require.Error(t, err)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.ErrorContains(
			t, err, vtxo.ErrAssetVTXORequiresTransition.Error(),
		)
	}

	// A committed asset VTXO still reports what holds it.
	committed := saveAssetVTXOWithStatus(
		t, store, 0x64, vtxo.VTXOStatusForfeiting,
	)
	_, _, err = r.admitLeaveTargets(
		t.Context(), []wire.OutPoint{committed.Outpoint}, true,
	)
	require.ErrorContains(t, err, "already committed to a round")

	// A sweep-all forfeits only the Bitcoin VTXO.
	targets, err := r.sweepAllTargets(t.Context())
	require.NoError(t, err)
	require.Equal(t, []wire.OutPoint{plain.Outpoint}, targets)
}

// TestAdmitLeaveTargetsStrictRejectsCommitted is the regression guard for
// wavelength#577: a second leave naming a VTXO already committed to a round
// must be refused with an actionable error, not with the VTXO manager's raw
// FSM event-type mismatch.
func TestAdmitLeaveTargetsStrictRejectsCommitted(t *testing.T) {
	t.Parallel()

	for _, committed := range []vtxo.VTXOStatus{
		vtxo.VTXOStatusPendingForfeit, vtxo.VTXOStatusForfeiting,
	} {
		t.Run(committed.String(), func(t *testing.T) {
			t.Parallel()

			r, store := newLeaveAdmissionServer(t)
			desc := saveVTXOWithStatus(t, store, 0x11, committed)

			_, _, err := r.admitLeaveTargets(
				t.Context(), []wire.OutPoint{desc.Outpoint},
				true,
			)
			require.Error(t, err)
			require.Equal(
				t, codes.FailedPrecondition, status.Code(err),
			)

			// The message must name the coin and say what holds
			// it — that is the whole point of the pre-check.
			require.Contains(t, err.Error(), desc.Outpoint.String())
			require.Contains(
				t, err.Error(),
				"already committed to a round",
			)
		})
	}
}

// TestAdmitLeaveTargetsAllSkipsCommitted asserts selection=all drops the
// VTXOs it cannot leave rather than failing the batch. ListLiveVTXOs returns
// every non-terminal VTXO, so without this filter one in-flight coin would
// sink an otherwise valid "leave everything" request.
func TestAdmitLeaveTargetsAllSkipsCommitted(t *testing.T) {
	t.Parallel()

	r, store := newLeaveAdmissionServer(t)

	live := saveVTXOWithStatus(t, store, 0x21, vtxo.VTXOStatusLive)
	forfeiting := saveVTXOWithStatus(
		t, store, 0x22, vtxo.VTXOStatusForfeiting,
	)

	admitted, skipped, err := r.admitLeaveTargets(
		t.Context(),
		[]wire.OutPoint{live.Outpoint, forfeiting.Outpoint}, false,
	)
	require.NoError(t, err)
	require.Equal(t, []wire.OutPoint{live.Outpoint}, admitted)

	// The drop must be counted, not silent: an empty answer would
	// otherwise be indistinguishable from an empty wallet.
	require.Equal(t, 1, skipped)
}

// TestAdmitLeaveTargetsAdmitsExpired asserts an expired VTXO stays leavable.
// Forfeiting it into a round is the only way its value is ever recovered, so
// a filter that refused it would strand the coin permanently.
func TestAdmitLeaveTargetsAdmitsExpired(t *testing.T) {
	t.Parallel()

	r, store := newLeaveAdmissionServer(t)
	desc := saveVTXOWithStatus(t, store, 0x31, vtxo.VTXOStatusExpired)

	admitted, skipped, err := r.admitLeaveTargets(
		t.Context(), []wire.OutPoint{desc.Outpoint}, true,
	)
	require.NoError(t, err)
	require.Equal(t, []wire.OutPoint{desc.Outpoint}, admitted)
	require.Zero(t, skipped)
}

// TestAdmitLeaveTargetsUnknownOutpoint asserts the two selection modes
// disagree on an unknown outpoint in the direction that matters: an explicit
// request is a caller mistake, an "all" sweep simply has nothing to say.
func TestAdmitLeaveTargetsUnknownOutpoint(t *testing.T) {
	t.Parallel()

	r, _ := newLeaveAdmissionServer(t)
	missing := wire.OutPoint{Hash: chainhash.Hash{0x41}, Index: 0}

	_, _, err := r.admitLeaveTargets(
		t.Context(), []wire.OutPoint{missing}, true,
	)
	require.Error(t, err)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	admitted, skipped, err := r.admitLeaveTargets(
		t.Context(), []wire.OutPoint{missing}, false,
	)
	require.NoError(t, err)
	require.Empty(t, admitted)
	require.Equal(t, 1, skipped)
}

// TestLeaveVTXOsDryRunRejectsCommitted asserts the refusal reaches the caller
// through the dry-run preview too. dry_run is the validity probe behind the
// CLI's consent prompt, so it must not echo an outpoint the real dispatch is
// guaranteed to refuse.
func TestLeaveVTXOsDryRunRejectsCommitted(t *testing.T) {
	t.Parallel()

	r, store := newLeaveAdmissionServer(t)
	desc := saveVTXOWithStatus(t, store, 0x51, vtxo.VTXOStatusForfeiting)

	_, err := r.LeaveVTXOs(t.Context(), &waverpc.LeaveVTXOsRequest{
		Selection: &waverpc.LeaveVTXOsRequest_Outpoints{
			Outpoints: &waverpc.OutpointSelection{
				Outpoints: []string{outpointStr(desc)},
			},
		},
		DefaultDestination: &waverpc.LeaveDestination{
			Target: &waverpc.LeaveDestination_PkScript{
				PkScript: desc.PkScript,
			},
		},
		DryRun: true,
	})
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

// TestSweepAllTargetsSkipsCommitted asserts a sweep_all SendOnChain drops the
// VTXOs it cannot forfeit rather than failing the whole sweep. This is the
// SendOnChain twin of TestAdmitLeaveTargetsAllSkipsCommitted: a VTXO the
// automatic refresh had just committed to a round sank an otherwise valid
// "exit my whole balance" request with the manager's raw reservation error.
func TestSweepAllTargetsSkipsCommitted(t *testing.T) {
	t.Parallel()

	r, store := newLeaveAdmissionServer(t)

	live := saveVTXOWithStatus(t, store, 0x41, vtxo.VTXOStatusLive)
	saveVTXOWithStatus(t, store, 0x42, vtxo.VTXOStatusForfeiting)
	saveVTXOWithStatus(t, store, 0x43, vtxo.VTXOStatusPendingForfeit)

	targets, err := r.sweepAllTargets(t.Context())
	require.NoError(t, err)
	require.Equal(t, []wire.OutPoint{live.Outpoint}, targets)
}

// TestSweepAllTargetsAllCommitted asserts that a wallet whose every coin is
// committed to a round answers FailedPrecondition rather than "no live VTXOs":
// the caller should retry once the rounds confirm, not conclude the wallet is
// empty.
func TestSweepAllTargetsAllCommitted(t *testing.T) {
	t.Parallel()

	r, store := newLeaveAdmissionServer(t)
	saveVTXOWithStatus(t, store, 0x51, vtxo.VTXOStatusForfeiting)

	_, err := r.sweepAllTargets(t.Context())
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Contains(t, err.Error(), "skipped (committed to a round")
}

// TestSweepAllTargetsEmptyWallet keeps the pre-existing empty-wallet answer
// distinct from the all-committed one.
func TestSweepAllTargetsEmptyWallet(t *testing.T) {
	t.Parallel()

	r, _ := newLeaveAdmissionServer(t)

	_, err := r.sweepAllTargets(t.Context())
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Contains(t, err.Error(), "no live VTXOs to sweep")
}
