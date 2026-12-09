package waved

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/customanchor"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/round"
	"github.com/lightninglabs/wavelength/tapassets"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightninglabs/wavelength/walletcore"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// defaultAssetDepositTargetConf is the funding confirmation target used
	// when a deposit sets neither a fee rate nor a target.
	defaultAssetDepositTargetConf = 6

	// maxAssetDepositRequestID bounds a deposit's request ID.
	maxAssetDepositRequestID = 128

	// assetDepositPollInterval is how often published deposits are checked
	// for a confirmed proof.
	assetDepositPollInterval = 10 * time.Second

	// assetDepositPollTimeout bounds one pass over published deposits.
	assetDepositPollTimeout = time.Minute
)

// assetDepositBackend is the slice of the asset backend client that selects
// and exports deposit proofs.
type assetDepositBackend interface {
	GetInfo(context.Context) (*tapsdk.Info, error)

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

// assetOnboarder funds and publishes one deposit output.
type assetOnboarder interface {
	Onboard(context.Context,
		*tapassets.OnboardingRequest) (
		*tapassets.OnboardingResult,
		error,
	)
}

// boardingFeeQuoter returns the operator's boarding fee quote for an input of
// the given value.
type boardingFeeQuoter func(context.Context, btcutil.Amount) (btcutil.Amount,
	error)

// assetBoardingRegistrar registers a deposit with the next round.
type assetBoardingRegistrar func(context.Context,
	*round.RegisterAssetBoardingRequest) error

// assetDepositStore persists deposits.
type assetDepositStore interface {
	CreateAssetDeposit(context.Context,
		*db.AssetDepositRequest) (*db.AssetDeposit, error)

	GetAssetDeposit(context.Context, string) (*db.AssetDeposit, error)

	ListAssetDeposits(context.Context) ([]*db.AssetDeposit, error)

	ListAssetDepositsByStatus(context.Context,
		db.AssetDepositStatus) ([]*db.AssetDeposit, error)

	MarkAssetDepositPublished(context.Context, string,
		*db.AssetDepositOutput) error

	MarkAssetDepositConfirmedLeaves(context.Context, string,
		[]db.AssetDepositLeaf, uint32) error

	SetAssetDepositError(context.Context, string, string) error

	AssetDepositRound(context.Context, string) (string, error)
}

// assetDepositService funds asset deposits from the asset wallet and tracks
// them until their proofs confirm.
type assetDepositService struct {
	log       btclog.Logger
	store     assetDepositStore
	backend   assetDepositBackend
	onboarder assetOnboarder

	// terms returns the operator terms the deposit policy commits to.
	terms func() *types.OperatorTerms

	// quoteBoardingFee sizes the round fee the deposit value must cover.
	quoteBoardingFee boardingFeeQuoter

	// chainParams derives deposit addresses for round boarding.
	chainParams *chaincfg.Params

	// registerBoarding hands a confirmed deposit to the round actor.
	registerBoarding assetBoardingRegistrar

	// claims, claimer, broadcastClaim and reserveClaim return a deposit
	// no round holds to the asset wallet. Claims are unavailable while any
	// of them is nil.
	claims         assetDepositClaimStore
	claimer        assetClaimer
	broadcastClaim claimBroadcaster
	reserveClaim   claimReserver

	// bestBlockHash checks the block a claim confirmed in against the
	// best chain. Without it, the block the backend reports is trusted.
	bestBlockHash blockHashReader

	// claimsMu guards trackedClaims, the claims txconfirm tracks in this
	// process. txconfirm keeps no state across restarts.
	claimsMu      sync.Mutex
	trackedClaims map[chainhash.Hash]struct{}

	// mu serializes funding, because asset wallet input selection must
	// not interleave between deposits.
	mu sync.Mutex

	// poll asks the watcher to check published deposits now.
	poll chan struct{}
}

// assetDepositConfig holds the dependencies of a deposit service.
type assetDepositConfig struct {
	log              btclog.Logger
	store            assetDepositStore
	backend          assetDepositBackend
	onboarder        assetOnboarder
	terms            func() *types.OperatorTerms
	quoteBoardingFee boardingFeeQuoter
	chainParams      *chaincfg.Params
	registerBoarding assetBoardingRegistrar
	claims           assetDepositClaimStore
	claimer          assetClaimer
	broadcastClaim   claimBroadcaster
	reserveClaim     claimReserver
	bestBlockHash    blockHashReader
}

// newAssetDepositService returns a deposit service over its dependencies.
func newAssetDepositService(cfg *assetDepositConfig) *assetDepositService {
	return &assetDepositService{
		log:              cfg.log,
		store:            cfg.store,
		backend:          cfg.backend,
		onboarder:        cfg.onboarder,
		terms:            cfg.terms,
		quoteBoardingFee: cfg.quoteBoardingFee,
		chainParams:      cfg.chainParams,
		registerBoarding: cfg.registerBoarding,
		claims:           cfg.claims,
		claimer:          cfg.claimer,
		broadcastClaim:   cfg.broadcastClaim,
		reserveClaim:     cfg.reserveClaim,
		bestBlockHash:    cfg.bestBlockHash,
		trackedClaims:    make(map[chainhash.Hash]struct{}),
		poll:             make(chan struct{}, 1),
	}
}

// Deposit funds the requested deposit, or resumes the stored deposit with
// the same request ID. A deposit that published returns without funding
// again.
func (d *assetDepositService) Deposit(ctx context.Context,
	req *waverpc.DepositAssetRequest) (*db.AssetDeposit, error) {

	if err := validateDepositAssetRequest(req); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	deposit, err := d.store.GetAssetDeposit(ctx, req.RequestId)
	switch {
	case errors.Is(err, db.ErrAssetDepositNotFound):
		deposit, err = d.create(ctx, req)
		if err != nil {
			return nil, err
		}

	case err != nil:
		return nil, status.Errorf(codes.Internal, "load asset "+
			"deposit: %v", err)

	case !depositMatchesRequest(deposit, req):
		return nil, status.Errorf(codes.AlreadyExists, "request_id %s "+
			"belongs to a different deposit", req.RequestId)
	}
	if deposit.Status != db.AssetDepositFunding {
		return deposit, nil
	}

	return d.fund(ctx, deposit)
}

// create sizes the deposit, selects its funding proofs and records the
// request.
func (d *assetDepositService) create(ctx context.Context,
	req *waverpc.DepositAssetRequest) (*db.AssetDeposit, error) {

	terms := d.terms()
	if terms == nil || terms.PubKey == nil || terms.BoardingExitDelay == 0 {
		return nil, status.Error(
			codes.Unavailable, "operator terms are not loaded",
		)
	}
	if !operatorAdmitsAsset(terms, req.AssetRef) {
		return nil, status.Errorf(codes.FailedPrecondition, "operator "+
			"does not admit asset %s into rounds", req.AssetRef)
	}

	roundFee, err := d.quoteBoardingFee(
		ctx,
		terms.EffectiveAssetCarrierFloor()+terms.MinVTXOAmountFloor(),
	)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "quote "+
			"boarding fee: %v", err)
	}
	value := depositValue(terms, roundFee)

	proofs, err := tapassets.SelectOnboardingProofs(
		ctx, d.backend, req.AssetRef, req.AssetAmount,
	)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "select "+
			"asset to deposit: %v", err)
	}

	deposit, err := d.store.CreateAssetDeposit(ctx, &db.AssetDepositRequest{
		RequestID:          req.RequestId,
		AssetRef:           req.AssetRef,
		AssetAmount:        req.AssetAmount,
		CarrierValueSat:    uint64(value),
		FeeRateSatPerVByte: req.SatPerVbyte,
		TargetConf:         depositTargetConf(req),
		MaxFeeSat:          req.MaxFeeSat,
		OperatorKey:        terms.PubKey,
		ExitDelay:          terms.BoardingExitDelay,
		FundingProofs:      proofs,
	})
	if errors.Is(err, db.ErrAssetDepositMismatch) {
		return nil, status.Errorf(codes.AlreadyExists, "request_id %s "+
			"belongs to a different deposit", req.RequestId)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "record asset "+
			"deposit: %v", err)
	}

	return deposit, nil
}

