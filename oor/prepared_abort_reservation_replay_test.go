package oor

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/chainsource"
	clientdb "github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/ledger"
	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightningnetwork/lnd/clock"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
)

// preparedReplayChainSource keeps the real VTXO actors below their expiry
// threshold without introducing unrelated block notifications.
type preparedReplayChainSource struct{}

// Receive supplies the subscription and initial tip used by recovered actors.
func (*preparedReplayChainSource) Receive(_ context.Context,
	msg chainsource.ChainSourceMsg) fn.Result[chainsource.ChainSourceResp] {

	switch msg.(type) {
	case *chainsource.SubscribeBlocksRequest:
		return fn.Ok[chainsource.ChainSourceResp](
			&chainsource.SubscribeBlocksResponse{},
		)

	case *chainsource.BestHeightRequest:
		return fn.Ok[chainsource.ChainSourceResp](
			&chainsource.BestHeightResponse{
				Height: 100,
			},
		)

	default:
		return fn.Err[chainsource.ChainSourceResp](
			fmt.Errorf("unexpected chain request %T", msg),
		)
	}
}

// preparedReplayBoot groups one simulated daemon lifetime backed by a shared
// SQLite database and reservation index.
type preparedReplayBoot struct {
	system *actor.ActorSystem
	wallet *wallet.Ark
	mgrRef actor.ActorRef[
		actormsg.VTXOManagerMsg, actormsg.VTXOManagerResp,
	]
	stopOnce sync.Once
}

// stop shuts down the boot's actor system at most once.
func (b *preparedReplayBoot) stop(t *testing.T) {
	t.Helper()

	b.stopOnce.Do(func() {
		stopCtx, cancel := context.WithTimeout(
			context.Background(), 5*time.Second,
		)
		defer cancel()
		require.NoError(t, b.system.Shutdown(stopCtx))
	})
}

// preparedReplayFixture holds the durable stores and test coin shared across
// same-process and cross-restart prepared abort replay tests.
type preparedReplayFixture struct {
	t            *testing.T
	operator     *btcec.PrivateKey
	input        TransferInput
	op           wire.OutPoint
	coins        *clientdb.VTXOPersistenceStore
	reservations *clientdb.SpendingReservationPersistenceStore
	base         *fakeRegistryStore
}

// newPreparedReplayFixture creates one test coin and its backing SQLite VTXO
// and spending-reservation stores.
func newPreparedReplayFixture(t *testing.T, seed byte) *preparedReplayFixture {
	t.Helper()

	ctx := t.Context()
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	client, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	input := newTestTransferInput(
		t, client, operator.PubKey(), wire.OutPoint{
			Hash: [32]byte{seed},
		},
		btcutil.Amount(10_000),
	)
	input.VTXO.Status = vtxo.VTXOStatusLive
	input.VTXO.RoundID = "prepared-replay-round"
	input.VTXO.CreatedHeight = 100
	input.VTXO.BatchExpiry = 10_000

	sqlDB := clientdb.NewTestDB(t)
	roundDB := clientdb.NewTransactionExecutor(
		sqlDB.BaseDB,
		func(tx *sql.Tx) clientdb.RoundStore {
			return sqlDB.WithTx(tx)
		},
		btclog.Disabled,
	)
	coins := clientdb.NewVTXOPersistenceStore(
		roundDB, clock.NewDefaultClock(),
	)
	require.NoError(t, coins.SaveVTXO(ctx, input.VTXO))

	resDB := clientdb.NewTransactionExecutor(
		sqlDB.BaseDB,
		func(tx *sql.Tx) clientdb.SpendingReservationStore {
			return sqlDB.WithTx(tx)
		},
		btclog.Disabled,
	)
	reservations := clientdb.NewSpendingReservationPersistenceStore(
		resDB, clock.NewDefaultClock(),
	)

	return &preparedReplayFixture{
		t:            t,
		operator:     operator,
		input:        input,
		op:           input.VTXO.Outpoint,
		coins:        coins,
		reservations: reservations,
		base:         newFakeRegistryStore(),
	}
}

