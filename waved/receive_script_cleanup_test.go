package waved

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	btclog "github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/db/sqlc"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightningnetwork/lnd/clock"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// testUnregisterRPCClient records UnregisterReceiveScript RPCs and lets tests
// inject per-script responses.
type testUnregisterRPCClient struct {
	unregisteredScripts [][]byte
	lastScript          []byte
	errByScript         map[string]error
}

// SendRPC records one UnregisterReceiveScript call.
func (c *testUnregisterRPCClient) SendRPC(_ context.Context,
	method mailboxrpc.ServiceMethod, req proto.Message,
	_ mailboxrpc.RPCOptions) (mailboxrpc.SendResult, error) {

	if method.Service != "arkrpc.IndexerService" ||
		method.Method != "UnregisterReceiveScript" {
		return mailboxrpc.SendResult{}, fmt.Errorf("unexpected RPC "+
			"%s/%s", method.Service, method.Method)
	}

	unregReq, ok := req.(*arkrpc.UnregisterReceiveScriptRequest)
	if !ok {
		return mailboxrpc.SendResult{}, fmt.Errorf("unexpected "+
			"request type: %T", req)
	}

	scriptCopy := append([]byte(nil), unregReq.GetPkScript()...)
	c.unregisteredScripts = append(c.unregisteredScripts, scriptCopy)
	c.lastScript = scriptCopy

	return mailboxrpc.SendResult{
		CorrelationID:  "unreg-corr-id",
		IdempotencyKey: "unreg-idem-key",
	}, nil
}

// AwaitRPC returns the configured result for the last sent unregister request.
func (c *testUnregisterRPCClient) AwaitRPC(_ context.Context, _ string,
	resp proto.Message) error {

	if err := c.errByScript[string(c.lastScript)]; err != nil {
		return err
	}

	unregResp, ok := resp.(*arkrpc.UnregisterReceiveScriptResponse)
	if !ok {
		return fmt.Errorf("unexpected response type: %T", resp)
	}

	*unregResp = arkrpc.UnregisterReceiveScriptResponse{}

	return nil
}

// stubExpiredSwapProvider returns a fixed list of expired unfunded claim
// scripts and captures the cutoff passed by the janitor.
type stubExpiredSwapProvider struct {
	scripts        [][]byte
	completedClaim [][]byte
	completedPay   [][]byte
	err            error
	lastCutoff     time.Time
}

// blockingReceiveScriptProvider holds a sweep until the test releases it,
// even after the worker's context is cancelled.
type blockingReceiveScriptProvider struct {
	stubExpiredSwapProvider
	started  chan struct{}
	canceled chan struct{}
	release  chan struct{}
}

// ListExpiredUnfundedReceiveScripts signals entry and waits for shutdown.
func (s *blockingReceiveScriptProvider) ListExpiredUnfundedReceiveScripts(
	ctx context.Context, _ time.Time) ([][]byte, error) {

	close(s.started)
	<-ctx.Done()
	close(s.canceled)
	<-s.release

	return nil, ctx.Err()
}

// ListExpiredUnfundedReceiveScripts returns the configured scripts.
func (s *stubExpiredSwapProvider) ListExpiredUnfundedReceiveScripts(
	_ context.Context, cutoff time.Time) ([][]byte, error) {

	s.lastCutoff = cutoff
	if s.err != nil {
		return nil, s.err
	}

	return s.scripts, nil
}

// ListCompletedReceiveClaimScripts returns the configured claim destinations.
func (s *stubExpiredSwapProvider) ListCompletedReceiveClaimScripts(
	context.Context) ([][]byte, error) {

	return s.completedClaim, nil
}

// ListCompletedPayRefundScripts returns the configured refund destinations.
func (s *stubExpiredSwapProvider) ListCompletedPayRefundScripts(
	context.Context) ([][]byte, error) {

	return s.completedPay, nil
}