// operatorAdmitsAsset reports whether the operator lists assetRef among the
// assets it admits into rounds.
func operatorAdmitsAsset(terms *types.OperatorTerms, assetRef string) bool {
	ref, err := tapsdk.ParseAssetRef(assetRef)
	if err != nil {
		return false
	}
	for _, admitted := range terms.AssetRefs {
		admittedRef, err := tapsdk.ParseAssetRef(admitted)
		if err == nil && admittedRef.Equivalent(ref) {
			return true
		}
	}

	return false
}

// fund runs the onboarding of a funding deposit and records its output. The
// onboarding journal makes a retry of an interrupted attempt replay it rather
// than fund twice.
func (d *assetDepositService) fund(ctx context.Context,
	deposit *db.AssetDeposit) (*db.AssetDeposit, error) {

	req := &deposit.Request
	result, err := d.onboarder.Onboard(ctx, &tapassets.OnboardingRequest{
		RequestID:          req.RequestID,
		AssetRef:           req.AssetRef,
		AssetAmount:        req.AssetAmount,
		ProofFiles:         req.FundingProofs,
		CarrierValueSat:    req.CarrierValueSat,
		FeeRateSatPerVByte: req.FeeRateSatPerVByte,
		TargetConf:         req.TargetConf,
		MaxFeeSat:          req.MaxFeeSat,
		OperatorKey:        req.OperatorKey,
		ExitDelay:          req.ExitDelay,
	})
	if err != nil {
		d.recordError(ctx, req.RequestID, err)

		code := codes.Internal
		switch {
		case errors.Is(err, tapassets.ErrReconciliationRequired):
			code = codes.Unavailable

		case errors.Is(err, customanchor.ErrUnsupportedCapability):
			code = codes.FailedPrecondition
		}

		return nil, status.Errorf(code, "fund asset deposit %s: %v",
			req.RequestID, err)
	}

	leaves := make([]db.AssetDepositLeaf, len(result.Leaves))
	for idx, leaf := range result.Leaves {
		leaves[idx] = db.AssetDepositLeaf{
			IssuanceID:    leaf.IssuanceID,
			Amount:        leaf.Amount,
			ScriptKey:     bytes.Clone(leaf.ScriptKey[:]),
			OPTrueWitness: cloneWitnessStack(leaf.OPTrueWitness),
		}
	}
	output := &db.AssetDepositOutput{
		Outpoint:         result.Outpoint,
		ValueSat:         result.ValueSat,
		FeeSat:           result.ActualFeeSat,
		PkScript:         result.PkScript,
		PolicyTemplate:   result.PolicyTemplate,
		OwnerKey:         result.OwnerKey,
		Digest:           result.Digest,
		ScriptKey:        bytes.Clone(result.ScriptKey[:]),
		TaprootAssetRoot: result.TaprootAssetRoot,
		OPTrueWitness:    result.OPTrueWitness,
		Leaves:           leaves,
	}
	err = d.store.MarkAssetDepositPublished(ctx, req.RequestID, output)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "record published "+
			"asset deposit %s: %v", req.RequestID, err)
	}
	d.requestPoll()

	published, err := d.store.GetAssetDeposit(ctx, req.RequestID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load asset "+
			"deposit: %v", err)
	}

	return published, nil
}

