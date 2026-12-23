package actordelivery

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/google/uuid"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/tree"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/round"
	"github.com/lightninglabs/wavelength/serverconn"
	"github.com/lightninglabs/wavelength/timeout"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// roundRuntimeQuery returns a fixed response for a process-local dependency.
type roundRuntimeQuery[M actor.Message, R any] struct {
	actor.ActorRef[M, R]
	response R
}

// Ask supplies the configured dependency response without spawning a worker.
func (r *roundRuntimeQuery[M, R]) Ask(_ context.Context, _ M) actor.Future[R] {
	promise := actor.NewPromise[R]()
	promise.Complete(fn.Ok(r.response))

	return promise.Future()
}

// roundRuntimeCollectingStore stages a collecting attempt through startup.
// Domain writes still go to the real store in the actor's SQL transaction.
type roundRuntimeCollectingStore struct {
	round.RoundStore
	state *round.ForfeitSignaturesCollectingState
}

// ListActiveRounds supplies the staged attempt for the initial import.
func (s *roundRuntimeCollectingStore) ListActiveRounds(_ context.Context) (
	[]*round.Round, error) {

	return []*round.Round{{RoundID: s.state.RoundID}}, nil
}

// FetchState supplies the pre-checkpoint state without running tree signing.
func (s *roundRuntimeCollectingStore) FetchState(_ context.Context,
	id round.RoundID) (*round.Round, round.ClientState, error) {

	return &round.Round{RoundID: id}, s.state, nil
}

// TestDurableRoundRejectsForfeitCollection sends a refusal through the same
// durable mailbox as the VTXO manager. The refusal must commit the failed
// state and release the peer's reservation without a signature submission.
func TestDurableRoundRejectsForfeitCollection(t *testing.T) {
	testDB := db.NewTestDB(t)
	clk := clock.NewDefaultClock()
	store, err := NewTxAwareDeliveryStoreFromDB(
		testDB.DB, testDB.Backend(), clk, btclog.Disabled,
	)
	require.NoError(t, err)
	domain := db.NewStore(
		testDB.DB, testDB.Queries, testDB.Backend(), btclog.Disabled,
	)
	roundStore := domain.NewRoundStore(&chaincfg.MainNetParams, clk)
	id := round.RoundID(uuid.New())
	missing := wire.OutPoint{Hash: [32]byte{1}, Index: 3}
	peer := wire.OutPoint{Hash: [32]byte{2}, Index: 7}
	collected := map[wire.OutPoint]*round.ForfeitSignatureResponse{
		peer: {
			RoundID:      id.String(),
			VTXOOutpoint: peer,
		},
	}
	collecting := &round.ForfeitSignaturesCollectingState{
		RoundID: id,
		Intents: round.Intents{Forfeits: []types.ForfeitRequest{
			{
				VTXOOutpoint: &missing,
			}, {
				VTXOOutpoint: &peer,
			},
		}},
		ExpectedForfeits: map[wire.OutPoint]*round.ConnectorLeafInfo{
			missing: {}, peer: {},
		},
		CollectedForfeits: collected,
	}
	serverRef := actor.NewChannelTellOnlyRef[serverconn.ServerConnMsg](
		"server", 1,
	)
	managerRef := actor.NewChannelTellOnlyRef[round.VTXOManagerMsg](
		"manager", 1,
	)
	timerRef := actor.NewChannelTellOnlyRef[timeout.Msg]("timer", 1)
	cfg := &round.RoundClientConfig{
		Name: "round-client", Logger: btclog.Disabled,
		RoundStore: &roundRuntimeCollectingStore{
			RoundStore: roundStore, state: collecting,
		},
		VTXOStore: roundStore,
		OperatorTerms: &types.OperatorTerms{
			MinConfirmations: 1,
		},
		ChainParams: &chaincfg.MainNetParams,
		WalletActor: &roundRuntimeQuery[
			wallet.WalletMsg,
			wallet.WalletResp,
		]{
			response: &wallet.RegisterConfirmationNotifierResponse{
				Success: true,
			},
		},
		ChainSource: &roundRuntimeQuery[
			chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
		]{response: &chainsource.BestHeightResponse{
			Height: 100,
		}},
		ServerConn:   serverRef,
		TimeoutActor: timerRef,
		VTXOManager:  managerRef,
	}
	runtime, err := round.NewDurableRoundClientActor(cfg, store)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(
			context.Background(), 5*time.Second,
		)
		defer cancel()
		require.NoError(t, runtime.StopAndWait(ctx))
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, runtime.Start(ctx))

	ref := runtime.Ref()
	reason := "input is exiting"
	require.NoError(
		t,
		ref.Tell(
			ctx, &round.ForfeitSignatureRejected{
				RoundID:      id.String(),
				VTXOOutpoint: missing,
				Reason:       reason,
			},
		),
	)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		resp, err := ref.Ask(
			ctx, &round.GetClientStateRequest{},
		).Await(ctx).Unpack()
		require.NoError(collect, err)
		state, ok := resp.(*round.GetClientStateResponse)
		require.True(collect, ok, "response is %T", resp)
		info := state.States[id.String()]
		failed, ok := info.State.(*round.ClientFailedState)
		require.True(collect, ok, "state is %T", info.State)
		require.True(collect, failed.Recoverable)
		require.Contains(collect, failed.Reason, missing.String())
		require.Contains(collect, failed.Reason, reason)
	}, 5*time.Second, 20*time.Millisecond)

	// Publish only after the failed state is committed. These are the
	// normal outbox and mailbox paths for rollback and timer cancellation.
	system := actor.NewActorSystem()
	t.Cleanup(func() {
		require.NoError(t, system.Shutdown(context.Background()))
	})
	require.NoError(
		t,
		actor.RegisterWithReceptionist(
			system.Receptionist(),
			actor.NewServiceKey[actor.Message, any](
				cfg.Name,
			),
			runtime.OutboxRef(),
		),
	)
	codec := actor.NewMessageCodec()
	round.RegisterDurableClientMessages(codec)
	publisher := actor.NewOutboxPublisher(
		actor.DefaultOutboxPublisherConfig(store, codec, system),
	)
	t.Cleanup(publisher.Stop)
	publisher.PublishPending()

	msg, ok := managerRef.AwaitMessage(5 * time.Second)
	require.True(t, ok, "missing reservation release")
	release, ok := msg.(*actormsg.ReleaseForfeitRequest)
	require.True(t, ok, "received %T", msg)
	require.Equal(t, id.String(), release.RoundID)
	require.ElementsMatch(
		t, []wire.OutPoint{missing, peer}, release.Outpoints,
	)
	timer, ok := timerRef.AwaitMessage(5 * time.Second)
	require.True(t, ok, "missing collection timer cancellation")
	require.IsType(t, &timeout.CancelTimeoutRequest{}, timer)
	require.Empty(t, serverRef.Messages())
	active, err := roundStore.ListActiveRounds(ctx)
	require.NoError(t, err)
	require.Empty(t, active, "no signature checkpoint may be written")
}