// newTestCleanupStores constructs SQLite-backed OOR artifact and VTXO stores
// sharing one test database and deterministic clock.
func newTestCleanupStores(t *testing.T, now time.Time) (
	*db.OORArtifactPersistenceStore, *db.VTXOPersistenceStore,
	*sqlc.Queries) {

	t.Helper()

	testDB := db.NewTestDB(t)
	clk := clock.NewTestClock(now)

	artifactDB := db.NewTransactionExecutor(
		testDB.BaseDB,
		func(tx *sql.Tx) db.OORArtifactStore {
			return testDB.WithTx(tx)
		},
		btclog.Disabled,
	)
	vtxoDB := db.NewTransactionExecutor(
		testDB.BaseDB,
		func(tx *sql.Tx) db.RoundStore {
			return testDB.WithTx(tx)
		},
		btclog.Disabled,
	)

	return db.NewOORArtifactPersistenceStore(artifactDB, clk),
		db.NewVTXOPersistenceStore(vtxoDB, clk), testDB.Queries
}

// TestReceiveScriptJanitorQueuesAndJoins covers a full queue and an active
// sweep during daemon shutdown.
func TestReceiveScriptJanitorQueuesAndJoins(t *testing.T) {
	t.Parallel()

	provider := &blockingReceiveScriptProvider{
		started: make(chan struct{}), canceled: make(chan struct{}),
		release: make(chan struct{}),
	}
	server := &Server{
		daemonReady:     make(chan struct{}),
		db:              db.NewTestSqliteDB(t),
		clk:             clock.NewTestClock(time.Now()),
		proofKeyBackend: &stubProofKeyBackend{},
		indexer: indexer.New(
			&testUnregisterRPCClient{}, nil, "test-server",
			"client:test", fn.None[btclog.Logger](),
		),
	}
	server.rpcServer = NewRPCServer(server)
	server.setRetiredSwapScriptProvider(provider)
	stop := server.startReceiveScriptJanitor(t.Context())
	t.Cleanup(stop)
	t.Cleanup(func() {
		select {
		case <-provider.release:
		default:
			close(provider.release)
		}
	})
	close(server.daemonReady)
	select {
	case <-provider.started:
	case <-time.After(5 * time.Second):
		t.Fatal("janitor did not start")
	}

	queued := make(chan struct{})
	go func() {
		defer close(queued)

		for i := 0; i <= receiveScriptCleanupBuffer; i++ {
			server.queueReceiveScriptCleanup([]*vtxo.Descriptor{{}})
		}
	}()
	select {
	case <-queued:
	case <-time.After(5 * time.Second):
		t.Fatal("receive-script notification blocked on a full queue")
	}
	require.Len(
		t, server.receiveScriptCleanupRequests,
		receiveScriptCleanupBuffer,
	)

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)

		stop()
	}()
	select {
	case <-provider.canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("janitor context was not canceled")
	}
	select {
	case <-stopped:
		t.Fatal("janitor cleanup returned during an active sweep")

	default:
	}

	close(provider.release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("janitor did not join")
	}
}