// Board joins the next round with a confirmed deposit. The asset VTXO gets the
// operator's minimum VTXO amount, and the BTC VTXO targets the rest of the
// deposit's value after the quoted round fee; the operator's quote sets its
// final value. Board takes no lock, because the round actor refuses a deposit
// that a tracked round holds in the turn that registers it.
func (d *assetDepositService) Board(ctx context.Context, requestID string) (
	*db.AssetDeposit, error) {

	if requestID == "" {
		return nil, status.Error(
			codes.InvalidArgument, "request_id is required",
		)
	}

	deposit, err := d.store.GetAssetDeposit(ctx, requestID)
	if errors.Is(err, db.ErrAssetDepositNotFound) {
		return nil, status.Errorf(codes.NotFound, "asset deposit %s "+
			"not found", requestID)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load asset "+
			"deposit: %v", err)
	}
	if deposit.Status != db.AssetDepositConfirmed {
		return nil, status.Errorf(codes.FailedPrecondition, "asset "+
			"deposit %s is %s, not confirmed", requestID,
			deposit.Status)
	}
	roundID, err := d.store.AssetDepositRound(ctx, requestID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load asset deposit "+
			"round: %v", err)
	}
	if roundID != "" {
		return nil, status.Errorf(codes.AlreadyExists, "asset deposit "+
			"%s is boarded by round %s", requestID, roundID)
	}
	claim, err := d.ClaimOf(ctx, requestID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load asset deposit "+
			"claim: %v", err)
	}
	if claim != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "asset "+
			"deposit %s is claimed by %s", requestID,
			claim.ClaimTxid)
	}

	terms := d.terms()
	if terms == nil {
		return nil, status.Error(
			codes.Unavailable, "operator terms are not loaded",
		)
	}
	value := btcutil.Amount(deposit.Output.ValueSat)
	roundFee, err := d.quoteBoardingFee(ctx, value)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "quote "+
			"boarding fee: %v", err)
	}
	assetSat, changeSat := boardingAmounts(terms, value, roundFee)
	if changeSat < terms.MinVTXOAmountFloor() {
		return nil, status.Errorf(codes.FailedPrecondition, "asset "+
			"deposit of %v cannot fund a %v asset VTXO, the round "+
			"fee and a BTC VTXO", value, assetSat)
	}

	// A reorg deeper than the boarding confirmations moves the anchor, so
	// the proof stored at confirmation can be stale. Board with the proof
	// the asset backend holds for the current best chain.
	deposit, err = d.withCurrentProof(ctx, deposit)
	if err != nil {
		return nil, err
	}

	boarding, err := deposit.RoundBoarding()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	intent, err := round.NewAssetBoardingIntent(boarding, d.chainParams)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "asset deposit "+
			"%s: %v", requestID, err)
	}

	err = d.registerBoarding(ctx, &round.RegisterAssetBoardingRequest{
		Boarding:        intent,
		AssetVTXOAmount: assetSat,
		ChangeAmount:    changeSat,
	})
	if errors.Is(err, round.ErrBoardingInFlight) {
		return nil, status.Errorf(codes.AlreadyExists, "asset deposit "+
			"%s is already in a round", requestID)
	}
	if errors.Is(err, round.ErrDepositClaimed) {
		return nil, status.Errorf(codes.FailedPrecondition, "asset "+
			"deposit %s is being claimed", requestID)
	}
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "register asset "+
			"deposit %s: %v", requestID, err)
	}
	d.log.InfoS(ctx, "Asset deposit registered for boarding",
		slog.String("request_id", requestID),
		slog.Int64("asset_vtxo_sat", int64(assetSat)),
		slog.Int64("change_sat", int64(changeSat)),
	)

	return deposit, nil
}