// startBoot spawns a fresh VTXO manager (with the real durable reservation
// store so startup sweep runs) and wallet, registering shutdown via t.Cleanup.
func (f *preparedReplayFixture) startBoot() *preparedReplayBoot {
	f.t.Helper()

	sys := actor.NewActorSystem()
	boot := &preparedReplayBoot{system: sys}
	f.t.Cleanup(func() {
		boot.stop(f.t)
	})

	chainKey := actor.NewServiceKey[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	](
		"prepared-replay-chain",
	)
	chainRef := chainKey.Spawn(
		sys, "prepared-replay-chain", &preparedReplayChainSource{},
	)
	mgr := vtxo.NewManager(&vtxo.ManagerConfig{
		Store:            f.coins,
		ReservationStore: f.reservations,
		ActorSystem:      sys,
		ChainSource:      chainRef,
		Log:              fn.Some[btclog.Logger](btclog.Disabled),
	})
	mgrRef := actormsg.VTXOManagerServiceKey().Spawn(
		sys, actormsg.VTXOManagerServiceKeyName, mgr,
	)
	require.NoError(f.t, mgr.Start(f.t.Context(), mgrRef))

	boot.mgrRef = mgrRef
	boot.wallet = wallet.NewArk(
		nil, nil, nil, nil, sys, fn.None[ledger.Sink](),
		btclog.Disabled,
	)

	return boot
}

// reserve locks the fixture coin in boot and returns the reservation epoch.
func (f *preparedReplayFixture) reserve(boot *preparedReplayBoot) uint64 {
	f.t.Helper()

	ctx := f.t.Context()
	response, err := boot.wallet.Receive(
		ctx, &wallet.SelectAndLockVTXOsRequest{
			TargetAmount: f.input.VTXO.Amount,
			Outpoints:    []wire.OutPoint{f.op},
		},
	).Unpack()
	require.NoError(f.t, err)
	locked, ok := response.(*wallet.SelectAndLockVTXOsResponse)
	require.True(f.t, ok)
	require.Len(f.t, locked.SelectedVTXOs, 1)

	// Selection is detached from the durable Spending write.
	require.Eventually(f.t, func() bool {
		desc, err := f.coins.GetVTXO(ctx, f.op)

		return err == nil && desc.Status == vtxo.VTXOStatusSpending
	}, 5*time.Second, time.Millisecond)

	return locked.SelectedVTXOs[0].ReserveEpoch
}

// makeReleaser builds a SpendReleaser targeting boot's VTXO manager while
// recording released counts and presented epochs.
func (f *preparedReplayFixture) makeReleaser(boot *preparedReplayBoot,
	released *[]int, releaseEpochs *[]uint64) SpendReleaser {

	return func(ctx context.Context, ops []wire.OutPoint,
		epochs map[wire.OutPoint]uint64) error {

		response, err := boot.mgrRef.Ask(
			ctx, &actormsg.ReleaseSpendRequest{
				Outpoints:     ops,
				ReserveEpochs: epochs,
			},
		).Await(ctx).Unpack()
		if err != nil {
			return err
		}
		releasedResp, ok := response.(*actormsg.ReleaseSpendResponse)
		require.True(f.t, ok)
		*released = append(*released, releasedResp.ReleasedCount)
		if releaseEpochs != nil {
			*releaseEpochs = append(*releaseEpochs, epochs[f.op])
		}

		return nil
	}
}

