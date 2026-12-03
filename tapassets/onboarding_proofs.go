package tapassets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
)

// ErrOnboardedProofPending reports an onboarding transfer that the asset
// backend has not seen confirm yet, so its proof file cannot be exported.
var ErrOnboardedProofPending = errors.New("onboarded asset proof is not " +
	"confirmed yet")

// onboardingProofClient is the slice of the tap-sdk client that selects and
// exports onboarding proofs.
type onboardingProofClient interface {
	ListUtxos(context.Context,
		*tapsdk.ListUtxosRequest) (
		map[string]*tapsdk.ManagedUtxo,
		error,
	)

	ListTransfers(context.Context,
		*tapsdk.ListTransfersRequest) ([]*tapsdk.AssetTransfer, error)

	ExportProof(context.Context, tapsdk.AssetRef, tapsdk.PubKey,
		*tapsdk.Outpoint) (*tapsdk.ProofFile, error)
}

// ownedAssetRecord is one spendable asset record carried by an anchor UTXO.
type ownedAssetRecord struct {
	outpoint   tapsdk.Outpoint
	issuanceID tapsdk.AssetID
	scriptKey  tapsdk.PubKey
	amount     uint64
}

// ownedAssetAnchor is one Bitcoin anchor UTXO whose asset records all belong
// to the requested asset reference and are spendable by the wallet.
type ownedAssetAnchor struct {
	outpoint  tapsdk.Outpoint
	records   []ownedAssetRecord
	amount    uint64
	issuances int
}

// OnboardedProof is one confirmed asset leaf proof exported from a published
// onboarding output.
type OnboardedProof struct {
	IssuanceID tapsdk.AssetID
	ScriptKey  tapsdk.PubKey
	Amount     uint64
	ProofFile  []byte
}

