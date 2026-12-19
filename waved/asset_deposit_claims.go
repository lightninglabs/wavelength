package waved

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/round"
	"github.com/lightninglabs/wavelength/tapassets"
	"github.com/lightninglabs/wavelength/txconfirm"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// assetClaimJournalPrefix keys deposit claims in the claim journal.
	assetClaimJournalPrefix = "deposit/"

	// assetClaimSubscriberName names the actor that wakes the deposit
	// watcher when txconfirm reports on a claim.
	assetClaimSubscriberName = "asset-deposit-claims"

	// claimFinalityDepth is the depth at which a claim is final. txconfirm
	// stops following a transaction through reorgs at the same depth.
	claimFinalityDepth = chainsource.DefaultFinalityDepth
)

// assetDepositClaimStore persists deposit claims.
type assetDepositClaimStore interface {
	CreateAssetDepositClaim(context.Context, string,
		chainhash.Hash) (*db.AssetDepositClaim, error)

	GetAssetDepositClaim(context.Context,
		string) (*db.AssetDepositClaim, error)

	ListAssetDepositClaimsByStatus(context.Context,
		db.AssetDepositClaimStatus) ([]*db.AssetDepositClaim, error)

	MarkAssetDepositClaimed(context.Context, string) error

	DeleteAssetDepositClaim(context.Context, string) error
}

// assetClaimer claims a composed output to an external Taproot Assets V2
// address. Prepare signs the claim without recording it in the backend, Claim
// records it, and HasJournal reports whether a claim journal already exists.
type assetClaimer interface {
	Prepare(context.Context,
		*tapassets.ClaimRequest) (*tapassets.ClaimResult, error)

	Claim(context.Context,
		*tapassets.ClaimRequest) (*tapassets.ClaimResult, error)

	HasJournal(context.Context, string) (bool, error)
}

// claimReserver reserves a deposit for a claim with the round actor, which
// refuses while a round holds the deposit.
type claimReserver func(context.Context, wire.OutPoint) error

// claimNotifications receives txconfirm notifications for deposit claims.
type claimNotifications = actor.TellOnlyRef[txconfirm.Notification]

// claimBroadcaster confirms a zero-fee claim with a CPFP child.
type claimBroadcaster func(context.Context, *wire.MsgTx, uint32) error

// claimUntracker stops txconfirm tracking a claim transaction.
type claimUntracker func(context.Context, chainhash.Hash) error

// claimTransferDropper removes the asset engine's pending transfer for a claim
// transaction. Removing a transfer that is not recorded succeeds, and one that
// has advanced past pending fails with db.ErrAssetTransferAdvanced.
type claimTransferDropper func(context.Context, chainhash.Hash) error

// blockHashReader returns the hash of the best chain's block at a height.
type blockHashReader func(context.Context, uint32) (chainhash.Hash, error)

