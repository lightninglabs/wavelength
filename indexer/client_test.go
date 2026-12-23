package indexer

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chainhash/v2"
	btclog "github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/internal/indexerlimits"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// TestEncodeProofTLVRoundTrip encodes a proof and decodes it via a TLV
// stream, verifying all nine fields survive the round trip.
func TestEncodeProofTLVRoundTrip(t *testing.T) {
	t.Parallel()

	const (
		msgType   = "receive_script_registration"
		serverID  = "server-abc"
		principal = "client:xyz"
		purpose   = "register_receive_script"
		issuedAt  = uint64(1700000000)
		expiresAt = uint64(1700000600)
	)
	pkScript := []byte{0x51, 0x20, 0x01, 0x02, 0x03}
	nonce := []byte{0xaa, 0xbb, 0xcc, 0xdd}

	encoded, err := encodeProofTLV(
		msgType, serverID, principal, purpose, pkScript, nonce,
		issuedAt, expiresAt,
	)
	require.NoError(t, err)
	require.NotEmpty(t, encoded)

	// Decode the fields back out using a fresh TLV stream.
	var (
		gotType      []byte
		gotVersion   uint32
		gotServerID  []byte
		gotPrincipal []byte
		gotPkScript  []byte
		gotIssuedAt  uint64
		gotExpiresAt uint64
		gotNonce     []byte
		gotPurpose   []byte
	)

	stream, err := tlv.NewStream(
		tlv.MakeDynamicRecord(
			proofTLVTypeType, &gotType, tlv.SizeVarBytes(&gotType),
			tlv.EVarBytes, tlv.DVarBytes,
		),
		tlv.MakePrimitiveRecord(
			proofTLVTypeVersion, &gotVersion,
		),
		tlv.MakeDynamicRecord(
			proofTLVTypeServerID, &gotServerID,
			tlv.SizeVarBytes(&gotServerID), tlv.EVarBytes,
			tlv.DVarBytes,
		),
		tlv.MakeDynamicRecord(
			proofTLVTypePrincipal, &gotPrincipal,
			tlv.SizeVarBytes(&gotPrincipal), tlv.EVarBytes,
			tlv.DVarBytes,
		),
		tlv.MakeDynamicRecord(
			proofTLVTypePkScript, &gotPkScript,
			tlv.SizeVarBytes(&gotPkScript), tlv.EVarBytes,
			tlv.DVarBytes,
		),
		tlv.MakePrimitiveRecord(
			proofTLVTypeIssuedAt, &gotIssuedAt,
		),
		tlv.MakePrimitiveRecord(
			proofTLVTypeExpiresAt, &gotExpiresAt,
		),
		tlv.MakeDynamicRecord(
			proofTLVTypeNonce, &gotNonce,
			tlv.SizeVarBytes(&gotNonce), tlv.EVarBytes,
			tlv.DVarBytes,
		),
		tlv.MakeDynamicRecord(
			proofTLVTypePurpose, &gotPurpose,
			tlv.SizeVarBytes(&gotPurpose), tlv.EVarBytes,
			tlv.DVarBytes,
		),
	)
	require.NoError(t, err)

	err = stream.Decode(bytes.NewReader(encoded))
	require.NoError(t, err)

	require.Equal(t, msgType, string(gotType))
	require.Equal(t, uint32(registrationMessageVersion), gotVersion)
	require.Equal(t, serverID, string(gotServerID))
	require.Equal(t, principal, string(gotPrincipal))
	require.Equal(t, pkScript, gotPkScript)
	require.Equal(t, issuedAt, gotIssuedAt)
	require.Equal(t, expiresAt, gotExpiresAt)
	require.Equal(t, nonce, gotNonce)
	require.Equal(t, purpose, string(gotPurpose))
}

