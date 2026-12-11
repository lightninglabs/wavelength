package waved

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightninglabs/wavelength/internal/expiryfixture"
	libtypes "github.com/lightninglabs/wavelength/lib/types"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightningnetwork/lnd/clock"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// recoveryTestExitDelay is the operator's VTXO exit delay used to build the
// receive scripts under test.
const recoveryTestExitDelay = 144

// recoveryKeyBackend derives a distinct deterministic key per key locator so a
// test can tell the families recovery scans apart by the scripts they produce.
type recoveryKeyBackend struct{}

// DeriveKey returns a deterministic key for the requested locator.
func (b *recoveryKeyBackend) DeriveKey(_ context.Context,
	loc keychain.KeyLocator) (*keychain.KeyDescriptor, error) {

	seed := byte(uint32(loc.Family)*31 + loc.Index + 1)
	privKey, _ := btcec.PrivKeyFromBytes([]byte{
		seed, seed, seed, seed, seed, seed, seed, seed,
		seed, seed, seed, seed, seed, seed, seed, seed,
		seed, seed, seed, seed, seed, seed, seed, seed,
		seed, seed, seed, seed, seed, seed, seed, seed,
	})

	return &keychain.KeyDescriptor{
		KeyLocator: loc,
		PubKey:     privKey.PubKey(),
	}, nil
}

// DeriveNextKey is unused by the indexed-VTXO scan.
func (b *recoveryKeyBackend) DeriveNextKey(_ context.Context,
	_ keychain.KeyFamily) (*keychain.KeyDescriptor, error) {

	return nil, nil
}

// ProofSigner returns a canned proof signer for the requested wallet key.
func (b *recoveryKeyBackend) ProofSigner(
	keyDesc keychain.KeyDescriptor) indexer.SchnorrSigner {

	return &testOwnedReceiveScriptSigner{
		keyDesc: keyDesc,
		tagSig:  make([]byte, 64),
	}
}

// recoveryIndexerStub answers indexer queries from a fixed script-to-VTXO map,
// so a scan only finds a VTXO if it actually asked about the right script.
type recoveryIndexerStub struct {
	waitSupported bool
	mu            sync.Mutex
	byScript      map[string]*arkrpc.VTXO
	lastReq       proto.Message
	askedFor      [][]byte
	registers     int
}

// SendRPC records the outgoing request and returns a static correlation pair.
func (s *recoveryIndexerStub) SendRPC(_ context.Context,
	_ mailboxrpc.ServiceMethod, req proto.Message,
	_ mailboxrpc.RPCOptions) (mailboxrpc.SendResult, error) {

	s.mu.Lock()
	defer s.mu.Unlock()

	s.lastReq = proto.Clone(req)
	switch typed := s.lastReq.(type) {
	case *arkrpc.RegisterReceiveScriptRequest:
		s.registers++

	case *arkrpc.ListVTXOsByScriptsRequest:
		for _, scope := range typed.GetScripts() {
			s.askedFor = append(
				s.askedFor,
				append(
					[]byte(nil), scope.GetPkScript()...,
				),
			)
		}
	}

	return mailboxrpc.SendResult{
		CorrelationID:  "corr-1",
		IdempotencyKey: "idemp-1",
	}, nil
}

// AwaitRPC answers the recorded request. A list query returns the configured
// VTXO for the queried script and nothing for any other script.
func (s *recoveryIndexerStub) AwaitRPC(_ context.Context, _ string,
	resp proto.Message) error {

	s.mu.Lock()
	defer s.mu.Unlock()

	listResp, ok := resp.(*arkrpc.ListVTXOsByScriptsResponse)
	if !ok {
		return nil
	}

	listReq, ok := s.lastReq.(*arkrpc.ListVTXOsByScriptsRequest)
	if !ok {
		return nil
	}

	listResp.WaitSupported = s.waitSupported

	for _, scope := range listReq.GetScripts() {
		indexed, ok := s.byScript[string(scope.GetPkScript())]
		if !ok {
			continue
		}

		listResp.Vtxos = append(listResp.Vtxos, indexed)
	}

	return nil
}

// scriptQueried reports whether the scan asked the indexer about pkScript.
func (s *recoveryIndexerStub) scriptQueried(pkScript []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, asked := range s.askedFor {
		if string(asked) == string(pkScript) {
			return true
		}
	}

	return false
}

