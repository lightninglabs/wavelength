package waved

import (
	"context"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/db/sqlc"
	"github.com/lightninglabs/wavelength/txconfirm"
)

// feeInputJournal stores txconfirm's per-parent CPFP fee inputs in the daemon
// database.
type feeInputJournal struct {
	queries *sqlc.Queries
}

// A compile-time check that feeInputJournal implements the journal.
var _ txconfirm.FeeInputJournal = (*feeInputJournal)(nil)

// SaveFeeInput records input for parent.
func (j *feeInputJournal) SaveFeeInput(ctx context.Context,
	parent chainhash.Hash, input *txconfirm.FeeInput) error {

	return j.queries.SaveTxConfirmFeeInput(
		ctx, sqlc.SaveTxConfirmFeeInputParams{
			ParentTxid:    parent[:],
			OutpointHash:  input.Outpoint.Hash[:],
			OutpointIndex: int32(input.Outpoint.Index),
			AmountSat:     input.Output.Value,
			PkScript:      input.Output.PkScript,
		},
	)
}

// ListFeeInputs returns the inputs recorded for parent.
func (j *feeInputJournal) ListFeeInputs(ctx context.Context,
	parent chainhash.Hash) ([]*txconfirm.FeeInput, error) {

	rows, err := j.queries.ListTxConfirmFeeInputs(ctx, parent[:])
	if err != nil {
		return nil, err
	}

	inputs := make([]*txconfirm.FeeInput, 0, len(rows))
	for _, row := range rows {
		hash, err := chainhash.NewHash(row.OutpointHash)
		if err != nil {
			return nil, err
		}

		inputs = append(inputs, &txconfirm.FeeInput{
			Outpoint: wire.OutPoint{
				Hash:  *hash,
				Index: uint32(row.OutpointIndex),
			},
			Output: &wire.TxOut{
				Value:    row.AmountSat,
				PkScript: row.PkScript,
			},
			Confirmed: true,
		})
	}

	return inputs, nil
}

// DeleteFeeInput removes one input recorded for parent.
func (j *feeInputJournal) DeleteFeeInput(ctx context.Context,
	parent chainhash.Hash, op wire.OutPoint) error {

	return j.queries.DeleteTxConfirmFeeInput(
		ctx, sqlc.DeleteTxConfirmFeeInputParams{
			ParentTxid:    parent[:],
			OutpointHash:  op.Hash[:],
			OutpointIndex: int32(op.Index),
		},
	)
}

// DeleteFeeInputs removes every input recorded for parent.
func (j *feeInputJournal) DeleteFeeInputs(ctx context.Context,
	parent chainhash.Hash) error {

	return j.queries.DeleteTxConfirmFeeInputs(ctx, parent[:])
}