// TestEncodeProofTLVDeterministic verifies that encoding the same
// inputs twice yields identical byte output.
func TestEncodeProofTLVDeterministic(t *testing.T) {
	t.Parallel()

	const (
		msgType  = "script_scope"
		serverID = "srv"
		prin     = "prin"
		purpose  = "list_vtxos_by_scripts"
		issued   = uint64(1700000000)
		expires  = uint64(1700000600)
	)

	pkScript := []byte{0x51, 0x20, 0x01}
	nonce := []byte{0xde, 0xad, 0xbe, 0xef}

	encode := func() []byte {
		b, err := encodeProofTLV(
			msgType, serverID, prin, purpose, pkScript, nonce,
			issued, expires,
		)
		require.NoError(t, err)

		return b
	}

	require.Equal(t, encode(), encode())
}

// TestEncodeProofTLVDistinctPurposes verifies that different purpose
// strings produce different encoded output.
func TestEncodeProofTLVDistinctPurposes(t *testing.T) {
	t.Parallel()

	common := func(purpose string) []byte {
		b, err := encodeProofTLV(
			"script_scope", "srv", "prin", purpose,
			[]byte{0x51, 0x20, 0x01},
			[]byte{0x00, 0x01, 0x02, 0x03}, 1700000000, 1700000600,
		)
		require.NoError(t, err)

		return b
	}

	a := common("list_vtxos_by_scripts")
	b := common("get_subtree_by_scripts")

	require.NotEqual(
		t, a, b, "different purposes must produce different TLV bytes",
	)
}

// TestSchnorrSigOverMessageSignVerify signs a message and verifies
// the signature using the corresponding public key.
func TestSchnorrSigOverMessageSignVerify(t *testing.T) {
	t.Parallel()

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	msg := []byte("test proof message content")

	signer := &PrivKeySchnorrSigner{Key: priv}
	sig64, err := schnorrSigOverMessage(
		t.Context(), msg, nil, signer,
	)
	require.NoError(t, err)
	require.Len(t, sig64, 64)

	// Verify the signature using the same tagged hash logic.
	msgHash := chainhash.TaggedHash(proofTag(), msg)
	sig, err := schnorr.ParseSignature(sig64)
	require.NoError(t, err)

	pub := priv.PubKey()
	require.True(
		t, sig.Verify(msgHash[:], pub),
		"signature must verify with correct key",
	)
}

// TestSchnorrSigOverMessageDeterministic verifies that signing the
// same message with the same key produces the same signature.
func TestSchnorrSigOverMessageDeterministic(t *testing.T) {
	t.Parallel()

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	msg := []byte("deterministic signing test")

	signer := &PrivKeySchnorrSigner{Key: priv}
	sig1, err := schnorrSigOverMessage(
		t.Context(), msg, nil, signer,
	)
	require.NoError(t, err)

	sig2, err := schnorrSigOverMessage(
		t.Context(), msg, nil, signer,
	)
	require.NoError(t, err)

	require.Equal(t, sig1, sig2)
}

// TestSchnorrSigOverMessageWrongKeyFails verifies that a signature
// does not verify under a different public key.
func TestSchnorrSigOverMessageWrongKeyFails(t *testing.T) {
	t.Parallel()

	priv1, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	priv2, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	msg := []byte("wrong key test")

	signer1 := &PrivKeySchnorrSigner{Key: priv1}
	sig64, err := schnorrSigOverMessage(
		t.Context(), msg, nil, signer1,
	)
	require.NoError(t, err)

	// Parse and verify against the wrong key.
	msgHash := chainhash.TaggedHash(proofTag(), msg)
	sig, err := schnorr.ParseSignature(sig64)
	require.NoError(t, err)

	wrongPub := priv2.PubKey()
	require.False(
		t, sig.Verify(msgHash[:], wrongPub),
		"signature must not verify with wrong key",
	)
}

// TestSchnorrSigOverMessageUsesMessageSigner verifies that the helper prefers
// the tagged-message signing path when it is available.
func TestSchnorrSigOverMessageUsesMessageSigner(t *testing.T) {
	t.Parallel()

	signer := &testMessageSchnorrSigner{
		result: []byte("message-signed"),
	}
	msg := []byte("message signer path")
	pkScript := []byte{0x51, 0x20, 0x01}

	sig, err := schnorrSigOverMessage(
		t.Context(), msg, pkScript, signer,
	)
	require.NoError(t, err)
	require.Equal(t, []byte("message-signed"), sig)
	require.Equal(t, msg, signer.message)
	require.Equal(t, pkScript, signer.pkScript)
	require.Equal(t, proofTag(), signer.tag)
	require.False(t, signer.rawCalled)
}

