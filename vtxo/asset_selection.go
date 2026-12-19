package vtxo

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/wire/v2"
	fn "github.com/lightningnetwork/lnd/fn/v2"
)

// AssetTransferRoom reports why an asset VTXO cannot be an input to an
// out-of-round transfer, or nil when it can. The transfer builder refuses a
// piece whose proof path has no room for the checkpoint and Ark steps, and a
// Descriptor carries no proof path, so the caller supplies the check.
type AssetTransferRoom func(desc *Descriptor) error

// SelectAssetVTXOCandidates picks up to maxInputs live asset VTXOs for
// assetRef using largest-first ordering until targetAmount units are covered.
// Candidates without an asset root, sealed package, or matching canonical
// assetRef are ignored so plain Bitcoin VTXOs and foreign assets are never
// mixed.
//
// Candidates that hasRoom refuses are ignored too. Selection is
// deterministic, so a candidate the transfer builder refuses would otherwise
// be chosen again on every retry, even when other candidates cover the
// target. A nil hasRoom admits every candidate.
func SelectAssetVTXOCandidates(candidates []*Descriptor, assetRef string,
	targetAmount uint64, maxInputs int, hasRoom AssetTransferRoom) (
	[]*Descriptor, uint64, error) {

	switch {
	case assetRef == "":
		return nil, 0, fmt.Errorf("asset ref must be provided")

	case targetAmount == 0:
		return nil, 0, fmt.Errorf("target asset amount must be " +
			"positive")

	case maxInputs <= 0:
		return nil, 0, fmt.Errorf("max asset inputs must be positive")
	}

	var (
		noRoomUnits uint64
		noRoomCount int
	)
	matching := make([]*Descriptor, 0, len(candidates))
	for _, desc := range candidates {
		if !isSpendableAssetDescriptor(desc, assetRef) {
			continue
		}
		if hasRoom != nil && hasRoom(desc) != nil {
			noRoomUnits = saturatingAddUint64(
				noRoomUnits, desc.TaprootAssetAmount,
			)
			noRoomCount++

			continue
		}

		matching = append(matching, desc)
	}

	// Name the units set aside for lack of proof path room in a
	// shortfall, so a caller can tell them from an absent balance.
	var noRoomNote string
	if noRoomCount > 0 {
		noRoomNote = fmt.Sprintf(" (%d units in %d VTXOs have no "+
			"proof path room for a transfer)", noRoomUnits,
			noRoomCount)
	}

	// Sort largest asset balance first, breaking ties deterministically by
	// outpoint so selection is reproducible across runs and platforms.
	slices.SortFunc(matching, compareAssetSelectionOrder)

	selected := make([]*Descriptor, 0, min(len(matching), maxInputs))
	var selectedTotal uint64
	for _, desc := range matching {
		if len(selected) >= maxInputs {
			break
		}
		if desc.TaprootAssetAmount > math.MaxUint64-selectedTotal {
			return nil, 0, fmt.Errorf("selected asset amount " +
				"overflows uint64")
		}

		selected = append(selected, desc)
		selectedTotal += desc.TaprootAssetAmount
		if selectedTotal >= targetAmount {
			return selected, selectedTotal, nil
		}
	}

	// Distinguish a shortfall caused by the per-transfer merge cap from an
	// absolute balance shortfall so callers get an actionable message.
	var uncappedTotal uint64
	for _, desc := range matching {
		if desc.TaprootAssetAmount > math.MaxUint64-uncappedTotal {
			uncappedTotal = math.MaxUint64

			break
		}
		uncappedTotal += desc.TaprootAssetAmount
	}
	if len(matching) > maxInputs && uncappedTotal >= targetAmount {
		return nil, selectedTotal, fmt.Errorf("%w: top %d %s VTXOs "+
			"cover %d of %d units (total live %d across %d "+
			"VTXOs)%s", ErrInsufficientSpendableFunds, maxInputs,
			assetRef, selectedTotal, targetAmount, uncappedTotal,
			len(matching), noRoomNote)
	}

	return nil, selectedTotal, fmt.Errorf("%w: need %d %s units, "+
		"spendable %d%s", ErrInsufficientSpendableFunds, targetAmount,
		assetRef, selectedTotal, noRoomNote)
}