// Round returns the round that spends a deposit, or an empty ID.
func (d *assetDepositService) Round(ctx context.Context, requestID string) (
	string, error) {

	return d.store.AssetDepositRound(ctx, requestID)
}

// List returns every deposit.
func (d *assetDepositService) List(ctx context.Context) ([]*db.AssetDeposit,
	error) {

	return d.store.ListAssetDeposits(ctx)
}

// run checks published deposits for a confirmed proof until ctx ends.
func (d *assetDepositService) run(ctx context.Context) {
	ticker := time.NewTicker(assetDepositPollInterval)
	defer ticker.Stop()

	for {
		d.confirmPublished(ctx)
		d.confirmClaims(ctx)

		select {
		case <-ctx.Done():
			return

		case <-ticker.C:
		case <-d.poll:
		}
	}
}

// requestPoll wakes the watcher without blocking.
func (d *assetDepositService) requestPoll() {
	select {
	case d.poll <- struct{}{}:
	default:
	}
}

// confirmPublished stores the proof of every published deposit whose funding
// transfer has reached the operator's boarding depth. The operator rejects a
// shallower boarding input, and a reorg within that depth would change the
// block the proof commits to.
func (d *assetDepositService) confirmPublished(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, assetDepositPollTimeout)
	defer cancel()

	deposits, err := d.store.ListAssetDepositsByStatus(
		ctx, db.AssetDepositPublished,
	)
	if err != nil {
		d.log.DebugS(ctx, "Unable to list published asset deposits",
			slog.String("error", err.Error()),
		)

		return
	}
	terms := d.terms()
	if len(deposits) == 0 || terms == nil {
		return
	}
	depth := max(terms.MinConfirmations, wallet.MinBoardingConfs)
	info, err := d.backend.GetInfo(ctx)
	if err != nil || info == nil {
		d.log.DebugS(ctx, "Unable to read the asset chain tip",
			btclog.Fmt("error", "%v", err),
		)

		return
	}

	for _, deposit := range deposits {
		if deposit.Output == nil {
			continue
		}
		proofs, height, err := tapassets.ExportOnboardedProofs(
			ctx, d.backend, deposit.Output.Outpoint,
		)
		if errors.Is(err, tapassets.ErrOnboardedProofPending) {
			continue
		}
		if err != nil {
			d.recordError(ctx, deposit.Request.RequestID, err)

			continue
		}
		if info.BlockHeight < height ||
			info.BlockHeight-height+1 < depth {

			continue
		}

		leaves, err := attachConfirmedLeafProofs(deposit, proofs)
		if err != nil {
			d.recordError(ctx, deposit.Request.RequestID, err)

			continue
		}

		err = d.store.MarkAssetDepositConfirmedLeaves(
			ctx, deposit.Request.RequestID, leaves, height,
		)
		if err != nil {
			d.recordError(ctx, deposit.Request.RequestID, err)

			continue
		}
		d.log.InfoS(ctx, "Asset deposit confirmed",
			slog.String("request_id", deposit.Request.RequestID),
			slog.String(
				"outpoint", deposit.Output.Outpoint.String(),
			),
			slog.Int("height", int(height)),
			slog.Int("leaves", len(leaves)),
		)
	}
}