// TestRegisterReceiveScriptTaprootUsesShortLivedProof verifies that the
// registration proof TTL remains short even when the registration retention
// window is much longer.
func TestRegisterReceiveScriptTaprootUsesShortLivedProof(t *testing.T) {
	t.Parallel()

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	pkScript := append(
		[]byte{0x51, 0x20},
		privKey.PubKey().SerializeCompressed()[1:]...,
	)

	rpcClient := &recordingRPCClient{}
	client := New(
		rpcClient, &PrivKeySchnorrSigner{
			Key: privKey,
		}, "test-server", "client:test",
		fn.None[btclog.Logger](),
	)

	registrationExpiry := time.Now().Add(30 * 24 * time.Hour)
	_, err = client.RegisterReceiveScriptTaproot(
		t.Context(), pkScript, registrationExpiry, "oor receive",
	)
	require.NoError(t, err)

	req := rpcClient.lastRegisterReceiveScriptRequest(t)
	require.Equal(
		t,
		uint64(
			registrationExpiry.Unix(),
		),
		req.ExpiresAtUnixS,
	)

	decoded := decodeProofTLVBytes(
		t, req.GetTaprootSchnorr().GetMessage(),
	)
	require.Equal(t, purposeRegisterReceiveScript, decoded.purpose)
	require.Equal(t, uint64(registrationExpiry.Unix()), req.ExpiresAtUnixS)
	require.NotEqual(t, req.ExpiresAtUnixS, decoded.expiresAt)
	require.Equal(
		t, uint64(offlineReceiveProofTTL/time.Second),
		decoded.expiresAt-decoded.issuedAt,
	)
}

// TestBuildListVTXOsByScriptsTaprootRequestRejectsOversizedCursor verifies
// untrusted opaque pagination cursors are capped before being copied into the
// request body.
func TestBuildListVTXOsByScriptsTaprootRequestRejectsOversizedCursor(
	t *testing.T) {

	t.Parallel()

	client := New(
		&recordingRPCClient{}, nil, "test-server", "client:test",
		fn.None[btclog.Logger](),
	)

	_, err := client.BuildListVTXOsByScriptsTaprootRequest(
		t.Context(), nil,
		make([]byte, indexerlimits.MaxVTXOsByScriptsCursorBytes+1), 1,
		nil,
	)
	require.ErrorContains(t, err, "after cursor: vtxo cursor length")
}

type testMessageSchnorrSigner struct {
	result    []byte
	message   []byte
	pkScript  []byte
	tag       []byte
	rawCalled bool
}

// SignSchnorr records an unexpected raw-digest call.
func (s *testMessageSchnorrSigner) SignSchnorr(_ []byte, _ [32]byte) ([]byte,
	error) {

	s.rawCalled = true

	return nil, nil
}

// SignSchnorrMessage records the canonical inputs passed by the helper.
func (s *testMessageSchnorrSigner) SignSchnorrMessage(_ context.Context,
	pkScript []byte, message []byte, tag []byte) ([]byte, error) {

	s.message = append([]byte(nil), message...)
	s.pkScript = append([]byte(nil), pkScript...)
	s.tag = append([]byte(nil), tag...)

	return append([]byte(nil), s.result...), nil
}

