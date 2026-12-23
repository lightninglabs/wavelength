package vtxo

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/tree"
	"github.com/stretchr/testify/require"
)

// TestValidateIncomingBatchExpiry verifies new receives cannot persist an
// inconsistent expiry while zero creation heights remain compatible.
func TestValidateIncomingBatchExpiry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		expiry        int32
		createdHeight int32
		invalid       bool
	}{
		{
			name:          "valid creation height",
			expiry:        1000,
			createdHeight: 700,
		},
		{
			name:   "unknown creation height",
			expiry: 1000,
		},
		{
			name:          "creation at expiry",
			expiry:        1000,
			createdHeight: 1000,
		},
		{
			name:          "creation after expiry",
			expiry:        1000,
			createdHeight: 1001,
			invalid:       true,
		},
		{
			name:          "maximum creation height",
			expiry:        1000,
			createdHeight: math.MaxInt32,
			invalid:       true,
		},
		{
			name:    "missing expiry",
			invalid: true,
		},
		{
			name:    "negative expiry",
			expiry:  -1,
			invalid: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateIncomingBatchExpiry(
				test.expiry, test.createdHeight,
			)
			if test.invalid {
				require.ErrorIs(
					t, err, ErrInvalidBatchExpiryEvidence,
				)

				return
			}

			require.NoError(t, err)
		})
	}
}

// TestAuthenticateBatchExpiryUsesEarliestCommitment verifies multi-parent
// expiry selection and per-commitment lookup deduplication.
func TestAuthenticateBatchExpiryUsesEarliestCommitment(t *testing.T) {
	t.Parallel()

	first, firstConfirmation := testExpiryAncestry(t, 50, 100)
	second, secondConfirmation := testExpiryAncestry(t, 20, 120)
	duplicate := first
	duplicate.InputIndices = []uint32{1}

	confirmations := map[chainhash.Hash]CommitmentConfirmation{
		first.CommitmentTxID:  firstConfirmation,
		second.CommitmentTxID: secondConfirmation,
	}
	resolveCalls := make(map[chainhash.Hash]int)
	evidence, err := AuthenticateBatchEvidence(
		t.Context(), []Ancestry{first, duplicate, second},
		func(_ context.Context, txid chainhash.Hash, _ []byte,
			_ uint32) (CommitmentConfirmation, error) {

			resolveCalls[txid]++

			return confirmations[txid], nil
		},
	)
	require.NoError(t, err)
	require.Equal(t, int32(140), evidence.BatchExpiry)
	require.Equal(t, int32(100),
		evidence.EarliestCommitmentHeight)
	require.Equal(t, 1, resolveCalls[first.CommitmentTxID])
	require.Equal(t, 1, resolveCalls[second.CommitmentTxID])
}

