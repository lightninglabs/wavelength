package waved

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/google/uuid"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/customanchor"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/tapassets"
	"github.com/lightninglabs/wavelength/unroll"
	"github.com/lightninglabs/wavelength/vhtlcrecovery/unrollpolicy"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
)

const (
	// assetVTXOClaimJournalPrefix keys VTXO claims in the claim journal.
	assetVTXOClaimJournalPrefix = "vtxo/"

	// assetVTXOClaimChainTimeout bounds the lookup of the blocks that
	// confirmed an asset VTXO's tree path. The unroll actor retries a
	// timed-out claim at the next block.
	assetVTXOClaimChainTimeout = time.Minute
)

// assetVTXOClaimer claims the asset VTXOs whose exit leaf has matured for the
// unroll subsystem. It proves the asset from the VTXO's sealed package, with
// the blocks that confirmed its tree path, and claims directly to the external
// Taproot Assets V2 address recorded for the VTXO (or configured via
// assets.defaultexitaddress).
type assetVTXOClaimer struct {
	claimer            assetClaimer
	chainSource        chainSourceRef
	exitPolicyResolver unroll.ExitSpendPolicyResolver
	destStore          tapassets.Store
	defaultExitAddr    func(context.Context, string) (string, error)
}

// ClaimAssetVTXO spends an asset VTXO through its owner's exit leaf into the
// asset wallet. The claim journal returns the same claim for every call.
func (c *assetVTXOClaimer) ClaimAssetVTXO(ctx context.Context,
	req unroll.AssetClaimRequest) (*wire.MsgTx, error) {

	request, err := c.claimRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	result, err := c.claimer.Claim(ctx, request)
	if err != nil {
		if isPermanentClaimerErr(err) {
			return nil, fmt.Errorf("%w: %w",
				unroll.ErrAssetClaimPermanent, err)
		}

		return nil, err
	}

	return result.Tx, nil
}

// isPermanentClaimerErr reports whether a tapassets.Claimer error is a
// deterministic witness or journal-conflict failure that cannot succeed on
// retry without changing the request or state.
func isPermanentClaimerErr(err error) bool {
	return errors.Is(err, tapassets.ErrClaimWitnessInvalid) ||
		errors.Is(err, tapassets.ErrClaimJournalConflict)
}

// resolvedAssetExitSpend holds the exit spend path and signing key resolved
// for one asset VTXO claim.
type resolvedAssetExitSpend struct {
	spendPath *arkscript.SpendPath
	ownerKey  keychain.KeyDescriptor
}