// TestValidateTaprootPkScript uses a table-driven approach to verify
// that only valid P2TR scripts pass validation.
func TestValidateTaprootPkScript(t *testing.T) {
	t.Parallel()

	// Build a valid 34-byte P2TR script: OP_1 OP_DATA_32 <32 bytes>.
	validP2TR := make([]byte, 34)
	validP2TR[0] = 0x51 // OP_1 (witness version 1)
	validP2TR[1] = 0x20 // OP_DATA_32
	for i := 2; i < 34; i++ {
		validP2TR[i] = byte(i)
	}

	tests := []struct {
		name    string
		script  []byte
		wantErr bool
	}{
		{
			name:    "valid P2TR",
			script:  validP2TR,
			wantErr: false,
		},
		{
			name:    "empty script",
			script:  nil,
			wantErr: true,
		},
		{
			name: "P2PKH",
			script: []byte{
				0x76, 0xa9, 0x14, // OP_DUP OP_HASH160 20
				0x00, 0x01, 0x02, 0x03, 0x04,
				0x05, 0x06, 0x07, 0x08, 0x09,
				0x0a, 0x0b, 0x0c, 0x0d, 0x0e,
				0x0f, 0x10, 0x11, 0x12, 0x13,
				0x88, 0xac, // OP_EQUALVERIFY OP_CHECKSIG
			},
			wantErr: true,
		},
		{
			name: "P2WSH (witness v0, 32 bytes)",
			script: append(
				[]byte{0x00, 0x20}, make([]byte, 32)...,
			),
			wantErr: true,
		},
		{
			name: "too short",
			script: []byte{
				0x51,
				0x20,
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := validateTaprootPkScript(tc.script)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestRandomNonceRejectsZeroAndNegative verifies that randomNonce
// returns an error for non-positive lengths.
func TestRandomNonceRejectsZeroAndNegative(t *testing.T) {
	t.Parallel()

	for _, n := range []int{0, -1, -100} {
		_, err := randomNonce(n)
		require.Error(t, err, "n=%d should fail", n)
	}
}

// TestRandomNoncePositive verifies that randomNonce returns a
// non-nil, non-zero slice of the correct length.
func TestRandomNoncePositive(t *testing.T) {
	t.Parallel()

	nonce, err := randomNonce(32)
	require.NoError(t, err)
	require.Len(t, nonce, 32)

	// Sanity: all-zero would indicate a broken RNG.
	allZero := make([]byte, 32)
	require.NotEqual(t, allZero, nonce)
}

// TestProofTagImmutable verifies that mutating one proofTag() return
// does not affect subsequent calls.
func TestProofTagImmutable(t *testing.T) {
	t.Parallel()

	tag1 := proofTag()
	original := make([]byte, len(tag1))
	copy(original, tag1)

	// Mutate the first return value.
	tag1[0] = 0xff

	tag2 := proofTag()
	require.Equal(
		t, original, tag2,
		"mutating one proofTag() return must not affect the next",
	)
}

type recordingRPCClient struct {
	mu      sync.Mutex
	lastReq proto.Message
}

// SendRPC records the last request and returns a static correlation pair.
func (r *recordingRPCClient) SendRPC(_ context.Context,
	_ mailboxrpc.ServiceMethod, req proto.Message,
	_ mailboxrpc.RPCOptions) (mailboxrpc.SendResult, error) {

	r.mu.Lock()
	r.lastReq = proto.Clone(req)
	r.mu.Unlock()

	return mailboxrpc.SendResult{
		CorrelationID:  "corr-1",
		IdempotencyKey: "idemp-1",
	}, nil
}

// AwaitRPC completes successfully with the zero-value response.
func (r *recordingRPCClient) AwaitRPC(_ context.Context, _ string,
	_ proto.Message) error {

	return nil
}

// lastRegisterReceiveScriptRequest returns the last recorded registration
// request.
func (r *recordingRPCClient) lastRegisterReceiveScriptRequest(
	t *testing.T) *arkrpc.RegisterReceiveScriptRequest {

	t.Helper()

	r.mu.Lock()
	defer r.mu.Unlock()

	req, ok := r.lastReq.(*arkrpc.RegisterReceiveScriptRequest)
	require.True(t, ok)

	return req
}

// TestPolicyScopeCommitsTemplate verifies an exact-policy query
// signs the actual output and complete policy with the participant key. A
// policy substitution invalidates the signature even when the key is retained.
func TestPolicyScopeCommitsTemplate(t *testing.T) {
	t.Parallel()

	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiver, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	contract, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender: key.PubKey(), Receiver: receiver.PubKey(),
		Server: operator.PubKey(), PreimageHash: lntypes.Hash{1},
		RefundLocktime: 1000, UnilateralClaimDelay: 144,
		UnilateralRefundDelay:                144,
		UnilateralRefundWithoutReceiverDelay: 144,
	})
	require.NoError(t, err)
	pkScript, err := contract.PkScript()
	require.NoError(t, err)
	policy, err := contract.Template.Encode()
	require.NoError(t, err)
	rpcClient := &recordingRPCClient{}
	client := New(
		rpcClient, &PrivKeySchnorrSigner{
			Key: key,
		}, "test-server", "client:test",
		fn.None[btclog.Logger](),
	)
	scope, err := client.newPolicyScope(t.Context(), TaprootScriptScope{
		PkScript: pkScript, PolicyTemplate: policy,
	}, "list_vtxos_by_scripts")
	require.NoError(t, err)
	require.Equal(t, pkScript, scope.PkScript)
	proof := scope.GetTaprootSchnorr()
	var decodedPolicy []byte
	stream, err := tlv.NewStream(
		tlv.MakePrimitiveRecord(
			proofTLVTypePolicyTemplate, &decodedPolicy,
		),
	)
	require.NoError(t, err)
	require.NoError(t, stream.DecodeP2P(bytes.NewReader(proof.Message)))
	require.Equal(t, policy, decodedPolicy)
	sig, err := schnorr.ParseSignature(proof.Sig64)
	require.NoError(t, err)
	digest := chainhash.TaggedHash(proofTag(), proof.Message)
	require.True(t, sig.Verify(digest[:], key.PubKey()))
	changed := append([]byte(nil), proof.Message...)
	changed[len(changed)-1] ^= 1
	digest = chainhash.TaggedHash(proofTag(), changed)
	require.False(t, sig.Verify(digest[:], key.PubKey()))

	changedScript := append([]byte(nil), pkScript...)
	changedScript[len(changedScript)-1] ^= 1
	_, err = client.newPolicyScope(t.Context(), TaprootScriptScope{
		PkScript: changedScript, PolicyTemplate: policy,
	}, "list_vtxos_by_scripts")
	require.Error(t, err)
	_, err = client.newPolicyScope(t.Context(), TaprootScriptScope{
		PkScript: pkScript, PolicyTemplate: policy,
	}, "list_vtxo_events")
	require.Error(t, err)
}

// TestPolicyScopeComposedAssetRoot verifies that an exact-policy query with
// TaprootAssetRoot validates against the composed P2TR script, commits the
// sibling root in TLV 14 under the Schnorr proof, and rejects uncomposed or
// mismatched scripts.
func TestPolicyScopeComposedAssetRoot(t *testing.T) {
	t.Parallel()

	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiver, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	contract, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender: key.PubKey(), Receiver: receiver.PubKey(),
		Server: operator.PubKey(), PreimageHash: lntypes.Hash{2},
		RefundLocktime: 1000, UnilateralClaimDelay: 144,
		UnilateralRefundDelay:                144,
		UnilateralRefundWithoutReceiverDelay: 144,
	})
	require.NoError(t, err)

	uncomposedScript, err := contract.PkScript()
	require.NoError(t, err)
	assetRoot := chainhash.HashH([]byte("indexer-composed-asset-root"))
	composed, err := contract.ComposeWithSiblingRoot(assetRoot)
	require.NoError(t, err)
	composedScript, err := composed.PkScript()
	require.NoError(t, err)
	policyBytes, err := contract.Template.Encode()
	require.NoError(t, err)

	client := New(
		&recordingRPCClient{}, &PrivKeySchnorrSigner{
			Key: key,
		}, "test-server", "client:test",
		fn.None[btclog.Logger](),
	)

	scope, err := client.newPolicyScope(t.Context(), TaprootScriptScope{
		PkScript:         composedScript,
		PolicyTemplate:   policyBytes,
		TaprootAssetRoot: &assetRoot,
	}, "list_vtxos_by_scripts")
	require.NoError(t, err)
	require.Equal(t, composedScript, scope.PkScript)

	proof := scope.GetTaprootSchnorr()
	var (
		decodedPolicy []byte
		decodedRoot   [32]byte
	)
	stream, err := tlv.NewStream(
		tlv.MakePrimitiveRecord(
			proofTLVTypePolicyTemplate, &decodedPolicy,
		),
		tlv.MakePrimitiveRecord(
			proofTLVTypeTaprootAssetRoot, &decodedRoot,
		),
	)
	require.NoError(t, err)
	require.NoError(t, stream.DecodeP2P(bytes.NewReader(proof.Message)))
	require.Equal(t, policyBytes, decodedPolicy)
	require.Equal(t, [32]byte(assetRoot), decodedRoot)

	sig, err := schnorr.ParseSignature(proof.Sig64)
	require.NoError(t, err)
	digest := chainhash.TaggedHash(proofTag(), proof.Message)
	require.True(t, sig.Verify(digest[:], key.PubKey()))

	// Uncomposed script must fail when TaprootAssetRoot is set.
	_, err = client.newPolicyScope(t.Context(), TaprootScriptScope{
		PkScript:         uncomposedScript,
		PolicyTemplate:   policyBytes,
		TaprootAssetRoot: &assetRoot,
	}, "list_vtxos_by_scripts")
	require.Error(t, err)

	// Composed script must fail when TaprootAssetRoot is omitted.
	_, err = client.newPolicyScope(t.Context(), TaprootScriptScope{
		PkScript:       composedScript,
		PolicyTemplate: policyBytes,
	}, "list_vtxos_by_scripts")
	require.Error(t, err)

	// Setting TaprootAssetRoot without PolicyTemplate must fail closed.
	_, err = client.BuildListVTXOsByScriptsTaprootRequest(
		t.Context(), []TaprootScriptScope{{
			PkScript:         composedScript,
			TaprootAssetRoot: &assetRoot,
		}}, nil, 10, nil,
	)
	require.ErrorContains(t, err, "requires policy template")
}