// Claim spends a confirmed deposit that no round holds through its owner's
// exit leaf, once the exit delay has passed, directly to destinationAddress
// (an external Taproot Assets V2 address with automatic courier delivery).
// A retry resumes the journaled claim.
func (d *assetDepositService) Claim(ctx context.Context, requestID,
	destinationAddress string) (*db.AssetDeposit, error) {

	if requestID == "" {
		return nil, status.Error(
			codes.InvalidArgument, "request_id is required",
		)
	}
	if destinationAddress == "" {
		return nil, status.Error(
			codes.InvalidArgument,
			"destination_address is required",
		)
	}
	if d.claims == nil || d.claimer == nil || d.broadcastClaim == nil ||
		d.reserveClaim == nil {
		return nil, status.Error(
			codes.FailedPrecondition,
			"asset deposit claims are not available",
		)
	}

	d.claimMu.Lock()
	defer d.claimMu.Unlock()

	deposit, err := d.store.GetAssetDeposit(ctx, requestID)
	if errors.Is(err, db.ErrAssetDepositNotFound) {
		return nil, status.Errorf(codes.NotFound, "asset deposit %s "+
			"not found", requestID)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load asset "+
			"deposit: %v", err)
	}
	if deposit.Status != db.AssetDepositConfirmed ||
		deposit.Output == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "asset "+
			"deposit %s is %s, not confirmed", requestID,
			deposit.Status)
	}
	ownAddrs, err := loadBoardingAddrStrings(ctx, d.journal)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load boarding "+
			"addresses: %v", err)
	}
	if err := validateExternalV2Destination(
		ctx, d.backend, destinationAddress, deposit.Request.AssetRef,
		deposit.Request.AssetAmount, ownAddrs...,
	); err != nil {
		return nil, err
	}

	claim, err := d.ClaimOf(ctx, requestID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load asset deposit "+
			"claim: %v", err)
	}
	if claim != nil && claim.Status == db.AssetDepositClaimed {
		return deposit, nil
	}

	// A round the client signed but has not seen confirm does not hold
	// the deposit back. The operator holds the input signature and may
	// never broadcast or answer, so waiting on it could lock the deposit
	// past its exit. A claim, which checkClaimable allows only once the
	// exit leaf opens, spends the same outpoint as the round's commitment,
	// so at most one of them confirms. A confirmed round has spent the
	// deposit.
	roundID, roundStatus, err := d.store.AssetDepositRoundStatus(
		ctx, requestID,
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load asset deposit "+
			"round: %v", err)
	}
	if roundID != "" && roundStatus != db.RoundStatusInputSigSent {
		return nil, status.Errorf(codes.FailedPrecondition, "asset "+
			"deposit %s is held by round %s", requestID, roundID)
	}
	deposit, err = d.withCurrentProof(ctx, deposit)
	if err != nil {
		return nil, err
	}
	if err := d.checkClaimable(ctx, deposit); err != nil {
		return nil, err
	}

	// A claim journal without a claim row means an earlier attempt
	// prepared the claim and stopped before recording it, for example
	// because a round held the deposit. The journal binds that attempt's
	// destination, so a retry is held to it as a recorded claim is;
	// otherwise a new destination reaches Prepare and fails there as an
	// internal journal conflict.
	pinned := claim != nil
	if !pinned {
		pinned, err = d.claimer.HasJournal(
			ctx, assetClaimJournalPrefix+requestID,
		)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "check "+
				"asset deposit claim journal: %v", err)
		}
	}

	// Pin the destination address only after eligibility checks pass and
	// right before recording/resuming the claim, so an early or refused
	// attempt never locks the deposit to an unintended address.
	if err := d.pinDepositClaimDestination(
		ctx, requestID, destinationAddress, pinned,
	); err != nil {
		return nil, err
	}

	// The claim is recorded before the asset backend learns of it, so
	// the watcher resumes every claim the backend may hold after a
	// restart.
	if claim == nil {
		if err := d.recordClaim(
			ctx, deposit, destinationAddress,
		); err != nil {
			return nil, err
		}
	}

	result, err := d.resumeClaim(ctx, deposit, destinationAddress)
	if err != nil {
		return nil, err
	}

	return deposit, d.trackClaim(ctx, deposit, result.Tx)
}

func (d *assetDepositService) pinDepositClaimDestination(ctx context.Context,
	requestID, destAddr string, alreadyRecorded bool) error {

	if d.journal == nil {
		return nil
	}
	key := depositClaimDestPrefix + requestID
	if alreadyRecorded {
		existing, err := d.journal.Load(ctx, key)
		if err == nil && len(existing) != 0 {
			if string(existing) == destAddr {
				return nil
			}

			return status.Errorf(codes.AlreadyExists, "asset "+
				"deposit %s claim already recorded for "+
				"another destination", requestID)
		}
		if err != nil && !errors.Is(err, tapassets.ErrStoreNotFound) {
			return status.Errorf(codes.Internal, "load deposit "+
				"claim destination: %v", err)
		}
	}
	if err := d.journal.Store(ctx, key, []byte(destAddr)); err != nil {
		return status.Errorf(codes.Internal, "store deposit claim "+
			"destination: %v", err)
	}

	return nil
}

func (d *assetDepositService) loadDepositClaimDestination(ctx context.Context,
	requestID string) (string, error) {

	if d.journal == nil {
		return "", nil
	}
	raw, err := d.journal.Load(ctx, depositClaimDestPrefix+requestID)
	if errors.Is(err, tapassets.ErrStoreNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}

	return string(raw), nil
}