// attachConfirmedLeafProofs matches every exported onboarding proof to its
// published leaf on the deposit output, returning the confirmed leaves in the
// published order. Legacy single-leaf rows without stored issuance IDs match
// by script key.
func attachConfirmedLeafProofs(deposit *db.AssetDeposit,
	proofs []tapassets.OnboardedProof) ([]db.AssetDepositLeaf, error) {

	expected := deposit.EffectiveLeaves()
	if len(expected) == 0 {
		return nil, fmt.Errorf("asset deposit %s has no leaves",
			deposit.Request.RequestID)
	}
	if len(proofs) != len(expected) {
		return nil, fmt.Errorf("asset deposit %s exported %d "+
			"proof(s), expected %d", deposit.Request.RequestID,
			len(proofs), len(expected))
	}

	byIssuance := make(
		map[[32]byte]tapassets.OnboardedProof, len(proofs),
	)
	for _, proof := range proofs {
		if len(proof.ProofFile) == 0 {
			return nil, fmt.Errorf("asset deposit %s exported an "+
				"empty proof for issuance %x",
				deposit.Request.RequestID, proof.IssuanceID[:])
		}
		if _, dup := byIssuance[proof.IssuanceID]; dup {
			return nil, fmt.Errorf("asset deposit %s exported "+
				"duplicate issuance %x",
				deposit.Request.RequestID, proof.IssuanceID[:])
		}
		byIssuance[proof.IssuanceID] = proof
	}

	var total uint64
	matched := make(map[[32]byte]struct{}, len(expected))
	confirmed := make([]db.AssetDepositLeaf, len(expected))
	for idx, leaf := range expected {
		var (
			proof tapassets.OnboardedProof
			ok    bool
		)
		if leaf.IssuanceID == ([32]byte{}) {
			if len(proofs) != 1 {
				return nil, fmt.Errorf("asset deposit %s leaf "+
					"%d is missing its issuance ID",
					deposit.Request.RequestID, idx)
			}
			proof = proofs[0]
			ok = true
			leaf.IssuanceID = proof.IssuanceID
		} else {
			proof, ok = byIssuance[leaf.IssuanceID]
		}
		if !ok {
			return nil, fmt.Errorf("asset deposit %s missing "+
				"proof for issuance %x",
				deposit.Request.RequestID, leaf.IssuanceID[:])
		}
		if !bytes.Equal(proof.ScriptKey[:], leaf.ScriptKey) {
			return nil, fmt.Errorf("asset deposit %s issuance %x "+
				"script key mismatch",
				deposit.Request.RequestID, leaf.IssuanceID[:])
		}
		if proof.Amount != 0 && proof.Amount != leaf.Amount {
			return nil, fmt.Errorf("asset deposit %s issuance %x "+
				"exported amount %d, expected %d",
				deposit.Request.RequestID, leaf.IssuanceID[:],
				proof.Amount, leaf.Amount)
		}
		if _, dup := matched[leaf.IssuanceID]; dup {
			return nil, fmt.Errorf("asset deposit %s repeats "+
				"issuance %x", deposit.Request.RequestID,
				leaf.IssuanceID[:])
		}
		matched[leaf.IssuanceID] = struct{}{}

		if leaf.Amount > math.MaxUint64-total {
			return nil, fmt.Errorf("asset deposit %s leaf amounts "+
				"overflow", deposit.Request.RequestID)
		}
		total += leaf.Amount

		leaf.ProofFile = bytes.Clone(proof.ProofFile)
		confirmed[idx] = leaf
	}
	if total != deposit.Request.AssetAmount {
		return nil, fmt.Errorf("asset deposit %s leaf amounts sum to "+
			"%d, expected %d", deposit.Request.RequestID, total,
			deposit.Request.AssetAmount)
	}

	return confirmed, nil
}

