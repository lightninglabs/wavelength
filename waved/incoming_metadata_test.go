package waved

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	btclog "github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightninglabs/wavelength/internal/expiryfixture"
	"github.com/lightninglabs/wavelength/internal/indexerlimits"
	lib_tree "github.com/lightninglabs/wavelength/lib/tree"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
	"github.com/lightninglabs/wavelength/oor"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// TestResolveIncomingMetadataFromIndexerRejectsOversizedNextCursor verifies a
// remote indexer cannot force the metadata resolver to copy and replay an
// attacker-sized opaque cursor.
func TestResolveIncomingMetadataFromIndexerRejectsOversizedNextCursor(
	t *testing.T) {

	t.Parallel()

	idx, rpcClient, recipient, sessionID := newTestIncomingMetadataIndexer(
		t,
		testIncomingMetadataResponse(
			make(
				[]byte,
				indexerlimits.MaxVTXOsByScriptsCursorBytes+1,
			),
			&arkrpc.VTXO{
				Outpoint: &arkrpc.OutPoint{
					Txid: testTxIDBytes(2),
					Vout: 0,
				},
			},
		),
	)

	_, err := ResolveIncomingMetadataFromIndexerWithLimits(
		t.Context(), idx, sessionID, recipient, oor.ReceiveLimits{
			MaxVTXOMatches: 2,
		},
	)
	require.ErrorContains(t, err, "indexer next cursor: vtxo cursor length")
	require.Equal(t, 1, rpcClient.sendCount())
}

// TestIncomingMetadataFromRPCFloorsChainDepth verifies the direct receive
// resolver cannot persist an OOR target as round-direct when the validated
// package evidence proves an OOR hop.
func TestIncomingMetadataFromRPCFloorsChainDepth(t *testing.T) {
	t.Parallel()

	candidate, _ := expiryfixture.Merge(t, false)
	candidate.ChainDepth = 0

	metadata, err := incomingMetadataFromRPC(candidate)
	require.NoError(t, err)
	require.Equal(t, 1, metadata.ChainDepth)
}

// TestResolveIncomingMetadataFromIndexerCapsScannedVTXOs verifies the direct
// metadata resolver bounds pagination work even when a remote indexer keeps
// returning non-matching VTXOs.
func TestResolveIncomingMetadataFromIndexerCapsScannedVTXOs(t *testing.T) {
	t.Parallel()

	idx, rpcClient, recipient, sessionID := newTestIncomingMetadataIndexer(
		t,
		testIncomingMetadataResponse(
			nil, &arkrpc.VTXO{
				Outpoint: &arkrpc.OutPoint{
					Txid: testTxIDBytes(2),
					Vout: 0,
				},
			}, &arkrpc.VTXO{
				Outpoint: &arkrpc.OutPoint{
					Txid: testTxIDBytes(3),
					Vout: 0,
				},
			},
		),
	)

	_, err := ResolveIncomingMetadataFromIndexerWithLimits(
		t.Context(), idx, sessionID, recipient, oor.ReceiveLimits{
			MaxVTXOMatches: 1,
		},
	)
	require.ErrorContains(
		t, err, "incoming metadata index scan exceeds limit 1",
	)
	require.Equal(t, 1, rpcClient.sendCount())
}

// TestResolveIncomingMetadataFromIndexerRejectsZeroTreeDepth verifies a
// malicious indexer cannot strand an OOR-received VTXO by returning a
// matching VTXO whose AncestryPath claims tree_depth = 0. Without
// validation at this trust boundary the descriptor would persist as
// "valid" and only fail later during unilateral exit or under-report
// the worst-case CSV window for expiry monitoring — both fund-availability
// issues. This is the regression test for wavelength#370.
func TestResolveIncomingMetadataFromIndexerRejectsZeroTreeDepth(t *testing.T) {
	t.Parallel()

	sessionID := oor.SessionID(testTxID(1))
	candidate := testIncomingVTXO(sessionID, recipientIndex)

	// Override the otherwise-valid ancestry with a zero tree_depth
	// claim. The reconstructed tree still has depth 1, so this models
	// an indexer that returns a usable tree path but under-reports the
	// scalar that drives expiry/refresh decisions.
	candidate.AncestryPaths[0].TreeDepth = 0

	idx, _, recipient, _ := newTestIncomingMetadataIndexer(
		t, testIncomingMetadataResponse(nil, candidate),
	)

	_, err := ResolveIncomingMetadataFromIndexerWithLimits(
		t.Context(), idx, sessionID, recipient, oor.ReceiveLimits{
			MaxVTXOMatches: 1,
		},
	)
	require.Error(t, err)
	require.ErrorContains(t, err, "tree_depth")
}