// withCurrentProof refreshes the confirmed proof files and confirmation height
// for a direct V2 boarding deposit from the asset backend's current UTXO
// inventory and address receive events. If the UTXO was already spent by an
// in-flight claim broadcast, it returns the stored confirmed deposit so the
// journaled claim can be retracked.
func (d *assetDepositService) withCurrentProof(ctx context.Context,
	deposit *db.AssetDeposit) (*db.AssetDeposit, error) {

	utxos, err := d.backend.ListUtxos(ctx, &tapsdk.ListUtxosRequest{
		ScriptKeyType: &tapsdk.ScriptKeyTypeQuery{AllTypes: true},
	})
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "list asset "+
			"UTXOs: %v", err)
	}
	utxo := findManagedUtxo(utxos, deposit.Output.Outpoint)
	if utxo == nil {
		return deposit, nil
	}

	sdkOp := tapsdk.Outpoint{
		Txid:  deposit.Output.Outpoint.Hash,
		Index: deposit.Output.Outpoint.Index,
	}
	proofs := make([]exportedLeafProof, 0, len(utxo.Assets))
	for _, held := range utxo.Assets {
		if held == nil {
			continue
		}
		exported, err := d.backend.ExportProof(
			ctx, tapsdk.AssetRefFromAssetID(
				held.Genesis.IssuanceID,
			),
			held.ScriptKey.PubKey,
			&sdkOp,
		)
		if err != nil {
			return nil, status.Errorf(codes.Unavailable, "export "+
				"direct deposit %s proof: %v",
				deposit.Request.RequestID, err)
		}
		if exported == nil || len(exported.RawProofFile) == 0 {
			return nil, status.Errorf(codes.Internal, "direct "+
				"deposit %s exported an empty proof",
				deposit.Request.RequestID)
		}
		proofs = append(proofs, exportedLeafProof{
			IssuanceID: held.Genesis.IssuanceID,
			ScriptKey:  held.ScriptKey.PubKey,
			Amount:     held.Amount,
			ProofFile:  exported.RawProofFile,
		})
	}
	leaves, err := attachConfirmedLeafProofs(deposit, proofs)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "match direct "+
			"deposit %s proofs: %v", deposit.Request.RequestID, err)
	}

	current := *deposit
	output := *deposit.Output
	output.Leaves = leaves
	current.Output = &output
	current.ProofFile = leaves[0].ProofFile

	// Refresh ConfirmedHeight from the backend's current receive events so
	// a reorganization that moved the deposit to another block updates the
	// exit-delay maturity check.
	if events, err := d.backend.AddrReceives(
		ctx, &tapsdk.AddressReceivesQuery{
			Direction: tapsdk.SortAscending,
		},
	); err == nil {

		var latestHeight uint32
		completed := tapsdk.AddressEventStatusCompleted
		for _, ev := range events {
			if ev == nil || ev.Status != completed {
				continue
			}
			evOp, err := parseOutpointString(ev.Outpoint)
			if err != nil || evOp != deposit.Output.Outpoint {
				continue
			}
			if ev.ConfirmationHeight > latestHeight {
				latestHeight = ev.ConfirmationHeight
			}
		}
		if latestHeight > 0 {
			current.ConfirmedHeight = latestHeight
		}
	}

	return &current, nil
}

// checkClaimable fails unless the asset backend credits a claimed asset and
// the deposit's exit leaf is open.
func (d *assetDepositService) checkClaimable(ctx context.Context,
	deposit *db.AssetDeposit) error {

	info, err := d.backend.GetInfo(ctx)
	if err != nil || info == nil {
		return status.Errorf(codes.Unavailable, "read asset backend "+
			"info: %v", err)
	}
	// The exit leaf's relative timelock lets the claim into the block
	// at confirmed_height + exit_delay at the earliest.
	mature := uint64(deposit.ConfirmedHeight) +
		uint64(deposit.Request.ExitDelay)
	if uint64(info.BlockHeight)+1 < mature {
		return status.Errorf(codes.FailedPrecondition, "asset deposit "+
			"%s can be claimed from height %d",
			deposit.Request.RequestID, mature)
	}

	return nil
}

