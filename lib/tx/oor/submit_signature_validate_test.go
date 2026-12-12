package oor

import (
	"bytes"
	"crypto/sha256"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/stretchr/testify/require"
)

// TestValidateSubmitPackageSignedHappyPath asserts a signed submit package
// with valid tapscript data passes full validation.
func TestValidateSubmitPackageSignedHappyPath(t *testing.T) {
	t.Parallel()

	operatorKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	policy := arkscript.CheckpointPolicy{
		OperatorKey: operatorKey.PubKey(),
		CSVDelay:    10,
	}

	ownerLeafScript := []byte{txscript.OP_TRUE}
	checkpointRes, err := BuildCheckpointPSBT(policy, CheckpointInput{
		SpentVTXO: SpentVTXORef{
			Outpoint: wire.OutPoint{
				Hash:  [32]byte{1},
				Index: 0,
			},
			Output: &wire.TxOut{
				Value:    5000,
				PkScript: randomP2TRScript(t),
			},
		},
		OwnerLeafScript: ownerLeafScript,
	})
	require.NoError(t, err)

	arkPSBT, err := BuildArkPSBT([]CheckpointOutput{{
		Txid:           checkpointRes.PSBT.UnsignedTx.TxHash(),
		Output:         checkpointRes.PSBT.UnsignedTx.TxOut[0],
		TapTreeEncoded: checkpointRes.TapTreeEncoded,
	}}, []RecipientOutput{{
		PkScript: randomP2TRScript(t),
		Value:    btcutil.Amount(5000),
	}})
	require.NoError(t, err)

	leaf, err := BuildTaprootTapLeafScript(
		checkpointRes.TapTreeEncoded, ownerLeafScript,
	)
	require.NoError(t, err)
	arkPSBT.Inputs[0].TaprootLeafScript =
		[]*psbt.TaprootTapLeafScript{leaf}

	_, err = ValidateSubmitPackageSigned(
		arkPSBT, []*psbt.Packet{checkpointRes.PSBT},
	)
	require.NoError(t, err)
}

// TestValidateSubmitPackageSignedRejectsBadControlBlock asserts a tampered
// control block fails full validation.
func TestValidateSubmitPackageSignedRejectsBadControlBlock(t *testing.T) {
	t.Parallel()

	operatorKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	policy := arkscript.CheckpointPolicy{
		OperatorKey: operatorKey.PubKey(),
		CSVDelay:    10,
	}

	ownerLeafScript := []byte{txscript.OP_TRUE}
	checkpointRes, err := BuildCheckpointPSBT(policy, CheckpointInput{
		SpentVTXO: SpentVTXORef{
			Outpoint: wire.OutPoint{
				Hash:  [32]byte{2},
				Index: 0,
			},
			Output: &wire.TxOut{
				Value:    5000,
				PkScript: randomP2TRScript(t),
			},
		},
		OwnerLeafScript: ownerLeafScript,
	})
	require.NoError(t, err)

	arkPSBT, err := BuildArkPSBT([]CheckpointOutput{{
		Txid:           checkpointRes.PSBT.UnsignedTx.TxHash(),
		Output:         checkpointRes.PSBT.UnsignedTx.TxOut[0],
		TapTreeEncoded: checkpointRes.TapTreeEncoded,
	}}, []RecipientOutput{{
		PkScript: randomP2TRScript(t),
		Value:    btcutil.Amount(5000),
	}})
	require.NoError(t, err)

	leaf, err := BuildTaprootTapLeafScript(
		checkpointRes.TapTreeEncoded, ownerLeafScript,
	)
	require.NoError(t, err)
	leaf.ControlBlock[0] ^= 0x01
	arkPSBT.Inputs[0].TaprootLeafScript =
		[]*psbt.TaprootTapLeafScript{leaf}

	_, err = ValidateSubmitPackageSigned(
		arkPSBT, []*psbt.Packet{checkpointRes.PSBT},
	)
	require.Error(t, err)
}