// newRecoveryScanServer builds an RPC server wired to a real VTXO store and a
// stub indexer holding one live VTXO on the supplied script.
func newRecoveryScanServer(t *testing.T, liveScript []byte,
	live *arkrpc.VTXO) (*RPCServer, *recoveryIndexerStub) {

	t.Helper()

	walletReady := make(chan struct{})
	close(walletReady)

	stub := &recoveryIndexerStub{
		byScript: map[string]*arkrpc.VTXO{
			string(liveScript): live,
		},
	}
	// The indexer validates registration expiry against the wall clock.
	clk := clock.NewTestClock(time.Now())
	sqliteDB := db.NewTestDB(t)

	// The scan only touches vtxoStore; leaving the concrete db field unset
	// keeps this buildable under both database tags.
	return NewRPCServer(&Server{
		walletReady: walletReady,
		clk:         clk,
		vtxoStore: db.NewStore(
			sqliteDB.DB, sqliteDB.Queries, sqliteDB.Backend(),
			btclog.Disabled,
		).NewVTXOStore(clk),
		proofKeyBackend: &recoveryKeyBackend{},
		expiryAuthenticator: func(context.Context, []vtxo.Ancestry) (
			vtxo.AuthenticatedBatchEvidence, error) {

			return vtxo.AuthenticatedBatchEvidence{
				BatchExpiry:              965281,
				EarliestCommitmentHeight: 964273,
			}, nil
		},
		indexer: indexer.New(
			stub, nil, "test-server", "client:test",
			fn.None[btclog.Logger](),
		),
	}), stub
}

// TestRecoverIndexedVTXOsCoversOORReceiveScripts verifies seed recovery finds
// a live VTXO sitting on an OOR receive script, which the VTXO-owner family
// scan alone misses.
func TestRecoverIndexedVTXOsCoversOORReceiveScripts(t *testing.T) {
	t.Parallel()

	operatorKey := testKeyDescriptor(t, 200)
	terms := &libtypes.OperatorTerms{
		PubKey:        operatorKey.PubKey,
		VTXOExitDelay: recoveryTestExitDelay,
	}

	backend := &recoveryKeyBackend{}
	oorKey, err := backend.DeriveKey(t.Context(), keychain.KeyLocator{
		Family: oorReceiveKeyFamily,
		Index:  0,
	})
	require.NoError(t, err)

	oorScript, err := BuildPubKeyVTXOReceiveScript(
		oorKey.PubKey, terms.PubKey, terms.VTXOExitDelay,
	)
	require.NoError(t, err)

	live, commitment := expiryfixture.Round(
		t, 28674, oorScript, 1008, 964273, 2,
	)
	live.BatchExpiryHeight = 965281
	live.CreatedHeight = 965282
	live.CommitmentTxid = nil
	live.RelativeExpiry = recoveryTestExitDelay

	// The VTXO-owner family alone never queries the OOR receive script.
	ownerOnly, ownerStub := newRecoveryScanServer(t, oorScript, live)
	var ownerResult WalletRecoveryResult
	require.NoError(
		t,
		ownerOnly.recoverIndexedVTXOs(
			t.Context(), terms, libtypes.VTXOOwnerKeyFamily, 1,
			&ownerResult,
		),
	)
	require.Zero(t, ownerResult.VTXOs)
	require.False(t, ownerStub.scriptQueried(oorScript))

	// The full family list finds and persists it.
	full, fullStub := newRecoveryScanServer(t, oorScript, live)
	var fullResult WalletRecoveryResult
	for _, family := range recoveryIndexedVTXOFamilies {
		require.NoError(
			t,
			full.recoverIndexedVTXOs(
				t.Context(), terms, family, 1, &fullResult,
			),
		)
	}
	require.Equal(t, uint32(1), fullResult.VTXOs)
	require.True(t, fullStub.scriptQueried(oorScript))

	outpoint, err := recoveryOutpoint(live.GetOutpoint())
	require.NoError(t, err)

	saved, err := full.server.vtxoStore.GetVTXO(t.Context(), outpoint)
	require.NoError(t, err)
	require.NotNil(t, saved)
	require.Equal(t, oorScript, saved.PkScript)
	require.Equal(t, commitment.TxHash(), saved.CommitmentTxID)
	require.Equal(t, int32(964273), saved.CreatedHeight)
	require.True(t, vtxo.HasUsableBatchExpiry(saved))

	// The indexer can still report live after the local wallet has spent
	// the output. A repeated recovery must keep the durable lifecycle.
	require.NoError(
		t,
		full.server.vtxoStore.UpdateVTXOStatus(
			t.Context(), outpoint, vtxo.VTXOStatusSpent,
		),
	)
	var repeated WalletRecoveryResult
	require.NoError(
		t,
		full.recoverIndexedVTXOs(
			t.Context(), terms, oorReceiveKeyFamily, 1, &repeated,
		),
	)
	require.Zero(t, repeated.VTXOs)
	saved, err = full.server.vtxoStore.GetVTXO(t.Context(), outpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusSpent, saved.Status)
	require.Equal(t, commitment.TxHash(), saved.CommitmentTxID)

}