// recordClaim signs a deposit's claim, reserves the deposit against round
// boarding, and records the claim.
func (d *assetDepositService) recordClaim(ctx context.Context,
	deposit *db.AssetDeposit, destinationAddress string) error {

	requestID := deposit.Request.RequestID
	request, err := depositClaimRequest(deposit, destinationAddress)
	if err != nil {
		return status.Errorf(codes.Internal, "build asset deposit "+
			"claim: %v", err)
	}
	prepared, err := d.claimer.Prepare(ctx, request)
	if err != nil {
		return status.Errorf(codes.Internal, "prepare asset deposit "+
			"claim: %v", err)
	}

	err = d.reserveClaim(ctx, deposit.Output.Outpoint)
	if errors.Is(err, round.ErrBoardingInFlight) {
		return status.Errorf(codes.FailedPrecondition, "asset deposit "+
			"%s is in a round", requestID)
	}
	if err != nil {
		return status.Errorf(codes.Unavailable, "reserve asset "+
			"deposit %s: %v", requestID, err)
	}

	_, err = d.claims.CreateAssetDepositClaim(
		ctx, requestID, prepared.Tx.TxHash(),
	)
	if err != nil {
		return status.Errorf(codes.Internal, "record asset deposit "+
			"claim: %v", err)
	}

	return nil
}

// ClaimOf returns the claim of a deposit, or nil when it has none.
func (d *assetDepositService) ClaimOf(ctx context.Context, requestID string) (
	*db.AssetDepositClaim, error) {

	if d.claims == nil {
		return nil, nil
	}
	claim, err := d.claims.GetAssetDepositClaim(ctx, requestID)
	if errors.Is(err, db.ErrAssetDepositClaimNotFound) {
		return nil, nil
	}

	return claim, err
}

// resumeClaim signs and records the deposit's claim in the asset backend, or
// returns the journaled claim.
func (d *assetDepositService) resumeClaim(ctx context.Context,
	deposit *db.AssetDeposit, destinationAddress string) (
	*tapassets.ClaimResult, error) {

	request, err := depositClaimRequest(deposit, destinationAddress)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "build asset "+
			"deposit claim: %v", err)
	}
	result, err := d.claimer.Claim(ctx, request)
	switch {
	case errors.Is(err, tapassets.ErrReconciliationRequired):
		return nil, status.Errorf(codes.Unavailable, "asset deposit "+
			"claim: %v", err)

	case err != nil:
		return nil, status.Errorf(codes.Internal, "asset deposit "+
			"claim: %v", err)
	}

	return result, nil
}

// trackClaim hands a recorded claim to txconfirm. A claim that txconfirm did
// not accept stays recorded, and the watcher retries it.
func (d *assetDepositService) trackClaim(ctx context.Context,
	deposit *db.AssetDeposit, tx *wire.MsgTx) error {

	requestID := deposit.Request.RequestID
	txid := tx.TxHash()
	err := d.broadcastClaim(ctx, tx, deposit.ConfirmedHeight)
	if err != nil {
		return status.Errorf(codes.Unavailable, "broadcast asset "+
			"deposit claim %s: %v", txid, err)
	}

	d.claimsMu.Lock()
	d.trackedClaims[txid] = struct{}{}
	d.claimsMu.Unlock()

	d.log.InfoS(ctx, "Asset deposit claim broadcast",
		slog.String("request_id", requestID),
		slog.String("claim_txid", txid.String()),
	)
	d.requestPoll()

	return nil
}