// TestValidateFinalizePackageSignedWithFinalWitness asserts finalize signed
// validation accepts checkpoint inputs when FinalScriptWitness is present and
// spendable.
func TestValidateFinalizePackageSignedWithFinalWitness(t *testing.T) {
	t.Parallel()

	operatorKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	policy := arkscript.CheckpointPolicy{
		OperatorKey: operatorKey.PubKey(),
		CSVDelay:    10,
	}

	checkpointRes, err := BuildCheckpointPSBT(policy, CheckpointInput{
		SpentVTXO: SpentVTXORef{
			Outpoint: wire.OutPoint{
				Hash:  [32]byte{3},
				Index: 0,
			},
			Output: &wire.TxOut{
				Value:    5000,
				PkScript: p2WSHTrueScript(),
			},
		},
		OwnerLeafScript: []byte{txscript.OP_TRUE},
	})
	require.NoError(t, err)

	finalWitness, err := encodeFinalWitness(
		wire.TxWitness{[]byte{txscript.OP_TRUE}},
	)
	require.NoError(t, err)
	checkpointRes.PSBT.Inputs[0].FinalScriptWitness = finalWitness
	checkpointRes.PSBT.Inputs[0].Unknowns = nil

	arkPSBT, err := BuildArkPSBT([]CheckpointOutput{{
		Txid:           checkpointRes.PSBT.UnsignedTx.TxHash(),
		Output:         checkpointRes.PSBT.UnsignedTx.TxOut[0],
		TapTreeEncoded: checkpointRes.TapTreeEncoded,
	}}, []RecipientOutput{{
		PkScript: randomP2TRScript(t),
		Value:    btcutil.Amount(5000),
	}})
	require.NoError(t, err)

	err = ValidateFinalizePackageSigned(
		arkPSBT, []*psbt.Packet{checkpointRes.PSBT},
	)
	require.NoError(t, err)
}

// TestValidateSubmitSignedRejectsMissingArkInputLeafScript asserts submit
// signed validation still requires explicit Ark-input tapleaf metadata for a
// script spend.
func TestValidateSubmitSignedRejectsMissingArkInputLeafScript(t *testing.T) {
	t.Parallel()

	operatorKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	policy := arkscript.CheckpointPolicy{
		OperatorKey: operatorKey.PubKey(),
		CSVDelay:    10,
	}

	checkpointRes, err := BuildCheckpointPSBT(policy, CheckpointInput{
		SpentVTXO: SpentVTXORef{
			Outpoint: wire.OutPoint{
				Hash:  [32]byte{5},
				Index: 0,
			},
			Output: &wire.TxOut{
				Value:    5000,
				PkScript: randomP2TRScript(t),
			},
		},
		OwnerLeafScript: []byte{txscript.OP_TRUE},
	})
	require.NoError(t, err)

	arkPSBT, err := BuildArkPSBT([]CheckpointOutput{{
		Txid:           checkpointRes.PSBT.UnsignedTx.TxHash(),
		Output:         checkpointRes.PSBT.UnsignedTx.TxOut[0],
		TapTreeEncoded: checkpointRes.TapTreeEncoded,
	}}, []RecipientOutput{{
		PkScript: randomP2TRScript(t),
		Value:    btcutil.Amount(5000),
	}})
	require.NoError(t, err)

	_, err = ValidateSubmitPackageSigned(
		arkPSBT, []*psbt.Packet{checkpointRes.PSBT},
	)
	require.ErrorContains(
		t, err, "missing taproot signature or leaf script",
	)
}

