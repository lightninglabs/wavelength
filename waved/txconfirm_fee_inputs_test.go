package waved

import (
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/txconfirm"
	"github.com/stretchr/testify/require"
)

// TestFeeInputJournal verifies that recorded CPFP fee inputs survive in the
// database per parent until they are deleted.
func TestFeeInputJournal(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	journal := &feeInputJournal{queries: db.NewTestDB(t).Queries}
	parent := chainhash.Hash{0x01}
	other := chainhash.Hash{0x02}
	input := func(seed byte) *txconfirm.FeeInput {
		return &txconfirm.FeeInput{
			Outpoint: wire.OutPoint{
				Hash: chainhash.Hash{
					seed,
				},
				Index: uint32(seed),
			},
			Output: &wire.TxOut{
				Value: int64(seed) * 1_000,
				PkScript: []byte{
					0x51,
					0x20,
					seed,
				},
			},
			Confirmed: true,
		}
	}

	first, second := input(0xa1), input(0xa2)
	require.NoError(t, journal.SaveFeeInput(ctx, parent, first))
	require.NoError(t, journal.SaveFeeInput(ctx, parent, first))
	require.NoError(t, journal.SaveFeeInput(ctx, parent, second))
	require.NoError(t, journal.SaveFeeInput(ctx, other, first))

	got, err := journal.ListFeeInputs(ctx, parent)
	require.NoError(t, err)
	require.ElementsMatch(
		t, []*txconfirm.FeeInput{first, second}, got,
	)

	require.NoError(t, journal.DeleteFeeInput(ctx, parent, first.Outpoint))
	got, err = journal.ListFeeInputs(ctx, parent)
	require.NoError(t, err)
	require.Equal(t, []*txconfirm.FeeInput{second}, got)

	require.NoError(t, journal.DeleteFeeInputs(ctx, parent))
	got, err = journal.ListFeeInputs(ctx, parent)
	require.NoError(t, err)
	require.Empty(t, got)

	got, err = journal.ListFeeInputs(ctx, other)
	require.NoError(t, err)
	require.Equal(t, []*txconfirm.FeeInput{first}, got)
}