// confirmClaims marks the claims buried at the finality depth by the asset
// backend's chain tip, and hands every other pending claim to txconfirm
// again after a restart. txconfirm follows a claim through reorgs until that
// depth.
func (d *assetDepositService) confirmClaims(ctx context.Context) {
	if d.claims == nil || d.claimer == nil {
		return
	}

	claims, err := d.claims.ListAssetDepositClaimsByStatus(
		ctx, db.AssetDepositClaiming,
	)
	if err != nil {
		d.log.DebugS(ctx, "Unable to list asset deposit claims",
			slog.String("error", err.Error()),
		)

		return
	}

	if len(claims) == 0 {
		return
	}
	info, err := d.backend.GetInfo(ctx)
	if err != nil || info == nil {
		d.log.DebugS(ctx, "Unable to read the asset backend chain tip",
			btclog.Fmt("error", "%v", err),
		)

		return
	}

	for _, claim := range claims {
		final, err := d.claimFinal(
			ctx, claim.ClaimTxid, info.BlockHeight,
		)
		if err != nil {
			d.log.DebugS(ctx, "Unable to read asset deposit claim",
				slog.String("request_id", claim.RequestID),
				btclog.Fmt("error", "%v", err),
			)

			continue
		}
		if final {
			err := d.claims.MarkAssetDepositClaimed(
				ctx, claim.RequestID,
			)
			if err != nil {
				d.recordError(ctx, claim.RequestID, err)

				continue
			}
			d.log.InfoS(ctx, "Asset deposit claimed",
				slog.String("request_id", claim.RequestID),
				slog.String(
					"claim_txid", claim.ClaimTxid.String(),
				),
			)

			continue
		}

		superseded, err := d.claimSuperseded(
			ctx, claim, info.BlockHeight,
		)
		if err != nil {
			d.log.DebugS(ctx, "Unable to read asset deposit round",
				slog.String("request_id", claim.RequestID),
				btclog.Fmt("error", "%v", err),
			)

			continue
		}
		if superseded {
			d.retireClaim(ctx, claim)

			continue
		}

		d.claimsMu.Lock()
		_, tracked := d.trackedClaims[claim.ClaimTxid]
		d.claimsMu.Unlock()
		if tracked {
			continue
		}

		if err := d.retrackClaim(ctx, claim); err != nil {
			d.log.DebugS(ctx, "Unable to resume asset deposit "+
				"claim",
				slog.String("request_id", claim.RequestID),
				btclog.Fmt("error", "%v", err),
			)
		}
	}
}

// claimSuperseded reports whether a round that held the deposit when the
// claim was made has since confirmed, and that confirmation is buried
// claimFinalityDepth deep. Claim lets a matured deposit go ahead past a round
// the client signed, so the round's commitment and the claim spend the same
// outpoint; once the commitment is final, the claim can never confirm. A
// shallower confirmation can still be reorganized out, after which the claim
// mines instead and needs its transfer record.
func (d *assetDepositService) claimSuperseded(ctx context.Context,
	claim *db.AssetDepositClaim, tip uint32) (bool, error) {

	roundID, roundStatus, err := d.store.AssetDepositRoundStatus(
		ctx, claim.RequestID,
	)
	if err != nil {
		return false, err
	}
	if roundID == "" || roundStatus == db.RoundStatusInputSigSent {
		return false, nil
	}

	height, err := d.store.AssetDepositRoundHeight(ctx, claim.RequestID)
	if err != nil {
		return false, err
	}

	return height > 0 && tip >= height &&
		tip-height+1 >= claimFinalityDepth, nil
}

// retireClaim stops tracking a claim whose deposit a round spent and removes
// its row, so neither txconfirm nor a restart retries a transaction that can
// never confirm. The asset engine's pending transfer for the claim goes too,
// since the engine cannot cancel it and would otherwise follow it forever; a
// transfer that already advanced past pending leaves the claim alone. The row
// goes last: a failure leaves it for the next poll to retire.
func (d *assetDepositService) retireClaim(ctx context.Context,
	claim *db.AssetDepositClaim) {

	if d.dropClaimTransfer != nil {
		err := d.dropClaimTransfer(ctx, claim.ClaimTxid)

		// The claim's transaction confirmed after all, so the claim is
		// not superseded and the watcher settles it as confirmed.
		if errors.Is(err, db.ErrAssetTransferAdvanced) {
			d.log.DebugS(ctx, "Asset deposit claim transfer "+
				"advanced; leaving the claim",
				slog.String("request_id", claim.RequestID),
			)

			return
		}
		if err != nil {
			d.recordError(ctx, claim.RequestID, err)

			return
		}
	}

	d.claimsMu.Lock()
	_, tracked := d.trackedClaims[claim.ClaimTxid]
	d.claimsMu.Unlock()
	if tracked && d.untrackClaim != nil {
		err := d.untrackClaim(ctx, claim.ClaimTxid)
		if err != nil {
			d.log.DebugS(ctx, "Unable to stop tracking asset "+
				"deposit claim",
				slog.String("request_id", claim.RequestID),
				btclog.Fmt("error", "%v", err),
			)

			return
		}
	}

	err := d.claims.DeleteAssetDepositClaim(ctx, claim.RequestID)
	if err != nil {
		d.recordError(ctx, claim.RequestID, err)

		return
	}

	d.claimsMu.Lock()
	delete(d.trackedClaims, claim.ClaimTxid)
	d.claimsMu.Unlock()

	d.log.InfoS(ctx, "Asset deposit claim superseded by its round",
		slog.String("request_id", claim.RequestID),
		slog.String("claim_txid", claim.ClaimTxid.String()),
	)
}

