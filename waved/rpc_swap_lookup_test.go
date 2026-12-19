package waved

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/internal/expiryfixture"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/vhtlcrecovery"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestGetIndexedVTXOByPkScriptTaprootAssetRoot verifies that
// GetIndexedVTXOByPkScript validates an optional taproot_asset_root against the
// supplied policy_template, checks the composed P2TR script, and forwards the
// root in TLV 14 of the signed policy scope proof for both immediate and
// bounded-wait queries.
func TestGetIndexedVTXOByPkScriptTaprootAssetRoot(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	job, _, composedScript, uncomposedScript :=
		newTestAssetVHTLCRecoveryJob(t, "claim")
	policy, err := recoveryPolicy(job)
	require.NoError(t, err)
	policyBytes, err := policy.Template.Encode()
	require.NoError(t, err)

	assetRoot := *job.TaprootAssetRoot
	senderPub, err := btcec.ParsePubKey(job.SenderPubkey)
	require.NoError(t, err)

	indexed, _ := expiryfixture.Round(t, 1_000, composedScript, 50, 100, 1)
	indexed.Status = arkrpc.VTXOStatus_VTXO_STATUS_LIVE
	expectedTxid, err := chainhash.NewHash(indexed.GetOutpoint().GetTxid())
	require.NoError(t, err)
	expectedOutpoint := wire.OutPoint{
		Hash:  *expectedTxid,
		Index: indexed.GetOutpoint().GetVout(),
	}.String()

	rpcSrv, stub := newRecoveryScanServer(t, composedScript, indexed)
	ready := make(chan struct{})
	close(ready)
	rpcSrv.server.walletServicesReady = ready
	rpcSrv.server.clientKeyDesc = keychain.KeyDescriptor{
		PubKey: senderPub,
	}

	otherRoot := chainhash.HashH([]byte("different-asset-root"))
	invalidCases := []struct {
		name string
		req  *waverpc.GetIndexedVTXOByPkScriptRequest
	}{
		{
			name: "missing policy_template",
			req: &waverpc.GetIndexedVTXOByPkScriptRequest{
				PkScript:         composedScript,
				TaprootAssetRoot: assetRoot[:],
			},
		},
		{
			name: "short taproot_asset_root",
			req: &waverpc.GetIndexedVTXOByPkScriptRequest{
				PkScript:       composedScript,
				PolicyTemplate: policyBytes,
				TaprootAssetRoot: bytes.Repeat(
					[]byte{0x01}, 31,
				),
			},
		},
		{
			name: "long taproot_asset_root",
			req: &waverpc.GetIndexedVTXOByPkScriptRequest{
				PkScript:       composedScript,
				PolicyTemplate: policyBytes,
				TaprootAssetRoot: bytes.Repeat(
					[]byte{0x01}, 33,
				),
			},
		},
		{
			name: "zero taproot_asset_root",
			req: &waverpc.GetIndexedVTXOByPkScriptRequest{
				PkScript:       composedScript,
				PolicyTemplate: policyBytes,
				TaprootAssetRoot: make(
					[]byte, chainhash.HashSize,
				),
			},
		},
		{
			name: "uncomposed pk_script",
			req: &waverpc.GetIndexedVTXOByPkScriptRequest{
				PkScript:         uncomposedScript,
				PolicyTemplate:   policyBytes,
				TaprootAssetRoot: assetRoot[:],
			},
		},
		{
			name: "mismatched asset root",
			req: &waverpc.GetIndexedVTXOByPkScriptRequest{
				PkScript:         composedScript,
				PolicyTemplate:   policyBytes,
				TaprootAssetRoot: otherRoot[:],
			},
		},
		{
			name: "composed script without asset root",
			req: &waverpc.GetIndexedVTXOByPkScriptRequest{
				PkScript:       composedScript,
				PolicyTemplate: policyBytes,
			},
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := rpcSrv.GetIndexedVTXOByPkScript(ctx, tc.req)
			require.Equal(
				t, codes.InvalidArgument, status.Code(err),
			)
		})
	}

	const proofTLVTypeTaprootAssetRoot tlv.Type = 14
	assertScopeProof := func(waitMS uint32) {
		resp, err := rpcSrv.GetIndexedVTXOByPkScript(
			ctx, &waverpc.GetIndexedVTXOByPkScriptRequest{
				PkScript:         composedScript,
				PolicyTemplate:   policyBytes,
				TaprootAssetRoot: assetRoot[:],
				WaitForMatchMs:   waitMS,
				StatusFilter: []waverpc.VTXOStatus{
					waverpc.VTXOStatus_VTXO_STATUS_LIVE,
				},
			},
		)
		require.NoError(t, err)
		require.True(t, resp.GetPolicyAuthorized())
		require.NotNil(t, resp.GetVtxo())
		require.Equal(t, expectedOutpoint, resp.GetVtxo().GetOutpoint())

		stub.mu.Lock()
		last, ok := stub.lastReq.(*arkrpc.ListVTXOsByScriptsRequest)
		stub.mu.Unlock()
		require.True(t, ok)
		require.Len(t, last.GetScripts(), 1)
		require.Equal(t, composedScript, last.GetScripts()[0].PkScript)

		proofMsg := last.GetScripts()[0].GetTaprootSchnorr().
			GetMessage()
		var decodedRoot [32]byte
		stream, err := tlv.NewStream(
			tlv.MakePrimitiveRecord(
				proofTLVTypeTaprootAssetRoot, &decodedRoot,
			),
		)
		require.NoError(t, err)
		require.NoError(t, stream.DecodeP2P(bytes.NewReader(proofMsg)))
		require.Equal(t, [32]byte(assetRoot), decodedRoot)
	}

	assertScopeProof(0)
	assertScopeProof(1_500)
}