// TestAuthenticateBatchExpiryRejectsInvalidEvidence verifies every untrusted
// proof boundary and transient resolver classification.
func TestAuthenticateBatchExpiryRejectsInvalidEvidence(t *testing.T) {
	t.Parallel()

	fragment, confirmation := testExpiryAncestry(t, 50, 100)

	t.Run("output mismatch", func(t *testing.T) {
		bad := confirmation
		bad.Tx = bad.Tx.Copy()
		bad.Tx.TxOut[0].Value++

		_, err := AuthenticateBatchExpiry(
			t.Context(), []Ancestry{fragment},
			func(context.Context, chainhash.Hash, []byte, uint32) (
				CommitmentConfirmation, error) {

				return bad, nil
			},
		)
		require.ErrorIs(t, err, ErrInvalidBatchExpiryEvidence)
		require.ErrorContains(t, err, "does not match commitment")
	})

	t.Run("sweep mismatch", func(t *testing.T) {
		bad := fragment
		bad.CommitmentSweepDelay++

		_, err := AuthenticateBatchExpiry(
			t.Context(), []Ancestry{bad},
			func(context.Context, chainhash.Hash, []byte, uint32) (
				CommitmentConfirmation, error) {

				return confirmation, nil
			},
		)
		require.ErrorIs(t, err, ErrInvalidBatchExpiryEvidence)
		require.ErrorContains(t, err, "committed sweep root")
	})

	t.Run("tree root substitution", func(t *testing.T) {
		bad := fragment
		otherKey, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		bad.TreePath = &tree.Tree{
			Root: &tree.Node{
				CoSigners: []*btcec.PublicKey{
					otherKey.PubKey(),
				},
			},
			BatchOutpoint: fragment.TreePath.BatchOutpoint,
			BatchOutput:   fragment.TreePath.BatchOutput,
			SweepTapscriptRoot: fragment.TreePath.
				SweepTapscriptRoot,
		}

		_, err = AuthenticateBatchExpiry(
			t.Context(), []Ancestry{bad},
			func(context.Context, chainhash.Hash, []byte, uint32) (
				CommitmentConfirmation, error) {

				return confirmation, nil
			},
		)
		require.ErrorIs(t, err, ErrInvalidBatchExpiryEvidence)
		require.ErrorContains(
			t, err, "batch output does not match tree root",
		)
	})

	t.Run("overflow", func(t *testing.T) {
		badConfirmation := confirmation
		badConfirmation.BlockHeight = math.MaxInt32 - 10

		_, err := AuthenticateBatchExpiry(
			t.Context(), []Ancestry{fragment},
			func(context.Context, chainhash.Hash, []byte, uint32) (
				CommitmentConfirmation, error) {

				return badConfirmation, nil
			},
		)
		require.ErrorIs(t, err, ErrInvalidBatchExpiryEvidence)
		require.ErrorContains(t, err, "overflows")
	})

	t.Run("resolver error remains retryable", func(t *testing.T) {
		resolverErr := errors.New("chain backend unavailable")
		_, err := AuthenticateBatchExpiry(
			t.Context(), []Ancestry{fragment},
			func(context.Context, chainhash.Hash, []byte, uint32) (
				CommitmentConfirmation, error) {

				return CommitmentConfirmation{}, resolverErr
			},
		)
		require.ErrorIs(t, err, resolverErr)
		require.ErrorIs(t, err, ErrCommitmentUnconfirmed)
		require.NotErrorIs(t, err, ErrInvalidBatchExpiryEvidence)
	})

	t.Run("incomplete confirmation remains retryable", func(t *testing.T) {
		tests := []CommitmentConfirmation{
			{
				BlockHeight: confirmation.BlockHeight,
			},
			{
				Tx: confirmation.Tx,
			},
		}
		for _, incomplete := range tests {
			_, err := AuthenticateBatchExpiry(
				t.Context(), []Ancestry{fragment},
				func(context.Context, chainhash.Hash, []byte,
					uint32) (CommitmentConfirmation,
					error) {

					return incomplete, nil
				},
			)
			require.Error(t, err)
			require.ErrorIs(t, err, ErrCommitmentUnconfirmed)
			require.NotErrorIs(
				t, err, ErrInvalidBatchExpiryEvidence,
			)
		}
	})
}

// testExpiryAncestry builds internally consistent tree and chain evidence.
func testExpiryAncestry(t *testing.T, delay uint32,
	height int32) (Ancestry, CommitmentConfirmation) {

	t.Helper()

	sweepKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	sweepLeaf, err := arkscript.UnilateralCSVTimeoutTapLeaf(
		sweepKey.PubKey(), delay,
	)
	require.NoError(t, err)
	sweepRoot := sweepLeaf.TapHash()
	ownerKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	cosigners := []*btcec.PublicKey{ownerKey.PubKey()}
	finalKey, err := tree.ComputeFinalKey(cosigners, sweepRoot[:])
	require.NoError(t, err)
	batchScript, err := txscript.PayToTaprootScript(finalKey)
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(
		&wire.TxIn{
			PreviousOutPoint: wire.OutPoint{
				Hash: chainhash.Hash{byte(delay)},
			},
		},
	)
	tx.AddTxOut(&wire.TxOut{
		Value:    int64(delay) * 100,
		PkScript: batchScript,
	})
	txid := tx.TxHash()

	return Ancestry{
		TreePath: &tree.Tree{
			Root: &tree.Node{
				CoSigners: cosigners,
			},
			BatchOutpoint: wire.OutPoint{
				Hash: txid,
			},
			BatchOutput:        tx.TxOut[0],
			SweepTapscriptRoot: sweepRoot[:],
		},
		CommitmentTxID:       txid,
		CommitmentHeight:     height,
		CommitmentSweepDelay: delay,
		CommitmentSweepKey:   sweepKey.PubKey(),
	}, CommitmentConfirmation{
		Tx:          tx,
		BlockHeight: height,
	}
}

