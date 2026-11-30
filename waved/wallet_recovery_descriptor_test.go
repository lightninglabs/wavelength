package waved

import (
	"testing"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/lightninglabs/wavelength/internal/expiryfixture"
	libtypes "github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/stretchr/testify/require"
)

// TestRecoveryDescriptorFromIndexerRebuildsIndexerScript verifies a recovered
// descriptor's tapscript hashes back to the pk script the operator holds when
// the indexer's relative_expiry differs from the operator's VTXO exit delay.
func TestRecoveryDescriptorFromIndexerRebuildsIndexerScript(t *testing.T) {
	t.Parallel()

	clientKey := testKeyDescriptor(t, 210)
	operatorKey := testKeyDescriptor(t, 211)
	terms := &libtypes.OperatorTerms{
		PubKey:        operatorKey.PubKey,
		VTXOExitDelay: recoveryTestExitDelay,
	}

	pkScript, err := BuildPubKeyVTXOReceiveScript(
		clientKey.PubKey, terms.PubKey, terms.VTXOExitDelay,
	)
	require.NoError(t, err)

	const batchRelativeExpiry = 1008
	require.NotEqual(
		t, uint32(batchRelativeExpiry), terms.VTXOExitDelay,
	)

	indexed, _ := expiryfixture.Round(
		t, 28674, pkScript, batchRelativeExpiry, 964273, 1,
	)
	indexed.BatchExpiryHeight = 965281
	indexed.RelativeExpiry = batchRelativeExpiry

	desc, ok, err := recoveryDescriptorFromIndexer(
		indexed, clientKey, terms,
	)
	require.NoError(t, err)
	require.True(t, ok)

	// The same check the operator runs when validating a join request.
	tapKey, err := desc.TapScript.TaprootKey()
	require.NoError(t, err)

	rebuilt, err := txscript.PayToTaprootScript(tapKey)
	require.NoError(t, err)
	require.Equal(t, desc.PkScript, rebuilt)
	require.Equal(t, pkScript, rebuilt)

	require.Equal(t, terms.VTXOExitDelay, desc.RelativeExpiry)
}

// TestRecoveryDescriptorFromIndexerFloorsChainDepth verifies wallet recovery
// cannot recreate an OOR descriptor with less depth than its authenticated
// package evidence.
func TestRecoveryDescriptorFromIndexerFloorsChainDepth(t *testing.T) {
	t.Parallel()

	clientKey := testKeyDescriptor(t, 212)
	operatorKey := testKeyDescriptor(t, 213)
	terms := &libtypes.OperatorTerms{
		PubKey:        operatorKey.PubKey,
		VTXOExitDelay: recoveryTestExitDelay,
	}
	indexed, _ := expiryfixture.Merge(t, false)
	indexed.ChainDepth = 0

	desc, ok, err := recoveryDescriptorFromIndexer(
		indexed, clientKey, terms,
	)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 1, desc.ChainDepth)
}

// TestRecoveryCrossRoundCommitment verifies that seed recovery keeps the
// designated parent of a multi-round transfer regardless of fragment order.
func TestRecoveryCrossRoundCommitment(t *testing.T) {
	t.Parallel()
	client := testKeyDescriptor(t, 210)
	terms := &libtypes.OperatorTerms{
		PubKey:        testKeyDescriptor(t, 211).PubKey,
		VTXOExitDelay: recoveryTestExitDelay,
	}
	indexed, commits := expiryfixture.Merge(t, false)
	primary := commits[1].TxHash()
	indexed.CommitmentTxid = primary[:]
	desc, ok, err := recoveryDescriptorFromIndexer(indexed, client, terms)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, primary, desc.CommitmentTxID)
	require.Len(t, desc.Ancestry, 2)

	indexed.CommitmentTxid = nil
	_, _, err = recoveryDescriptorFromIndexer(indexed, client, terms)
	require.ErrorIs(t, err, vtxo.ErrInvalidBatchExpiryEvidence)
}