// prepareAndAbortWithFailedCommit reserves the coin on boot, checkpoints a
// Prepared session with its durable reservation row, and runs one abort/fail
// turn whose release succeeds while snapshot commit fails.
func (f *preparedReplayFixture) prepareAndAbortWithFailedCommit(
	boot *preparedReplayBoot, event Event, released *[]int,
	releaseEpochs *[]uint64) (*Session, *sessionBehavior, uint64,
	clientdb.OORSessionRegistryRecord, fakeExec, *DriveEventRequest) {

	f.t.Helper()

	ctx := f.t.Context()
	epochA := f.reserve(boot)
	require.NotZero(f.t, epochA)

	in := f.input
	in.ReserveEpoch = epochA
	session, _, err := NewPreparedSessionWithIdempotencyKey(
		ctx, arkscript.CheckpointPolicy{
			OperatorKey: f.operator.PubKey(), CSVDelay: 10,
		}, []TransferInput{in}, []oortx.RecipientOutput{{
			PkScript: in.VTXO.PkScript,
			Value:    in.VTXO.Amount,
		}}, "", EnvConfig{},
	)
	require.NoError(f.t, err)

	initial, err := session.FSM.CurrentState()
	require.NoError(f.t, err)
	prepared, ok := initial.(*Prepared)
	require.True(f.t, ok)

	record, err := outgoingRegistryRecord(session.ID, prepared)
	require.NoError(f.t, err)
	require.NoError(f.t, f.base.UpsertSession(ctx, record))
	require.NoError(
		f.t,
		f.reservations.UpsertReservation(
			ctx, f.op, ReservationOwnerKindOOROutgoing,
			chainHashOf(session.ID),
		),
	)

	store := &failFirstUpsertStore{
		fakeRegistryStore: f.base, failsLeft: 1,
	}
	b := &sessionBehavior{
		cfg: SessionActorConfig{
			RegistryStore:    store,
			ReservationStore: f.reservations,
			ServerConn:       fakeServerConnRef{},
			VTXOStore:        f.coins,
			SpendReleaser: f.makeReleaser(
				boot, released, releaseEpochs,
			),
		},
		actorID:   ActorIDForSession(session.ID),
		log:       btclog.Disabled,
		sessionID: session.ID,
		direction: clientdb.OORSessionDirectionOutgoing,
		fsm:       session.FSM,
		loaded:    true,
	}
	f.t.Cleanup(b.stopFSM)

	ax := fakeExec{tx: oorTx{
		store: &fakeDeliveryStore{}, actorID: b.actorID,
	}}
	drive := &DriveEventRequest{
		SessionID: session.ID,
		Event:     event,
	}
	result := b.Receive(ctx, drive, ax)
	require.ErrorIs(f.t, result.Err(), errFilterBroken)
	require.True(f.t, b.commitFailed)
	require.Equal(f.t, []int{1}, *released)

	desc, err := f.coins.GetVTXO(ctx, f.op)
	require.NoError(f.t, err)
	require.Equal(f.t, vtxo.VTXOStatusLive, desc.Status)

	return session, b, epochA, record, ax, drive
}

// TestPreparedReserveEpochs keeps legacy unknown epochs out of guarded
// releases while retaining every known reservation by its exact outpoint.
func TestPreparedReserveEpochs(t *testing.T) {
	t.Parallel()

	first := wire.OutPoint{Hash: [32]byte{0x83}, Index: 1}
	second := wire.OutPoint{Hash: first.Hash, Index: 2}
	legacy := wire.OutPoint{Hash: first.Hash, Index: 3}
	state := &Prepared{TransferInputs: []TransferInput{
		{
			VTXO: &vtxo.Descriptor{
				Outpoint: first,
			},
			ReserveEpoch: 41,
		},
		{
			VTXO: &vtxo.Descriptor{
				Outpoint: second,
			},
			ReserveEpoch: 42,
		},
		{
			VTXO: &vtxo.Descriptor{
				Outpoint: legacy,
			},
		},
		{
			ReserveEpoch: 43,
		},
	}}
	require.Equal(t, map[wire.OutPoint]uint64{
		first: 41, second: 42,
	}, prePONRReserveEpochs(state))
}

// TestPreparedAbortReplayPreservesNewReservation exercises an abort whose
// release succeeds but snapshot commit fails. Replaying the saved Prepared
// state must not release a newer owner's reservation of the same input.
func TestPreparedAbortReplayPreservesNewReservation(t *testing.T) {
	t.Parallel()

	for name, event := range map[string]Event{
		"abort": &AbortPreparedEvent{
			Reason: "negotiation canceled",
		},
		"fail": &FailEvent{
			Reason: "preparation failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			assertPreparedAbortReplay(t, event)
		})
	}
}

