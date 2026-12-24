package oor

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/internal/expiryfixture"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// TestIsIncomingMetadataCorrelationID verifies only durable incoming metadata
// query correlation IDs match the OOR metadata route prefix.
func TestIsIncomingMetadataCorrelationID(t *testing.T) {
	t.Parallel()

	var sessionID SessionID
	sessionID[0] = 1

	require.True(
		t,
		IsIncomingMetadataCorrelationID(
			IncomingMetadataCorrelationID(sessionID),
		),
	)
	require.False(t, IsIncomingMetadataCorrelationID(""))
	require.False(
		t, IsIncomingMetadataCorrelationID("00aa8bfb11f09881bbd2"),
	)
	require.False(
		t, IsIncomingMetadataCorrelationID(
			incomingMetadataCorrelationPrefix,
		),
	)
}

// TestIncomingMetadataFromRPCOperatorKey verifies incoming metadata parsing
// preserves the per-VTXO operator key returned by the indexer.
func TestIncomingMetadataFromRPCOperatorKey(t *testing.T) {
	t.Parallel()

	operatorKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	candidate, _ := expiryfixture.Round(t, 1000, []byte{0x51}, 50, 100, 1)
	candidate.OperatorPubkey = operatorKey.PubKey().SerializeCompressed()
	meta, err := incomingMetadataFromRPC(candidate)
	require.NoError(t, err)
	require.NotNil(t, meta.OperatorKey)
	require.True(t, meta.OperatorKey.IsEqual(operatorKey.PubKey()))
}

// TestIncomingMetadataFromRPCLegacyOperatorKey verifies older indexer
// responses that omit operator_pubkey still decode for compatibility.
func TestIncomingMetadataFromRPCLegacyOperatorKey(t *testing.T) {
	t.Parallel()

	candidate, _ := expiryfixture.Round(t, 1000, []byte{0x51}, 50, 100, 2)
	meta, err := incomingMetadataFromRPC(candidate)
	require.NoError(t, err)
	require.Nil(t, meta.OperatorKey)
}

// TestIncomingMetadataFromRPCRejectsInvalidOperatorKey verifies malformed
// operator key bytes fail before incoming VTXO materialization.
func TestIncomingMetadataFromRPCRejectsInvalidOperatorKey(t *testing.T) {
	t.Parallel()

	candidate, _ := expiryfixture.Round(t, 1000, []byte{0x51}, 50, 100, 3)
	candidate.OperatorPubkey = []byte{0x02}
	_, err := incomingMetadataFromRPC(candidate)
	require.ErrorContains(t, err, "parse indexer vtxo operator pubkey")
}

// TestIncomingMetadataFromRPCFloorsChainDepth verifies the durable receive
// path persists the package-authenticated OOR depth while preserving a larger
// indexer report.
func TestIncomingMetadataFromRPCFloorsChainDepth(t *testing.T) {
	t.Parallel()

	candidate, _ := expiryfixture.Merge(t, false)
	require.Len(t, candidate.GetAncestryPackages(), 1)

	for _, reported := range []uint32{0, 3} {
		reported := reported
		t.Run(fmt.Sprintf("reported_%d", reported), func(t *testing.T) {
			t.Parallel()

			candidate, ok := proto.Clone(candidate).(*arkrpc.VTXO)
			require.True(t, ok)
			candidate.ChainDepth = reported

			metadata, err := incomingMetadataFromRPC(candidate)
			require.NoError(t, err)
			require.Equal(
				t,
				int(
					max(
						reported, uint32(1),
					),
				),
				metadata.ChainDepth,
			)
		})
	}
}

// TestIncomingMetadataFromRPCRejectsZeroTreeDepth is the unit-level
// regression for wavelength#370 on the OOR-package boundary: a
// matching VTXO whose AncestryPath claims tree_depth = 0 must be
// rejected before persistence.
func TestIncomingMetadataFromRPCRejectsZeroTreeDepth(t *testing.T) {
	t.Parallel()

	commitmentTxID := chainhash.Hash{0xab}
	path := testValidAncestryPath(commitmentTxID)
	path.TreeDepth = 0

	_, err := incomingMetadataFromRPC(&arkrpc.VTXO{
		RoundId:        "round-zero-depth",
		CommitmentTxid: commitmentTxID[:],
		AncestryPaths:  []*arkrpc.AncestryPath{path},
	})
	require.ErrorContains(t, err, "tree_depth must be non-zero")
}

// TestIncomingMetadataFromRPCStatus verifies that metadata conversion keeps
// the terminal states the indexer reports. Statuses that do not prove the
// output was consumed stay live.
func TestIncomingMetadataFromRPCStatus(t *testing.T) {
	t.Parallel()

	candidate, _ := expiryfixture.Merge(t, false)
	want := map[arkrpc.VTXOStatus]vtxo.VTXOStatus{
		arkrpc.VTXOStatus_VTXO_STATUS_SPENT: vtxo.VTXOStatusSpent,
		arkrpc.VTXOStatus_VTXO_STATUS_FORFEITED: vtxo.
			VTXOStatusForfeited,
		arkrpc.VTXOStatus_VTXO_STATUS_FAILED: vtxo.VTXOStatusFailed,
	}
	for value, name := range arkrpc.VTXOStatus_name {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			candidate, ok := proto.Clone(candidate).(*arkrpc.VTXO)
			require.True(t, ok)
			candidate.Status = arkrpc.VTXOStatus(value)

			metadata, err := incomingMetadataFromRPC(candidate)
			require.NoError(t, err)

			// The map's zero value is the live status.
			require.Equal(
				t, want[candidate.Status], metadata.Status,
			)
		})
	}
}
