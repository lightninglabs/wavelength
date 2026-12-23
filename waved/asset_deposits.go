package waved

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btclog/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/round"
	"github.com/lightninglabs/wavelength/tapassets"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/keychain"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// assetDepositPollInterval is how often direct deposits, published
	// deposits, and claims are polled for confirmation.
	assetDepositPollInterval = 10 * time.Second

	// assetDepositPollTimeout bounds one pass over deposits and claims.
	assetDepositPollTimeout = time.Minute
)

// assetDepositBackend is the slice of the asset backend client used by direct
// boarding address creation, deposit ingest, proof export, and claim tracking.
type assetDepositBackend interface {
	GetInfo(context.Context) (*tapsdk.Info, error)

	NewAddr(context.Context,
		*tapsdk.NewAddressRequest) (*tapsdk.Address, error)

	DecodeAddr(context.Context, string) (*tapsdk.Address, error)

	AddrReceives(context.Context,
		*tapsdk.AddressReceivesQuery) ([]*tapsdk.AddressEvent, error)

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

	RefreshAssetDepositProofs(context.Context, string,
		[]db.AssetDepositLeaf, uint32) error

	SetAssetDepositError(context.Context, string, string) error

	AssetDepositRoundStatus(context.Context, string) (string, string, error)

	AssetDepositRoundHeight(context.Context, string) (uint32, error)
}

// assetDepositService creates direct Taproot Assets V2 boarding addresses,
// ingests and pre-signs confirmed deposits, boards them into rounds, and
// claims unboarded deposits to external V2 addresses.
type assetDepositService struct {
	log              btclog.Logger
	store            assetDepositStore
	backend          assetDepositBackend
	journal          tapassets.Store
	deriveOwnerKey   tapassets.OnboardingKeyDeriver
	courierAddr      func() (*url.URL, error)
	addressesEnabled bool
	syncReceives     func(context.Context) error
	signSigHashNone  func(context.Context, []byte) ([][]byte, error)
	trustGroup       func(string) error

	// terms returns the operator terms the deposit policy commits to.
	terms func() *types.OperatorTerms

	// quoteBoardingFee sizes the round fee the deposit value must cover.
	quoteBoardingFee boardingFeeQuoter

	// chainParams derives deposit addresses for round boarding.
	chainParams *chaincfg.Params

	// registerBoarding hands a confirmed deposit to the round actor.
	registerBoarding assetBoardingRegistrar

	// claims, claimer, broadcastClaim and reserveClaim exit an unboarded
	// deposit to an external Taproot Assets V2 address. Claims are
	// unavailable while any of them is nil.
	claims         assetDepositClaimStore
	claimer        assetClaimer
	broadcastClaim claimBroadcaster
	reserveClaim   claimReserver

	// untrackClaim stops txconfirm tracking a claim that lost to its
	// round. Without it, the retired claim's transaction is left to
	// txconfirm until the process exits.
	untrackClaim claimUntracker

	// dropClaimTransfer removes the asset engine's pending transfer of a
	// claim that lost to its round. The engine cannot cancel a transfer,
	// so without it the transfer stays recorded, is followed on every
	// restart and counts as unconfirmed, though it can never confirm. It
	// fails with db.ErrAssetTransferAdvanced for a transfer past pending.
	dropClaimTransfer claimTransferDropper

	// bestBlockHash checks the block a claim confirmed in against the
	// best chain. Without it, the block the backend reports is trusted.
	bestBlockHash blockHashReader

	// claimsMu guards trackedClaims, the claims txconfirm tracks in this
	// process. txconfirm keeps no state across restarts.
	claimsMu      sync.Mutex
	trackedClaims map[chainhash.Hash]struct{}

	// mu serializes boarding address creation and direct deposit ingest.
	mu sync.Mutex

	// claimMu serializes deposit claim RPCs so concurrent requests with
	// different destination addresses cannot race between pinning the
	// destination and recording/signing the claim.
	claimMu sync.Mutex

	// poll asks the watcher to check deposits and claims now.
	poll chan struct{}
}

