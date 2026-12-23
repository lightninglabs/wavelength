package waved

import (
	"fmt"
	"math"
	"slices"

	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/waverpc"
)

// validateAssetRefFilter rejects ambiguous and malformed asset identifiers.
func validateAssetRefFilter(value string) error {
	if value == "" {
		return nil
	}
	ref, err := tapsdk.ParseAssetRef(value)
	if err != nil {
		return fmt.Errorf("invalid asset reference: %w", err)
	}
	if ref.String() != value {
		return fmt.Errorf("asset reference must use canonical encoding")
	}

	return nil
}

// assetBalances groups asset holdings by semantic asset reference. A live
// holding counts toward amount and carrier_sat, one being consumed by an
// in-flight spend toward the pending fields, and one mid unilateral exit
// toward the exiting fields, so a holding stays visible while it is in
// flight. Other statuses are skipped. Amounts from different assets are
// never summed, and no decimal conversion is inferred from an identifier.
// Carrier satoshis stay separate from asset units.
func assetBalances(descs []*vtxo.Descriptor) ([]*waverpc.AssetBalance, error) {
	byRef := make(map[string]*waverpc.AssetBalance)
	for _, desc := range descs {
		if desc == nil {
			continue
		}
		if desc.TaprootAssetRoot == nil {
			if desc.TaprootAssetRef != "" ||
				desc.TaprootAssetAmount != 0 {
				return nil, fmt.Errorf("asset holding lacks " +
					"commitment root")
			}

			continue
		}

		var amount *uint64
		var carrier *int64
		balance := byRef[desc.TaprootAssetRef]
		if balance == nil {
			balance = &waverpc.AssetBalance{
				AssetRef: desc.TaprootAssetRef,
			}
		}
		switch desc.Status {
		case vtxo.VTXOStatusLive:
			amount, carrier = &balance.Amount, &balance.CarrierSat

		case vtxo.VTXOStatusPendingForfeit,
			vtxo.VTXOStatusForfeiting, vtxo.VTXOStatusSpending:

			amount = &balance.PendingAmount
			carrier = &balance.PendingCarrierSat

		case vtxo.VTXOStatusUnilateralExit:
			amount = &balance.ExitingAmount
			carrier = &balance.ExitingCarrierSat

		default:
			continue
		}

		if desc.TaprootAssetRef == "" || desc.TaprootAssetAmount == 0 ||
			desc.Amount <= 0 {
			return nil, fmt.Errorf("asset holding is incomplete")
		}
		if err := validateAssetRefFilter(
			desc.TaprootAssetRef,
		); err != nil {
			return nil, err
		}
		if desc.TaprootAssetAmount > math.MaxUint64-*amount ||
			int64(desc.Amount) > math.MaxInt64-*carrier {
			return nil, fmt.Errorf("asset balance overflow for %s",
				desc.TaprootAssetRef)
		}
		*amount += desc.TaprootAssetAmount
		*carrier += int64(desc.Amount)
		byRef[desc.TaprootAssetRef] = balance
	}

	refs := make([]string, 0, len(byRef))
	for ref := range byRef {
		refs = append(refs, ref)
	}
	slices.Sort(refs)
	balances := make([]*waverpc.AssetBalance, 0, len(refs))
	for _, ref := range refs {
		balances = append(balances, byRef[ref])
	}

	return balances, nil
}
