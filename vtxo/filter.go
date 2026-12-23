package vtxo

import "github.com/btcsuite/btcd/btcutil/v2"

// FilterOptions specifies the criteria for filtering a set of VTXO
// descriptors. A zero-value FilterOptions matches everything.
type FilterOptions struct {
	// Status filters to VTXOs matching this exact status. A zero
	// value (VTXOStatusLive) is treated as "no filter" only when
	// StatusSet is false.
	Status VTXOStatus

	// StatusSet indicates whether the Status field was explicitly
	// provided. This distinguishes "filter to live" from "no
	// filter", since VTXOStatusLive is the zero value.
	StatusSet bool

	// MinAmount filters to VTXOs with at least this amount in
	// satoshis. Zero means no minimum.
	MinAmount btcutil.Amount

	// AssetRef restricts results to one canonical asset reference.
	AssetRef string
}

// FilterDescriptors returns the subset of descriptors matching the
// given filter options. This is a pure function with no side effects,
// suitable for use by both RPC handlers and a future SDK.
func FilterDescriptors(descs []*Descriptor, opts FilterOptions) []*Descriptor {
	var result []*Descriptor

	for _, d := range descs {
		// Apply status filter if set.
		if opts.StatusSet && d.Status != opts.Status {
			continue
		}

		// Apply minimum amount filter.
		if opts.MinAmount > 0 && d.Amount < opts.MinAmount {
			continue
		}

		if opts.AssetRef != "" && d.TaprootAssetRef != opts.AssetRef {
			continue
		}

		result = append(result, d)
	}

	return result
}

// SumBalance computes the total balance across a set of VTXO
// descriptors. This is a convenience function used by both the
// GetBalance RPC handler and the future SDK.
func SumBalance(descs []*Descriptor) btcutil.Amount {
	var total btcutil.Amount
	for _, d := range descs {
		total += d.Amount
	}

	return total
}

// SumSpendableBalance computes the total balance across only the
// spendable subset of descriptors. Only Live VTXOs can fund a spend;
// the other non-terminal states (PendingForfeit, Forfeiting, Spending)
// are still "live" for actor-recovery purposes but cannot back a spend,
// so they are excluded here. Asset carriers are also excluded because
// they cannot fund Bitcoin payments. Callers reporting a spendable balance must
// use this rather than SumBalance over a recovery-oriented VTXO set,
// otherwise the figure overstates spendable liquidity.
func SumSpendableBalance(descs []*Descriptor) btcutil.Amount {
	spendable := FilterDescriptors(descs, FilterOptions{
		Status:    VTXOStatusLive,
		StatusSet: true,
	})

	var total btcutil.Amount
	for _, desc := range spendable {
		if desc.TaprootAssetRoot == nil {
			total += desc.Amount
		}
	}

	return total
}

// SumBitcoinBalance sums the descriptors that carry no asset. An asset VTXO's
// satoshis are its carrier, which moves with the asset units, so the
// Bitcoin balance views leave it out, as SumSpendableBalance does, and the
// asset balance reports it instead.
func SumBitcoinBalance(descs []*Descriptor) btcutil.Amount {
	var total btcutil.Amount
	for _, d := range descs {
		if d.TaprootAssetRoot == nil {
			total += d.Amount
		}
	}

	return total
}

// SumPendingBalance sums VTXOs in a non-terminal, non-spendable state
// (PendingForfeit, Forfeiting, Spending): the complement of
// SumSpendableBalance over the set ListLiveVTXOs returns. UnilateralExit
// is not in that set and is accounted for separately. Asset carriers are
// excluded, as SumSpendableBalance excludes them, so a VTXO's satoshis don't
// enter the Bitcoin balance views only while it is pending.
func SumPendingBalance(descs []*Descriptor) btcutil.Amount {
	var total btcutil.Amount
	for _, d := range descs {
		if d.TaprootAssetRoot != nil {
			continue
		}

		switch d.Status {
		case VTXOStatusPendingForfeit, VTXOStatusForfeiting,
			VTXOStatusSpending:

			total += d.Amount

		// Spendable, terminal, or separately accounted.
		case VTXOStatusLive, VTXOStatusForfeited, VTXOStatusSpent,
			VTXOStatusUnilateralExit, VTXOStatusFailed,
			VTXOStatusExpired, VTXOStatusRecoveryOnly:
		}
	}

	return total
}

// InventoryStatuses returns the statuses a listing covers without a filter:
// every status except Forfeited and Spent, whose value has moved to another
// output.
func InventoryStatuses() []VTXOStatus {
	return []VTXOStatus{
		VTXOStatusLive, VTXOStatusPendingForfeit, VTXOStatusForfeiting,
		VTXOStatusSpending, VTXOStatusUnilateralExit, VTXOStatusFailed,
		VTXOStatusExpired,
	}
}