// TestUnregisterOwnedOORReceiveScript covers happy-path unregistration,
// idempotent skipping, NotFound handling, transient failure retryability, and
// skipping RPCs for registrations well past their known expiry.
func TestUnregisterOwnedOORReceiveScript(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0).UTC()
	store, _, _ := newTestCleanupStores(t, now)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	signerFactory := func(
		keyDesc keychain.KeyDescriptor) indexer.SchnorrSigner {

		return &testOwnedReceiveScriptSigner{
			keyDesc: keyDesc,
			tagSig:  make([]byte, 64),
		}
	}

	makeRecord := func(idx byte, label string,
		expiresAt time.Time) db.OwnedReceiveScriptRecord {

		key := testKeyDescriptor(t, idx)
		script, err := BuildPubKeyVTXOReceiveScript(
			key.PubKey, operatorPriv.PubKey(), 144,
		)
		require.NoError(t, err)

		walletSource := db.OwnedReceiveScriptSourceWallet
		rec := db.OwnedReceiveScriptRecord{
			PkScript:                script,
			ClientKey:               key,
			OperatorPubKey:          operatorPriv.PubKey(),
			ExitDelay:               144,
			Source:                  walletSource,
			CreatedAt:               now,
			RegistrationLabel:       label,
			RegistrationExpiresAt:   expiresAt,
			RegistrationCompletedAt: fn.Some(now),
		}
		require.NoError(t, store.UpsertOwnedReceiveScript(ctx, rec))

		return rec
	}

	recOK := makeRecord(1, defaultOORChangeScriptLabel, now.Add(time.Hour))
	recNotFound := makeRecord(
		2, "swap-receive-claim", now.Add(time.Hour),
	)
	recTransient := makeRecord(
		3, "swap-pay-refund", now.Add(time.Hour),
	)
	recExpired := makeRecord(
		4, defaultOORChangeScriptLabel,
		now.Add(-2*receiveScriptExpiryGrace),
	)

	rpcClient := &testUnregisterRPCClient{
		errByScript: map[string]error{
			string(recNotFound.PkScript): status.Error(
				codes.NotFound, "already gone",
			),
			string(recTransient.PkScript): status.Error(
				codes.Unavailable, "operator unreachable",
			),
		},
	}
	idx := indexer.New(
		rpcClient, nil, "test-server", "client:test",
		fn.None[btclog.Logger](),
	)

	// Happy path unregisters on indexer and persists unregistered_at.
	removed, err := UnregisterOwnedOORReceiveScript(
		ctx, idx, store, signerFactory, recOK, now,
	)
	require.NoError(t, err)
	require.True(t, removed)
	require.Len(t, rpcClient.unregisteredScripts, 1)

	gotOK, err := store.LookupOwnedReceiveScript(ctx, recOK.PkScript)
	require.NoError(t, err)
	require.True(t, gotOK.UnregisteredAt.IsSome())

	// Re-running on an already-unregistered record is a no-op with no RPC.
	removed, err = UnregisterOwnedOORReceiveScript(
		ctx, idx, store, signerFactory, *gotOK, now,
	)
	require.NoError(t, err)
	require.False(t, removed)
	require.Len(t, rpcClient.unregisteredScripts, 1)

	// NotFound counts as already unregistered and persists unregistered_at.
	removed, err = UnregisterOwnedOORReceiveScript(
		ctx, idx, store, signerFactory, recNotFound, now,
	)
	require.NoError(t, err)
	require.True(t, removed)
	require.Len(t, rpcClient.unregisteredScripts, 2)

	gotNF, err := store.LookupOwnedReceiveScript(ctx, recNotFound.PkScript)
	require.NoError(t, err)
	require.True(t, gotNF.UnregisteredAt.IsSome())

	// Transient error does not mark unregistered so later sweeps retry.
	removed, err = UnregisterOwnedOORReceiveScript(
		ctx, idx, store, signerFactory, recTransient, now,
	)
	require.Error(t, err)
	require.False(t, removed)

	gotTransient, err := store.LookupOwnedReceiveScript(
		ctx, recTransient.PkScript,
	)
	require.NoError(t, err)
	require.True(t, gotTransient.UnregisteredAt.IsNone())

	// Already expired well past grace marks locally without sending an RPC.
	callsBefore := len(rpcClient.unregisteredScripts)
	removed, err = UnregisterOwnedOORReceiveScript(
		ctx, idx, store, signerFactory, recExpired, now,
	)
	require.NoError(t, err)
	require.True(t, removed)
	require.Len(t, rpcClient.unregisteredScripts, callsBefore)

	gotExp, err := store.LookupOwnedReceiveScript(ctx, recExpired.PkScript)
	require.NoError(t, err)
	require.True(t, gotExp.UnregisteredAt.IsSome())
}

