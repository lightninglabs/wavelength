package tapassets

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// newTestVHTLCPolicy constructs a 6-leaf VHTLCPolicy with distinct keys,
// preimage, refund CLTV locktime, and CSV delays for tapassets tests.
func newTestVHTLCPolicy(t *testing.T) (*arkscript.VHTLCPolicy,
	*btcec.PrivateKey, *btcec.PrivateKey, *btcec.PrivateKey,
	lntypes.Preimage) {

	t.Helper()

	senderPriv, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{0x11}, 32))
	receiverPriv, _ := btcec.PrivKeyFromBytes(
		bytes.Repeat(
			[]byte{0x22}, 32,
		),
	)
	operatorPriv, _ := btcec.PrivKeyFromBytes(
		bytes.Repeat(
			[]byte{0x33}, 32,
		),
	)
	preimage := lntypes.Preimage(sha256.Sum256([]byte("tapassets-vhtlc")))

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:                               senderPriv.PubKey(),
		Receiver:                             receiverPriv.PubKey(),
		Server:                               operatorPriv.PubKey(),
		PreimageHash:                         preimage.Hash(),
		RefundLocktime:                       500_000,
		UnilateralClaimDelay:                 10,
		UnilateralRefundDelay:                20,
		UnilateralRefundWithoutReceiverDelay: 30,
	})
	require.NoError(t, err)

	return policy, senderPriv, receiverPriv, operatorPriv, preimage
}

// TestOORTransferVHTLCAndCustomSpend verifies that buildOORTransfer can fund a
// 6-leaf VHTLCPolicy output (via SerializedSibling), rejects an unbound
// CustomSpend, and propagates bound CustomSpend CLTV/CSV constraints onto both
// the checkpoint and Ark transactions before asset commitment.
func TestOORTransferVHTLCAndCustomSpend(t *testing.T) {
	t.Parallel()

	f := newOORFixture(t)
	vhtlc, _, _, _, preimage := newTestVHTLCPolicy(t)
	vhtlcTemplate, err := vhtlc.Template.Encode()
	require.NoError(t, err)

	// Step 1: Fund a 6-leaf VHTLCPolicy asset output via buildOORTransfer.
	req := f.request(t)
	req.AssetOutputs[0].PolicyTemplate = vhtlcTemplate

	driver := &fakeOORDriver{}
	funded, err := buildOORTransfer(t.Context(), driver, req)
	require.NoError(t, err)
	require.Len(t, funded.Recipients, 4)

	var vhtlcOut *oortx.RecipientOutput
	for i := range funded.Recipients {
		if bytes.Equal(
			funded.Recipients[i].VTXOPolicyTemplate, vhtlcTemplate,
		) {

			vhtlcOut = &funded.Recipients[i]
		}
	}
	require.NotNil(t, vhtlcOut)
	require.NotNil(t, vhtlcOut.Asset)

	composedVHTLC, err := vhtlc.ComposeWithSiblingRoot(
		vhtlcOut.Asset.Root,
	)
	require.NoError(t, err)
	expectedPkScript, err := composedVHTLC.PkScript()
	require.NoError(t, err)
	require.Equal(t, expectedPkScript, vhtlcOut.PkScript)

	// Negative check: unbound CustomSpend (mismatching SpentVTXO.PkScript)
	// must be rejected before asset commitment.
	refundSpend, err := composedVHTLC.RefundWithoutReceiverPath()
	require.NoError(t, err)
	unboundReq := f.request(t)
	unboundReq.Inputs[0].CustomSpend = refundSpend
	_, err = buildOORTransfer(t.Context(), &fakeOORDriver{}, unboundReq)
	require.ErrorContains(t, err, "does not bind to spent VTXO pkScript")

	// Step 2: Spend a composed vHTLC input via CLTV
	// RefundWithoutReceiverPath and verify LockTime + non-final Sequence on
	// both checkpoint and Ark txs.
	require.Equal(t, uint32(500_000), refundSpend.RequiredLockTime)
	require.Equal(
		t, wire.MaxTxInSequenceNum-1, refundSpend.RequiredSequence,
	)

	spendReq := f.request(t)
	spendReq.Digest = tapsdk.Hash(
		sha256.Sum256(
			[]byte("vhtlc-refund-oor"),
		),
	)
	spendReq.Inputs[0].Checkpoint.SpentVTXO.Output = wire.NewTxOut(
		spendReq.Inputs[0].Checkpoint.SpentVTXO.Output.Value,
		expectedPkScript,
	)
	spendReq.Inputs[0].CustomSpend = refundSpend

	refundDriver := &fakeOORDriver{}
	refundTransfer, err := buildOORTransfer(
		t.Context(), refundDriver, spendReq,
	)
	require.NoError(t, err)
	require.Len(t, refundTransfer.Checkpoints, 1)

	cpTx := refundTransfer.Checkpoints[0].PSBT.UnsignedTx
	require.Equal(t, uint32(500_000), cpTx.LockTime)
	require.Equal(t, wire.MaxTxInSequenceNum-1, cpTx.TxIn[0].Sequence)

	arkTx := refundTransfer.Ark.UnsignedTx
	require.Equal(t, uint32(500_000), arkTx.LockTime)
	cpTxID := cpTx.TxHash()
	var matchedCPInput bool
	for _, txIn := range arkTx.TxIn {
		if txIn.PreviousOutPoint.Hash == cpTxID {
			require.Equal(
				t, wire.MaxTxInSequenceNum-1, txIn.Sequence,
			)
			matchedCPInput = true
		} else {
			require.Equal(
				t, wire.MaxTxInSequenceNum, txIn.Sequence,
			)
		}
	}
	require.True(t, matchedCPInput)

	// Step 3: ClaimPath (hashlock, no CLTV/CSV) preserves default LockTime
	// and final Sequence.
	claimSpend, err := composedVHTLC.ClaimPath(preimage)
	require.NoError(t, err)
	claimReq := f.request(t)
	claimReq.Digest = tapsdk.Hash(sha256.Sum256([]byte("vhtlc-claim-oor")))
	claimReq.Inputs[0].Checkpoint.SpentVTXO.Output = wire.NewTxOut(
		claimReq.Inputs[0].Checkpoint.SpentVTXO.Output.Value,
		expectedPkScript,
	)
	claimReq.Inputs[0].CustomSpend = claimSpend

	claimTransfer, err := buildOORTransfer(
		t.Context(), &fakeOORDriver{}, claimReq,
	)
	require.NoError(t, err)
	require.Zero(t, claimTransfer.Checkpoints[0].PSBT.UnsignedTx.LockTime)
	require.Equal(
		t, wire.MaxTxInSequenceNum,
		claimTransfer.Checkpoints[0].PSBT.UnsignedTx.TxIn[0].Sequence,
	)
	require.Zero(t, claimTransfer.Ark.UnsignedTx.LockTime)

	// Step 4: applyOORArkTxContext rejects mixed height and timestamp
	// locktimes in one Ark transaction.
	h1 := chainhash.Hash{0x01}
	h2 := chainhash.Hash{0x02}
	mixedTx := wire.NewMsgTx(3)
	mixedTx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: h1}, nil, nil))
	mixedTx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: h2}, nil, nil))
	err = applyOORArkTxContext(mixedTx, map[chainhash.Hash]oorTxContext{
		h1: {
			lockTime: 500_000,
			sequence: wire.MaxTxInSequenceNum - 1,
		},
		h2: {
			lockTime: txscript.LockTimeThreshold + 100,
			sequence: wire.MaxTxInSequenceNum - 1,
		},
	})
	require.ErrorContains(t, err, "mix block-height and timestamp")
}