// scriptAwareSigner records which lookup script was requested and only signs
// when that lookup script matches expectedScript.
type scriptAwareSigner struct {
	expectedScript []byte
	key            *btcec.PrivateKey
	seenPubScripts [][]byte
	seenSigScripts [][]byte
}

func (s *scriptAwareSigner) ProofPubKey(pkScript []byte) (*btcec.PublicKey,
	error) {

	s.seenPubScripts = append(s.seenPubScripts, bytes.Clone(pkScript))
	if !bytes.Equal(pkScript, s.expectedScript) {
		return nil, context.DeadlineExceeded
	}

	return s.key.PubKey(), nil
}

func (s *scriptAwareSigner) SignSchnorr(pkScript []byte, hash [32]byte) ([]byte,
	error) {

	s.seenSigScripts = append(s.seenSigScripts, bytes.Clone(pkScript))
	if !bytes.Equal(pkScript, s.expectedScript) {
		return nil, context.DeadlineExceeded
	}

	sig, err := schnorr.Sign(s.key, hash[:])
	if err != nil {
		return nil, err
	}

	return sig.Serialize(), nil
}

// TestBuildListVTXOsByScriptsTaprootRequestSignerScript verifies that a
// TaprootScriptScope with SignerScript looks up and signs with the local
// SignerScript while keeping the queried PkScript on the wire scope.
func TestBuildListVTXOsByScriptsTaprootRequestSignerScript(t *testing.T) {
	t.Parallel()

	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	uncomposed := make([]byte, 34)
	uncomposed[0] = 0x51
	uncomposed[1] = 0x20
	uncomposed[2] = 0xaa

	composed := make([]byte, 34)
	composed[0] = 0x51
	composed[1] = 0x20
	composed[2] = 0xbb

	signer := &scriptAwareSigner{
		expectedScript: uncomposed,
		key:            key,
	}
	client := New(
		&recordingRPCClient{}, signer, "test-server", "client:test",
		fn.None[btclog.Logger](),
	)

	req, err := client.BuildListVTXOsByScriptsTaprootRequest(
		t.Context(),
		[]TaprootScriptScope{{
			PkScript:     composed,
			SignerScript: uncomposed,
		}},
		nil, 10, nil,
	)
	require.NoError(t, err)
	require.Len(t, req.Scripts, 1)
	require.Equal(t, composed, req.Scripts[0].PkScript)
	require.Equal(t, [][]byte{uncomposed}, signer.seenPubScripts)
	require.Equal(t, [][]byte{uncomposed}, signer.seenSigScripts)

	proof := req.Scripts[0].GetTaprootSchnorr()
	require.NotNil(t, proof)
	sig, err := schnorr.ParseSignature(proof.Sig64)
	require.NoError(t, err)
	digest := chainhash.TaggedHash(proofTag(), proof.Message)
	require.True(t, sig.Verify(digest[:], key.PubKey()))
}