// TestUnregisterMaterializedReceiveScripts verifies that immediate
// post-materialization cleanup unregisters OOR change scripts (including
// composed Taproot Asset change outputs) while preserving payout destinations
// and user-facing receive addresses.
func TestUnregisterMaterializedReceiveScripts(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0).UTC()
	store, _, _ := newTestCleanupStores(t, now)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	signerFactory := func(
		keyDesc keychain.KeyDescriptor) indexer.SchnorrSigner {

		return &testOwnedReceiveScriptSigner{
			keyDesc: keyDesc,
			tagSig:  make([]byte, 64),
		}
	}

	registerKeyed := func(idx byte, label, idempotencyKey string,
		singleUse bool) (keychain.KeyDescriptor, []byte) {

		key := testKeyDescriptor(t, idx)
		script, err := BuildPubKeyVTXOReceiveScript(
			key.PubKey, operatorPriv.PubKey(), 144,
		)
		require.NoError(t, err)

		walletSource := db.OwnedReceiveScriptSourceWallet
		rec := db.OwnedReceiveScriptRecord{
			PkScript:                script,
			ClientKey:               key,
			OperatorPubKey:          operatorPriv.PubKey(),
			ExitDelay:               144,
			Source:                  walletSource,
			CreatedAt:               now,
			RegistrationLabel:       label,
			RegistrationExpiresAt:   now.Add(24 * time.Hour),
			RegistrationCompletedAt: fn.Some(now),
			IdempotencyKey:          idempotencyKey,
			SingleUse:               singleUse,
		}
		require.NoError(t, store.UpsertOwnedReceiveScript(ctx, rec))

		return key, script
	}
	register := func(idx byte, label string, singleUse bool) (
		keychain.KeyDescriptor, []byte) {

		return registerKeyed(idx, label, "", singleUse)
	}

	changeKey, changeScript := register(
		10, defaultOORChangeScriptLabel, true,
	)
	// Payout destinations a counterparty learns before paying: any
	// output landing there may not be the payout.
	claimKey, claimScript := register(11, "swap-receive-claim", true)
	refundKey, refundScript := registerKeyed(
		15, "swap-pay-refund", "swap-pay-refund:aa", true,
	)
	userKey, userScript := register(12, defaultOORReceiveScriptLabel, false)
	customKey, customScript := register(
		13, defaultOORChangeScriptLabel, false,
	)
	assetChangeKey, assetChangeBase := register(
		14, defaultOORChangeScriptLabel, true,
	)

	// Build a Taproot Asset composed pkScript for the asset change output.
	policyBytes, err := arkscript.EncodeStandardVTXOTemplate(
		assetChangeKey.PubKey, operatorPriv.PubKey(), 144,
	)
	require.NoError(t, err)
	tmpl, err := arkscript.DecodePolicyTemplate(policyBytes)
	require.NoError(t, err)
	compiled, err := tmpl.Compile()
	require.NoError(t, err)
	assetRoot := chainhash.Hash{0xde, 0xad, 0xbe, 0xef}
	composed, err := arkscript.ComposeWithSiblingRoot(compiled, assetRoot)
	require.NoError(t, err)
	assetComposedScript, err := txscript.PayToTaprootScript(
		composed.OutputKey(),
	)
	require.NoError(t, err)

	rpcClient := &testUnregisterRPCClient{}
	idx := indexer.New(
		rpcClient, nil, "test-server", "client:test",
		fn.None[btclog.Logger](),
	)

	descs := []*vtxo.Descriptor{
		{
			PkScript:       changeScript,
			ClientKey:      changeKey,
			OperatorKey:    operatorPriv.PubKey(),
			RelativeExpiry: 144,
		},
		// Duplicate descriptor for the same change script must only
		// trigger one RPC.
		{
			PkScript:       changeScript,
			ClientKey:      changeKey,
			OperatorKey:    operatorPriv.PubKey(),
			RelativeExpiry: 144,
		},
		{
			PkScript:       claimScript,
			ClientKey:      claimKey,
			OperatorKey:    operatorPriv.PubKey(),
			RelativeExpiry: 144,
		},
		{
			PkScript:         assetComposedScript,
			TaprootAssetRoot: &assetRoot,
			ClientKey:        assetChangeKey,
			OperatorKey:      operatorPriv.PubKey(),
			RelativeExpiry:   144,
		},
		{
			PkScript:       refundScript,
			ClientKey:      refundKey,
			OperatorKey:    operatorPriv.PubKey(),
			RelativeExpiry: 144,
			Amount:         1,
		},
		{
			PkScript:       userScript,
			ClientKey:      userKey,
			OperatorKey:    operatorPriv.PubKey(),
			RelativeExpiry: 144,
		},
		{
			PkScript:       customScript,
			ClientKey:      customKey,
			OperatorKey:    operatorPriv.PubKey(),
			RelativeExpiry: 144,
		},
	}

	removed := unregisterMaterializedReceiveScripts(
		ctx, store, (&RPCServer{}).receiveScriptRemover(
			idx,
			store,
			signerFactory,
		),
		descs,
		now,
		btclog.Disabled,
	)
	require.Equal(t, 2, removed)
	require.ElementsMatch(
		t, [][]byte{changeScript, assetChangeBase},
		rpcClient.unregisteredScripts,
	)

	// Payout destinations and user receive scripts stay registered.
	for _, script := range [][]byte{
		claimScript, refundScript, userScript, customScript,
	} {
		got, err := store.LookupOwnedReceiveScript(ctx, script)
		require.NoError(t, err)
		require.True(t, got.UnregisteredAt.IsNone())
	}
}