// TestClaimRequestDigestBackwardsCompatible verifies that standard claims with
// zero RequiredLockTime and empty Conditions produce the exact legacy v1
// digest, while custom locktimes or witness conditions bind distinctly.
func TestClaimRequestDigestBackwardsCompatible(t *testing.T) {
	t.Parallel()

	_, _, req := newClaimTest(t)
	req.DestinationAddress = ""
	require.Zero(t, req.ExitSpend.RequiredLockTime)
	require.Empty(t, req.ExitSpend.Conditions)

	// Recompute the exact pre-vHTLC v1 digest independently.
	h := sha256.New()
	h.Write([]byte("wavelength/asset-claim-request/v1"))
	writeBytes := func(data []byte) {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(data)))
		h.Write(size[:])
		h.Write(data)
	}
	writeUint := func(value uint64) {
		var encoded [8]byte
		binary.BigEndian.PutUint64(encoded[:], value)
		h.Write(encoded[:])
	}
	h.Write(req.Outpoint.Hash[:])
	writeUint(uint64(req.Outpoint.Index))
	writeUint(uint64(req.Output.Value))
	writeBytes(req.Output.PkScript)
	writeBytes(req.ExitSpend.WitnessScript)
	writeBytes(req.ExitSpend.ControlBlock)
	writeUint(uint64(req.ExitSpend.RequiredSequence))
	writeBytes(req.OwnerKey.PubKey.SerializeCompressed())
	writeBytes([]byte(req.AssetRef))
	writeUint(uint64(len(req.Inputs)))
	for _, in := range req.Inputs {
		writeUint(in.Amount)
		writeUint(uint64(len(in.OPTrueWitness)))
		for _, item := range in.OPTrueWitness {
			writeBytes(item)
		}
	}
	var legacy tapsdk.Hash
	copy(legacy[:], h.Sum(nil))

	require.Equal(t, legacy, claimRequestDigest(req))
}