// resolveAssetExitSpend returns the composed exit spend path and owner signing
// key for an asset VTXO claim. Standard VTXO exits use the composed standard
// exit leaf; custom exit policies (such as vHTLC recovery) resolve their
// composed spend path through exitPolicyResolver and enforce CLTV maturity.
func (c *assetVTXOClaimer) resolveAssetExitSpend(ctx context.Context,
	req unroll.AssetClaimRequest, output *wire.TxOut) (
	resolvedAssetExitSpend, error) {

	desc := req.VTXO
	if req.ExitPolicyKind == "" ||
		req.ExitPolicyKind == unroll.StandardVTXOTimeoutExitPolicyKind {

		if desc.ClientKey.PubKey == nil || desc.OperatorKey == nil {
			return resolvedAssetExitSpend{}, fmt.Errorf("%w: VTXO "+
				"%v has no exit keys",
				unroll.ErrAssetClaimPermanent, desc.Outpoint)
		}
		exitSpend, err := arkscript.ComposedBoardingExitSpend(
			desc.ClientKey.PubKey, desc.OperatorKey,
			desc.RelativeExpiry, *desc.TaprootAssetRoot,
		)
		if err != nil {
			return resolvedAssetExitSpend{}, fmt.Errorf("%w: %w",
				unroll.ErrAssetClaimPermanent, err)
		}

		return resolvedAssetExitSpend{
			spendPath: exitSpend,
			ownerKey:  desc.ClientKey,
		}, nil
	}

	if c.exitPolicyResolver == nil {
		return resolvedAssetExitSpend{}, fmt.Errorf("%w: exit spend "+
			"policy resolver required for %s",
			unroll.ErrAssetClaimPermanent, req.ExitPolicyKind)
	}
	policy, err := c.exitPolicyResolver.ResolveExitSpendPolicy(
		ctx, unroll.ExitSpendPolicyRequest{
			Kind: req.ExitPolicyKind,
			Ref:  req.ExitPolicyRef,
		},
	)
	if err != nil {
		if errors.Is(err, db.ErrVHTLCRecoveryJobNotFound) ||
			errors.Is(err, unrollpolicy.ErrExitPolicyInvalid) {
			return resolvedAssetExitSpend{}, fmt.Errorf("%w: %w",
				unroll.ErrAssetClaimPermanent, err)
		}

		return resolvedAssetExitSpend{}, err
	}
	if err := policy.ValidateTarget(output); err != nil {
		return resolvedAssetExitSpend{}, fmt.Errorf("%w: %w",
			unroll.ErrAssetClaimPermanent, err)
	}
	provider, ok := policy.(unroll.AssetExitSpendPolicy)
	if !ok {
		return resolvedAssetExitSpend{}, fmt.Errorf("%w: exit policy "+
			"%s does not support asset claims",
			unroll.ErrAssetClaimPermanent, req.ExitPolicyKind)
	}
	exitSpend := provider.ExitSpendPath()
	ownerKey := provider.SignerKeyDescriptor()
	if exitSpend == nil || ownerKey.PubKey == nil {
		return resolvedAssetExitSpend{}, fmt.Errorf("%w: exit policy "+
			"%s returned incomplete asset spend",
			unroll.ErrAssetClaimPermanent, req.ExitPolicyKind)
	}
	if lockTime := policy.RequiredLockTime(); lockTime > 0 &&
		(req.CurrentHeight <= 0 ||
			uint32(req.CurrentHeight) < lockTime) {
		return resolvedAssetExitSpend{}, fmt.Errorf("%w: locktime %d "+
			"> current height %d", unroll.ErrExitSpendNotMatured,
			lockTime, req.CurrentHeight)
	}

	return resolvedAssetExitSpend{
		spendPath: exitSpend,
		ownerKey:  ownerKey,
	}, nil
}