// isSpendableAssetDescriptor reports whether desc is a complete asset-bearing
// VTXO matching assetRef with a sealed asset package available for transition.
func isSpendableAssetDescriptor(desc *Descriptor, assetRef string) bool {
	if desc == nil {
		return false
	}

	return desc.TaprootAssetRoot != nil &&
		strings.EqualFold(desc.TaprootAssetRef, assetRef) &&
		desc.TaprootAssetAmount > 0 &&
		len(desc.TaprootAssetSealedPackage) > 0
}

// compareAssetSelectionOrder orders candidates by descending asset units and
// ascending outpoint bytes for deterministic tie-breaking.
func compareAssetSelectionOrder(a, b *Descriptor) int {
	if a.TaprootAssetAmount != b.TaprootAssetAmount {
		if a.TaprootAssetAmount > b.TaprootAssetAmount {
			return -1
		}

		return 1
	}

	if cmp := bytes.Compare(
		a.Outpoint.Hash[:], b.Outpoint.Hash[:],
	); cmp != 0 {
		return cmp
	}

	switch {
	case a.Outpoint.Index < b.Outpoint.Index:
		return -1

	case a.Outpoint.Index > b.Outpoint.Index:
		return 1

	default:
		return 0
	}
}

// handleSelectAndReserveAssetSpend selects live Taproot Asset VTXOs for one
// asset reference and reserves them for an out-of-round asset transfer via the
// shared detached spend-reservation lifecycle.
func (m *Manager) handleSelectAndReserveAssetSpend(ctx context.Context,
	req *SelectAndReserveAssetSpendRequest) fn.Result[ManagerResp] {

	if req == nil {
		return fn.Err[ManagerResp](
			fmt.Errorf("asset spend request must be provided"),
		)
	}

	var (
		selected   []*Descriptor
		totalAsset uint64
		err        error
	)
	if len(req.Outpoints) > 0 {
		selected, totalAsset, err = m.resolveExactAssetSpendOutpoints(
			ctx, req,
		)
		if err != nil {
			return fn.Err[ManagerResp](err)
		}
	} else {
		liveDescs, err := m.cfg.Store.ListVTXOsByStatus(
			ctx, VTXOStatusLive,
		)
		if err != nil {
			return fn.Err[ManagerResp](
				fmt.Errorf("list live asset vtxos: %w", err),
			)
		}

		candidates := make([]*Descriptor, 0, len(liveDescs))
		var inMemoryReserved uint64
		for _, desc := range liveDescs {
			if !isSpendableAssetDescriptor(desc, req.AssetRef) {
				continue
			}
			if m.isReserved(desc.Outpoint) {
				inMemoryReserved = saturatingAddUint64(
					inMemoryReserved,
					desc.TaprootAssetAmount,
				)

				continue
			}

			candidates = append(candidates, desc)
		}

		selected, totalAsset, err = SelectAssetVTXOCandidates(
			candidates, req.AssetRef, req.TargetAmount,
			req.MaxInputs, m.cfg.AssetTransferRoom,
		)
		if err != nil {
			return fn.Err[ManagerResp](
				m.classifyAssetShortfall(
					ctx, req.AssetRef, req.TargetAmount,
					totalAsset, inMemoryReserved, err,
				),
			)
		}
	}

	var reserved []wire.OutPoint
	epochs := make(map[wire.OutPoint]uint64, len(selected))
	for _, desc := range selected {
		ref, ok := m.actors[desc.Outpoint]
		if !ok {
			lazyRef, err := m.respawnActorFromStore(
				ctx, desc.Outpoint,
			)
			if err != nil {
				m.rollbackSpend(ctx, reserved)

				return fn.Err[ManagerResp](
					fmt.Errorf("no actor for asset "+
						"outpoint %s: %w",
						desc.Outpoint, err),
				)
			}

			ref = lazyRef
		}

		epoch := m.markReserved(desc.Outpoint)
		epochs[desc.Outpoint] = epoch
		m.detachedReserve(
			ctx, ref, desc.Outpoint, epoch, &SpendReserveEvent{
				AllowAssetTransition: true,
			}, "asset-spend",
		)
		reserved = append(reserved, desc.Outpoint)
	}

	selectedOut := make([]SelectedAssetVTXO, 0, len(selected))
	for _, desc := range selected {
		selectedOut = append(selectedOut, SelectedAssetVTXO{
			Outpoint:     desc.Outpoint,
			ReserveEpoch: epochs[desc.Outpoint],
			Amount:       desc.Amount,
			AssetAmount:  desc.TaprootAssetAmount,
			PkScript:     bytes.Clone(desc.PkScript),
		})
	}

	m.logger(ctx).InfoS(ctx, "Reserved asset VTXOs for OOR spend",
		slog.String("asset_ref", req.AssetRef),
		slog.Int("count", len(selectedOut)),
		slog.Uint64("total_asset", totalAsset),
		slog.Uint64("target_asset", req.TargetAmount),
	)

	return fn.Ok[ManagerResp](&SelectAndReserveAssetSpendResponse{
		SelectedVTXOs:      selectedOut,
		TotalAssetSelected: totalAsset,
	})
}