// cloneWitnessStack deep-copies a witness stack.
func cloneWitnessStack(stack [][]byte) [][]byte {
	if len(stack) == 0 {
		return nil
	}

	cloned := make([][]byte, len(stack))
	for idx := range stack {
		cloned[idx] = bytes.Clone(stack[idx])
	}

	return cloned
}

// recordError stores the latest failure of a deposit.
func (d *assetDepositService) recordError(ctx context.Context, requestID string,
	cause error) {

	d.log.InfoS(ctx, "Asset deposit attempt failed",
		slog.String("request_id", requestID),
		slog.String("error", cause.Error()),
	)
	err := d.store.SetAssetDepositError(ctx, requestID, cause.Error())
	if err != nil {
		d.log.DebugS(ctx, "Unable to record asset deposit error",
			slog.String("request_id", requestID),
			slog.String("error", err.Error()),
		)
	}
}

// validateDepositAssetRequest checks the caller's deposit parameters.
func validateDepositAssetRequest(req *waverpc.DepositAssetRequest) error {
	switch {
	case req == nil:
		return fmt.Errorf("request is required")

	case req.RequestId == "" ||
		len(req.RequestId) > maxAssetDepositRequestID:
		return fmt.Errorf("request_id must be 1 to %d bytes",
			maxAssetDepositRequestID)

	case req.AssetRef == "":
		return fmt.Errorf("asset_ref is required")

	case req.AssetAmount == 0:
		return fmt.Errorf("asset_amount is required")

	case req.MaxFeeSat == 0:
		return fmt.Errorf("max_fee_sat is required")
	}

	return validateAssetRefFilter(req.AssetRef)
}

// depositMatchesRequest reports whether a stored deposit was created from
// the same caller parameters.
func depositMatchesRequest(deposit *db.AssetDeposit,
	req *waverpc.DepositAssetRequest) bool {

	stored := &deposit.Request

	return stored.AssetRef == req.AssetRef &&
		stored.AssetAmount == req.AssetAmount &&
		stored.FeeRateSatPerVByte == req.SatPerVbyte &&
		stored.TargetConf == depositTargetConf(req) &&
		stored.MaxFeeSat == req.MaxFeeSat
}

// depositTargetConf returns the confirmation target a deposit funds with.
// An explicit fee rate leaves none, because the funding takes exactly one fee
// policy.
func depositTargetConf(req *waverpc.DepositAssetRequest) uint32 {
	switch {
	case req.SatPerVbyte != 0:
		return 0

	case req.TargetConf != 0:
		return req.TargetConf

	default:
		return defaultAssetDepositTargetConf
	}
}

// depositValue sizes a deposit output to board: the asset VTXO needs the
// operator's asset carrier floor, the BTC VTXO that takes the rest needs the
// minimum VTXO amount, and the round fee comes out of the same value. Doubling
// the fee quote lets the deposit board after fees rise; the unused part stays
// in the BTC VTXO.
func depositValue(terms *types.OperatorTerms,
	roundFee btcutil.Amount) btcutil.Amount {

	addCapped := func(a, b btcutil.Amount) btcutil.Amount {
		if b > btcutil.MaxSatoshi-a {
			return btcutil.MaxSatoshi
		}

		return a + b
	}

	fee := max(roundFee, terms.MinOperatorFee)
	value := addCapped(
		terms.EffectiveAssetCarrierFloor(), terms.MinVTXOAmountFloor(),
	)
	value = addCapped(value, addCapped(fee, fee))

	return max(value, terms.MinBoardingAmount)
}