// TestBuildTaprootWitnessIncludesConditionWitness asserts Ark condition
// witness metadata is inserted between script-spend signatures and the leaf
// script when reconstructing a tapscript witness.
func TestBuildTaprootWitnessIncludesConditionWitness(t *testing.T) {
	t.Parallel()

	receiverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	leafScript, err := (&arkscript.Multisig{
		Keys: []*btcec.PublicKey{
			receiverKey.PubKey(),
			serverKey.PubKey(),
		},
	}).Script()
	require.NoError(t, err)

	controlBlock := bytes.Repeat([]byte{0x01}, 33)
	leafHash := txscript.NewBaseTapLeaf(leafScript).TapHash()
	conditionA := bytes.Repeat([]byte{0x02}, 32)
	conditionB := bytes.Repeat([]byte{0x03}, 16)
	receiverSig := bytes.Repeat([]byte{0x04}, 64)
	serverSig := bytes.Repeat([]byte{0x06}, 64)

	pIn := psbt.PInput{
		TaprootScriptSpendSig: []*psbt.TaprootScriptSpendSig{
			{
				XOnlyPubKey: schnorr.SerializePubKey(
					receiverKey.PubKey(),
				),
				LeafHash:  leafHash[:],
				Signature: receiverSig,
			},
			{
				XOnlyPubKey: schnorr.SerializePubKey(
					serverKey.PubKey(),
				),
				LeafHash:  leafHash[:],
				Signature: serverSig,
			},
		},
		TaprootLeafScript: []*psbt.TaprootTapLeafScript{{
			ControlBlock: controlBlock,
			Script:       leafScript,
			LeafVersion:  txscript.BaseLeafVersion,
		}},
	}

	pkt, err := psbt.NewFromUnsignedTx(wire.NewMsgTx(2))
	require.NoError(t, err)
	pkt.Inputs = []psbt.PInput{pIn}

	err = arkscript.PutConditionWitnessPSBTInput(
		pkt, 0, [][]byte{conditionA, conditionB},
	)
	require.NoError(t, err)

	witness, err := buildTaprootWitness(pkt.Inputs[0])
	require.NoError(t, err)
	require.Len(t, witness, 6)
	require.Equal(t, serverSig, witness[0])
	require.Equal(t, receiverSig, witness[1])
	require.Equal(t, conditionA, witness[2])
	require.Equal(t, conditionB, witness[3])
	require.Equal(t, leafScript, witness[4])
	require.Equal(t, controlBlock, witness[5])
}

// TestOrderTaprootScriptSpendSignaturesSupportsMissingOptionalSignatures
// verifies optional checksig positions are preserved as empty witness items
// and that preceding non-data opcodes do not hide the last pushed pubkey.
func TestOrderTaprootScriptSpendSignaturesSupportsMissingOptionalSignatures(
	t *testing.T) {

	t.Parallel()

	keyA, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	keyB, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	keyC, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	leafScript, err := txscript.NewScriptBuilder().
		AddData(schnorr.SerializePubKey(keyA.PubKey())).
		AddOp(txscript.OP_DUP).
		AddOp(txscript.OP_CHECKSIGVERIFY).
		AddData(schnorr.SerializePubKey(keyB.PubKey())).
		AddOp(txscript.OP_CHECKSIG).
		AddData(schnorr.SerializePubKey(keyC.PubKey())).
		AddOp(txscript.OP_CHECKSIG).
		AddOp(txscript.OP_BOOLOR).
		Script()
	require.NoError(t, err)

	sigA := bytes.Repeat([]byte{0x0a}, 64)
	sigC := bytes.Repeat([]byte{0x0c}, 64)

	ordered, err := orderTaprootScriptSpendSignatures(
		[]*psbt.TaprootScriptSpendSig{
			{
				XOnlyPubKey: schnorr.SerializePubKey(
					keyA.PubKey(),
				),
				Signature: sigA,
			},
			{
				XOnlyPubKey: schnorr.SerializePubKey(
					keyC.PubKey(),
				),
				Signature: sigC,
			},
		},
		leafScript,
	)
	require.NoError(t, err)
	require.Len(t, ordered, 3)
	require.Equal(t, sigC, ordered[0])
	require.Empty(t, ordered[1])
	require.Equal(t, sigA, ordered[2])
}

func p2WSHTrueScript() []byte {
	scriptHash := sha256.Sum256([]byte{txscript.OP_TRUE})

	return append([]byte{txscript.OP_0, 0x20}, scriptHash[:]...)
}

func encodeFinalWitness(wit wire.TxWitness) ([]byte, error) {
	var b bytes.Buffer

	err := wire.WriteVarInt(&b, 0, uint64(len(wit)))
	if err != nil {
		return nil, err
	}

	for i := range wit {
		err = wire.WriteVarBytes(&b, 0, wit[i])
		if err != nil {
			return nil, err
		}
	}

	return b.Bytes(), nil
}