// signedBitcoinRound returns a signed round, ready to confirm, whose only
// output is a Bitcoin VTXO owned by this wallet.
func signedBitcoinRound(t *testing.T) (*round.Round, *round.InputSigSentState) {
	t.Helper()

	_, owner := btcec.PrivKeyFromBytes([]byte{1})
	_, signer := btcec.PrivKeyFromBytes([]byte{2})
	_, operator := btcec.PrivKeyFromBytes([]byte{3})
	policy, err := arkscript.EncodeStandardVTXOTemplate(
		owner, operator, 144,
	)
	require.NoError(t, err)
	request := types.VTXORequest{
		Amount:         50_000,
		PolicyTemplate: policy,
		Expiry:         144,
		ClientKey:      owner,
		OperatorKey:    operator,
		OwnerKey: keychain.KeyDescriptor{
			PubKey: owner,
			KeyLocator: keychain.KeyLocator{
				Family: types.VTXOOwnerKeyFamily,
				Index:  1,
			},
		},
		SigningKey: keychain.KeyDescriptor{
			PubKey: signer,
			KeyLocator: keychain.KeyLocator{
				Family: types.VTXOSigningKeyFamily,
				Index:  1,
			},
		},
		Origin: types.VTXOOriginRoundBoarding,
	}
	request.PkScript, err = request.EffectivePkScript()
	require.NoError(t, err)

	// The commitment pays a tree whose root is the wallet's own leaf.
	leaf := wire.NewTxOut(int64(request.Amount), request.PkScript)
	commitment := wire.NewMsgTx(2)
	commitment.AddTxIn(&wire.TxIn{})
	commitment.AddTxOut(leaf)
	packet, err := psbt.NewFromUnsignedTx(commitment)
	require.NoError(t, err)
	batch := wire.OutPoint{Hash: commitment.TxHash()}
	path := &tree.Tree{
		BatchOutpoint: batch,
		BatchOutput:   leaf,
		Root: &tree.Node{
			Input: batch,
			Outputs: []*wire.TxOut{
				leaf,
			},
			CoSigners: []*btcec.PublicKey{
				signer,
				operator,
			},
			Children: make(map[uint32]*tree.Node),
		},
	}

	id := round.RoundID(uuid.New())
	signed := &round.Round{
		RoundID:       id,
		StartHeight:   100,
		SweepDelay:    1_000,
		CommitmentTx:  fn.Some(packet),
		VTXOTreePaths: fn.Some(map[int]*tree.Tree{0: path}),
		Intents: round.Intents{
			VTXOs: []types.VTXORequest{
				request,
			},
		},
	}

	return signed, &round.InputSigSentState{
		RoundID: id,
		ClientTrees: map[round.SignerKey]*tree.Tree{
			round.NewSignerKey(signer): path,
		},
	}
}

