package waved

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/internal/expiryfixture"
	"github.com/lightninglabs/wavelength/lib/tx/psbtutil"
	libtypes "github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/unroll"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/stretchr/testify/require"
)

// recoveryExitArtifacts supplies the signed OOR package to the proof
// assembler. The descriptor uses a reopened SQL handle, so the exit path
// cannot rely on its in-memory recovery copy.
type recoveryExitArtifacts struct {
	target      wire.OutPoint
	packageView *db.OORPackageBundle
	calls       int
}

// ResolveUnrollPackages returns the package for the recovered output.
func (s *recoveryExitArtifacts) ResolveUnrollPackages(_ context.Context,
	target wire.OutPoint) (*db.OORUnrollPackages, error) {

	if target != s.target {
		return nil, fmt.Errorf("unexpected recovery target %s", target)
	}

	s.calls++

	return &db.OORUnrollPackages{
		TargetOutpoint: target,
		Packages: []*db.OORPackageBundle{
			s.packageView,
		},
	}, nil
}

// TestRecoveredOORExitKeepsDepthAndCommitment checks one signed, cross-round
// receipt through indexer admission, SQL restart, and local exit assembly.
// A zero reported depth keeps the OOR hop, and a primary commitment outside
// the signed proof is rejected.
func TestRecoveredOORExitKeepsDepthAndCommitment(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	clientKey := testKeyDescriptor(t, 210)
	terms := &libtypes.OperatorTerms{
		PubKey:        testKeyDescriptor(t, 211).PubKey,
		VTXOExitDelay: recoveryTestExitDelay,
	}
	indexed, commitments := expiryfixture.Merge(t, false)
	indexed.ChainDepth = 0

	// The indexed commitment is a selector for cross-round ancestry. An
	// unrelated value cannot become the durable exit anchor.
	unrelated := chainhash.Hash{0xfe}
	indexed.CommitmentTxid = unrelated[:]
	_, _, err := recoveryDescriptorFromIndexer(indexed, clientKey, terms)
	require.ErrorIs(t, err, vtxo.ErrInvalidBatchExpiryEvidence)

	primary := commitments[1].TxHash()
	indexed.CommitmentTxid = primary[:]
	metadata, err := incomingMetadataFromRPC(indexed)
	require.NoError(t, err)
	require.Equal(t, 1, metadata.ChainDepth)

	desc, ok, err := recoveryDescriptorFromIndexer(
		indexed, clientKey, terms,
	)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 1, desc.ChainDepth)
	require.Equal(t, primary, desc.CommitmentTxID)
	require.Len(t, desc.Ancestry, 2)
	desc.BatchExpiry = 500
	desc.CreatedHeight = 100

	dbPath := filepath.Join(t.TempDir(), "recovery.db")
	firstDB := db.NewTestDBHandleFromPath(t, dbPath)
	firstStore := db.NewStore(
		firstDB.DB, firstDB.Queries, firstDB.Backend(),
		btclog.Disabled,
	).NewVTXOStore(clock.NewDefaultClock())
	require.NoError(t, firstStore.SaveVTXO(ctx, desc))
	require.NoError(t, firstDB.DB.Close())

	// Reopen the durable descriptor as a restarted wallet would. The
	// local proof assembler must use that saved identity and the OOR Ark
	// transaction, not the indexer's reported zero depth.
	reopenedDB := db.NewTestDBHandleFromPath(t, dbPath)
	reopenedStore := db.NewStore(
		reopenedDB.DB, reopenedDB.Queries, reopenedDB.Backend(),
		btclog.Disabled,
	).NewVTXOStore(clock.NewDefaultClock())
	saved, err := reopenedStore.GetVTXO(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, 1, saved.ChainDepth)
	require.Equal(t, primary, saved.CommitmentTxID)

	require.Len(t, indexed.GetAncestryPackages(), 1)
	arkPSBT, err := psbtutil.Parse(
		indexed.GetAncestryPackages()[0].GetArkPsbt(),
	)
	require.NoError(t, err)
	artifacts := &recoveryExitArtifacts{
		target: desc.Outpoint,
		packageView: &db.OORPackageBundle{
			SessionID: arkPSBT.UnsignedTx.TxHash(),
			ArkPSBT:   arkPSBT,
		},
	}
	assembler := &unroll.LocalProofAssembler{
		VTXOStore:     reopenedStore,
		ArtifactStore: artifacts,
	}
	proof, err := assembler.EnsureProof(ctx, desc.Outpoint)
	require.NoError(t, err)
	require.Equal(t, 1, artifacts.calls)
	output, err := proof.TargetOutput()
	require.NoError(t, err)
	require.Equal(t, int64(indexed.GetValueSat()), output.Value)
	require.Equal(t, indexed.GetPkScript(), output.PkScript)
	_, ok = proof.Node(arkPSBT.UnsignedTx.TxHash())
	require.True(t, ok)
	parents, err := proof.ParentTxids(arkPSBT.UnsignedTx.TxHash())
	require.NoError(t, err)
	require.Len(t, parents, 2)
	for _, ancestor := range saved.Ancestry {
		leafID, err := ancestor.TreePath.Root.TXID()
		require.NoError(t, err)
		_, ok := proof.Node(leafID)
		require.True(t, ok)
	}
}