// TestBuildComposedTaprootTapLeafScript verifies that a composed checkpoint
// control block built via ComposeWithSiblingRoot satisfies full tapscript VM
// execution with real 2-of-2 Schnorr signatures across both even and odd
// composed output key parities, and rejects wrong or zero sibling roots.
func TestBuildComposedTaprootTapLeafScript(t *testing.T) {
	t.Parallel()

	ownerKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	policy := arkscript.CheckpointPolicy{
		OperatorKey: operatorKey.PubKey(),
		CSVDelay:    10,
	}

	collabLeaf, err := arkscript.MultiSigCollabTapLeaf(
		ownerKey.PubKey(), operatorKey.PubKey(),
	)
	require.NoError(t, err)

	checkpointRes, err := BuildCheckpointPSBT(policy, CheckpointInput{
		SpentVTXO: SpentVTXORef{
			Outpoint: wire.OutPoint{
				Hash:  [32]byte{0x42},
				Index: 0,
			},
			Output: &wire.TxOut{
				Value:    5_000,
				PkScript: randomP2TRScript(t),
			},
		},
		OwnerLeafScript: collabLeaf.Script,
	})
	require.NoError(t, err)

	tapscript, err := arkscript.CheckpointTapScript(
		policy, collabLeaf.Script,
	)
	require.NoError(t, err)

	policyLeaves := make([]arkscript.PolicyLeaf, len(tapscript.Leaves))
	for i, l := range tapscript.Leaves {
		policyLeaves[i] = arkscript.PolicyLeaf{Leaf: l}
	}
	compiled, err := arkscript.BuildTree(
		policyLeaves, &arkscript.ARKNUMSKey,
	)
	require.NoError(t, err)

	// Exercise sibling roots until both even and odd composed output key
	// parities have been verified under the real Bitcoin script engine.
	var sawEven, sawOdd bool
	for seed := byte(1); (!sawEven || !sawOdd) && seed < 128; seed++ {
		siblingRoot := chainhash.Hash{seed, 0xaa, 0xbb}
		composed, err := arkscript.ComposeWithSiblingRoot(
			compiled, siblingRoot,
		)
		require.NoError(t, err)

		if composed.OutputKey().SerializeCompressed()[0] == 0x02 {
			sawEven = true
		} else {
			sawOdd = true
		}

		composedPkScript, err := txscript.PayToTaprootScript(
			composed.OutputKey(),
		)
		require.NoError(t, err)

		cpTx := checkpointRes.PSBT.UnsignedTx.Copy()
		cpTx.TxOut[0].PkScript = composedPkScript
		cpPSBT, err := psbt.NewFromUnsignedTx(cpTx)
		require.NoError(t, err)
		cpPSBT.Inputs[0].WitnessUtxo =
			checkpointRes.PSBT.Inputs[0].WitnessUtxo
		cpPSBT.Outputs[0].TaprootTapTree = checkpointRes.TapTreeEncoded

		arkPSBT, err := BuildArkPSBT([]CheckpointOutput{{
			Txid:           cpTx.TxHash(),
			Output:         cpTx.TxOut[0],
			TapTreeEncoded: checkpointRes.TapTreeEncoded,
		}}, []RecipientOutput{{
			PkScript: randomP2TRScript(t),
			Value:    btcutil.Amount(5_000),
		}})
		require.NoError(t, err)

		leaf, err := BuildComposedTaprootTapLeafScript(
			checkpointRes.TapTreeEncoded, collabLeaf.Script,
			siblingRoot,
		)
		require.NoError(t, err)
		arkPSBT.Inputs[0].TaprootLeafScript =
			[]*psbt.TaprootTapLeafScript{leaf}

		prevFetcher := txscript.NewCannedPrevOutputFetcher(
			cpTx.TxOut[0].PkScript, cpTx.TxOut[0].Value,
		)
		sigHashes := txscript.NewTxSigHashes(
			arkPSBT.UnsignedTx, prevFetcher,
		)
		tapLeaf := txscript.NewBaseTapLeaf(collabLeaf.Script)
		sigHash, err := txscript.CalcTapscriptSignaturehash(
			sigHashes, txscript.SigHashDefault, arkPSBT.UnsignedTx,
			0, prevFetcher, tapLeaf,
		)
		require.NoError(t, err)

		ownerSig, err := schnorr.Sign(ownerKey, sigHash)
		require.NoError(t, err)
		opSig, err := schnorr.Sign(operatorKey, sigHash)
		require.NoError(t, err)

		leafHash := tapLeaf.TapHash()
		arkPSBT.Inputs[0].TaprootScriptSpendSig =
			[]*psbt.TaprootScriptSpendSig{
				{
					XOnlyPubKey: schnorr.SerializePubKey(
						ownerKey.PubKey(),
					),
					LeafHash:  leafHash[:],
					Signature: ownerSig.Serialize(),
					SigHash:   txscript.SigHashDefault,
				},
				{
					XOnlyPubKey: schnorr.SerializePubKey(
						operatorKey.PubKey(),
					),
					LeafHash:  leafHash[:],
					Signature: opSig.Serialize(),
					SigHash:   txscript.SigHashDefault,
				},
			}

		_, err = ValidateSubmitPackageSigned(
			arkPSBT, []*psbt.Packet{cpPSBT},
		)
		require.NoError(t, err)

		// Uncomposed control block must fail against the composed
		// checkpoint output.
		uncomposedLeaf, err := BuildTaprootTapLeafScript(
			checkpointRes.TapTreeEncoded, collabLeaf.Script,
		)
		require.NoError(t, err)
		arkPSBT.Inputs[0].TaprootLeafScript =
			[]*psbt.TaprootTapLeafScript{uncomposedLeaf}
		_, err = ValidateSubmitPackageSigned(
			arkPSBT, []*psbt.Packet{cpPSBT},
		)
		require.Error(t, err)

		// Wrong sibling root must also fail VM verification.
		wrongRoot := siblingRoot
		wrongRoot[0] ^= 0xff
		wrongLeaf, err := BuildComposedTaprootTapLeafScript(
			checkpointRes.TapTreeEncoded, collabLeaf.Script,
			wrongRoot,
		)
		require.NoError(t, err)
		arkPSBT.Inputs[0].TaprootLeafScript =
			[]*psbt.TaprootTapLeafScript{wrongLeaf}
		_, err = ValidateSubmitPackageSigned(
			arkPSBT, []*psbt.Packet{cpPSBT},
		)
		require.Error(t, err)
	}
	require.True(t, sawEven, "expected even composed output key parity")
	require.True(t, sawOdd, "expected odd composed output key parity")

	_, err = BuildComposedTaprootTapLeafScript(
		checkpointRes.TapTreeEncoded, collabLeaf.Script,
		chainhash.Hash{},
	)
	require.ErrorContains(t, err, "sibling root must not be zero")

	_, err = BuildComposedTaprootTapLeafScript(
		checkpointRes.TapTreeEncoded, nil, chainhash.Hash{0x01},
	)
	require.ErrorContains(t, err, "leaf script must be provided")

	_, err = BuildComposedTaprootTapLeafScript(
		checkpointRes.TapTreeEncoded, []byte{txscript.OP_FALSE},
		chainhash.Hash{0x01},
	)
	require.ErrorContains(t, err, "leaf not found")
}