// assertPreparedAbortReplay verifies reservation fencing across same-process
// abort replay.
func assertPreparedAbortReplay(t *testing.T, event Event) {
	t.Helper()

	ctx := t.Context()
	f := newPreparedReplayFixture(t, 0x84)
	boot := f.startBoot()

	var (
		released      []int
		releaseEpochs []uint64
	)
	session, b, epochA, record, ax, drive := f.
		prepareAndAbortWithFailedCommit(
			boot, event, &released, &releaseEpochs,
		)

	saved, err := f.base.GetSession(ctx, chainHashOf(session.ID))
	require.NoError(t, err)
	require.Equal(t, record.SnapshotData, saved.SnapshotData)
	snapshot, err := decodeOutgoingSnapshot(saved.SnapshotData)
	require.NoError(t, err)
	restored, err := OutgoingStateFromSnapshot(snapshot)
	require.NoError(t, err)
	prepared, ok := restored.(*Prepared)
	require.True(t, ok)
	require.Equal(t, epochA, prepared.TransferInputs[0].ReserveEpoch)

	epochB := f.reserve(boot)
	require.Greater(t, epochB, epochA)

	result := b.Receive(ctx, drive, ax)
	require.True(t, result.IsOk(), result.Err())
	require.False(t, b.commitFailed)
	require.Equal(
		t, []int{1, 0}, released,
		"replayed abort must not release the newer reservation",
	)
	require.Equal(t, []uint64{epochA, epochA}, releaseEpochs)

	desc, err := f.coins.GetVTXO(ctx, f.op)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusSpending, desc.Status)
	_, err = boot.wallet.Receive(ctx, &wallet.SelectAndLockVTXOsRequest{
		TargetAmount: f.input.VTXO.Amount,
		Outpoints:    []wire.OutPoint{f.op},
	}).Unpack()
	require.ErrorIs(t, err, vtxo.ErrVTXOLiquidityLocked)

	saved, err = f.base.GetSession(ctx, chainHashOf(session.ID))
	require.NoError(t, err)
	require.Equal(t, clientdb.OORSessionStatusFailed, saved.Status)

	// The newer owner's matching epoch must still release X.
	require.NoError(
		t,
		b.cfg.SpendReleaser(
			ctx, []wire.OutPoint{f.op}, map[wire.OutPoint]uint64{
				f.op: epochB,
			},
		),
	)
	require.Equal(t, []int{1, 0, 1}, released)
}