// TestResolveIncomingMetadataFromIndexerRejectsDepthMismatch verifies the
// receive boundary rejects an AncestryPath whose claimed tree_depth
// disagrees with the depth of the supplied tree_path. A low-but-non-zero
// claim is the more dangerous variant of wavelength#370 because it
// passes the obvious "zero" check downstream but still under-reports
// MaxTreeDepth for expiry monitoring.
func TestResolveIncomingMetadataFromIndexerRejectsDepthMismatch(t *testing.T) {
	t.Parallel()

	sessionID := oor.SessionID(testTxID(1))
	candidate := testIncomingVTXO(sessionID, recipientIndex)

	// Lie about the depth: reconstructed tree depth is 1; claim 7.
	candidate.AncestryPaths[0].TreeDepth = 7

	idx, _, recipient, _ := newTestIncomingMetadataIndexer(
		t, testIncomingMetadataResponse(nil, candidate),
	)

	_, err := ResolveIncomingMetadataFromIndexerWithLimits(
		t.Context(), idx, sessionID, recipient, oor.ReceiveLimits{
			MaxVTXOMatches: 1,
		},
	)
	require.Error(t, err)
	require.ErrorContains(t, err, "does not match reconstructed")
}

// TestResolveIncomingMetadataFromIndexerRejectsOverCapTreeDepth verifies
// the receive boundary rejects an AncestryPath whose claimed tree_depth
// exceeds the receive-path walk cap (arkrpc.MaxAncestryTreeWalkDepth).
// Such a claim cannot be honoured by the same client that persisted it,
// so accepting it would silently strand the VTXO.
func TestResolveIncomingMetadataFromIndexerRejectsOverCapTreeDepth(
	t *testing.T) {

	t.Parallel()

	sessionID := oor.SessionID(testTxID(1))
	candidate := testIncomingVTXO(sessionID, recipientIndex)

	candidate.AncestryPaths[0].TreeDepth = arkrpc.MaxAncestryTreeWalkDepth +
		1

	idx, _, recipient, _ := newTestIncomingMetadataIndexer(
		t, testIncomingMetadataResponse(nil, candidate),
	)

	_, err := ResolveIncomingMetadataFromIndexerWithLimits(
		t.Context(), idx, sessionID, recipient, oor.ReceiveLimits{
			MaxVTXOMatches: 1,
		},
	)
	require.Error(t, err)
	require.ErrorContains(t, err, "exceeds max")
}

// TestResolveIncomingMetadataFromIndexerAllowsMatchAtScanLimit verifies the
// scan cap is enforced per candidate, so a valid match at the final permitted
// item is still accepted.
func TestResolveIncomingMetadataFromIndexerAllowsMatchAtScanLimit(
	t *testing.T) {

	t.Parallel()

	candidate, _ := expiryfixture.Merge(t, false)
	var sessionID oor.SessionID
	copy(sessionID[:], candidate.Outpoint.Txid)
	idx, rpcClient, recipient, _ := newTestIncomingMetadataIndexer(
		t,
		testIncomingMetadataResponse(
			nil, &arkrpc.VTXO{
				Outpoint: &arkrpc.OutPoint{
					Txid: testTxIDBytes(2),
					Vout: 0,
				},
			},
			candidate,
		),
	)
	recipient.OutputIndex = candidate.Outpoint.Vout

	metadata, err := ResolveIncomingMetadataFromIndexerWithLimits(
		t.Context(), idx, sessionID, recipient, oor.ReceiveLimits{
			MaxVTXOMatches: 2,
		},
	)
	require.NoError(t, err)
	require.Equal(t, candidate.RoundId, metadata.RoundID)
	require.Equal(t, 1, rpcClient.sendCount())
}

