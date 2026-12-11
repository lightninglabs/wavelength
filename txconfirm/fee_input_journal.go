package txconfirm

import (
	"context"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// FeeInputJournal stores the confirmed fee inputs reserved for each parent.
// A CPFP child in the mempool hides its fee input from wallet listings, so
// after a restart only this record lets a replacement child spend it again.
type FeeInputJournal interface {
	// SaveFeeInput records input for parent. Saving it again is a no-op.
	SaveFeeInput(ctx context.Context, parent chainhash.Hash,
		input *FeeInput) error

	// ListFeeInputs returns the inputs recorded for parent.
	ListFeeInputs(ctx context.Context,
		parent chainhash.Hash) ([]*FeeInput, error)

	// DeleteFeeInput removes one input recorded for parent.
	DeleteFeeInput(ctx context.Context, parent chainhash.Hash,
		op wire.OutPoint) error

	// DeleteFeeInputs removes every input recorded for parent.
	DeleteFeeInputs(ctx context.Context, parent chainhash.Hash) error
}

// journalFeeInput records a confirmed reservation. The in-memory reservation
// stays authoritative, so a failed write only costs restart recovery.
func (b *CPFPBroadcaster) journalFeeInput(ctx context.Context,
	parentTxid chainhash.Hash, feeInput *FeeInput) {

	journal := b.cfg.FeeInputJournal
	if journal == nil || !feeInput.Confirmed || feeInput.Output == nil {
		return
	}

	err := journal.SaveFeeInput(ctx, parentTxid, feeInput)
	if err != nil {
		b.log.WarnS(ctx, "Unable to record CPFP fee input", err,
			"parent", parentTxid,
			"outpoint", feeInput.Outpoint,
		)
	}
}

// forgetJournaledFeeInput removes one recorded reservation.
func (b *CPFPBroadcaster) forgetJournaledFeeInput(ctx context.Context,
	parentTxid chainhash.Hash, op wire.OutPoint) {

	journal := b.cfg.FeeInputJournal
	if journal == nil {
		return
	}

	if err := journal.DeleteFeeInput(ctx, parentTxid, op); err != nil {
		b.log.WarnS(ctx, "Unable to clear CPFP fee input", err,
			"parent", parentTxid,
			"outpoint", op,
		)
	}
}

// forgetJournaledParent removes every recorded reservation of a parent.
func (b *CPFPBroadcaster) forgetJournaledParent(ctx context.Context,
	parentTxid chainhash.Hash) {

	delete(b.journalLoaded, parentTxid)

	journal := b.cfg.FeeInputJournal
	if journal == nil {
		return
	}

	if err := journal.DeleteFeeInputs(ctx, parentTxid); err != nil {
		b.log.WarnS(ctx, "Unable to clear CPFP fee inputs", err,
			"parent", parentTxid,
		)
	}
}

// leaseRestoredFeeInput leases a restored input again, so no other wallet
// operation spends it if its child has left the mempool. The wallet does not
// know an input that the live child still spends, so that error is expected.
func (b *CPFPBroadcaster) leaseRestoredFeeInput(ctx context.Context,
	op wire.OutPoint) {

	if b.cfg.Wallet == nil {
		return
	}

	_, err := b.cfg.Wallet.LeaseOutput(
		ctx, txconfirmLockID, op, DefaultFeeInputLeaseExpiry,
	)
	if err != nil && !isUnknownWalletOutput(err) {
		b.log.DebugS(ctx, "Unable to lease restored CPFP fee input",
			"err", err,
			"outpoint", op,
		)
	}
}

// loadJournaledFeeInputs restores a parent's recorded reservations once per
// process, before its first fee-input selection. An input another parent now
// holds is skipped: its earlier child left the mempool and the wallet handed
// the coin out again.
func (b *CPFPBroadcaster) loadJournaledFeeInputs(ctx context.Context,
	parentTxid chainhash.Hash) {

	journal := b.cfg.FeeInputJournal
	if journal == nil {
		return
	}
	if _, loaded := b.journalLoaded[parentTxid]; loaded {
		return
	}

	inputs, err := journal.ListFeeInputs(ctx, parentTxid)
	if err != nil {
		b.log.WarnS(ctx, "Unable to load recorded CPFP fee inputs", err,
			"parent", parentTxid,
		)

		return
	}
	b.journalLoaded[parentTxid] = struct{}{}
	if len(inputs) == 0 {
		return
	}

	taken := b.excludedOutpointsForOtherParents(parentTxid)
	state := b.parentState(parentTxid)
	for _, input := range inputs {
		if input == nil || input.Output == nil {
			continue
		}
		if _, held := taken[input.Outpoint]; held {
			continue
		}
		if _, held := state.UsedFeeOutpoints[input.Outpoint]; held {
			continue
		}

		restored := cloneFeeInput(input)
		restored.Confirmed = true
		state.UsedFeeOutpoints[input.Outpoint] = struct{}{}
		state.UsedFeeInputs[input.Outpoint] = restored
		b.leaseRestoredFeeInput(ctx, input.Outpoint)

		b.log.DebugS(ctx, "Restored recorded CPFP fee input",
			"parent", parentTxid,
			"outpoint", input.Outpoint,
		)
	}
}
