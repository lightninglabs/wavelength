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
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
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
	scripts    [][]byte
	err        error
	lastCutoff time.Time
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

// newTestCleanupStores constructs SQLite-backed OOR artifact and VTXO stores
// sharing one test database and deterministic clock.
func newTestCleanupStores(t *testing.T, now time.Time) (
	*db.OORArtifactPersistenceStore, *db.VTXOPersistenceStore,
	*clock.TestClock) {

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
		db.NewVTXOPersistenceStore(vtxoDB, clk), clk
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
		2, swapReceiveClaimScriptLabel, now.Add(time.Hour),
	)
	recTransient := makeRecord(
		3, swapPayRefundScriptLabel, now.Add(time.Hour),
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
// post-materialization cleanup unregisters single-use internal scripts
// (including composed Taproot Asset change outputs) while preserving
// user-facing receive addresses.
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

	register := func(idx byte, label string) (keychain.KeyDescriptor,
		[]byte) {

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
		}
		require.NoError(t, store.UpsertOwnedReceiveScript(ctx, rec))

		return key, script
	}

	changeKey, changeScript := register(10, defaultOORChangeScriptLabel)
	claimKey, claimScript := register(11, swapReceiveClaimScriptLabel)
	userKey, userScript := register(12, defaultOORReceiveScriptLabel)
	customKey, customScript := register(13, "merchant-static-address")
	assetChangeKey, assetChangeBase := register(
		14, defaultOORChangeScriptLabel,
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
		ctx, idx, store, signerFactory, descs, now, btclog.Disabled,
	)
	require.Equal(t, 3, removed)
	require.ElementsMatch(
		t, [][]byte{changeScript, claimScript, assetChangeBase},
		rpcClient.unregisteredScripts,
	)

	// External user receive scripts must remain registered.
	gotUser, err := store.LookupOwnedReceiveScript(ctx, userScript)
	require.NoError(t, err)
	require.True(t, gotUser.UnregisteredAt.IsNone())

	gotCustom, err := store.LookupOwnedReceiveScript(ctx, customScript)
	require.NoError(t, err)
	require.True(t, gotCustom.UnregisteredAt.IsNone())
}

// TestSweepReceiveScriptRegistrations verifies that the periodic janitor sweep
// unregisters both materialized single-use internal scripts and legacy expired
// unfunded receive-swap claim scripts, skips user-facing scripts, isolates
// per-script errors, and does not repeat calls on subsequent sweeps.
func TestSweepReceiveScriptRegistrations(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0).UTC()
	store, vtxoStore, _ := newTestCleanupStores(t, now)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	signerFactory := func(
		keyDesc keychain.KeyDescriptor) indexer.SchnorrSigner {

		return &testOwnedReceiveScriptSigner{
			keyDesc: keyDesc,
			tagSig:  make([]byte, 64),
		}
	}

	register := func(idx byte, label string) (keychain.KeyDescriptor,
		[]byte) {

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
		}
		require.NoError(t, store.UpsertOwnedReceiveScript(ctx, rec))

		return key, script
	}

	changeKey, changeScript := register(20, defaultOORChangeScriptLabel)
	failingClaimKey, failingClaimScript := register(
		21, swapReceiveClaimScriptLabel,
	)
	userKey, userScript := register(22, defaultOORReceiveScriptLabel)
	// Legacy v0.2.1 swap claim script registered with the default "oor
	// receive" label (or no label) before lazy allocation existed.
	_, legacyExpiredScript := register(23, defaultOORReceiveScriptLabel)
	// Still-open single-use swap claim script without a materialized VTXO.
	_, openClaimScript := register(24, swapReceiveClaimScriptLabel)

	insertVTXO := func(hashByte byte, key keychain.KeyDescriptor,
		script []byte) {

		require.NoError(
			t,
			vtxoStore.SaveVTXO(
				ctx, &vtxo.Descriptor{
					Outpoint: wire.OutPoint{
						Hash:  chainhash.Hash{hashByte},
						Index: 0,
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

	insertVTXO(1, changeKey, changeScript)
	insertVTXO(2, failingClaimKey, failingClaimScript)
	insertVTXO(3, userKey, userScript)

	rpcClient := &testUnregisterRPCClient{
		errByScript: map[string]error{
			string(failingClaimScript): status.Error(
				codes.Unavailable, "temporary error",
			),
		},
	}
	idx := indexer.New(
		rpcClient, nil, "test-server", "client:test",
		fn.None[btclog.Logger](),
	)

	expiredProvider := &stubExpiredSwapProvider{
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

	// First sweep unregisters the materialized change script and the legacy
	// expired swap script, while continuing past failingClaimScript's
	// error.
	removed := sweepReceiveScriptRegistrations(
		ctx, idx, store, signerFactory, expiredProvider, now,
		expiredReceiveSwapUnregisterGrace, btclog.Disabled,
	)
	require.Equal(t, 2, removed)
	require.Equal(
		t, now.Add(-expiredReceiveSwapUnregisterGrace),
		expiredProvider.lastCutoff,
	)
	require.ElementsMatch(
		t, [][]byte{
			changeScript, failingClaimScript, legacyExpiredScript,
		},
		rpcClient.unregisteredScripts,
	)

	// User-facing script and open (unmaterialized) claim script stay live.
	gotUser, err := store.LookupOwnedReceiveScript(ctx, userScript)
	require.NoError(t, err)
	require.True(t, gotUser.UnregisteredAt.IsNone())

	gotOpen, err := store.LookupOwnedReceiveScript(ctx, openClaimScript)
	require.NoError(t, err)
	require.True(t, gotOpen.UnregisteredAt.IsNone())

	// Clear the transient error and run a second sweep: only
	// failingClaimScript should be retried; already-unregistered scripts
	// must not trigger repeat RPCs.
	delete(rpcClient.errByScript, string(failingClaimScript))
	rpcClient.unregisteredScripts = nil

	removed = sweepReceiveScriptRegistrations(
		ctx, idx, store, signerFactory, expiredProvider, now,
		expiredReceiveSwapUnregisterGrace, btclog.Disabled,
	)
	require.Equal(t, 1, removed)
	require.Equal(
		t, [][]byte{failingClaimScript}, rpcClient.unregisteredScripts,
	)

	// Third sweep should perform zero RPCs.
	rpcClient.unregisteredScripts = nil
	removed = sweepReceiveScriptRegistrations(
		ctx, idx, store, signerFactory, expiredProvider, now,
		expiredReceiveSwapUnregisterGrace, btclog.Disabled,
	)
	require.Equal(t, 0, removed)
	require.Empty(t, rpcClient.unregisteredScripts)
}