// TestResolveIncomingMetadataSameCommitmentMultiLeaf pins the #969
// regression at the indexer-response seam: an incoming VTXO whose
// ancestry carries TWO paths anchored at the same commitment txid
// (different leaves of one commitment tree) must resolve into metadata
// preserving both fragments, so descriptor construction downstream sees
// the full multi-leaf ancestry rather than an error or a collapsed
// single fragment. This is exactly the response shape the indexer has
// emitted since multi-tree ancestry landed server-side, and the shape
// the old client rejected with "carries duplicate commitment txid".
func TestResolveIncomingMetadataSameCommitmentMultiLeaf(t *testing.T) {
	t.Parallel()

	candidate, _ := expiryfixture.Merge(t, true)
	var sessionID oor.SessionID
	copy(sessionID[:], candidate.Outpoint.Txid)
	var commitment chainhash.Hash
	copy(commitment[:], candidate.CommitmentTxid)

	idx, _, recipient, _ := newTestIncomingMetadataIndexer(
		t, testIncomingMetadataResponse(nil, candidate),
	)
	recipient.OutputIndex = candidate.Outpoint.Vout

	metadata, err := ResolveIncomingMetadataFromIndexerWithLimits(
		t.Context(), idx, sessionID, recipient, oor.ReceiveLimits{
			MaxVTXOMatches: 2,
		},
	)
	require.NoError(t, err)
	require.Len(
		t, metadata.Ancestry, 2,
		"both same-commitment fragments must survive resolution",
	)
	require.Equal(t, commitment, metadata.Ancestry[0].CommitmentTxID)
	require.Equal(t, commitment, metadata.Ancestry[1].CommitmentTxID)
	require.NotEqual(
		t, metadata.Ancestry[0].TreePath.BatchOutpoint,
		metadata.Ancestry[1].TreePath.BatchOutpoint,
		"fragments must keep their distinct tree paths",
	)
}

// TestResolveIncomingMetadataRecoveryRetriesShedPage pins that the recovery
// flavour of the resolver survives a shed page and re-issues it under one key.
//
// Recovery resolves metadata for every OOR event it replays, so this call is
// as much of the recovery scan as the listing calls around it. Left
// single-shot it was the one call in the flow that turned an operator's "slow
// down" into a failed InitWallet, and the natural response to that is to re-run
// recovery from the top, which re-mints a key for every script in the window.
func TestResolveIncomingMetadataRecoveryRetriesShedPage(t *testing.T) {
	t.Parallel()

	candidate, _ := expiryfixture.Merge(t, false)
	var sessionID oor.SessionID
	copy(sessionID[:], candidate.Outpoint.Txid)
	idx, rpcClient, recipient, _ := newTestIncomingMetadataIndexer(
		t, testIncomingMetadataResponse(
			nil, candidate,
		),
	)
	recipient.OutputIndex = candidate.Outpoint.Vout

	// The operator sheds the first two attempts, then serves the page.
	rpcClient.shedFirst = 2

	metadata, err := resolveIncomingMetadataWithRetry(
		t.Context(), idx, sessionID, recipient, oor.ReceiveLimits{
			MaxVTXOMatches: 2,
		},
		retryRecoveryIndexerRPC,
	)
	require.NoError(t, err)
	require.Equal(t, candidate.RoundId, metadata.RoundID)

	// Every attempt at the page has to carry the same key, or the operator
	// bills three separate scans for the one page we asked for.
	keys := rpcClient.idempotencyKeys()
	require.Len(t, keys, 3)
	require.NotEmpty(t, keys[0])
	require.Equal(t, keys[0], keys[1])
	require.Equal(t, keys[0], keys[2])
}

// TestResolveIncomingMetadataLiveReceiveStaysSingleShot pins that the live OOR
// receive path did not quietly inherit recovery's retries. It has a caller
// blocked on the other end of a receive, so failing fast beats holding that
// caller through a backoff.
func TestResolveIncomingMetadataLiveReceiveStaysSingleShot(t *testing.T) {
	t.Parallel()

	sessionID := oor.SessionID(testTxID(1))
	idx, rpcClient, recipient, _ := newTestIncomingMetadataIndexer(
		t,
		testIncomingMetadataResponse(
			nil, testIncomingVTXO(sessionID, recipientIndex),
		),
	)

	rpcClient.shedFirst = 1

	_, err := ResolveIncomingMetadataFromIndexerWithLimits(
		t.Context(), idx, sessionID, recipient, oor.ReceiveLimits{
			MaxVTXOMatches: 2,
		},
	)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Len(t, rpcClient.idempotencyKeys(), 1)
}