// TestDurableRoundSpawnsVTXOActor confirms a round and delivers its output to
// the VTXO manager through the durable outbox. The manager must save the coin
// and start the actor that refreshes it in the same run, not after a restart.
func TestDurableRoundSpawnsVTXOActor(t *testing.T) {
	testDB := db.NewTestDB(t)
	clk := clock.NewDefaultClock()
	store, err := NewTxAwareDeliveryStoreFromDB(
		testDB.DB, testDB.Backend(), clk, btclog.Disabled,
	)
	require.NoError(t, err)
	domain := db.NewStore(
		testDB.DB, testDB.Queries, testDB.Backend(), btclog.Disabled,
	)
	params := &chaincfg.RegressionNetParams
	roundStore := domain.NewRoundStore(params, clk)
	vtxoStore := domain.NewVTXOStore(clk)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	signed, state := signedBitcoinRound(t)
	require.NoError(t, roundStore.CommitState(ctx, signed, state))
	commitment, err := signed.CommitmentTx.UnwrapOrErr(
		errors.New("missing commitment"),
	)
	require.NoError(t, err)

	system := actor.NewActorSystem()
	t.Cleanup(func() {
		require.NoError(t, system.Shutdown(context.Background()))
	})
	type (
		chainMsg  = chainsource.ChainSourceMsg
		chainResp = chainsource.ChainSourceResp
	)
	answer := func(_ context.Context, msg chainMsg) fn.Result[chainResp] {
		if _, ok := msg.(*chainsource.SubscribeBlocksRequest); ok {
			return fn.Ok[chainResp](
				&chainsource.SubscribeBlocksResponse{},
			)
		}

		return fn.Ok[chainResp](&chainsource.BestHeightResponse{
			Height: 100,
		})
	}
	chain := actor.NewServiceKey[chainMsg, chainResp]("chain").Spawn(
		system, "chain", actor.NewFunctionBehavior(answer),
	)
	manager := vtxo.NewManager(&vtxo.ManagerConfig{
		Store:        vtxoStore,
		ActorSystem:  system,
		ChainSource:  chain,
		ChainParams:  params,
		ExpiryConfig: vtxo.DefaultExpiryConfig(),
	})
	managerRef := actor.RegisterWithSystem(
		system, "vtxo-manager",
		actor.NewServiceKey[vtxo.ManagerMsg, vtxo.ManagerResp](
			"vtxo-manager",
		),
		manager,
	)
	require.NoError(t, manager.Start(ctx, managerRef))

	cfg := &round.RoundClientConfig{
		Name: "round-client", Logger: btclog.Disabled,
		RoundStore: roundStore,
		VTXOStore:  roundStore,
		OperatorTerms: &types.OperatorTerms{
			MinConfirmations: 1,
		},
		ChainParams: params,
		WalletActor: &roundRuntimeQuery[
			wallet.WalletMsg,
			wallet.WalletResp,
		]{
			response: &wallet.RegisterConfirmationNotifierResponse{
				Success: true,
			},
		},
		ChainSource: chain,
		ServerConn: actor.NewChannelTellOnlyRef[serverconn.ServerConnMsg](
			"server", 10,
		),
		TimeoutActor: actor.NewChannelTellOnlyRef[timeout.Msg](
			"timer", 10,
		),
		VTXOManager: actor.NewMapInputRef(
			managerRef,
			func(msg round.VTXOManagerMsg) vtxo.ManagerMsg {
				return msg
			},
		),
	}
	runtime, err := round.NewDurableRoundClientActor(cfg, store)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(
			context.Background(), 5*time.Second,
		)
		defer cancel()
		require.NoError(t, runtime.StopAndWait(ctx))
	})
	require.NoError(
		t,
		actor.RegisterWithReceptionist(
			system.Receptionist(),
			actor.NewServiceKey[actor.Message, any](
				cfg.Name,
			),
			runtime.OutboxRef(),
		),
	)
	require.NoError(t, runtime.Start(ctx))

	// Confirming the round saves its output and queues the notification
	// for the manager in the outbox.
	_, err = runtime.Ref().Ask(ctx, &round.ConfirmationEvent{
		Txid:          commitment.UnsignedTx.TxHash(),
		BlockHeight:   101,
		Confirmations: 1,
	}).Await(ctx).Unpack()
	require.NoError(t, err)
	saved, err := vtxoStore.ListLiveVTXOs(ctx)
	require.NoError(t, err)
	require.Len(t, saved, 1)

	codec := actor.NewMessageCodec()
	round.RegisterDurableClientMessages(codec)
	publisher := actor.NewOutboxPublisher(
		actor.DefaultOutboxPublisherConfig(store, codec, system),
	)
	t.Cleanup(publisher.Stop)
	publisher.PublishPending()

	require.Eventually(t, func() bool {
		return len(
			actor.FindInReceptionist(
				system.Receptionist(),
				vtxo.VTXOActorServiceKey(saved[0].Outpoint),
			),
		) == 1
	}, 5*time.Second, 20*time.Millisecond, "coin has no VTXO actor")
}