// TestAuthenticateBatchExpiryAssetBatchOutput checks that an asset batch
// output composed from SweepTapscriptRoot and BatchAssetRoot authenticates
// its sweep policy and rejects tampered or malformed asset roots.
func TestAuthenticateBatchExpiryAssetBatchOutput(t *testing.T) {
	t.Parallel()

	const (
		delay  uint32 = 50
		height int32  = 100
	)

	sweepKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	sweepLeaf, err := arkscript.UnilateralCSVTimeoutTapLeaf(
		sweepKey.PubKey(), delay,
	)
	require.NoError(t, err)
	sweepRoot := sweepLeaf.TapHash()

	var batchAssetRoot chainhash.Hash
	copy(batchAssetRoot[:], []byte("batch-asset-root-32-bytes-012345"))
	composedRoot := arkscript.TapBranchHash(sweepRoot, batchAssetRoot)

	ownerKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	cosigners := []*btcec.PublicKey{ownerKey.PubKey()}
	finalKey, err := tree.ComputeFinalKey(cosigners, composedRoot[:])
	require.NoError(t, err)
	batchScript, err := txscript.PayToTaprootScript(finalKey)
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash: chainhash.Hash{0xaa},
		},
	})
	tx.AddTxOut(&wire.TxOut{
		Value:    2_000,
		PkScript: batchScript,
	})
	txid := tx.TxHash()

	fragment := Ancestry{
		TreePath: &tree.Tree{
			Root: &tree.Node{
				CoSigners: cosigners,
			},
			BatchOutpoint: wire.OutPoint{
				Hash: txid,
			},
			BatchOutput:        tx.TxOut[0],
			SweepTapscriptRoot: sweepRoot[:],
			BatchAssetRoot:     batchAssetRoot[:],
		},
		CommitmentTxID:       txid,
		CommitmentHeight:     height,
		CommitmentSweepDelay: delay,
		CommitmentSweepKey:   sweepKey.PubKey(),
	}
	confirmation := CommitmentConfirmation{
		Tx:          tx,
		BlockHeight: height,
	}
	resolve := func(context.Context, chainhash.Hash, []byte, uint32) (
		CommitmentConfirmation, error) {

		return confirmation, nil
	}

	evidence, err := AuthenticateBatchEvidence(
		t.Context(), []Ancestry{fragment}, resolve,
	)
	require.NoError(t, err)
	require.Equal(t, height+int32(delay), evidence.BatchExpiry)
	require.Equal(t, height, evidence.EarliestCommitmentHeight)

	t.Run("missing batch asset root fails", func(t *testing.T) {
		bad := fragment
		badTree := *fragment.TreePath
		badTree.BatchAssetRoot = nil
		bad.TreePath = &badTree

		_, err := AuthenticateBatchEvidence(
			t.Context(), []Ancestry{bad}, resolve,
		)
		require.ErrorIs(t, err, ErrInvalidBatchExpiryEvidence)
		require.ErrorContains(
			t, err, "batch output does not match tree root",
		)
	})

	t.Run("tampered batch asset root fails", func(t *testing.T) {
		bad := fragment
		badTree := *fragment.TreePath
		badRoot := append([]byte(nil), batchAssetRoot[:]...)
		badRoot[0] ^= 0xff
		badTree.BatchAssetRoot = badRoot
		bad.TreePath = &badTree

		_, err := AuthenticateBatchEvidence(
			t.Context(), []Ancestry{bad}, resolve,
		)
		require.ErrorIs(t, err, ErrInvalidBatchExpiryEvidence)
		require.ErrorContains(
			t, err, "batch output does not match tree root",
		)
	})

	t.Run("malformed batch asset root length fails", func(t *testing.T) {
		bad := fragment
		badTree := *fragment.TreePath
		badTree.BatchAssetRoot = []byte{0x01, 0x02}
		bad.TreePath = &badTree

		_, err := AuthenticateBatchEvidence(
			t.Context(), []Ancestry{bad}, resolve,
		)
		require.ErrorIs(t, err, ErrInvalidBatchExpiryEvidence)
		require.ErrorContains(
			t, err, "batch asset root: asset root must be 32",
		)
	})
}