// scriptedIndexerRPC returns scripted ListVTXOsByScripts responses.
type scriptedIndexerRPC struct {
	mu        sync.Mutex
	responses []*arkrpc.ListVTXOsByScriptsResponse
	sent      []*arkrpc.ListVTXOsByScriptsRequest
	sentOpts  []mailboxrpc.RPCOptions
	awaits    int

	// shedFirst makes the first shedFirst sends fail with
	// ResourceExhausted, standing in for the operator's per-client query
	// limiter shedding a page.
	shedFirst int
}

type scriptedMetadataResponse struct {
	nextCursor []byte
	vtxos      []*arkrpc.VTXO
}

// testIncomingMetadataResponse returns a script-keyed response fixture.
func testIncomingMetadataResponse(nextCursor []byte,
	vtxos ...*arkrpc.VTXO) scriptedMetadataResponse {

	return scriptedMetadataResponse{
		nextCursor: nextCursor,
		vtxos:      vtxos,
	}
}

// listVTXOsByScriptResponse returns the proto response for a generated
// script. The pkScript argument is unused: the indexer scopes responses
// to the queried scripts, so callers iterate the flat slice and match by
// outpoint / session metadata. The signature is retained so per-script
// fixtures stay readable at call sites.
func listVTXOsByScriptResponse(_ []byte,
	resp scriptedMetadataResponse) *arkrpc.ListVTXOsByScriptsResponse {

	return &arkrpc.ListVTXOsByScriptsResponse{
		Vtxos:      resp.vtxos,
		NextCursor: resp.nextCursor,
	}
}

// SendRPC records the request and returns a deterministic correlation id.
func (r *scriptedIndexerRPC) SendRPC(_ context.Context,
	_ mailboxrpc.ServiceMethod, req proto.Message,
	opts mailboxrpc.RPCOptions) (mailboxrpc.SendResult, error) {

	r.mu.Lock()
	defer r.mu.Unlock()

	// Record the options on every attempt, shed or not, so a test can
	// check what key the operator would have seen for each send.
	r.sentOpts = append(r.sentOpts, opts)

	if len(r.sentOpts) <= r.shedFirst {
		return mailboxrpc.SendResult{}, status.Error(
			codes.ResourceExhausted, "rate limited",
		)
	}

	listReq, ok := req.(*arkrpc.ListVTXOsByScriptsRequest)
	if !ok {
		return mailboxrpc.SendResult{}, fmt.Errorf("unexpected "+
			"request type %T", req)
	}

	cloned := proto.Clone(listReq)
	clonedReq, ok := cloned.(*arkrpc.ListVTXOsByScriptsRequest)
	if !ok {
		return mailboxrpc.SendResult{}, fmt.Errorf("unexpected cloned "+
			"request type %T", listReq)
	}
	r.sent = append(r.sent, clonedReq)

	return mailboxrpc.SendResult{
		CorrelationID: "corr-1",
	}, nil
}

// AwaitRPC copies the next scripted response into resp.
func (r *scriptedIndexerRPC) AwaitRPC(_ context.Context, _ string,
	resp proto.Message) error {

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.awaits >= len(r.responses) {
		return nil
	}

	dst, ok := resp.(*arkrpc.ListVTXOsByScriptsResponse)
	if !ok {
		return fmt.Errorf("unexpected response type %T", resp)
	}

	proto.Merge(dst, r.responses[r.awaits])
	r.awaits++

	return nil
}

// sendCount returns the number of recorded SendRPC calls.
func (r *scriptedIndexerRPC) sendCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.sent)
}