// TestPolicyScopeSignerScript verifies that newPolicyScope resolves and signs
// using SignerScript when set while committing to the composed PkScript in
// both the returned ScriptScope and the signed proof message.
func TestPolicyScopeSignerScript(t *testing.T) {
	t.Parallel()

	owner, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	template, err := arkscript.StandardVTXOTemplate(
		owner.PubKey(), operator.PubKey(), 144,
	)
	require.NoError(t, err)
	compiled, err := template.Compile()
	require.NoError(t, err)
	uncomposedScript, err := template.PkScript()
	require.NoError(t, err)

	assetRoot := chainhash.HashH([]byte("policy-scope-signer-script"))
	composed, err := arkscript.ComposeWithSiblingRoot(compiled, assetRoot)
	require.NoError(t, err)
	composedScript, err := composed.PkScript()
	require.NoError(t, err)
	require.NotEqual(t, uncomposedScript, composedScript)

	policyBytes, err := template.Encode()
	require.NoError(t, err)

	signer := &scriptAwareSigner{
		expectedScript: uncomposedScript,
		key:            owner,
	}
	client := New(
		&recordingRPCClient{}, signer, "test-server", "client:test",
		fn.None[btclog.Logger](),
	)

	scope, err := client.newPolicyScope(
		t.Context(), TaprootScriptScope{
			PkScript:         composedScript,
			SignerScript:     uncomposedScript,
			PolicyTemplate:   policyBytes,
			TaprootAssetRoot: &assetRoot,
		}, purposeListVTXOsByScripts,
	)
	require.NoError(t, err)
	require.Equal(t, composedScript, scope.PkScript)
	require.Equal(t, [][]byte{uncomposedScript}, signer.seenPubScripts)
	require.Equal(t, [][]byte{uncomposedScript}, signer.seenSigScripts)

	proof := scope.GetTaprootSchnorr()
	require.NotNil(t, proof)

	var (
		decodedPkScript []byte
		decodedOwner    []byte
		decodedPolicy   []byte
		decodedRoot     [32]byte
	)
	stream, err := tlv.NewStream(
		tlv.MakePrimitiveRecord(proofTLVTypePkScript, &decodedPkScript),
		tlv.MakePrimitiveRecord(proofTLVTypeOwnerPubKey, &decodedOwner),
		tlv.MakePrimitiveRecord(
			proofTLVTypePolicyTemplate, &decodedPolicy,
		),
		tlv.MakePrimitiveRecord(
			proofTLVTypeTaprootAssetRoot, &decodedRoot,
		),
	)
	require.NoError(t, err)
	require.NoError(t, stream.DecodeP2P(bytes.NewReader(proof.Message)))
	require.Equal(t, composedScript, decodedPkScript)
	require.Equal(t, owner.PubKey().SerializeCompressed(), decodedOwner)
	require.Equal(t, policyBytes, decodedPolicy)
	require.Equal(t, [32]byte(assetRoot), decodedRoot)

	sig, err := schnorr.ParseSignature(proof.Sig64)
	require.NoError(t, err)
	digest := chainhash.TaggedHash(proofTag(), proof.Message)
	require.True(t, sig.Verify(digest[:], owner.PubKey()))

	// A SignerScript that does not match policy.PkScript() is rejected.
	badSigner := append([]byte(nil), uncomposedScript...)
	badSigner[len(badSigner)-1] ^= 0x01
	_, err = client.newPolicyScope(
		t.Context(),
		TaprootScriptScope{
			PkScript:         composedScript,
			SignerScript:     badSigner,
			PolicyTemplate:   policyBytes,
			TaprootAssetRoot: &assetRoot,
		}, purposeListVTXOsByScripts,
	)
	require.ErrorContains(t, err, "signer script does not match policy")
}