// assetDepositConfig holds the dependencies of a deposit service.
type assetDepositConfig struct {
	log              btclog.Logger
	store            assetDepositStore
	backend          assetDepositBackend
	journal          tapassets.Store
	deriveOwnerKey   tapassets.OnboardingKeyDeriver
	courierAddr      func() (*url.URL, error)
	addressesEnabled bool
	syncReceives     func(context.Context) error
	signSigHashNone  func(context.Context, []byte) ([][]byte, error)
	trustGroup       func(string) error
	terms            func() *types.OperatorTerms
	quoteBoardingFee boardingFeeQuoter
	chainParams      *chaincfg.Params
	registerBoarding assetBoardingRegistrar
	claims           assetDepositClaimStore
	claimer          assetClaimer
	broadcastClaim   claimBroadcaster
	reserveClaim     claimReserver
	untrackClaim     claimUntracker
	bestBlockHash    blockHashReader

	dropClaimTransfer claimTransferDropper
}

// newAssetDepositService returns a deposit service over its dependencies.
func newAssetDepositService(cfg *assetDepositConfig) *assetDepositService {
	return &assetDepositService{
		log:               cfg.log,
		store:             cfg.store,
		backend:           cfg.backend,
		journal:           cfg.journal,
		deriveOwnerKey:    cfg.deriveOwnerKey,
		courierAddr:       cfg.courierAddr,
		addressesEnabled:  cfg.addressesEnabled,
		syncReceives:      cfg.syncReceives,
		signSigHashNone:   cfg.signSigHashNone,
		trustGroup:        cfg.trustGroup,
		terms:             cfg.terms,
		quoteBoardingFee:  cfg.quoteBoardingFee,
		chainParams:       cfg.chainParams,
		registerBoarding:  cfg.registerBoarding,
		claims:            cfg.claims,
		claimer:           cfg.claimer,
		broadcastClaim:    cfg.broadcastClaim,
		reserveClaim:      cfg.reserveClaim,
		untrackClaim:      cfg.untrackClaim,
		dropClaimTransfer: cfg.dropClaimTransfer,
		bestBlockHash:     cfg.bestBlockHash,
		trackedClaims:     make(map[chainhash.Hash]struct{}),
		poll:              make(chan struct{}, 1),
	}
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

// Board joins the next round with a confirmed deposit. When the deposit's
// Bitcoin value after the round fee leaves at least MinVTXOAmountFloor() above
// the asset carrier floor, it requests a fixed asset VTXO at the carrier floor
// plus a BTC change VTXO for the surplus. Otherwise (such as a standard
// 1,000-sat direct V2 deposit), it requests a single asset VTXO marked as the
// change/residual output whose carrier absorbs the round fee down to the asset
// carrier floor.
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
	roundID, _, err := d.store.AssetDepositRoundStatus(ctx, requestID)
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

	deposit, err = d.refreshBoardingProofs(ctx, deposit)
	if err != nil {
		return nil, err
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
	assetSat, changeSat, ok := boardingAmounts(terms, value, roundFee)
	if !ok {
		return nil, status.Errorf(codes.FailedPrecondition, "asset "+
			"deposit of %v cannot fund a %v asset VTXO and the "+
			"round fee", value, terms.EffectiveAssetCarrierFloor())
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

// refreshBoardingProofs returns the deposit with the asset backend's current
// proofs and confirmation height, and stores them when they differ from the
// row's. The proofs stored at confirmation name the block the deposit
// confirmed in; after a reorganization moves it to another block they no
// longer verify, and every boarding attempt that sent them would fail the
// same way. Storing them matters too: a restored round rebuilds its boarding
// intent from the deposit row, so the row must hold the proofs the round was
// registered with.
func (d *assetDepositService) refreshBoardingProofs(ctx context.Context,
	deposit *db.AssetDeposit) (*db.AssetDeposit, error) {

	current, err := d.withCurrentProof(ctx, deposit)
	if err != nil {
		return nil, err
	}
	if sameConfirmedProofs(deposit, current) {
		return current, nil
	}

	err = d.store.RefreshAssetDepositProofs(
		ctx, deposit.Request.RequestID, current.EffectiveLeaves(),
		current.ConfirmedHeight,
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "store current "+
			"proofs of asset deposit %s: %v",
			deposit.Request.RequestID, err)
	}
	d.log.InfoS(ctx, "Refreshed asset deposit proofs before boarding",
		slog.String("request_id", deposit.Request.RequestID),
		slog.Int("stored_height", int(deposit.ConfirmedHeight)),
		slog.Int("current_height", int(current.ConfirmedHeight)),
	)

	return current, nil
}

// sameConfirmedProofs reports whether two views of a deposit carry the same
// confirmation height and leaf proofs.
func sameConfirmedProofs(a, b *db.AssetDeposit) bool {
	if a.ConfirmedHeight != b.ConfirmedHeight {
		return false
	}

	aLeaves, bLeaves := a.EffectiveLeaves(), b.EffectiveLeaves()
	if len(aLeaves) != len(bLeaves) {
		return false
	}
	for idx := range aLeaves {
		aProof, bProof := aLeaves[idx].ProofFile, bLeaves[idx].ProofFile
		if !bytes.Equal(aProof, bProof) {
			return false
		}
	}

	return true
}

// Round returns the round that spends a deposit, or an empty ID.
func (d *assetDepositService) Round(ctx context.Context, requestID string) (
	string, error) {

	roundID, _, err := d.store.AssetDepositRoundStatus(ctx, requestID)

	return roundID, err
}

// List returns every deposit.
func (d *assetDepositService) List(ctx context.Context) ([]*db.AssetDeposit,
	error) {

	return d.store.ListAssetDeposits(ctx)
}

// run polls direct boarding receives, published deposits, and pending claims
// until ctx ends.
func (d *assetDepositService) run(ctx context.Context) {
	ticker := time.NewTicker(assetDepositPollInterval)
	defer ticker.Stop()

	for {
		d.pollOnce(ctx)

		select {
		case <-ctx.Done():
			return

		case <-ticker.C:
		case <-d.poll:
		}
	}
}

func (d *assetDepositService) pollOnce(ctx context.Context) {
	pollCtx, cancel := context.WithTimeout(ctx, assetDepositPollTimeout)
	defer cancel()

	if err := d.ingestDirectDeposits(pollCtx); err != nil {
		d.log.DebugS(pollCtx, "Unable to ingest direct asset deposits",
			slog.String("error", err.Error()),
		)
	}
	d.confirmClaims(pollCtx)
}

// requestPoll wakes the watcher without blocking.
func (d *assetDepositService) requestPoll() {
	select {
	case d.poll <- struct{}{}:
	default:
	}
}

// exportedLeafProof pairs one exported Taproot Asset proof file with the
// issuance ID, script key, and amount it proves on a direct boarding output.
type exportedLeafProof struct {
	IssuanceID tapsdk.AssetID
	ScriptKey  tapsdk.PubKey
	Amount     uint64
	ProofFile  []byte
}

// attachConfirmedLeafProofs matches every exported onboarding proof to its
// published leaf on the deposit output, returning the confirmed leaves in the
// published order.
func attachConfirmedLeafProofs(deposit *db.AssetDeposit,
	proofs []exportedLeafProof) ([]db.AssetDepositLeaf, error) {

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
		map[[32]byte]exportedLeafProof, len(proofs),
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
			proof exportedLeafProof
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

// boardingAmounts splits a deposit's value into the asset VTXO's satoshis and
// optional BTC change VTXO target after the round fee. If the value after fee
// leaves at least MinVTXOAmountFloor() above the asset carrier floor, it
// returns (assetFloor, surplus, true). If it covers at least the asset carrier
// floor after fee but not an additional BTC VTXO (the standard 1,000-sat V2
// direct deposit case), it returns (value - fee, 0, true) for single-output
// boarding. Returns (0, 0, false) if value cannot cover the carrier floor and
// round fee.
//
// It also returns false when the effective carrier floor is not positive,
// which happens only when the operator advertises no dust limit, VTXO
// minimum, or asset floor. Boarding with that floor would create an asset
// VTXO whose carrier is below dust, so it fails closed as the out-of-round
// path does.
func boardingAmounts(terms *types.OperatorTerms,
	value, roundFee btcutil.Amount) (btcutil.Amount, btcutil.Amount, bool) {

	assetFloor := terms.EffectiveAssetCarrierFloor()
	if assetFloor <= 0 {
		return 0, 0, false
	}
	fee := max(roundFee, terms.MinOperatorFee)
	if value < assetFloor+fee {
		return 0, 0, false
	}
	remainder := value - fee
	if remainder >= assetFloor+terms.MinVTXOAmountFloor() {
		return assetFloor, remainder - assetFloor, true
	}

	return remainder, 0, true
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