// TestRecoveryContinuesAfterConflictingEvidence verifies that one disputed
// output cannot prevent the next key in the recovery window from being scanned.
func TestRecoveryContinuesAfterConflictingEvidence(t *testing.T) {
	t.Parallel()
	operatorKey := testKeyDescriptor(t, 201)
	terms := &libtypes.OperatorTerms{
		PubKey:        operatorKey.PubKey,
		VTXOExitDelay: recoveryTestExitDelay,
	}
	backend := &recoveryKeyBackend{}
	var scripts [][]byte
	var entries []*arkrpc.VTXO
	for i := uint32(0); i < 2; i++ {
		key, err := backend.DeriveKey(
			t.Context(), keychain.KeyLocator{
				Family: oorReceiveKeyFamily,
				Index:  i,
			},
		)
		require.NoError(t, err)
		script, err := BuildPubKeyVTXOReceiveScript(
			key.PubKey, terms.PubKey, terms.VTXOExitDelay,
		)
		require.NoError(t, err)
		entry, _ := expiryfixture.Round(
			t, 10000, script, 50, 100, byte(i+20),
		)
		scripts = append(scripts, script)
		entries = append(entries, entry)
	}

	t.Run("stored commitment conflict", func(t *testing.T) {
		rpc, stub := newRecoveryScanServer(t, scripts[0], entries[0])
		stub.byScript[string(scripts[1])] = entries[1]
		key, err := backend.DeriveKey(
			t.Context(), keychain.KeyLocator{
				Family: oorReceiveKeyFamily,
			},
		)
		require.NoError(t, err)
		partial, ok, err := recoveryDescriptorFromIndexer(
			entries[0], *key, terms,
		)
		require.NoError(t, err)
		require.True(t, ok)
		partial.Ancestry = nil
		partial.CommitmentTxID[0]++
		require.NoError(
			t,
			rpc.server.vtxoStore.SaveVTXO(
				t.Context(), partial,
			),
		)

		var result WalletRecoveryResult
		err = rpc.recoverIndexedVTXOs(
			t.Context(), terms, oorReceiveKeyFamily, 2, &result,
		)
		require.ErrorIs(t, err, db.ErrVTXOCommitmentConflict)
		require.Equal(t, uint32(1), result.VTXOs)
		stored, err := rpc.server.vtxoStore.GetVTXO(
			t.Context(), partial.Outpoint,
		)
		require.NoError(t, err)
		require.Equal(t, partial.CommitmentTxID, stored.CommitmentTxID)
	})

	t.Run("unrelated target proof", func(t *testing.T) {
		// Keep the queried outpoint and script, but substitute a valid
		// tree belonging to the other output.
		entries[0].AncestryPaths = entries[1].AncestryPaths
		rpc, stub := newRecoveryScanServer(t, scripts[0], entries[0])
		stub.byScript[string(scripts[1])] = entries[1]
		var result WalletRecoveryResult
		err := rpc.recoverIndexedVTXOs(
			t.Context(), terms, oorReceiveKeyFamily, 2, &result,
		)
		require.ErrorIs(t, err, vtxo.ErrInvalidBatchExpiryEvidence)
		require.Equal(t, uint32(1), result.VTXOs)
		for i, entry := range entries {
			op, err := recoveryOutpoint(entry.Outpoint)
			require.NoError(t, err)
			saved, err := rpc.server.vtxoStore.GetVTXO(
				t.Context(), op,
			)
			if i == 0 {
				require.Error(t, err)
				require.Nil(t, saved)
				continue
			}
			require.NoError(t, err)
			require.Equal(t, op, saved.Outpoint)
		}
	})
}