// claimRequest builds the claim of an asset VTXO: the leaf spent through its
// exit leaf, composed with the asset root, and the proof of each issuance it
// holds confirmed by the blocks of the VTXO's tree path.
func (c *assetVTXOClaimer) claimRequest(ctx context.Context,
	req unroll.AssetClaimRequest) (*tapassets.ClaimRequest, error) {

	desc := req.VTXO
	switch {
	case desc == nil:
		return nil, fmt.Errorf("%w: asset VTXO descriptor is required",
			unroll.ErrAssetClaimPermanent)

	case desc.TaprootAssetRoot == nil || desc.TaprootAssetRef == "" ||
		desc.TaprootAssetAmount == 0 ||
		len(desc.TaprootAssetSealedPackage) == 0:
		return nil, fmt.Errorf("%w: VTXO %v carries no asset state",
			unroll.ErrAssetClaimPermanent, desc.Outpoint)
	}

	output := wire.NewTxOut(int64(desc.Amount), desc.PkScript)
	resolved, err := c.resolveAssetExitSpend(ctx, req, output)
	if err != nil {
		return nil, err
	}

	// Resolve the destination address before performing proof-path block
	// lookups so a parked standard exit does not re-query chain blocks on
	// every new block. Non-standard exit policies (such as vHTLC recovery,
	// where the counterparty's refund path is racing against our claim)
	// must never silently park; fail permanently instead.
	destAddr, err := c.resolveDestinationAddress(
		ctx, desc.Outpoint, desc.TaprootAssetRef,
	)
	if err != nil {
		isStandardPolicy := req.ExitPolicyKind == "" ||
			req.ExitPolicyKind ==
				unroll.StandardVTXOTimeoutExitPolicyKind
		if !isStandardPolicy &&
			errors.Is(err, unroll.ErrAssetDestinationRequired) {
			return nil, fmt.Errorf("%w: %w",
				unroll.ErrAssetClaimPermanent, err)
		}

		return nil, err
	}

	sources, err := tapassets.DecodeAssetVTXOClaimInputs(
		desc.TaprootAssetSealedPackage, desc.Outpoint,
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", unroll.ErrAssetClaimPermanent,
			err)
	}
	anchors, err := claimAnchorTransactions(sources)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", unroll.ErrAssetClaimPermanent,
			err)
	}
	confirmations, err := c.anchorConfirmations(
		ctx, anchors, req.HeightHint,
	)
	if err != nil {
		return nil, err
	}

	var total uint64
	inputs := make([]tapassets.ClaimInput, len(sources))
	for idx, source := range sources {
		proofFile, err := source.ProofPath.ConfirmProofFile(
			confirmations,
		)
		if err != nil {
			return nil, fmt.Errorf("%w: confirm asset VTXO proof "+
				"%d: %w", unroll.ErrAssetClaimPermanent, idx,
				err)
		}
		inputs[idx] = tapassets.ClaimInput{
			Amount:        source.Amount,
			ProofFile:     proofFile,
			OPTrueWitness: source.OPTrueWitness,
		}
		if source.Amount > math.MaxUint64-total {
			return nil, fmt.Errorf("%w: VTXO %v asset amount "+
				"overflow", unroll.ErrAssetClaimPermanent,
				desc.Outpoint)
		}
		total += source.Amount
	}
	if total != desc.TaprootAssetAmount {
		return nil, fmt.Errorf("%w: VTXO %v package holds %d units, "+
			"descriptor %d", unroll.ErrAssetClaimPermanent,
			desc.Outpoint, total, desc.TaprootAssetAmount)
	}

	reqID := assetVTXOClaimJournalPrefix + desc.Outpoint.String()

	return &tapassets.ClaimRequest{
		RequestID:          reqID,
		Outpoint:           desc.Outpoint,
		Output:             output,
		ExitSpend:          resolved.spendPath,
		OwnerKey:           resolved.ownerKey,
		AssetRef:           tapsdk.AssetRef(desc.TaprootAssetRef),
		DestinationAddress: destAddr,
		Inputs:             inputs,
	}, nil
}

// claimAnchorTransactions lists the anchor transactions of every piece's
// proof path once each.
func claimAnchorTransactions(sources []tapassets.AssetVTXOClaimInput) (
	[]*wire.MsgTx, error) {

	var anchors []*wire.MsgTx
	seen := make(map[chainhash.Hash]struct{})
	for idx, source := range sources {
		pathAnchors, err := source.ProofPath.AnchorTransactions()
		if err != nil {
			return nil, fmt.Errorf("asset VTXO proof path %d: %w",
				idx, err)
		}
		for _, anchor := range pathAnchors {
			txid := anchor.TxHash()
			if _, ok := seen[txid]; ok {
				continue
			}
			seen[txid] = struct{}{}
			anchors = append(anchors, anchor)
		}
	}

	return anchors, nil
}

// anchorConfirmations reads the block that confirmed each anchor transaction.
func (c *assetVTXOClaimer) anchorConfirmations(ctx context.Context,
	anchors []*wire.MsgTx, heightHint uint32) (
	map[tapsdk.Hash]customanchor.AnchorConfirmation, error) {

	if c.chainSource == nil {
		return nil, fmt.Errorf("chain source is required")
	}

	ctx, cancel := context.WithTimeout(ctx, assetVTXOClaimChainTimeout)
	defer cancel()

	confirmations := make(
		map[tapsdk.Hash]customanchor.AnchorConfirmation, len(anchors),
	)
	for _, anchor := range anchors {
		if len(anchor.TxOut) == 0 {
			return nil, fmt.Errorf("anchor transaction %v has "+
				"no outputs", anchor.TxHash())
		}
		txid := anchor.TxHash()
		confirmation, err := c.confirmedBlock(
			ctx, txid, anchor.TxOut[0].PkScript, heightHint,
		)
		if err != nil {
			return nil, fmt.Errorf("read the block of anchor "+
				"transaction %v: %w", txid, err)
		}
		confirmations[tapsdk.Hash(txid)] = confirmation
	}

	return confirmations, nil
}