// retrackClaim rebuilds a recorded claim from its journal and hands it to
// txconfirm.
func (d *assetDepositService) retrackClaim(ctx context.Context,
	claim *db.AssetDepositClaim) error {

	deposit, err := d.store.GetAssetDeposit(ctx, claim.RequestID)
	if err != nil {
		return err
	}
	deposit, err = d.withCurrentProof(ctx, deposit)
	if err != nil {
		return err
	}
	destAddr, err := d.loadDepositClaimDestination(ctx, claim.RequestID)
	if err != nil {
		return err
	}
	result, err := d.resumeClaim(ctx, deposit, destAddr)
	if err != nil {
		return err
	}
	if result.Tx.TxHash() != claim.ClaimTxid {
		return fmt.Errorf("journaled claim %s does not match recorded "+
			"claim %s", result.Tx.TxHash(), claim.ClaimTxid)
	}

	return d.trackClaim(ctx, deposit, result.Tx)
}

// claimFinal reports whether the asset backend recorded the claim
// transaction in a block at least claimFinalityDepth deep below tip. With a
// block hash reader, that block must also be the best chain's block at its
// height: a backend that was down while the block left the chain still
// reports it, and the claim is not confirmed until it is mined again.
func (d *assetDepositService) claimFinal(ctx context.Context,
	txid chainhash.Hash, tip uint32) (bool, error) {

	transfers, err := d.backend.ListTransfers(
		ctx, &tapsdk.ListTransfersRequest{
			AnchorTxid: txid.String(),
		},
	)
	if err != nil {
		return false, err
	}

	var (
		height    uint32
		blockHash chainhash.Hash
		confirmed bool
	)
	for _, transfer := range transfers {
		if transfer != nil &&
			transfer.TransferTxid == [32]byte(txid) &&
			transfer.AnchorTxBlockHash != [32]byte{} {

			height = transfer.AnchorTxBlockHeight
			blockHash = chainhash.Hash(transfer.AnchorTxBlockHash)
			confirmed = true

			break
		}
	}
	if !confirmed || tip < height ||
		tip-height+1 < claimFinalityDepth {
		return false, nil
	}
	if d.bestBlockHash == nil {
		return true, nil
	}

	best, err := d.bestBlockHash(ctx, height)
	if err != nil {
		return false, err
	}

	return best == blockHash, nil
}

// depositClaimRequest spends a deposit output through its owner's exit leaf.
// The asset commitment is the exit leaf's top-level sibling, so the spend
// binds to the composed output. Direct V2 boarding deposits sit under the
// embedded wallet's UniquePedersen script keys and use the backend signer;
// legacy OP_TRUE deposits supply their OP_TRUE witness stack.
func depositClaimRequest(deposit *db.AssetDeposit,
	destinationAddress string) (*tapassets.ClaimRequest, error) {

	output := deposit.Output
	exitSpend, err := arkscript.ComposedBoardingExitSpend(
		output.OwnerKey.PubKey, deposit.Request.OperatorKey,
		deposit.Request.ExitDelay, output.TaprootAssetRoot,
	)
	if err != nil {
		return nil, err
	}

	leaves := deposit.EffectiveLeaves()
	if len(leaves) == 0 {
		return nil, fmt.Errorf("asset deposit %s has no leaves",
			deposit.Request.RequestID)
	}
	inputs := make([]tapassets.ClaimInput, len(leaves))
	for idx, leaf := range leaves {
		inputs[idx] = tapassets.ClaimInput{
			Amount:           leaf.Amount,
			ProofFile:        leaf.ProofFile,
			UseBackendSigner: true,
		}
	}

	return &tapassets.ClaimRequest{
		RequestID: assetClaimJournalPrefix + deposit.Request.RequestID,
		Outpoint:  output.Outpoint,
		Output: wire.NewTxOut(
			output.ValueSat, output.PkScript,
		),
		ExitSpend:          exitSpend,
		OwnerKey:           output.OwnerKey,
		AssetRef:           tapsdk.AssetRef(deposit.Request.AssetRef),
		DestinationAddress: destinationAddress,
		Inputs:             inputs,
	}, nil
}