// TestBuildGetOORSessionByTxidTaprootScopeRequest verifies that a scoped OOR
// session lookup uses a standard script-scope proof signed by SignerScript for
// purposeGetOORSessionByTxid and rejects policy proofs (which the indexer only
// supports for ListVTXOsByScripts).
func TestBuildGetOORSessionByTxidTaprootScopeRequest(t *testing.T) {
	t.Parallel()

	owner, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	template, err := arkscript.StandardVTXOTemplate(
		owner.PubKey(), operator.PubKey(), 144,
	)
	require.NoError(t, err)
	compiled, err := template.Compile()
	require.NoError(t, err)
	policyBytes, err := template.Encode()
	require.NoError(t, err)
	uncomposedScript, err := template.PkScript()
	require.NoError(t, err)

	assetRoot := chainhash.HashH([]byte("session-scope-asset-root"))
	composed, err := arkscript.ComposeWithSiblingRoot(compiled, assetRoot)
	require.NoError(t, err)
	composedScript, err := composed.PkScript()
	require.NoError(t, err)

	signer := &scriptAwareSigner{
		expectedScript: uncomposedScript,
		key:            owner,
	}
	client := New(
		&recordingRPCClient{}, signer, "test-server", "client:test",
		fn.None[btclog.Logger](),
	)

	sessionTxid := chainhash.HashH([]byte("spent-vhtlc-session"))

	// Policy proofs are strictly rejected for GetOORSessionByTxid so
	// callers cannot build proofs the indexer will reject.
	_, err = client.BuildGetOORSessionByTxidTaprootScopeRequest(
		t.Context(), TaprootScriptScope{
			PkScript:         composedScript,
			SignerScript:     uncomposedScript,
			PolicyTemplate:   policyBytes,
			TaprootAssetRoot: &assetRoot,
		}, sessionTxid[:],
	)
	require.ErrorContains(t, err, "policy proof is only supported for")

	// Standard script-scope proof signed by SignerScript succeeds.
	req, err := client.BuildGetOORSessionByTxidTaprootScopeRequest(
		t.Context(), TaprootScriptScope{
			PkScript:     composedScript,
			SignerScript: uncomposedScript,
		}, sessionTxid[:],
	)
	require.NoError(t, err)
	require.Equal(t, sessionTxid[:], req.GetSessionTxid())
	require.Equal(t, composedScript, req.GetScript().GetPkScript())

	proof := req.GetScript().GetTaprootSchnorr()
	require.NotNil(t, proof)

	var (
		decodedType    []byte
		decodedPurpose []byte
		decodedSigner  []byte
	)
	stream, err := tlv.NewStream(
		tlv.MakePrimitiveRecord(proofTLVTypeType, &decodedType),
		tlv.MakePrimitiveRecord(proofTLVTypePurpose, &decodedPurpose),
		tlv.MakePrimitiveRecord(
			proofTLVTypeSignerPubKey, &decodedSigner,
		),
	)
	require.NoError(t, err)
	require.NoError(t, stream.DecodeP2P(bytes.NewReader(proof.Message)))
	require.Equal(t, scriptScopeMessageType, string(decodedType))
	require.Equal(t, purposeGetOORSessionByTxid, string(decodedPurpose))
	require.Equal(t, owner.PubKey().SerializeCompressed(), decodedSigner)
}