// confirmedBlock waits for one transaction's confirmation with its block.
func (c *assetVTXOClaimer) confirmedBlock(ctx context.Context,
	txid chainhash.Hash, pkScript []byte, heightHint uint32) (
	customanchor.AnchorConfirmation, error) {

	var empty customanchor.AnchorConfirmation

	callerID := "asset-claim-" + uuid.NewString()
	defer unregisterExpiryConfirmation(
		ctx, c.chainSource, callerID, txid, pkScript,
	)

	response, err := c.chainSource.Ask(
		ctx, &chainsource.RegisterConfRequest{
			CallerID:     callerID,
			Txid:         &txid,
			PkScript:     pkScript,
			TargetConfs:  1,
			HeightHint:   heightHint,
			IncludeBlock: true,
			NotifyActor:  fn.None[confRef](),
		},
	).Await(ctx).Unpack()
	if err != nil {
		return empty, err
	}
	registered, ok := response.(*confirmationRegistration)
	if !ok || registered.Future == nil {
		return empty, fmt.Errorf("unexpected response %T", response)
	}

	confirmation, err := registered.Future.Await(ctx).Unpack()
	if err != nil {
		return empty, err
	}
	if confirmation.Block == nil || confirmation.BlockHeight <= 0 {
		return empty, fmt.Errorf("confirmation carries no block")
	}

	var block bytes.Buffer
	if err := confirmation.Block.Serialize(&block); err != nil {
		return empty, err
	}

	return customanchor.AnchorConfirmation{
		BlockHeight: uint32(confirmation.BlockHeight),
		Block:       block.Bytes(),
	}, nil
}

// unrollAssetClaimer returns the claimer the unroll subsystem hands matured
// asset VTXOs to, or nil when assets are disabled.
func (s *Server) unrollAssetClaimer(chainSource chainSourceRef,
	resolver unroll.ExitSpendPolicyResolver) unroll.AssetClaimer {

	if s.assetClaimer == nil {
		return nil
	}

	return &assetVTXOClaimer{
		claimer:            s.assetClaimer,
		chainSource:        chainSource,
		exitPolicyResolver: resolver,
		destStore:          s.assetJournal,
		defaultExitAddr:    s.resolveDefaultAssetExitAddress,
	}
}

// resolveDestinationAddress returns the external Taproot Assets V2 address for
// an exiting asset VTXO: first the per-VTXO destination stored via Unroll/Exit,
// then any matching configured assets.defaultexitaddress. If neither is set,
// it returns unroll.ErrAssetDestinationRequired so the job parks safely with
// the leaf confirmed on-chain until the user supplies a destination.
//
// A default it falls back to is stored as the VTXO's destination before it is
// returned. The claim journal binds the destination of the first attempt, so
// a later attempt must resolve the same address: without the pin, a config
// change made the next attempt conflict with the journal, and an Unroll
// naming another address passed the guard that refuses a change once a claim
// is journaled, since that guard compares against the stored destination.
func (c *assetVTXOClaimer) resolveDestinationAddress(ctx context.Context,
	outpoint wire.OutPoint, assetRef string) (string, error) {

	key := vtxoClaimDestPrefix + outpoint.String()
	if c.destStore != nil {
		raw, err := c.destStore.Load(ctx, key)
		if err == nil && len(raw) != 0 {
			return string(raw), nil
		}
		if err != nil && !errors.Is(err, tapassets.ErrStoreNotFound) {
			return "", fmt.Errorf("load asset VTXO %v destination "+
				"address: %w", outpoint, err)
		}
	}
	if c.defaultExitAddr != nil {
		addr, err := c.defaultExitAddr(ctx, assetRef)
		if err != nil {
			return "", fmt.Errorf("resolve default exit address "+
				"for %v: %w", outpoint, err)
		}
		if addr != "" {
			if c.destStore != nil {
				err := c.destStore.Store(ctx, key, []byte(addr))
				if err != nil {
					return "", fmt.Errorf("pin default "+
						"exit address for %v: %w",
						outpoint, err)
				}
			}

			return addr, nil
		}
	}

	return "", fmt.Errorf("%w: asset VTXO %v has no recorded exit "+
		"destination address", unroll.ErrAssetDestinationRequired,
		outpoint)
}