// scriptLookupFallbackSigner mimics the daemon's owned-receive-script signer
// with an identity fallback: it records every lookup script and uses ownerKey
// only when the lookup script equals ownedScript, falling back to fallbackKey
// otherwise.
type scriptLookupFallbackSigner struct {
	ownedScript    []byte
	ownerKey       *btcec.PrivateKey
	fallbackKey    *btcec.PrivateKey
	seenPubScripts [][]byte
	seenSigScripts [][]byte
}

func (s *scriptLookupFallbackSigner) keyFor(pkScript []byte) *btcec.PrivateKey {
	if bytes.Equal(pkScript, s.ownedScript) {
		return s.ownerKey
	}

	return s.fallbackKey
}

func (s *scriptLookupFallbackSigner) ProofPubKey(pkScript []byte) (
	*btcec.PublicKey, error) {

	s.seenPubScripts = append(s.seenPubScripts, bytes.Clone(pkScript))

	return s.keyFor(pkScript).PubKey(), nil
}

func (s *scriptLookupFallbackSigner) SignSchnorr(pkScript []byte,
	hash [32]byte) ([]byte, error) {

	s.seenSigScripts = append(s.seenSigScripts, bytes.Clone(pkScript))
	sig, err := schnorr.Sign(s.keyFor(pkScript), hash[:])
	if err != nil {
		return nil, err
	}

	return sig.Serialize(), nil
}