// TestBuildTaprootWitnessRejectsOversizedCount verifies that a final witness
// whose item count exceeds its remaining bytes is rejected before anything is
// allocated, while a well-formed witness still parses.
func TestBuildTaprootWitnessRejectsOversizedCount(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		count   uint64
		wantErr bool
	}{
		{
			name:    "beyond slice limit",
			count:   1 << 55,
			wantErr: true,
		},
		{
			name:    "beyond memory",
			count:   1 << 40,
			wantErr: true,
		},
		{
			name:    "one more than bytes",
			count:   5,
			wantErr: true,
		},
		{
			name:    "well formed",
			count:   2,
			wantErr: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			require.NoError(t, wire.WriteVarInt(&buf, 0, tc.count))
			require.NoError(
				t,
				wire.WriteVarBytes(
					&buf, 0, []byte{1},
				),
			)
			require.NoError(
				t,
				wire.WriteVarBytes(
					&buf, 0, []byte{2},
				),
			)

			witness, err := BuildTaprootWitness(psbt.PInput{
				FinalScriptWitness: buf.Bytes(),
			})
			if tc.wantErr {
				require.ErrorContains(
					t, err, "exceeds remaining",
				)

				return
			}

			require.NoError(t, err)
			require.Equal(
				t, wire.TxWitness{{1}, {2}}, witness,
			)
		})
	}
}