// applyAssetDepositClaim adds a deposit's claim to its RPC form.
func applyAssetDepositClaim(resp *waverpc.AssetDeposit,
	claim *db.AssetDepositClaim) *waverpc.AssetDeposit {

	if claim == nil {
		return resp
	}
	resp.ClaimTxid = claim.ClaimTxid.String()
	resp.Claimed = claim.Status == db.AssetDepositClaimed

	return resp
}

// claimSigner signs deposit claims with the daemon wallet, which holds the
// deposit owner keys. The wallet adapter resolves at signing time, after the
// wallet is ready.
type claimSigner struct {
	server *Server
}

// SignOutputRaw signs one claim input with the daemon wallet.
func (c claimSigner) SignOutputRaw(tx *wire.MsgTx,
	signDesc *input.SignDescriptor) (input.Signature, error) {

	signer, err := c.server.newSweepWallet()
	if err != nil {
		return nil, err
	}

	return signer.SignOutputRaw(tx, signDesc)
}

// broadcastAssetClaim hands a zero-fee claim to txconfirm, which pays its fee
// with a CPFP child from the daemon wallet until it confirms.
func (s *Server) broadcastAssetClaim(ctx context.Context, tx *wire.MsgTx,
	heightHint uint32) error {

	if s.actorSystem == nil || s.assetClaimSubscriber == nil {
		return fmt.Errorf("actor system unavailable")
	}

	future := txconfirm.LookupRef(s.actorSystem).Ask(
		ctx, &txconfirm.EnsureConfirmedReq{
			Tx:                   tx,
			ConfirmationPkScript: tx.TxOut[0].PkScript,
			Label:                "asset deposit claim",
			HeightHint:           heightHint,
			TargetConfs:          1,
			RetryUntilAccepted:   true,
			Subscriber:           s.assetClaimSubscriber,
		},
	)
	result := future.Await(ctx)
	if result.IsErr() {
		return fmt.Errorf("ensure confirmed: %w", result.Err())
	}
	resp, ok := result.UnwrapOr(nil).(*txconfirm.EnsureConfirmedResp)
	if !ok || resp == nil {
		return fmt.Errorf("ensure confirmed: unexpected response")
	}
	if resp.State == txconfirm.TxStateFailed {
		return fmt.Errorf("txconfirm failed the claim at registration")
	}

	return nil
}

// untrackAssetClaim removes the deposit service's interest in a claim from
// txconfirm, which stops tracking the claim when no other subscriber wants
// it.
func (s *Server) untrackAssetClaim(ctx context.Context,
	txid chainhash.Hash) error {

	if s.actorSystem == nil || s.assetClaimSubscriber == nil {
		return fmt.Errorf("actor system unavailable")
	}

	_, err := txconfirm.LookupRef(s.actorSystem).Ask(
		ctx, &txconfirm.CancelInterestReq{
			Txid:         txid,
			SubscriberID: s.assetClaimSubscriber.ID(),
		},
	).Await(ctx).Unpack()

	return err
}

// reserveAssetDepositClaim reserves a deposit for a claim with the round
// actor.
func (s *Server) reserveAssetDepositClaim(ctx context.Context,
	outpoint wire.OutPoint) error {

	if s.actorSystem == nil {
		return fmt.Errorf("actor system not initialized")
	}

	roundRef := round.NewServiceKey().Ref(s.actorSystem)

	return roundRef.Ask(
		ctx, &round.ReserveAssetDepositClaimRequest{
			Outpoint: outpoint,
		},
	).Await(ctx).Err()
}

// registerAssetClaimSubscriber registers the actor that wakes the deposit
// watcher whenever txconfirm reports on a claim.
func (s *Server) registerAssetClaimSubscriber(
	deposits *assetDepositService) claimNotifications {

	behavior := actor.NewFunctionBehavior(
		func(context.Context,
			txconfirm.Notification) fn.Result[struct{}] {

			deposits.requestPoll()

			return fn.Ok(struct{}{})
		},
	)

	return actor.RegisterWithSystem(
		s.actorSystem, assetClaimSubscriberName,
		actor.NewServiceKey[txconfirm.Notification, struct{}](
			assetClaimSubscriberName,
		),
		behavior,
	)
}