// TestGetIndexedVTXOByPkScriptStandardAssetSignerScript verifies that querying
// a composed Taproot Asset output for a standard receive policy whose owner
// differs from the daemon identity passes the uncomposed policy script to the
// signer (avoiding fallback to the identity key) while keeping the composed
// PkScript on the wire RPC and inside the signed proof message.
func TestGetIndexedVTXOByPkScriptStandardAssetSignerScript(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	identityKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	ownerKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	template, err := arkscript.StandardVTXOTemplate(
		ownerKey.PubKey(), operatorKey.PubKey(), 144,
	)
	require.NoError(t, err)
	compiled, err := template.Compile()
	require.NoError(t, err)
	uncomposedScript, err := template.PkScript()
	require.NoError(t, err)

	assetRoot := chainhash.HashH([]byte("std-receive-asset-root"))
	composed, err := arkscript.ComposeWithSiblingRoot(compiled, assetRoot)
	require.NoError(t, err)
	composedScript, err := composed.PkScript()
	require.NoError(t, err)
	require.NotEqual(t, uncomposedScript, composedScript)

	policyBytes, err := template.Encode()
	require.NoError(t, err)

	indexed, _ := expiryfixture.Round(t, 1_000, composedScript, 50, 100, 1)
	indexed.Status = arkrpc.VTXOStatus_VTXO_STATUS_LIVE

	rpcSrv, stub := newRecoveryScanServer(t, composedScript, indexed)
	ready := make(chan struct{})
	close(ready)
	rpcSrv.server.walletServicesReady = ready
	rpcSrv.server.clientKeyDesc = keychain.KeyDescriptor{
		PubKey: identityKey.PubKey(),
	}

	signer := &scriptLookupFallbackSigner{
		ownedScript: uncomposedScript,
		ownerKey:    ownerKey,
		fallbackKey: identityKey,
	}
	rpcSrv.server.indexer = rpcSrv.server.indexer.WithSigner(signer)

	const (
		proofTLVTypePkScript         tlv.Type = 5
		proofTLVTypeOwnerPubKey      tlv.Type = 10
		proofTLVTypeTaprootAssetRoot tlv.Type = 14
	)

	for _, waitMS := range []uint32{0, 1_500} {
		signer.seenPubScripts = nil
		signer.seenSigScripts = nil

		resp, err := rpcSrv.GetIndexedVTXOByPkScript(
			ctx, &waverpc.GetIndexedVTXOByPkScriptRequest{
				PkScript:         composedScript,
				PolicyTemplate:   policyBytes,
				TaprootAssetRoot: assetRoot[:],
				WaitForMatchMs:   waitMS,
				StatusFilter: []waverpc.VTXOStatus{
					waverpc.VTXOStatus_VTXO_STATUS_LIVE,
				},
			},
		)
		require.NoError(t, err)
		require.True(t, resp.GetPolicyAuthorized())
		require.NotNil(t, resp.GetVtxo())

		require.Equal(
			t, [][]byte{uncomposedScript}, signer.seenPubScripts,
		)
		require.Equal(
			t, [][]byte{uncomposedScript}, signer.seenSigScripts,
		)

		stub.mu.Lock()
		last, ok := stub.lastReq.(*arkrpc.ListVTXOsByScriptsRequest)
		stub.mu.Unlock()
		require.True(t, ok)
		require.Len(t, last.GetScripts(), 1)
		require.Equal(t, composedScript, last.GetScripts()[0].PkScript)

		proof := last.GetScripts()[0].GetTaprootSchnorr()
		require.NotNil(t, proof)

		var (
			decodedPkScript []byte
			decodedOwner    []byte
			decodedRoot     [32]byte
		)
		stream, err := tlv.NewStream(
			tlv.MakePrimitiveRecord(
				proofTLVTypePkScript, &decodedPkScript,
			),
			tlv.MakePrimitiveRecord(
				proofTLVTypeOwnerPubKey, &decodedOwner,
			),
			tlv.MakePrimitiveRecord(
				proofTLVTypeTaprootAssetRoot, &decodedRoot,
			),
		)
		require.NoError(t, err)
		require.NoError(
			t,
			stream.DecodeP2P(
				bytes.NewReader(
					proof.GetMessage(),
				),
			),
		)
		require.Equal(t, composedScript, decodedPkScript)
		require.Equal(
			t, ownerKey.PubKey().SerializeCompressed(),
			decodedOwner,
		)
		require.Equal(t, [32]byte(assetRoot), decodedRoot)

		sig, err := schnorr.ParseSignature(proof.GetSig64())
		require.NoError(t, err)
		digest := chainhash.TaggedHash(
			[]byte("wavelength/indexer/v1"), proof.GetMessage(),
		)
		require.True(t, sig.Verify(digest[:], ownerKey.PubKey()))
	}
}