// TestPreparedAbortReplayAcrossRestartPreservesNewReservation verifies that
// replaying a pre-restart prepared abort after a daemon restart (through real
// session restore and manager startup sweep) never frees a coin owned by a
// newer session, whether the new owner reserved the coin after the restart
// (protected by the per-process epoch seed) or checkpointed it before the
// restart (protected by the durable spending-reservation owner check).
func TestPreparedAbortReplayAcrossRestartPreservesNewReservation(t *testing.T) {
	t.Parallel()

	t.Run("reserved after restart", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		f := newPreparedReplayFixture(t, 0x85)
		boot1 := f.startBoot()

		var released []int
		sessionA, b1, epochA, _, ax, drive := f.
			prepareAndAbortWithFailedCommit(
				boot1,
				&AbortPreparedEvent{
					Reason: "negotiation canceled",
				},
				&released, nil,
			)
		b1.stopFSM()
		boot1.stop(t)

		// Boot 2 runs startup sweep, then new owner B reserves X as
		// its very first reservation (before checkpointing a row).
		boot2 := f.startBoot()
		epochB := f.reserve(boot2)
		require.NotZero(t, epochB)
		require.NotEqual(t, epochA, epochB)

		// Rehydrate session A via the real restore path and replay
		// the stale abort against boot 2's manager.
		release2 := f.makeReleaser(boot2, &released, nil)
		b2 := &sessionBehavior{
			cfg: SessionActorConfig{
				RegistryStore:    f.base,
				ReservationStore: f.reservations,
				ServerConn:       fakeServerConnRef{},
				VTXOStore:        f.coins,
				SpendReleaser:    release2,
			},
			actorID:   ActorIDForSession(sessionA.ID),
			log:       btclog.Disabled,
			sessionID: sessionA.ID,
			direction: clientdb.OORSessionDirectionOutgoing,
		}
		t.Cleanup(b2.stopFSM)
		require.NoError(t, b2.restore(ctx))

		res := b2.Receive(ctx, drive, ax)
		require.True(t, res.IsOk(), res.Err())
		require.Equal(
			t, []int{1, 0}, released,
			"replayed pre-restart abort must not release new lock",
		)

		desc, err := f.coins.GetVTXO(ctx, f.op)
		require.NoError(t, err)
		require.Equal(t, vtxo.VTXOStatusSpending, desc.Status)
		_, err = boot2.wallet.Receive(
			ctx, &wallet.SelectAndLockVTXOsRequest{
				TargetAmount: f.input.VTXO.Amount,
				Outpoints:    []wire.OutPoint{f.op},
			},
		).Unpack()
		require.ErrorIs(t, err, vtxo.ErrVTXOLiquidityLocked)

		require.NoError(
			t,
			release2(
				ctx, []wire.OutPoint{f.op},
				map[wire.OutPoint]uint64{
					f.op: epochB,
				},
			),
		)
		require.Equal(t, []int{1, 0, 1}, released)
	})

	t.Run("checkpointed before restart", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		f := newPreparedReplayFixture(t, 0x86)
		boot1 := f.startBoot()

		var released []int
		sessionA, b1, _, _, ax, drive := f.
			prepareAndAbortWithFailedCommit(
				boot1,
				&AbortPreparedEvent{
					Reason: "negotiation canceled",
				},
				&released, nil,
			)

		// New owner B reserves X and checkpoints its durable
		// spending-reservation row BEFORE the daemon restarts.
		_ = f.reserve(boot1)
		ownerB := chainhash.Hash{0xbb, 0x01}
		require.NotEqual(t, chainHashOf(sessionA.ID), ownerB)
		require.NoError(
			t, f.reservations.UpsertReservation(
				ctx, f.op, ReservationOwnerKindOOROutgoing,
				ownerB,
			),
		)

		b1.stopFSM()
		boot1.stop(t)

		// Boot 2 runs startup sweep: X is Spending with B's durable
		// reservation row, so the sweep keeps X in Spending with no
		// non-zero in-memory epoch mark.
		boot2 := f.startBoot()

		// Rehydrate session A via the real restore path and replay
		// A's stale abort. releaseSpend must skip X because the
		// durable reservation row belongs to B.
		release2 := f.makeReleaser(boot2, &released, nil)
		b2 := &sessionBehavior{
			cfg: SessionActorConfig{
				RegistryStore:    f.base,
				ReservationStore: f.reservations,
				ServerConn:       fakeServerConnRef{},
				VTXOStore:        f.coins,
				SpendReleaser:    release2,
			},
			actorID:   ActorIDForSession(sessionA.ID),
			log:       btclog.Disabled,
			sessionID: sessionA.ID,
			direction: clientdb.OORSessionDirectionOutgoing,
		}
		t.Cleanup(b2.stopFSM)
		require.NoError(t, b2.restore(ctx))

		res := b2.Receive(ctx, drive, ax)
		require.True(t, res.IsOk(), res.Err())
		require.Equal(
			t, []int{1}, released,
			"replayed abort must skip outpoint owned by session B",
		)

		desc, err := f.coins.GetVTXO(ctx, f.op)
		require.NoError(t, err)
		require.Equal(t, vtxo.VTXOStatusSpending, desc.Status)

		kind, gotOwner, found, err := f.reservations.ReservationOwner(
			ctx, f.op,
		)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, ReservationOwnerKindOOROutgoing, kind)
		require.Equal(t, ownerB, gotOwner)

		_, err = boot2.wallet.Receive(
			ctx, &wallet.SelectAndLockVTXOsRequest{
				TargetAmount: f.input.VTXO.Amount,
				Outpoints:    []wire.OutPoint{f.op},
			},
		).Unpack()
		require.ErrorIs(t, err, vtxo.ErrVTXOLiquidityLocked)
	})
}