// SelectOnboardingProofs exports the proof files of the asset UTXOs that fund
// an onboarding of amount units of assetRef. An onboarding spends whole anchors
// across any issuances of assetRef, and any surplus returns to the asset wallet
// as change. Candidates hold only spendable records of assetRef and nothing
// else of any script key type, since spending an anchor consumes every record
// on it. The asset backend omits anchors under an active lease. The asset
// backend exports proofs only for confirmed anchors, so the export enforces
// confirmation.
func SelectOnboardingProofs(ctx context.Context, client onboardingProofClient,
	assetRef string, amount uint64) ([][]byte, error) {

	if client == nil {
		return nil, fmt.Errorf("asset backend client is required")
	}
	ref, err := tapsdk.ParseAssetRef(assetRef)
	if err != nil {
		return nil, fmt.Errorf("parse asset ref: %w", err)
	}

	bip86Type := tapsdk.ScriptKeyTypeBIP86
	bip86Utxos, err := client.ListUtxos(ctx, &tapsdk.ListUtxosRequest{
		ScriptKeyType: &tapsdk.ScriptKeyTypeQuery{
			ExplicitType: &bip86Type,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("list BIP-86 asset UTXOs: %w", err)
	}
	uniqueType := tapsdk.ScriptKeyTypeUniquePedersen
	uniqueUtxos, err := client.ListUtxos(ctx, &tapsdk.ListUtxosRequest{
		ScriptKeyType: &tapsdk.ScriptKeyTypeQuery{
			ExplicitType: &uniqueType,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("list unique-pedersen asset UTXOs: %w",
			err)
	}
	held, err := client.ListUtxos(ctx, &tapsdk.ListUtxosRequest{
		ScriptKeyType: &tapsdk.ScriptKeyTypeQuery{AllTypes: true},
	})
	if err != nil {
		return nil, fmt.Errorf("list asset UTXOs: %w", err)
	}
	heldCounts := make(map[tapsdk.Outpoint]int, len(held))
	for _, utxo := range held {
		if utxo != nil {
			heldCounts[utxo.OutPoint] = len(utxo.Assets)
		}
	}

	spendableByOp := mergeSpendableUtxos(bip86Utxos, uniqueUtxos)

	candidates := make([]ownedAssetAnchor, 0, len(spendableByOp))
	for _, utxo := range spendableByOp {
		if utxo == nil || len(utxo.Assets) == 0 ||
			heldCounts[utxo.OutPoint] != len(utxo.Assets) {

			continue
		}

		anchor, ok := buildOwnedAssetAnchor(utxo, ref)
		if !ok {
			continue
		}
		candidates = append(candidates, anchor)
	}

	selected, err := selectOwnedAssetAnchors(candidates, amount)
	if err != nil {
		return nil, fmt.Errorf("select asset UTXOs holding %d units "+
			"of %s: %w", amount, assetRef, err)
	}

	var proofs [][]byte
	for _, anchor := range selected {
		for _, rec := range anchor.records {
			exported, err := client.ExportProof(
				ctx, tapsdk.AssetRefFromAssetID(rec.issuanceID),
				rec.scriptKey, &rec.outpoint,
			)
			if err != nil {
				return nil, fmt.Errorf("export asset proof "+
					"%v: %w", rec.outpoint, err)
			}
			if exported == nil || len(exported.RawProofFile) == 0 {
				return nil, fmt.Errorf("exported asset proof "+
					"%v is empty", rec.outpoint)
			}
			proofs = append(proofs, exported.RawProofFile)
		}
	}

	return proofs, nil
}

// mergeSpendableUtxos combines spendable UTXO listings (BIP-86 and
// UniquePedersen) by outpoint, deduplicating identical (issuanceID, scriptKey)
// records so multi-issuance change anchors are selectable alongside BIP-86
// anchors.
func mergeSpendableUtxos(
	sets ...map[string]*tapsdk.ManagedUtxo) []*tapsdk.ManagedUtxo {

	type assetKey struct {
		issuanceID tapsdk.AssetID
		scriptKey  tapsdk.PubKey
	}

	byOp := make(map[tapsdk.Outpoint]*tapsdk.ManagedUtxo)
	seen := make(map[tapsdk.Outpoint]map[assetKey]struct{})
	for _, set := range sets {
		for _, utxo := range set {
			if utxo == nil || len(utxo.Assets) == 0 {
				continue
			}
			merged := byOp[utxo.OutPoint]
			if merged == nil {
				merged = &tapsdk.ManagedUtxo{
					OutPoint: utxo.OutPoint,
				}
				byOp[utxo.OutPoint] = merged
				seen[utxo.OutPoint] = make(
					map[assetKey]struct{},
				)
			}
			for _, a := range utxo.Assets {
				if a == nil {
					continue
				}
				k := assetKey{
					issuanceID: a.Genesis.IssuanceID,
					scriptKey:  a.ScriptKey.PubKey,
				}
				if _, dup := seen[utxo.OutPoint][k]; dup {
					continue
				}
				seen[utxo.OutPoint][k] = struct{}{}
				merged.Assets = append(merged.Assets, a)
			}
		}
	}

	result := make([]*tapsdk.ManagedUtxo, 0, len(byOp))
	for _, utxo := range byOp {
		result = append(result, utxo)
	}

	return result
}

// buildOwnedAssetAnchor collects every record on utxo when every record is a
// non-zero holding of ref. Anchors carrying another asset are skipped so
// spending them cannot encounter passive assets.
func buildOwnedAssetAnchor(utxo *tapsdk.ManagedUtxo,
	ref tapsdk.AssetRef) (ownedAssetAnchor, bool) {

	var (
		records   = make([]ownedAssetRecord, 0, len(utxo.Assets))
		issuances = make(map[tapsdk.AssetID]struct{}, len(utxo.Assets))
		total     uint64
	)
	for _, asset := range utxo.Assets {
		if asset == nil || !asset.AssetRef.Equivalent(ref) ||
			asset.Amount == 0 {
			return ownedAssetAnchor{}, false
		}
		if total > math.MaxUint64-asset.Amount {
			return ownedAssetAnchor{}, false
		}
		total += asset.Amount
		issuances[asset.Genesis.IssuanceID] = struct{}{}
		records = append(records, ownedAssetRecord{
			outpoint:   utxo.OutPoint,
			issuanceID: asset.Genesis.IssuanceID,
			scriptKey:  asset.ScriptKey.PubKey,
			amount:     asset.Amount,
		})
	}

	slices.SortFunc(records, func(a, b ownedAssetRecord) int {
		if c := bytes.Compare(
			a.issuanceID[:], b.issuanceID[:],
		); c != 0 {
			return c
		}

		return bytes.Compare(a.scriptKey[:], b.scriptKey[:])
	})

	return ownedAssetAnchor{
		outpoint:  utxo.OutPoint,
		records:   records,
		amount:    total,
		issuances: len(issuances),
	}, true
}

// selectOwnedAssetAnchors picks the anchors that fund amount across any
// issuances of the asset: first the smallest single anchor covering amount,
// else a single-issuance pool if one covers amount within MaxTransitionInputs,
// else the largest anchors accumulated across issuances while keeping both the
// distinct issuance count and per-issuance input count within
// MaxTransitionInputs (so the resulting VTXO stays spendable in OOR transfers).
func selectOwnedAssetAnchors(candidates []ownedAssetAnchor,
	amount uint64) ([]ownedAssetAnchor, error) {

	if amount == 0 {
		return nil, fmt.Errorf("onboarding amount is required")
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no asset UTXO holds the asset alone")
	}

	// Deterministic ascending order by amount, fewest issuances, then
	// outpoint.
	ordered := slices.Clone(candidates)
	slices.SortFunc(ordered, func(a, b ownedAssetAnchor) int {
		if a.amount != b.amount {
			if a.amount < b.amount {
				return -1
			}

			return 1
		}
		if a.issuances != b.issuances {
			return a.issuances - b.issuances
		}
		if c := bytes.Compare(
			a.outpoint.Txid[:], b.outpoint.Txid[:],
		); c != 0 {
			return c
		}

		return int(a.outpoint.Index) - int(b.outpoint.Index)
	})

	// Prefer a single anchor that covers the requested amount on its own.
	for idx := range ordered {
		if ordered[idx].amount >= amount {
			if err := checkAnchorIssuanceLimits(
				ordered[idx : idx+1],
			); err != nil {

				continue
			}

			return ordered[idx : idx+1 : idx+1], nil
		}
	}

	// Next prefer a single issuance that covers amount within
	// MaxTransitionInputs, minimizing distinct issuances and avoiding a
	// fragmented issuance's small anchors crowding out a clean cover.
	if singleIssuance := selectSingleIssuancePool(ordered, amount); len(
		singleIssuance,
	) > 0 {
		return singleIssuance, nil
	}

	// Otherwise accumulate the largest anchors first so both the distinct
	// issuance count and each issuance's input count stay within
	// MaxTransitionInputs.
	var (
		selected       []ownedAssetAnchor
		issuanceCounts = make(map[tapsdk.AssetID]int)
		total          uint64
		skippedByLimit bool
		availableTotal uint64
	)
	for idx := len(ordered) - 1; idx >= 0; idx-- {
		anchor := ordered[idx]
		if availableTotal > math.MaxUint64-anchor.amount {
			return nil, fmt.Errorf("asset amounts overflow")
		}
		availableTotal += anchor.amount

		if exceedsIssuanceLimit(issuanceCounts, anchor.records) {
			skippedByLimit = true
			continue
		}
		for _, rec := range anchor.records {
			issuanceCounts[rec.issuanceID]++
		}
		selected = append(selected, anchor)
		total += anchor.amount
		if total >= amount {
			return selected, nil
		}
	}
	if skippedByLimit && availableTotal >= amount {
		return nil, fmt.Errorf("%w: wallet holds %d units across more "+
			"than %d issuances or inputs per issuance",
			ErrTooManyTransitionInputs, availableTotal,
			MaxTransitionInputs)
	}

	return nil, fmt.Errorf("asset wallet holds at most %d units, need %d",
		availableTotal, amount)
}

// selectSingleIssuancePool returns the smallest-count single-issuance anchor
// set (largest anchors first within that issuance) that covers amount within
// MaxTransitionInputs, or nil if no single issuance can cover amount alone.
func selectSingleIssuancePool(ordered []ownedAssetAnchor,
	amount uint64) []ownedAssetAnchor {

	byIssuance := make(map[tapsdk.AssetID][]ownedAssetAnchor)
	issuanceOrder := make([]tapsdk.AssetID, 0)
	for _, anchor := range ordered {
		if anchor.issuances != 1 || len(anchor.records) == 0 {
			continue
		}
		id := anchor.records[0].issuanceID
		if _, exists := byIssuance[id]; !exists {
			issuanceOrder = append(issuanceOrder, id)
		}
		byIssuance[id] = append(byIssuance[id], anchor)
	}
	slices.SortFunc(issuanceOrder, func(a, b tapsdk.AssetID) int {
		return bytes.Compare(a[:], b[:])
	})

	var best []ownedAssetAnchor
	for _, id := range issuanceOrder {
		pool := byIssuance[id]
		var (
			picked []ownedAssetAnchor
			total  uint64
			inputs int
		)
		for idx := len(pool) - 1; idx >= 0; idx-- {
			anchor := pool[idx]
			if inputs+len(anchor.records) > MaxTransitionInputs {
				break
			}
			inputs += len(anchor.records)
			picked = append(picked, anchor)
			if total > math.MaxUint64-anchor.amount {
				total = math.MaxUint64
			} else {
				total += anchor.amount
			}
			if total >= amount {
				if len(best) == 0 || len(picked) < len(best) {
					best = picked
				}

				break
			}
		}
	}

	return best
}

// exceedsIssuanceLimit reports whether adding records would push either the
// distinct issuance count or any single issuance's input count past
// MaxTransitionInputs.
func exceedsIssuanceLimit(counts map[tapsdk.AssetID]int,
	records []ownedAssetRecord) bool {

	added := make(map[tapsdk.AssetID]int, len(records))
	newIssuances := 0
	for _, rec := range records {
		if counts[rec.issuanceID] == 0 && added[rec.issuanceID] == 0 {
			newIssuances++
		}
		added[rec.issuanceID]++
		if counts[rec.issuanceID]+added[rec.issuanceID] >
			MaxTransitionInputs {
			return true
		}
	}

	return len(counts)+newIssuances > MaxTransitionInputs
}

// checkAnchorIssuanceLimits verifies that a candidate anchor selection stays
// within MaxTransitionInputs both in distinct issuances and per issuance.
func checkAnchorIssuanceLimits(anchors []ownedAssetAnchor) error {
	counts := make(map[tapsdk.AssetID]int)
	for _, anchor := range anchors {
		for _, rec := range anchor.records {
			counts[rec.issuanceID]++
			if counts[rec.issuanceID] > MaxTransitionInputs {
				return fmt.Errorf("%w: issuance %x exceeds %d",
					ErrTooManyTransitionInputs,
					rec.issuanceID[:], MaxTransitionInputs)
			}
		}
	}
	if len(counts) > MaxTransitionInputs {
		return fmt.Errorf("%w: %d issuances exceeds %d",
			ErrTooManyTransitionInputs, len(counts),
			MaxTransitionInputs)
	}

	return nil
}

// ExportOnboardedProofs exports every confirmed proof file anchored in an
// onboarding output (one per issuance) along with the anchor confirmation
// height. An unconfirmed transfer returns ErrOnboardedProofPending.
func ExportOnboardedProofs(ctx context.Context, client onboardingProofClient,
	outpoint wire.OutPoint) ([]OnboardedProof, uint32, error) {

	if client == nil {
		return nil, 0, fmt.Errorf("asset backend client is required")
	}

	transfers, err := client.ListTransfers(
		ctx, &tapsdk.ListTransfersRequest{
			AnchorTxid: outpoint.Hash.String(),
		},
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list asset transfers: %w", err)
	}

	target := sdkOutpoint(outpoint)
	var (
		found  []*tapsdk.TransferOutput
		height uint32
	)
	for _, transfer := range transfers {
		if transfer == nil ||
			transfer.AnchorTxid != outpoint.Hash.String() {

			continue
		}
		for idx := range transfer.Outputs {
			output := &transfer.Outputs[idx]
			if output.AnchorOutpoint != target {
				continue
			}
			if transfer.AnchorTxBlockHash == ([32]byte{}) {
				return nil, 0, ErrOnboardedProofPending
			}
			found = append(found, output)
			height = transfer.AnchorTxBlockHeight
		}
	}
	if len(found) == 0 {
		return nil, 0, fmt.Errorf("no asset transfer creates %v",
			outpoint)
	}

	slices.SortFunc(found, func(a, b *tapsdk.TransferOutput) int {
		if c := bytes.Compare(
			a.IssuanceID[:], b.IssuanceID[:],
		); c != 0 {
			return c
		}

		return bytes.Compare(a.ScriptKey[:], b.ScriptKey[:])
	})

	seen := make(map[tapsdk.AssetID]struct{}, len(found))
	proofs := make([]OnboardedProof, 0, len(found))
	for _, out := range found {
		if _, ok := seen[out.IssuanceID]; ok {
			return nil, 0, fmt.Errorf("onboarding output %v "+
				"repeats issuance %x", outpoint,
				out.IssuanceID[:])
		}
		seen[out.IssuanceID] = struct{}{}

		exported, err := client.ExportProof(
			ctx, tapsdk.AssetRefFromAssetID(out.IssuanceID),
			out.ScriptKey, &out.AnchorOutpoint,
		)
		if err != nil {
			return nil, 0, fmt.Errorf("export onboarded proof for "+
				"issuance %x: %w", out.IssuanceID[:], err)
		}
		if exported == nil || len(exported.RawProofFile) == 0 {
			return nil, 0, fmt.Errorf("exported onboarded proof "+
				"for issuance %x is empty", out.IssuanceID[:])
		}
		proofs = append(proofs, OnboardedProof{
			IssuanceID: out.IssuanceID,
			ScriptKey:  out.ScriptKey,
			Amount:     out.Amount,
			ProofFile:  exported.RawProofFile,
		})
	}

	return proofs, height, nil
}