// idempotencyKeys returns the key carried by every attempted send, including
// the ones that were shed.
func (r *scriptedIndexerRPC) idempotencyKeys() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	keys := make([]string, 0, len(r.sentOpts))
	for _, opts := range r.sentOpts {
		keys = append(keys, opts.IdempotencyKey)
	}

	return keys
}

// newTestIncomingMetadataIndexer returns a proof-capable indexer client and a
// recipient using a valid taproot script.
func newTestIncomingMetadataIndexer(t *testing.T,
	responses ...scriptedMetadataResponse) (*indexer.Client,
	*scriptedIndexerRPC, oor.ArkRecipientOutput, oor.SessionID) {

	t.Helper()

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	pkScript := append(
		[]byte{0x51, 0x20},
		privKey.PubKey().SerializeCompressed()[1:]...,
	)

	protoResponses := make(
		[]*arkrpc.ListVTXOsByScriptsResponse, 0, len(responses),
	)
	for _, resp := range responses {
		protoResponses = append(
			protoResponses,
			listVTXOsByScriptResponse(pkScript, resp),
		)
	}

	rpcClient := &scriptedIndexerRPC{
		responses: protoResponses,
	}
	idx := indexer.New(
		rpcClient, &indexer.PrivKeySchnorrSigner{
			Key: privKey,
		}, "test-server", "client:test",
		fn.None[btclog.Logger](),
	)

	return idx, rpcClient, oor.ArkRecipientOutput{
		OutputIndex: recipientIndex,
		PkScript:    pkScript,
	}, oor.SessionID(testTxID(1))
}

const recipientIndex uint32 = 1

// testIncomingVTXO returns a minimally valid matching incoming VTXO.
func testIncomingVTXO(sessionID oor.SessionID,
	outputIndex uint32) *arkrpc.VTXO {

	txid := chainhash.Hash(sessionID)

	return &arkrpc.VTXO{
		Outpoint: &arkrpc.OutPoint{
			Txid: txid[:],
			Vout: outputIndex,
		},
		RoundId:           testTxID(10).String(),
		CommitmentTxid:    testTxIDBytes(11),
		BatchOutputIndex:  0,
		BatchExpiryHeight: 1000,
		OperatorPubkey:    testPubKeyBytes(3),
		ChainDepth:        1,
		AncestryPaths: []*arkrpc.AncestryPath{
			testAncestryPath(testTxID(13)),
		},
	}
}

// testAncestryPath returns a minimally valid AncestryPath whose
// reconstructed tree depth matches the wire-format tree_depth. Receive-time
// validation (arkrpc.ValidateAncestryPathDepth) rejects zero or
// inconsistent depths, so test fixtures must keep these in sync.
func testAncestryPath(commitmentTxID chainhash.Hash) *arkrpc.AncestryPath {
	return testAncestryPathAtIndex(commitmentTxID, 0, []uint32{0})
}

// testAncestryPathAtIndex is testAncestryPath with a caller-chosen batch
// outpoint index and input indices, so a fixture can carry several
// distinct tree paths anchored at one commitment txid (the batch
// outpoint index stands in for distinct leaf paths).
func testAncestryPathAtIndex(commitmentTxID chainhash.Hash, batchIndex uint32,
	inputIndices []uint32) *arkrpc.AncestryPath {

	t := &lib_tree.Tree{
		Root: &lib_tree.Node{},
		BatchOutpoint: wire.OutPoint{
			Hash:  commitmentTxID,
			Index: batchIndex,
		},
	}

	p, err := arkrpc.AncestryPathFromTree(t, commitmentTxID, inputIndices)
	if err != nil {
		panic(fmt.Sprintf("build test ancestry path: %v", err))
	}

	return p
}

// testPubKeyBytes returns a deterministic compressed public key.
func testPubKeyBytes(prefix byte) []byte {
	privKey, _ := btcec.PrivKeyFromBytes(testTxIDBytes(prefix))

	return privKey.PubKey().SerializeCompressed()
}

// testTxID returns a deterministic 32-byte txid.
func testTxID(prefix byte) chainhash.Hash {
	var txid chainhash.Hash
	txid[0] = prefix

	return txid
}

// testTxIDBytes returns a deterministic txid byte slice.
func testTxIDBytes(prefix byte) []byte {
	txid := testTxID(prefix)

	return txid[:]
}