// TestGetIndexedVTXOByPkScriptVerifyAssetPackage verifies that
// GetIndexedVTXOByPkScript validates verify_asset_ref/verify_asset_amount,
// fails closed when no asset verifier is configured or the transfer container
// is missing/rejected, and returns the verified sealed Ark package on success.
func TestGetIndexedVTXOByPkScriptVerifyAssetPackage(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	job, indexed, wantSealed, _ := indexedAssetRecoveryFixture(t)
	policy, err := recoveryPolicy(job)
	require.NoError(t, err)
	policyBytes, err := policy.Template.Encode()
	require.NoError(t, err)

	assetRoot := *job.TaprootAssetRoot
	assetRef := job.TaprootAssetRef
	composedScript := indexed.GetPkScript()
	senderPub, err := btcec.ParsePubKey(job.SenderPubkey)
	require.NoError(t, err)

	rpcSrv, _ := newRecoveryScanServer(t, composedScript, indexed)
	ready := make(chan struct{})
	close(ready)
	rpcSrv.server.walletServicesReady = ready
	rpcSrv.server.clientKeyDesc = keychain.KeyDescriptor{
		PubKey: senderPub,
	}

	// Parameter validation failures.
	_, err = rpcSrv.GetIndexedVTXOByPkScript(
		ctx, &waverpc.GetIndexedVTXOByPkScriptRequest{
			PkScript:         composedScript,
			PolicyTemplate:   policyBytes,
			TaprootAssetRoot: assetRoot[:],
			VerifyAssetRef:   assetRef,
		},
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = rpcSrv.GetIndexedVTXOByPkScript(
		ctx, &waverpc.GetIndexedVTXOByPkScriptRequest{
			PkScript:          composedScript,
			PolicyTemplate:    policyBytes,
			TaprootAssetRoot:  assetRoot[:],
			VerifyAssetAmount: job.TaprootAssetAmount,
		},
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Missing asset verifier fails upfront with FailedPrecondition.
	validReq := &waverpc.GetIndexedVTXOByPkScriptRequest{
		PkScript:          composedScript,
		PolicyTemplate:    policyBytes,
		TaprootAssetRoot:  assetRoot[:],
		VerifyAssetRef:    assetRef,
		VerifyAssetAmount: job.TaprootAssetAmount,
		StatusFilter: []waverpc.VTXOStatus{
			waverpc.VTXOStatus_VTXO_STATUS_LIVE,
		},
	}
	_, err = rpcSrv.GetIndexedVTXOByPkScript(ctx, validReq)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// Wired verifier succeeds and returns sealed package + verified bit.
	var captured oor.IncomingAssetVerification
	rpcSrv.server.incomingAssetVerifierOverride = func(_ context.Context,
		req oor.IncomingAssetVerification) error {

		captured = req

		return nil
	}
	resp, err := rpcSrv.GetIndexedVTXOByPkScript(ctx, validReq)
	require.NoError(t, err)
	require.True(t, resp.GetPolicyAuthorized())
	require.True(t, resp.GetAssetPackageVerified())
	require.Equal(t, wantSealed, resp.GetTaprootAssetSealedPackage())
	require.NotNil(t, captured.Recipient.Asset)
	require.Equal(t, assetRef, captured.Recipient.Asset.Ref)
	require.EqualValues(
		t, job.TaprootAssetAmount, captured.Recipient.Asset.Amount,
	)
	require.Equal(t, assetRoot, captured.Recipient.Asset.Root)

	// Verifier rejection fails closed with DataLoss.
	rpcSrv.server.incomingAssetVerifierOverride = func(context.Context,
		oor.IncomingAssetVerification) error {

		return errors.New("proof mismatch")
	}
	_, err = rpcSrv.GetIndexedVTXOByPkScript(ctx, validReq)
	require.Equal(t, codes.DataLoss, status.Code(err))

	// Missing TaprootAssetTransfer fails closed with DataLoss.
	for _, pkg := range indexed.AncestryPackages {
		pkg.TaprootAssetTransfer = nil
	}
	rpcSrv.server.incomingAssetVerifierOverride = func(context.Context,
		oor.IncomingAssetVerification) error {

		return nil
	}
	_, err = rpcSrv.GetIndexedVTXOByPkScript(ctx, validReq)
	require.Equal(t, codes.DataLoss, status.Code(err))
}

// TestGetIndexedOORSessionByTxidPolicyAndAssetRoot verifies that
// GetIndexedOORSessionByTxid validates policy_template + taproot_asset_root
// and commits TLV 14 in the signed indexer proof.
func TestGetIndexedOORSessionByTxidPolicyAndAssetRoot(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	job, _, composedScript, uncomposedScript :=
		newTestAssetVHTLCRecoveryJob(
			t, vhtlcrecovery.ActionRefundWithoutReceiver,
		)
	policy, err := recoveryPolicy(job)
	require.NoError(t, err)
	policyBytes, err := policy.Template.Encode()
	require.NoError(t, err)

	assetRoot := *job.TaprootAssetRoot
	senderPub, err := btcec.ParsePubKey(job.SenderPubkey)
	require.NoError(t, err)

	rpcSrv, stub := newRecoveryScanServer(t, composedScript, nil)
	ready := make(chan struct{})
	close(ready)
	rpcSrv.server.walletServicesReady = ready
	rpcSrv.server.clientKeyDesc = keychain.KeyDescriptor{
		PubKey: senderPub,
	}

	sessionTxid := chainhash.HashH([]byte("asset-vhtlc-claim-session"))

	// taproot_asset_root without policy_template is rejected.
	_, err = rpcSrv.GetIndexedOORSessionByTxid(
		ctx, &waverpc.GetIndexedOORSessionByTxidRequest{
			PkScript:         composedScript,
			SessionTxid:      sessionTxid[:],
			TaprootAssetRoot: assetRoot[:],
		},
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Uncomposed pk_script with asset root is rejected.
	_, err = rpcSrv.GetIndexedOORSessionByTxid(
		ctx, &waverpc.GetIndexedOORSessionByTxidRequest{
			PkScript:         uncomposedScript,
			SessionTxid:      sessionTxid[:],
			PolicyTemplate:   policyBytes,
			TaprootAssetRoot: assetRoot[:],
		},
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Valid composed vHTLC lookup signs TLV 14 into the session scope.
	_, err = rpcSrv.GetIndexedOORSessionByTxid(
		ctx, &waverpc.GetIndexedOORSessionByTxidRequest{
			PkScript:         composedScript,
			SessionTxid:      sessionTxid[:],
			PolicyTemplate:   policyBytes,
			TaprootAssetRoot: assetRoot[:],
		},
	)
	require.NoError(t, err)

	stub.mu.Lock()
	last, ok := stub.lastReq.(*arkrpc.GetOORSessionByTxidRequest)
	stub.mu.Unlock()
	require.True(t, ok)
	require.Equal(t, composedScript, last.GetScript().GetPkScript())

	const proofTLVTypeTaprootAssetRoot tlv.Type = 14
	var decodedRoot [32]byte
	stream, err := tlv.NewStream(
		tlv.MakePrimitiveRecord(
			proofTLVTypeTaprootAssetRoot, &decodedRoot,
		),
	)
	require.NoError(t, err)
	require.NoError(
		t,
		stream.DecodeP2P(
			bytes.NewReader(
				last.GetScript().GetTaprootSchnorr().
					GetMessage(),
			),
		),
	)
	require.Equal(t, [32]byte(assetRoot), decodedRoot)
}