// TestSweepReceiveScriptRegistrations verifies that the periodic janitor sweep
// unregisters materialized OOR change scripts, terminal swap scripts and legacy
// expired unfunded receive-swap claim scripts, skips user-facing scripts and
// materialized payout destinations, isolates per-script errors, and does not
// repeat calls on subsequent sweeps.
func TestSweepReceiveScriptRegistrations(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0).UTC()
	store, vtxoStore, queries := newTestCleanupStores(t, now)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	signerFactory := func(
		keyDesc keychain.KeyDescriptor) indexer.SchnorrSigner {

		return &testOwnedReceiveScriptSigner{
			keyDesc: keyDesc,
			tagSig:  make([]byte, 64),
		}
	}

	register := func(idx byte, label string, singleUse bool) (
		keychain.KeyDescriptor, []byte) {

		key := testKeyDescriptor(t, idx)
		script, err := BuildPubKeyVTXOReceiveScript(
			key.PubKey, operatorPriv.PubKey(), 144,
		)
		require.NoError(t, err)

		walletSource := db.OwnedReceiveScriptSourceWallet
		rec := db.OwnedReceiveScriptRecord{
			PkScript:          script,
			ClientKey:         key,
			OperatorPubKey:    operatorPriv.PubKey(),
			ExitDelay:         144,
			Source:            walletSource,
			CreatedAt:         now,
			RegistrationLabel: label,
			SingleUse:         singleUse,
		}
		if label != "" {
			rec.RegistrationExpiresAt = now.Add(24 * time.Hour)
			rec.RegistrationCompletedAt = fn.Some(now)
		}
		require.NoError(t, store.UpsertOwnedReceiveScript(ctx, rec))

		return key, script
	}

	changeKey, changeScript := register(
		20, defaultOORChangeScriptLabel, true,
	)
	failingChangeKey, failingChangeScript := register(
		21, defaultOORChangeScriptLabel, true,
	)
	// Legacy scripts had no local registration metadata. A caller-owned
	// recipient paid by the same transaction must stay registered.
	userKey, userScript := register(22, "", false)
	_, legacyExpiredScript := register(23, "", false)
	// Still-open single-use swap claim script without a materialized VTXO.
	_, openClaimScript := register(24, "swap-receive-claim", true)
	legacyClaimKey, legacyClaimScript := register(25, "", false)
	_, legacyRefundScript := register(26, "", false)
	legacyChangeKey, legacyChange := register(27, "", false)
	_, pendingClaim := register(28, "", false)
	// A materialized output at a payout destination is not the payout.
	refundKey, refundScript := register(29, "swap-pay-refund", true)

	insertVTXO := func(hash chainhash.Hash, index uint32,
		key keychain.KeyDescriptor, script []byte) {

		require.NoError(
			t,
			vtxoStore.SaveVTXO(
				ctx, &vtxo.Descriptor{
					Outpoint: wire.OutPoint{
						Hash:  hash,
						Index: index,
					},
					RoundID:        "round-1",
					Amount:         5_000,
					PkScript:       script,
					RelativeExpiry: 144,
					ClientKey:      key,
					OperatorKey:    operatorPriv.PubKey(),
					Status:         vtxo.VTXOStatusLive,
				},
			),
		)
	}

	insertVTXO(chainhash.Hash{1}, 0, changeKey, changeScript)
	insertVTXO(chainhash.Hash{2}, 0, failingChangeKey, failingChangeScript)
	insertVTXO(chainhash.Hash{5}, 0, refundKey, refundScript)
	insertVTXO(chainhash.Hash{3}, 0, legacyClaimKey, legacyClaimScript)

	requested := []oortx.RecipientOutput{
		{
			PkScript: userScript,
			Value:    5_000,
		},
	}
	outputs := append(
		append(
			[]oortx.RecipientOutput(nil), requested...,
		),
		oortx.RecipientOutput{
			PkScript: legacyChange,
			Value:    5_000,
		},
	)
	proof, err := oor.NewOutgoingReplayData(outputs, requested)
	require.NoError(t, err)
	recipients, err := oor.OutgoingReplayRecipients(proof)
	require.NoError(t, err)
	session := chainhash.Hash{4}
	require.NoError(
		t,
		queries.InsertOORDispatchAttempt(
			ctx, sqlc.InsertOORDispatchAttemptParams{
				IdempotencyKey: "legacy-change-test",
				SessionID:      session[:],
				RequestData:    proof,
				CreatedAt:      now.Unix(),
			},
		),
	)
	userIndex := recipients[0].OutputIndex
	insertVTXO(session, userIndex, userKey, userScript)
	insertVTXO(session, 1-userIndex, legacyChangeKey, legacyChange)

	rpcClient := &testUnregisterRPCClient{
		errByScript: map[string]error{
			string(failingChangeScript): status.Error(
				codes.Unavailable, "temporary error",
			),
		},
	}
	idx := indexer.New(
		rpcClient, nil, "test-server", "client:test",
		fn.None[btclog.Logger](),
	)

	expiredProvider := &stubExpiredSwapProvider{
		completedClaim: [][]byte{
			legacyClaimScript,
			pendingClaim,
		},
		completedPay: [][]byte{
			legacyRefundScript,
		},
		scripts: [][]byte{
			legacyExpiredScript,
			// Unknown script not in owned_receive_scripts is safely
			// ignored.
			{
				0x51,
				0x20,
				0xff,
			},
		},
	}
	remove := (&RPCServer{}).receiveScriptRemover(idx, store, signerFactory)

	// The first sweep frees quota from terminal swaps and materialized
	// change, while continuing past a transient indexer error.
	removed := sweepReceiveScriptRegistrations(
		ctx, store, remove, expiredProvider, now,
		expiredReceiveSwapUnregisterGrace, btclog.Disabled,
	)
	require.Equal(t, 5, removed)
	require.Equal(
		t, now.Add(-expiredReceiveSwapUnregisterGrace),
		expiredProvider.lastCutoff,
	)
	require.ElementsMatch(
		t, [][]byte{
			changeScript, failingChangeScript, legacyExpiredScript,
			legacyClaimScript, legacyRefundScript, legacyChange,
		},
		rpcClient.unregisteredScripts,
	)

	// User-facing, open claim and materialized refund scripts stay live.
	for _, script := range [][]byte{
		userScript, openClaimScript, refundScript,
	} {
		got, err := store.LookupOwnedReceiveScript(ctx, script)
		require.NoError(t, err)
		require.True(t, got.UnregisteredAt.IsNone())
	}

	// Clear the transient error and run a second sweep: only
	// failingChangeScript should be retried; already-unregistered scripts
	// must not trigger repeat RPCs.
	delete(rpcClient.errByScript, string(failingChangeScript))
	rpcClient.unregisteredScripts = nil

	removed = sweepReceiveScriptRegistrations(
		ctx, store, remove, expiredProvider, now,
		expiredReceiveSwapUnregisterGrace, btclog.Disabled,
	)
	require.Equal(t, 1, removed)
	require.Equal(
		t, [][]byte{failingChangeScript}, rpcClient.unregisteredScripts,
	)

	// Third sweep should perform zero RPCs.
	rpcClient.unregisteredScripts = nil
	removed = sweepReceiveScriptRegistrations(
		ctx, store, remove, expiredProvider, now,
		expiredReceiveSwapUnregisterGrace, btclog.Disabled,
	)
	require.Equal(t, 0, removed)
	require.Empty(t, rpcClient.unregisteredScripts)
}