// TestRoundRuntimeRestart restores a pre-admission round through the actual
// durable mailbox and SQL checkpoint store. No legacy active-round row exists
// for this state, so a domain recovery scan cannot make this test pass.
func TestRoundRuntimeRestart(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		name := "committed"
		if rollback {
			name = "rollback"
		}
		t.Run(name, func(t *testing.T) {
			testRoundRuntimeRestart(t, rollback)
		})
	}
}

// roundCheckpointFault rolls back a final checkpoint after the turn has
// attempted its outbox writes. Stage checkpoints still commit normally.
type roundCheckpointFault struct {
	actor.TxAwareDeliveryStore
	fail     atomic.Bool
	rejected chan struct{}
}

// roundFaultTx preserves the real SQL transaction while injecting its failure.
type roundFaultTx struct {
	actor.DeliveryStore
	owner *roundCheckpointFault
}

// SaveCheckpoint fails exactly one final commit, after prior transaction
// writes.
func (s *roundFaultTx) SaveCheckpoint(ctx context.Context,
	p actor.CheckpointParams) error {

	if p.StateType == "client-round" &&
		s.owner.fail.CompareAndSwap(true, false) {

		close(s.owner.rejected)

		return errors.New("injected round checkpoint failure")
	}

	return s.DeliveryStore.SaveCheckpoint(ctx, p)
}

// ExecTx wraps the transaction-scoped store, so failure exercises SQL rollback.
func (s *roundCheckpointFault) ExecTx(ctx context.Context, readOnly bool,
	f actor.TxFunc) error {

	return s.TxAwareDeliveryStore.ExecTx(
		ctx, readOnly,
		func(txCtx context.Context, tx actor.DeliveryStore) error {
			return f(
				txCtx, &roundFaultTx{
					DeliveryStore: tx,
					owner:         s,
				},
			)
		},
	)
}