// boardingAmounts splits a deposit's value into the asset VTXO's satoshis and
// the BTC VTXO's target after the round fee.
func boardingAmounts(terms *types.OperatorTerms,
	value, roundFee btcutil.Amount) (btcutil.Amount, btcutil.Amount) {

	assetSat := terms.EffectiveAssetCarrierFloor()
	fee := max(roundFee, terms.MinOperatorFee)

	return assetSat, value - assetSat - fee
}

// assetDepositToRPC projects a stored deposit and the round that spends it.
func assetDepositToRPC(deposit *db.AssetDeposit,
	roundID string) *waverpc.AssetDeposit {

	resp := &waverpc.AssetDeposit{
		RoundId:         roundID,
		RequestId:       deposit.Request.RequestID,
		AssetRef:        deposit.Request.AssetRef,
		AssetAmount:     deposit.Request.AssetAmount,
		ConfirmedHeight: deposit.ConfirmedHeight,
		Error:           deposit.LastError,
	}
	switch deposit.Status {
	case db.AssetDepositFunding:
		resp.Status = waverpc.
			AssetDepositStatus_ASSET_DEPOSIT_STATUS_FUNDING

	case db.AssetDepositPublished:
		resp.Status = waverpc.
			AssetDepositStatus_ASSET_DEPOSIT_STATUS_PUBLISHED

	case db.AssetDepositConfirmed:
		resp.Status = waverpc.
			AssetDepositStatus_ASSET_DEPOSIT_STATUS_CONFIRMED
	}
	if deposit.Output != nil {
		resp.Outpoint = deposit.Output.Outpoint.String()
		resp.ValueSat = deposit.Output.ValueSat
		resp.FeeSat = deposit.Output.FeeSat
	}

	return resp
}

// depositWallet is the part of a daemon wallet adapter that pays and signs
// for deposit transactions.
type depositWallet interface {
	walletcore.OutputLeaser

	ListUnspent(ctx context.Context, minConfs,
		maxConfs int32) ([]*wallet.Utxo, error)

	FundTemplate(ctx context.Context, packet *psbt.Packet,
		feeRate chainfee.SatPerKWeight, lockID wallet.LockID,
		lockExpiry time.Duration) (int32, error)

	SignInputs(ctx context.Context, packet *psbt.Packet) error
}

// depositExclusionLockID leases the coins a deposit must not spend while the
// wallet selects its inputs.
var depositExclusionLockID = walletcore.LockID(
	sha256.Sum256(
		[]byte("wavelength/asset-deposit/excluded-input"),
	),
)

// depositExclusionExpiry bounds how long a deposit holds the coins it
// excludes, should their release fail.
const depositExclusionExpiry = time.Minute

// depositFunder pays deposit transactions from the daemon wallet. The wallet
// is resolved per call, because it unlocks after startup.
type depositFunder struct {
	wallet      func() (depositWallet, error)
	estimateFee func(context.Context, uint32) (chainfee.SatPerKWeight,
		error)
}

var _ tapassets.OnboardingFunder = (*depositFunder)(nil)

// FeeRate returns the chain backend's fee estimate.
func (f *depositFunder) FeeRate(ctx context.Context, targetConf uint32) (
	chainfee.SatPerKWeight, error) {

	return f.estimateFee(ctx, targetConf)
}

// FundTemplate funds an outputs-only template from the daemon wallet. A
// nested SegWit coin gains a scriptSig when signed, which would change the
// txid the asset backend seals, so such coins are leased away from coin
// selection while the wallet funds.
func (f *depositFunder) FundTemplate(ctx context.Context, packet *psbt.Packet,
	feeRate chainfee.SatPerKWeight, lockID walletcore.LockID,
	lockExpiry time.Duration) (int32, error) {

	w, err := f.wallet()
	if err != nil {
		return 0, err
	}
	utxos, err := w.ListUnspent(ctx, 1, math.MaxInt32)
	if err != nil {
		return 0, fmt.Errorf("list wallet coins: %w", err)
	}

	var excluded []wire.OutPoint
	defer func() {
		releaseCtx := context.WithoutCancel(ctx)
		for _, op := range excluded {
			_ = w.ReleaseOutput(
				releaseCtx, depositExclusionLockID, op,
			)
		}
	}()
	for _, utxo := range utxos {
		if tapassets.NativeSegWitScript(utxo.PkScript) {
			continue
		}

		// A coin another lease holds is out of selection already.
		_, err := w.LeaseOutput(
			ctx, depositExclusionLockID, utxo.Outpoint,
			depositExclusionExpiry,
		)
		if err == nil {
			excluded = append(excluded, utxo.Outpoint)
		}
	}

	return w.FundTemplate(ctx, packet, feeRate, lockID, lockExpiry)
}