// resolveExactAssetSpendOutpoints validates and loads an explicit list of
// live asset VTXO outpoints for reservation, rejecting duplicates, missing
// rows, non-asset rows, non-live statuses, and already-reserved outpoints.
func (m *Manager) resolveExactAssetSpendOutpoints(ctx context.Context,
	req *SelectAndReserveAssetSpendRequest) ([]*Descriptor, uint64, error) {

	seen := make(map[wire.OutPoint]struct{}, len(req.Outpoints))
	selected := make([]*Descriptor, 0, len(req.Outpoints))
	var totalAsset uint64

	for _, op := range req.Outpoints {
		if _, dup := seen[op]; dup {
			return nil, 0, fmt.Errorf("duplicate asset outpoint %s",
				op)
		}
		seen[op] = struct{}{}

		desc, err := m.cfg.Store.GetVTXO(ctx, op)
		if err != nil {
			return nil, 0, fmt.Errorf("load asset VTXO %s: %w", op,
				err)
		}
		if desc == nil {
			return nil, 0, fmt.Errorf("load asset VTXO %s: %w", op,
				ErrVTXONotFound)
		}
		if desc.TaprootAssetRoot == nil ||
			desc.TaprootAssetAmount == 0 {
			return nil, 0, fmt.Errorf("VTXO %s is not a spendable "+
				"asset VTXO", op)
		}
		if req.AssetRef != "" &&
			!strings.EqualFold(desc.TaprootAssetRef, req.AssetRef) {
			return nil, 0, fmt.Errorf("asset VTXO %s carries "+
				"%s, want %s", op, desc.TaprootAssetRef,
				req.AssetRef)
		}
		if m.isReserved(op) {
			return nil, 0, fmt.Errorf("%w: asset VTXO %s is "+
				"already reserved", ErrVTXOLiquidityLocked, op)
		}
		if desc.Status != VTXOStatusLive {
			switch desc.Status {
			case VTXOStatusSpending, VTXOStatusPendingForfeit,
				VTXOStatusForfeiting:
				return nil, 0, fmt.Errorf("%w: asset VTXO "+
					"%s is %s", ErrVTXOLiquidityLocked, op,
					desc.Status)

			default:
				return nil, 0, fmt.Errorf("%w: asset VTXO "+
					"%s is %s",
					ErrInsufficientSpendableFunds, op,
					desc.Status)
			}
		}
		if desc.TaprootAssetAmount > math.MaxUint64-totalAsset {
			return nil, 0, fmt.Errorf("selected asset amount " +
				"overflows uint64")
		}
		totalAsset += desc.TaprootAssetAmount
		selected = append(selected, desc)
	}

	return selected, totalAsset, nil
}

// classifyAssetShortfall distinguishes temporarily locked asset liquidity from
// an actual balance shortfall so callers can retry locked-liquidity errors.
func (m *Manager) classifyAssetShortfall(ctx context.Context, assetRef string,
	targetAmount, liveSpendable, inMemoryReserved uint64,
	selectErr error) error {

	nonTerminal, err := m.cfg.Store.ListLiveVTXOs(ctx)
	if err != nil {
		return selectErr
	}

	locked := inMemoryReserved
	for _, desc := range nonTerminal {
		if !isSpendableAssetDescriptor(desc, assetRef) {
			continue
		}
		if desc.Status == VTXOStatusLive {
			continue
		}

		locked = saturatingAddUint64(locked, desc.TaprootAssetAmount)
	}

	if locked > 0 &&
		saturatingAddUint64(liveSpendable, locked) >= targetAmount {
		return fmt.Errorf("%w: need %d %s units, spendable %d, "+
			"locked %d", ErrVTXOLiquidityLocked, targetAmount,
			assetRef, liveSpendable, locked)
	}

	return selectErr
}

// saturatingAddUint64 adds a and b, clamping to math.MaxUint64 on overflow.
func saturatingAddUint64(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}

	return a + b
}