// TestClaimComposedVHTLC verifies that Claimer propagates RequiredLockTime,
// RequiredSequence, and preimage Conditions onto unilateral vHTLC asset claims,
// validates the finalized witness under txscript.NewEngine (rejecting wrong
// signers before journaling/publishing), and binds LockTime and Conditions
// into claimRequestDigest.
func TestClaimComposedVHTLC(t *testing.T) {
	t.Parallel()

	vhtlc, senderPriv, receiverPriv, _, preimage := newTestVHTLCPolicy(t)
	assetRoot := chainhash.HashH([]byte("vhtlc-claim-root"))
	composed, err := vhtlc.ComposeWithSiblingRoot(assetRoot)
	require.NoError(t, err)
	pkScript, err := composed.PkScript()
	require.NoError(t, err)

	t.Run("unilateral claim with preimage passes script engine", func(
		t *testing.T) {

		t.Parallel()

		claimSpend, err := composed.UnilateralClaimPath(preimage)
		require.NoError(t, err)

		driver := &fakeClaimDriver{}
		claimer := &Claimer{
			driver: driver,
			store:  newMemoryStore(),
			signer: fakeClaimSigner{
				priv: receiverPriv,
			},
		}
		req := &ClaimRequest{
			RequestID: "vhtlc-claim-1",
			Outpoint: wire.OutPoint{
				Hash: chainhash.Hash{
					0x41,
				},
			},
			Output:    wire.NewTxOut(1_000, pkScript),
			ExitSpend: claimSpend,
			OwnerKey: keychain.KeyDescriptor{
				PubKey: receiverPriv.PubKey(),
			},
			AssetRef:           tapsdk.AssetRef("asset-vhtlc"),
			DestinationAddress: "taprt1qvhtlcclaimdestv2",
			Inputs: []ClaimInput{{
				Amount:    400,
				ProofFile: []byte("proof"),
				OPTrueWitness: [][]byte{
					{
						txscript.OP_TRUE,
					},
				},
			}},
		}

		res, err := claimer.Claim(t.Context(), req)
		require.NoError(t, err)
		require.Zero(t, res.Tx.LockTime)
		require.Equal(
			t, claimSpend.RequiredSequence, res.Tx.TxIn[0].Sequence,
		)
		// Witness stack: [sig, preimage, witnessScript, controlBlock].
		require.Len(t, res.Tx.TxIn[0].Witness, 4)
		require.Equal(t, preimage[:], res.Tx.TxIn[0].Witness[1])
		require.Equal(
			t, claimSpend.WitnessScript, res.Tx.TxIn[0].Witness[2],
		)
		require.Equal(
			t, claimSpend.ControlBlock, res.Tx.TxIn[0].Witness[3],
		)

		// Wrong signer key must be rejected by script-engine
		// verification before journaling or publishing.
		badDriver := &fakeClaimDriver{}
		badStore := newMemoryStore()
		badClaimer := &Claimer{
			driver: badDriver,
			store:  badStore,
			signer: fakeClaimSigner{
				priv: senderPriv,
			},
		}
		_, err = badClaimer.Claim(t.Context(), req)
		require.ErrorContains(t, err, "verify claim witness")
		require.Zero(t, badDriver.publishes)

		// Different preimage condition produces a distinct digest.
		otherSpend := *claimSpend
		otherPreimage := sha256.Sum256([]byte("other-preimage"))
		otherSpend.Conditions = [][]byte{otherPreimage[:]}
		otherReq := *req
		otherReq.ExitSpend = &otherSpend
		require.NotEqual(
			t, claimRequestDigest(req),
			claimRequestDigest(&otherReq),
		)
	})

	t.Run("unilateral refund without receiver propagates CLTV and CSV",
		func(t *testing.T) {
			t.Parallel()

			refundSpend, err := composed.
				UnilateralRefundWithoutReceiverPath()
			require.NoError(t, err)
			require.Equal(
				t, uint32(500_000),
				refundSpend.RequiredLockTime,
			)
			require.Equal(
				t, uint32(30), refundSpend.RequiredSequence,
			)

			driver := &fakeClaimDriver{}
			claimer := &Claimer{
				driver: driver,
				store:  newMemoryStore(),
				signer: fakeClaimSigner{
					priv: senderPriv,
				},
			}
			req := &ClaimRequest{
				RequestID: "vhtlc-refund-1",
				Outpoint: wire.OutPoint{
					Hash: chainhash.Hash{
						0x42,
					},
				},
				Output:    wire.NewTxOut(1_000, pkScript),
				ExitSpend: refundSpend,
				OwnerKey: keychain.KeyDescriptor{
					PubKey: senderPriv.PubKey(),
				},
				AssetRef: tapsdk.AssetRef(
					"asset-vhtlc",
				),
				DestinationAddress: "taprt1qvhtlcrefunddestv2",
				Inputs: []ClaimInput{{
					Amount:    400,
					ProofFile: []byte("proof"),
					OPTrueWitness: [][]byte{
						{
							txscript.OP_TRUE,
						},
					},
				}},
			}

			res, err := claimer.Claim(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, uint32(500_000), res.Tx.LockTime)
			require.Equal(t, uint32(30), res.Tx.TxIn[0].Sequence)
			require.Len(t, res.Tx.TxIn[0].Witness, 3)

			// Different RequiredLockTime produces a distinct
			// digest.
			otherSpend := *refundSpend
			otherSpend.RequiredLockTime = 500_001
			otherReq := *req
			otherReq.ExitSpend = &otherSpend
			require.NotEqual(
				t, claimRequestDigest(req),
				claimRequestDigest(&otherReq),
			)
		},
	)
}