// SignInputs signs and finalizes the daemon wallet's inputs.
func (f *depositFunder) SignInputs(ctx context.Context,
	packet *psbt.Packet) error {

	w, err := f.wallet()
	if err != nil {
		return err
	}

	return w.SignInputs(ctx, packet)
}

// LeaseOutput leases a daemon wallet output.
func (f *depositFunder) LeaseOutput(ctx context.Context, id walletcore.LockID,
	op wire.OutPoint, expiry time.Duration) (time.Time, error) {

	w, err := f.wallet()
	if err != nil {
		return time.Time{}, err
	}

	return w.LeaseOutput(ctx, id, op, expiry)
}

// ReleaseOutput releases a daemon wallet output.
func (f *depositFunder) ReleaseOutput(ctx context.Context, id walletcore.LockID,
	op wire.OutPoint) error {

	w, err := f.wallet()
	if err != nil {
		return err
	}

	return w.ReleaseOutput(ctx, id, op)
}

// depositWallet returns the daemon wallet adapter that pays for deposits.
func (s *Server) depositWallet() (depositWallet, error) {
	sweepWallet, err := s.newSweepWallet()
	if err != nil {
		return nil, err
	}
	w, ok := sweepWallet.(depositWallet)
	if !ok {
		return nil, fmt.Errorf("wallet %T cannot fund deposits",
			sweepWallet)
	}

	return w, nil
}

// feePerKWEstimator is a chain backend that estimates fee rates in sat/kWU.
type feePerKWEstimator interface {
	EstimateFeePerKW(ctx context.Context,
		targetConf uint32) (chainfee.SatPerKWeight, error)
}

// estimateDepositFee returns the chain backend's fee estimate, at full
// precision where the backend offers it.
func (s *Server) estimateDepositFee(ctx context.Context, targetConf uint32) (
	chainfee.SatPerKWeight, error) {

	backend := s.chainBackend
	if backend == nil {
		return 0, fmt.Errorf("chain backend is not ready")
	}
	if estimator, ok := backend.(feePerKWEstimator); ok {
		return estimator.EstimateFeePerKW(ctx, targetConf)
	}

	satPerVByte, err := backend.EstimateFee(ctx, targetConf)
	if err != nil {
		return 0, err
	}

	return chainfee.SatPerKVByte(satPerVByte * 1000).FeePerKWeight(), nil
}

// depositOwnerKeyDeriver derives deposit owner keys from the daemon wallet.
// The wallet is read at call time, because it unlocks after startup.
func (s *Server) depositOwnerKeyDeriver() tapassets.OnboardingKeyDeriver {
	return func(ctx context.Context) (*keychain.KeyDescriptor, error) {
		backend := s.proofKeyBackend
		if backend == nil {
			return nil, fmt.Errorf("wallet is not ready")
		}

		return backend.DeriveNextKey(ctx, wallet.BoardingKeyFamily)
	}
}

// registerAssetBoarding hands a deposit to the round actor, which joins a
// round with it in the same turn. The Ask outlives a cancelled caller, so a
// deposit is never queued without its join.
func (s *Server) registerAssetBoarding(ctx context.Context,
	req *round.RegisterAssetBoardingRequest) error {

	if s.actorSystem == nil {
		return fmt.Errorf("actor system not initialized")
	}

	roundRef := round.NewServiceKey().Ref(s.actorSystem)

	return roundRef.Ask(context.WithoutCancel(ctx), req).Await(ctx).Err()
}

// quoteBoardingFee asks the operator for the round fee of one boarding input.
func (s *Server) quoteBoardingFee(ctx context.Context, amount btcutil.Amount) (
	btcutil.Amount, error) {

	return s.quoteOperatorFee(ctx, int64(amount), true, 0)
}