// testRoundRuntimeRestart verifies committed and rolled-back input recovery
// against one shared SQL database and two separately owned actor lifetimes.
func testRoundRuntimeRestart(t *testing.T, rollback bool) {
	t.Helper()
	testDB := db.NewTestDB(t)
	clk := clock.NewDefaultClock()
	delivery, err := NewTxAwareDeliveryStoreFromDB(
		testDB.DB, testDB.Backend(), clk, btclog.Disabled,
	)
	require.NoError(t, err)
	store := &roundCheckpointFault{
		TxAwareDeliveryStore: delivery,
		rejected:             make(chan struct{}),
	}
	domain := db.NewStore(
		testDB.DB, testDB.Queries, testDB.Backend(), btclog.Disabled,
	)
	serverRef := actor.NewChannelTellOnlyRef[serverconn.ServerConnMsg](
		"server", 1,
	)
	timerRef := actor.NewChannelTellOnlyRef[timeout.Msg]("timer", 1)
	walletRef := &roundRuntimeQuery[wallet.WalletMsg, wallet.WalletResp]{
		response: &wallet.RegisterConfirmationNotifierResponse{
			Success: true,
		},
	}
	chainRef := &roundRuntimeQuery[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	]{response: &chainsource.BestHeightResponse{
		Height: 100,
	}}
	exitStore := domain.NewRoundStore(&chaincfg.MainNetParams, clk)
	cfg := &round.RoundClientConfig{
		CommitExitReceipt: exitStore.CommitExitBatch,
		// Match the daemon identity so typed and outbox registration
		// exercise the production namespace collision.
		Name: "round-client", Logger: btclog.Disabled,
		RoundStore: domain.NewRoundStore(
			&chaincfg.MainNetParams, clk,
		),
		VTXOStore: domain.NewRoundStore(
			&chaincfg.MainNetParams, clk,
		),
		OperatorTerms: &types.OperatorTerms{
			MinConfirmations: 1,
		},
		ChainParams:  &chaincfg.MainNetParams,
		WalletActor:  walletRef,
		ChainSource:  chainRef,
		ServerConn:   serverRef,
		TimeoutActor: timerRef,
	}
	require.NotEqual(t, actormsg.RoundActorServiceKeyName, cfg.Name)
	start := func() *round.DurableRoundClientActor {
		runtime, err := round.NewDurableRoundClientActor(cfg, store)
		require.NoError(t, err)
		system := actor.NewActorSystem()
		require.NoError(
			t,
			actor.RegisterWithReceptionist(
				system.Receptionist(), round.NewServiceKey(),
				runtime.Ref(),
			),
		)
		require.NoError(
			t,
			actor.RegisterWithReceptionist(
				system.Receptionist(),
				actor.NewServiceKey[actor.Message, any](
					cfg.Name,
				),
				runtime.OutboxRef(),
			),
		)
		t.Cleanup(func() {
			require.NoError(
				t,
				system.Shutdown(
					context.Background(),
				),
			)
		})
		startupCtx, cancelStartup := context.WithCancel(t.Context())
		require.NoError(t, runtime.Start(startupCtx))
		cancelStartup()
		queryCtx, cancelQuery := context.WithTimeout(
			t.Context(), 5*time.Second,
		)
		defer cancelQuery()
		_, err = round.NewServiceKey().Ref(system).Ask(
			queryCtx, &round.GetClientStateRequest{},
		).Await(queryCtx).Unpack()
		require.NoError(t, err)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(
				context.Background(), 5*time.Second,
			)
			defer cancel()
			require.NoError(t, runtime.StopAndWait(ctx))
		})

		return runtime
	}
	first := start()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// Manual registration must cross the actual SQL mailbox codec. An
	// empty queue remains a typed no-op, and its reply must not strand the
	// owner or prevent a later intent from being committed.
	_, err = first.Ref().Ask(
		ctx, &round.TriggerRegistrationRequest{},
	).Await(ctx).Unpack()
	require.ErrorIs(t, err, round.ErrNoPendingRound)
	baseline, err := store.LoadCheckpoint(ctx, cfg.Name)
	require.NoError(t, err)
	intent := &actormsg.RegisterIntentMsg{
		Forfeits: []types.ForfeitRequest{
			{
				VTXOOutpoint: &wire.OutPoint{
					Index: 7,
				},
			},
		},
		VTXOs: []types.VTXORequest{
			{
				Amount:      321,
				FixedAmount: true,
			},
		},
	}
	if !rollback {
		// Recovery that wins before delivery fences even a valid
		// intent.
		_, err := exitStore.ResolveExitBatch(ctx, "closed")
		require.NoError(t, err)
		intent.ExitRequestID, intent.ExitReceipt = "closed", []byte(
			"original",
		)
		require.ErrorIs(
			t, first.Ref().Ask(ctx, intent).Await(ctx).Err(),
			db.ErrExitBatchIDUsed,
		)

		// An FSM rejection leaves no receipt or effects, even though
		// the command reached the durable inbox and its Ask returned an
		// error.
		require.NoError(t, exitStore.BeginExitBatch(ctx, "rejected"))
		rejected := &actormsg.RegisterIntentMsg{
			ExitRequestID: "rejected",
			ExitReceipt:   []byte("never accepted"),
		}
		require.Error(
			t, first.Ref().Ask(ctx, rejected).Await(ctx).Err(),
		)
		missing, err := exitStore.ResolveExitBatch(ctx, "rejected")
		require.NoError(t, err)
		require.Empty(t, missing)
		require.NoError(t, exitStore.BeginExitBatch(ctx, "accepted"))
		intent.ExitRequestID = "accepted"
	}
	_, err = first.Ref().Ask(ctx, intent).Await(ctx).Unpack()
	require.NoError(t, err)
	if rollback {
		baseline, err = store.LoadCheckpoint(ctx, cfg.Name)
		require.NoError(t, err)
		store.fail.Store(true)
		// Remote mailbox ingress admits Tell deliveries. A failed Tell
		// must remain queued, even though the final transaction already
		// tried effects.
		require.NoError(
			t,
			first.Ref().Tell(ctx, &round.CancelRoundRequest{}),
		)
		select {
		case <-store.rejected:
		case <-ctx.Done():
			t.Fatal("cancel did not reach injected commit failure")
		}
	}
	// Join before inspecting persisted rows: the owner must have finished
	// nacking the failed input, rather than racing test teardown.
	require.NoError(t, first.StopAndWait(ctx))
	checkpoint, err := store.LoadCheckpoint(ctx, cfg.Name)
	require.NoError(t, err)
	require.NotNil(t, checkpoint)
	if rollback {
		require.Equal(t, baseline.Version, checkpoint.Version)
		require.Equal(t, "client-round-in-flight", checkpoint.StateType)
		// The row may be in retry backoff. ListPendingMailboxIDs must
		// still expose it for restart recovery.
		lister, ok := delivery.(actor.PendingMailboxLister)
		require.True(t, ok)
		ids, err := lister.ListPendingMailboxIDs(ctx, cfg.Name)
		require.NoError(t, err)
		require.Contains(t, ids, cfg.Name)
	} else {
		require.Equal(t, "client-round", checkpoint.StateType)
		require.Greater(t, checkpoint.Version, baseline.Version)
	}
	// No uncommitted timer may escape the failed final transaction.
	effects, err := store.ClaimOutboxBatch(ctx, actor.OutboxClaimParams{
		Limit: 10, ClaimToken: "inspect",
		ClaimDuration: time.Nanosecond,
	})
	require.NoError(t, err)
	require.Empty(t, effects)

	second := start()
	if !rollback {
		receipt, err := exitStore.ResolveExitBatch(ctx, "accepted")
		require.NoError(t, err)
		require.Equal(t, []byte("original"), receipt)
	}
	var state *round.GetClientStateResponse
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		after, err := second.Ref().Ask(
			ctx, &round.GetClientStateRequest{},
		).Await(ctx).Unpack()
		require.NoError(collect, err)
		var ok bool
		state, ok = after.(*round.GetClientStateResponse)
		require.True(collect, ok)
		if rollback {
			require.Empty(collect, state.States)
		} else {
			require.Len(collect, state.States, 1)
		}
	}, 5*time.Second, 20*time.Millisecond)
	for _, info := range state.States {
		pending, ok := info.State.(*round.PendingRoundAssembly)
		require.True(t, ok)
		require.EqualValues(t, 321, pending.VTXOs[0].Amount)
	}
	if rollback {
		effects, err = store.ClaimOutboxBatch(
			ctx, actor.OutboxClaimParams{
				Limit:         10,
				ClaimToken:    "after-recovery",
				ClaimDuration: time.Minute,
			},
		)
		require.NoError(t, err)
		require.Len(
			t, effects, 1,
			"only the committed reservation release may escape",
		)
	}
	require.Empty(t, serverRef.Messages())
	require.Empty(t, timerRef.Messages())
}
