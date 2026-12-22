package vtxo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/build"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/ledger"
	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/round"
	"github.com/lightninglabs/wavelength/timeout"
	fn "github.com/lightningnetwork/lnd/fn/v2"
)

// autoRefreshRetryDelayBlocks prevents a rejected maintenance round from
// being re-created on every block. Six blocks is long enough to avoid a
// same-hour retry storm while remaining far inside the default 72-block
// refresh-to-critical safety buffer. Critical expiry always bypasses it.
const autoRefreshRetryDelayBlocks int32 = 6

// assetAutoRefreshRetryStaggerBlocks offsets asset cohort retry cooldowns from
// plain Bitcoin cohorts so a same-block deferral or asset-gate rejection does
// not retry in lockstep on the same block.
const assetAutoRefreshRetryStaggerBlocks int32 = 2

// autoRefreshTermsPollBlocks bounds discovery traffic while a live VTXO waits
// for a free window. Window entry and critical-exit assessment are not delayed.
const autoRefreshTermsPollBlocks int64 = 6

// VTXOActorServiceKey returns the service key for looking up a VTXO actor.
// This delegates to actormsg.VTXOActorServiceKey to ensure both packages use
// the same key for registration and lookup, avoiding type mismatches.
func VTXOActorServiceKey(outpoint wire.OutPoint) actor.ServiceKey[
	actormsg.VTXOActorMsg, actormsg.VTXOActorResp,
] {

	return actormsg.VTXOActorServiceKey(outpoint)
}

// RefreshFeeQuoter is the VTXO actor's hook into the operator's
// EstimateFee RPC. Under the seal-time fee handshake (#270) the
// quoter is advisory only: its return value is carried on
// RefreshVTXORequest.OperatorFee as a hint for observability and
// later decision-making (e.g. "is the projected fee acceptable
// right now, or should I defer this refresh until non-critical"),
// but it is NOT subtracted from the new VTXO output or otherwise
// persisted into the intent. The server computes the authoritative
// per-input fee at seal time via computeSealTimeQuotes and the
// client's refresh VTXO is marked IsChange=true so the resulting
// residual lands on the new output automatically.
//
// A zero return is valid and means "I don't have a live quote" —
// the refresh still goes through; the server decides the fee at
// seal time and the client's MaxOperatorFee cap in
// QuoteReceivedState is the authoritative upper bound, not this
// value.
type RefreshFeeQuoter func(ctx context.Context,
	amount btcutil.Amount, remainingBlocks uint32) btcutil.Amount

// CriticalExitAssessment reports whether the backing wallet can execute an
// automatic unilateral exit at the current fee rate. Reason is a short,
// stable diagnostic when Feasible is false.
type CriticalExitAssessment struct {
	// Feasible permits the existing automatic unilateral-exit transition.
	Feasible bool

	// Reason explains an infeasible verdict in logs.
	Reason string
}

// CriticalExitAssessor checks the whole exit package before a live VTXO enters
// unilateral exit due to critical expiry. Errors preserve the existing direct
// exit behavior so an unavailable assessment cannot suppress the safety path.
type CriticalExitAssessor func(context.Context, *Descriptor) (
	CriticalExitAssessment, error,
)

// VTXOActorConfig holds configuration for a single VTXO actor.
type VTXOActorConfig struct {
	VTXO        *Descriptor
	Store       VTXOStore
	Wallet      VTXOWallet
	ChainSource actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	]
	ChainParams  *chaincfg.Params
	ExpiryConfig *ExpiryConfig

	// RepairCreatedHeight authenticates and persists inconsistent legacy
	// metadata before a block can make an expiry decision. Failures retry
	// on later epochs while manual recovery remains available.
	RepairCreatedHeight CreatedHeightRepairer

	// Log is an optional logger for this actor instance. If None, the
	// actor falls back to extracting a logger from context via
	// LoggerFromContext, or uses btclog.Disabled if no logger is found.
	Log fn.Option[btclog.Logger]

	// ChainResolver receives expiring notifications for unilateral exit.
	ChainResolver actor.TellOnlyRef[ExpiringNotification]

	// Manager receives relay messages and termination notifications.
	// The VTXO actor routes round-bound signals through the manager
	// rather than holding a direct round actor reference.
	Manager actor.TellOnlyRef[ManagerMsg]

	// TimeoutActor retains manager notifications under mailbox pressure.
	// It must be running before this actor receives events. Nil preserves
	// synchronous delivery for callers without a scheduler.
	TimeoutActor actor.TellOnlyRef[timeout.Msg]

	// LedgerSink is an optional reference to the client-side
	// ledger accounting actor. The VTXO actor does not know the
	// confirmed exit miner fee; unroll emits ExitCostMsg once the
	// final sweep confirms.
	LedgerSink fn.Option[ledger.Sink]

	// RefreshFeeQuoter, when set, is invoked on every auto-refresh
	// emission so the relayed RefreshVTXORequest.OperatorFee field
	// carries an advisory hint about the server's projected fee.
	// Under the seal-time fee handshake (#270) this value is
	// observability only — the server decides the authoritative
	// fee at seal time and the client accepts or rejects via the
	// QuoteReceivedState MaxOperatorFee cap. When nil, the actor
	// emits RefreshVTXORequest with OperatorFee=0, which is fine:
	// the seal-time quote is still the source of truth.
	RefreshFeeQuoter RefreshFeeQuoter

	// CriticalExitAssessor, when set, checks wallet funding and package
	// economics before an automatic critical-expiry exit. An infeasible
	// verdict starts or continues cooperative refresh; the actor reassesses
	// each block and exits when viable. Nil, errors, and feasible verdicts
	// retain the existing direct exit.
	CriticalExitAssessor CriticalExitAssessor

	// FetchOperatorKey, when set, returns the operator's current
	// long-term public key by issuing a fresh GetInfo round-trip to
	// the operator at the moment of an auto-refresh emission. The
	// production callback also refreshes the operator-terms cache, so the
	// actor can recheck the current free-refresh window before reserving.
	// The fetched key is used to build the NEW VTXO output's policy
	// template; the input VTXO's stored operator key is intentionally
	// not reused for the new output because VTXOs commit to their
	// operator key for their entire lifetime, and the new output is a
	// fresh VTXO whose operator key is chosen at join time.
	//
	// A nil callback causes refreshOutputTemplate to fall back to the
	// descriptor's stored bytes (harness paths and pre-fix behavior).
	// A non-nil callback that errors propagates the error so the
	// refresh fails loudly rather than silently emitting against a
	// stale key; the next expiry tick will retry.
	FetchOperatorKey func(context.Context) (*btcec.PublicKey, error)

	// ForfeitParticipantSigner, when set, obtains keyed signatures
	// from non-local participants for custom VTXO policies. The hook is
	// called after connector assignment, so signatures bind the exact
	// forfeit transaction that will be submitted to the operator.
	ForfeitParticipantSigner ForfeitParticipantSigner
}

// VTXOActor manages the lifecycle of a single VTXO. It processes events using
// the FSM state machine pattern, subscribes to block epochs for expiry
// monitoring, and returns outbox messages for the caller to dispatch.
type VTXOActor struct {
	cfg   *VTXOActorConfig
	state VTXOState
	env   *VTXOEnvironment

	selfRef actor.TellOnlyRef[actormsg.VTXOActorMsg]

	// pendingRefreshDelivery fences a deferred leader relay to its original
	// PendingForfeit reservation. Only this child writes it; the manager
	// reads it when processing a retained notification.
	pendingRefreshDelivery *atomic.Bool

	// lastObservedHeight tracks block progress while the VTXO is reserved,
	// so a late release starts its cooldown from the current tip rather
	// than the original request height.
	lastObservedHeight int32

	// lastEpochHeight is the highest block epoch height this actor has
	// received. It fences sampled startup and maintenance tips, which
	// may arrive after a newer block; real epochs are never filtered by
	// it, so a reorg still reaches the FSM.
	lastEpochHeight int32

	// autoRefreshRetryHeight is an in-memory maintenance cooldown. It is
	// deliberately fail-safe on restart: clearing it can cause one earlier
	// retry, but can never delay the critical path decision.
	autoRefreshRetryHeight int32

	// lastAutoRefreshTermsHeight throttles discovery while waiting for a
	// waiver. It is actor-local and resets on restart or a backward epoch;
	// neither case may suppress a fresh join-time key lookup.
	lastAutoRefreshTermsHeight int32
	hasAutoRefreshTermsHeight  bool

	// assetWindowTooShortWarned suppresses duplicate Info logs when the
	// operator's free refresh window is at or below this asset VTXO's
	// critical exit threshold.
	assetWindowTooShortWarned bool

	// autoRefreshCohortLeader owns a manager-forced pending reservation.
	// Token-matched rollback prevents a timed-out cohort Ask from releasing
	// a reservation that a manual or competing round acquired first.
	autoRefreshCohortLeader     wire.OutPoint
	autoRefreshCohortGeneration uint64
	hasAutoRefreshCohort        bool
}

// NewVTXOActor creates a new VTXO actor with the given configuration. For
// actors being recovered from storage (e.g., in forfeiting state), this
// fetches persisted data like the forfeit tx.
func NewVTXOActor(ctx context.Context, cfg *VTXOActorConfig) *VTXOActor {
	// Metadata repair belongs to this actor. A recovery snapshot or caller
	// must not share the mutable descriptor header with its receive loop.
	ownedConfig := *cfg
	ownedDescriptor := *cfg.VTXO
	ownedConfig.VTXO = &ownedDescriptor
	cfg = &ownedConfig

	actorID := fmt.Sprintf("vtxo.%s", cfg.VTXO.Outpoint.String())
	env := NewVTXOEnvironment(
		actorID, cfg.Store, cfg.Wallet, cfg.ExpiryConfig,
		cfg.ChainParams, cfg.ForfeitParticipantSigner,
	)

	logger := cfg.Log.UnwrapOr(build.LoggerFromContext(ctx))

	return &VTXOActor{
		cfg:   cfg,
		state: statusToState(ctx, cfg.VTXO, cfg.Store, logger),
		env:   env,
	}
}

// logger returns the configured logger or falls back to extracting from
// context. If no logger is found in either location, returns btclog.Disabled.
func (a *VTXOActor) logger(ctx context.Context) btclog.Logger {
	return a.cfg.Log.UnwrapOr(build.LoggerFromContext(ctx))
}

// refreshOutputTemplate returns the policy template the auto-refresh emission
// should attach to the relayed RefreshVTXORequest for the NEW VTXO output.
//
// The new output is a freshly-minted VTXO whose operator key is chosen at
// join time — VTXOs commit to their operator key for life, so the input
// VTXO's stored key must not leak into the new output. When the
// FetchOperatorKey seam is wired, the actor issues a fresh GetInfo and uses
// the returned key to rebuild the standard template. For non-standard shapes
// (vHTLC etc.) the rebuild surface is unavailable and the actor falls back
// to the descriptor's stored bytes, accepting that a key rotation across
// those VTXOs will still be rejected by the rounds validator. When the seam
// is unset the actor also falls back, which keeps harness paths working
// unchanged.
func (a *VTXOActor) refreshOutputTemplate(ctx context.Context,
	vtxo *Descriptor) ([]byte, error) {

	return a.refreshOutputTemplateWithKey(ctx, vtxo, nil)
}

// refreshOutputTemplateWithKey returns the new output policy using a
// pre-fetched operator key when one is available.
func (a *VTXOActor) refreshOutputTemplateWithKey(ctx context.Context,
	vtxo *Descriptor, currentKey *btcec.PublicKey) ([]byte, error) {

	if a.cfg.FetchOperatorKey == nil {
		return vtxo.EffectivePolicyTemplate()
	}

	if currentKey == nil {
		var err error
		currentKey, err = a.fetchOperatorKey(ctx)
		if err != nil {
			return nil, err
		}
	}

	rebuilt, err := vtxo.RefreshOutputTemplate(currentKey)
	if err != nil {
		// Non-standard policy: keep the stored bytes. The server may
		// still accept the request if the operator key happens to
		// match; if not, the rounds validator will reject it and the
		// caller will see the same error surface as before the fix.
		if errors.Is(err, ErrRefreshOperatorKeyUnsupported) {
			return vtxo.EffectivePolicyTemplate()
		}

		return nil, err
	}

	return rebuilt, nil
}

// fetchOperatorKey fetches and validates the current operator key.
func (a *VTXOActor) fetchOperatorKey(ctx context.Context) (*btcec.PublicKey,
	error) {

	currentKey, err := a.cfg.FetchOperatorKey(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetch current operator key: %w", err)
	}
	if currentKey == nil {
		return nil, fmt.Errorf("fetch current operator key: nil key " +
			"returned")
	}

	return currentKey, nil
}

// composeAssetAutoRefreshFields derives the canonicalized asset metadata and
// composed BIP-322 join-round authorization spend path for an asset-bearing
// VTXO descriptor. Plain Bitcoin descriptors return zero values and nil error.
func composeAssetAutoRefreshFields(desc *Descriptor) (string, uint64,
	*arkscript.SpendPath, error) {

	if desc == nil || desc.TaprootAssetRoot == nil {
		return "", 0, nil, nil
	}
	if !hasAutoRefreshableAssetFields(desc) {
		return "", 0, nil, fmt.Errorf("asset VTXO %s missing metadata "+
			"or keys for automatic refresh", desc.Outpoint)
	}

	authSpend, err := arkscript.ComposedBoardingExitSpend(
		desc.ClientKey.PubKey, desc.OperatorKey, desc.RelativeExpiry,
		*desc.TaprootAssetRoot,
	)
	if err != nil {
		return "", 0, nil, fmt.Errorf("build composed asset auth "+
			"spend for %s: %w", desc.Outpoint, err)
	}
	if err := authSpend.VerifyBindsToPkScript(desc.PkScript); err != nil {
		return "", 0, nil, fmt.Errorf("composed asset auth spend does "+
			"not bind to VTXO %s pkScript: %w", desc.Outpoint, err)
	}

	return strings.ToLower(strings.TrimSpace(desc.TaprootAssetRef)),
		desc.TaprootAssetAmount, authSpend, nil
}

// preflightAutoRefresh refreshes terms before automatic reservation, including
// reclaim and the unfunded-critical fallback. Even a below-minimum input must
// refresh terms so a stale high minimum cannot suppress recovery indefinitely.
// It defers a non-critical live attempt if the fresh waiver window moved later.
func (a *VTXOActor) preflightAutoRefresh(ctx context.Context, event VTXOEvent) (
	*btcec.PublicKey, bool, error) {

	if a.cfg.FetchOperatorKey == nil {
		return nil, false, nil
	}

	height, automatic := automaticRefreshHeight(event)
	if !automatic {
		return nil, false, nil
	}

	isAsset := a.cfg.VTXO.TaprootAssetRoot != nil
	if isAsset && (a.env.ExpiryConfig.CanAutoRefreshAsset == nil ||
		!hasAutoRefreshableAssetFields(a.cfg.VTXO)) {
		return nil, false, nil
	}

	// Cohort members reuse the leader's refreshed terms and key snapshot.
	if _, cohort := event.(*CohortRefreshEvent); cohort {
		return nil, false, nil
	}

	liveState, live := a.state.(*LiveState)
	_, expired := a.state.(*ExpiredState)
	_, critical := event.(*criticalRefreshEvent)
	if isAsset && (!live || critical) {
		return nil, false, nil
	}
	if !live && !expired {
		return nil, false, nil
	}
	status := a.env.ExpiryConfig.CheckExpiry(a.cfg.VTXO, height)
	if !(live && (status == ExpiryStatusNeedsRefresh || critical)) &&
		!(expired && status == ExpiryStatusExpired) {
		return nil, false, nil
	}

	// A deferred live actor stays NeedsRefresh for potentially hundreds of
	// blocks. Poll periodically rather than serializing a GetInfo RPC per
	// VTXO on every epoch. Check cached eligibility first so entering the
	// window (including a shared cache update) still fetches a fresh key.
	// Critical-exit assessment already ran before this preflight; only its
	// unfunded cooperative fallback can reach this throttle.
	waitingForPolicy := live &&
		(a.env.ExpiryConfig.ShouldWaitForFreeRefreshWindow(
			liveState.VTXO, height,
		) || (isAsset && !a.env.ExpiryConfig.canAutoRefreshAsset(
			liveState.VTXO,
		)))
	if a.hasAutoRefreshTermsHeight && waitingForPolicy {
		elapsed := int64(height) - int64(a.lastAutoRefreshTermsHeight)
		if elapsed >= 0 && elapsed < autoRefreshTermsPollBlocks {
			liveState.LastCheckedHeight = height

			return nil, true, nil
		}
	}
	if live {
		a.lastAutoRefreshTermsHeight = height
		a.hasAutoRefreshTermsHeight = true
	}

	currentKey, err := a.fetchOperatorKey(ctx)
	if err != nil {
		return nil, false, err
	}

	if !live || critical {
		return currentKey, false, nil
	}

	blocksRemaining := BlocksUntilExpiry(
		liveState.VTXO, height,
	)
	refreshThreshold := a.env.ExpiryConfig.CalculateRefreshThreshold(
		liveState.VTXO,
	)
	if blocksRemaining <= refreshThreshold &&
		!a.env.ExpiryConfig.ShouldWaitForFreeRefreshWindow(
			liveState.VTXO, height,
		) &&
		(!isAsset || a.env.ExpiryConfig.canAutoRefreshAsset(
			liveState.VTXO,
		)) {
		return currentKey, false, nil
	}

	// Keep the input available while waiting for a free quote. Subsequent
	// epochs recheck terms, including a window widened by the operator.
	liveState.LastCheckedHeight = height
	a.logger(ctx).DebugS(ctx, "Deferring automatic refresh to latest "+
		"operator window",
		slog.Int("blocks_remaining", int(blocksRemaining)),
		slog.Int("refresh_threshold", int(refreshThreshold)),
	)

	return currentKey, true, nil
}

// preflightCriticalExit chooses between the normal critical-expiry event and
// cooperative refresh. Only a live or pending-forfeit critical VTXO with an
// explicit infeasible assessment is diverted. The check repeats each block,
// so funding the wallet restores the unilateral path without another state
// transition. Missing or failed assessments retain the unilateral path.
func (a *VTXOActor) preflightCriticalExit(ctx context.Context,
	event VTXOEvent) VTXOEvent {

	blockEvent, ok := event.(*BlockEpochEvent)
	if !ok || a.cfg.CriticalExitAssessor == nil {
		return event
	}

	var desc *Descriptor
	switch state := a.state.(type) {
	case *LiveState:
		desc = state.VTXO

	case *PendingForfeitState:
		desc = state.VTXO

	default:
		return event
	}

	// Asset exits materialize the leaf without a Bitcoin sweep. Its
	// carrier cannot be assessed against the Bitcoin sweep fee budget.
	if desc.TaprootAssetRoot != nil {
		return event
	}

	status := a.env.ExpiryConfig.CheckExpiry(
		desc, blockEvent.Height,
	)
	if status != ExpiryStatusCritical {
		return event
	}

	blocksRemaining := BlocksUntilExpiry(
		desc, blockEvent.Height,
	)
	assessment, err := a.cfg.CriticalExitAssessor(ctx, desc)
	if err != nil {
		a.logger(ctx).WarnS(ctx, "Automatic expiry decision",
			err,
			slog.String("action", "unilateral_exit"),
			slog.String("reason", "exit assessment unavailable"),
			slog.Int("height", int(blockEvent.Height)),
			slog.Int("blocks_remaining", int(blocksRemaining)),
			slog.String("outpoint", desc.Outpoint.String()),
		)

		return event
	}

	if assessment.Feasible {
		a.logger(ctx).InfoS(ctx, "Automatic expiry decision",
			slog.String("action", "unilateral_exit"),
			slog.String("reason", "exit funding is feasible"),
			slog.Int("height", int(blockEvent.Height)),
			slog.Int("blocks_remaining", int(blocksRemaining)),
			slog.String("outpoint", desc.Outpoint.String()),
		)

		return event
	}

	reason := assessment.Reason
	if reason == "" {
		reason = "exit funding is infeasible"
	}
	action := "cooperative_refresh"
	if a.env.ExpiryConfig.ShouldWaitForFreeRefreshWindow(
		desc, blockEvent.Height,
	) {

		action = "wait_for_free_refresh_window"
	}
	a.logger(ctx).InfoS(ctx, "Automatic expiry decision",
		slog.String("action", action),
		slog.String("reason", reason),
		slog.Int("height", int(blockEvent.Height)),
		slog.Int("blocks_remaining", int(blocksRemaining)),
		slog.Bool("reassess_next_block", true),
		slog.String("outpoint", desc.Outpoint.String()),
	)

	return &criticalRefreshEvent{Height: blockEvent.Height}
}

// emitExitCost is the VTXO-actor entry point for unilateral-exit accounting.
// It is intentionally empty: the VTXO actor hands off to unroll before the
// final sweep is built, so it never sees the confirmed miner fee or height.
// Unroll emits ExitCostMsg after the final sweep confirms.
func (a *VTXOActor) emitExitCost(ctx context.Context,
	notif *ExpiringNotification) {

	// Intentionally empty. See docstring.
	_ = ctx
	_ = notif
}

// tellManager sends a message to the manager. All outbound signals from
// the VTXO actor are routed through this single point.
func (a *VTXOActor) tellManager(ctx context.Context, msg ManagerMsg) {
	if a.cfg.Manager == nil {
		return
	}

	if err := a.deliverManagerNotification(ctx, msg); err != nil {
		a.logger(ctx).WarnS(ctx, "Failed to tell manager",
			err,
			slog.String("msg_type", fmt.Sprintf("%T", msg)),
			slog.String("outpoint", a.cfg.VTXO.Outpoint.String()),
		)
	}
}

// quoteRefreshFee asks the configured RefreshFeeQuoter for this
// VTXO's projected operator fee at the observed block height, so
// the auto-refresh RefreshVTXORequest carries an advisory hint for
// observability. Under the seal-time fee handshake (#270) the
// returned value is NOT persisted into the intent or subtracted
// from the new VTXO's amount — the server decides the authoritative
// fee at seal time via computeSealTimeQuotes, and the client's
// MaxOperatorFee cap in QuoteReceivedState is the upper bound the
// FSM enforces against that value.
//
// lastCheckedHeight is the height observed by the FSM when it
// emitted the ForfeitRequest outbox message, carried on the
// message itself so this helper does not have to look at
// a.state — by the time processOutbox runs a.state has already
// transitioned past LiveState.
//
// Returns zero when no quoter is configured (tests, or operators
// running a zero fee schedule) or when the quoter itself returns
// zero. A zero advisory does not suppress the refresh — the
// refresh still goes through and the server fills in the residual
// at seal time.
func (a *VTXOActor) quoteRefreshFee(ctx context.Context, vtxo *Descriptor,
	lastCheckedHeight int32) btcutil.Amount {

	// Expired recovery is a pure one-for-one ordinary refresh whose
	// authoritative seal-time fee is waived by the operator. Avoid an
	// advisory EstimateFee call with remaining_blocks=0: that value means
	// "use the full lifetime" to the generic estimator and would report a
	// fee the round will not charge.
	if HasUsableBatchExpiry(vtxo) &&
		lastCheckedHeight >= vtxo.BatchExpiry {
		return 0
	}

	if a.cfg.RefreshFeeQuoter == nil {
		return 0
	}

	// Compute remaining blocks until batch expiry from the height
	// the FSM observed when it emitted the ForfeitRequest. Clamp
	// non-positive differences to zero; the server's EstimateFee
	// treats zero as the SweepDelay default, which slightly
	// over-quotes but still validates because implicit_fee >=
	// expected.
	var remainingBlocks uint32
	if lastCheckedHeight > 0 &&
		vtxo.BatchExpiry > lastCheckedHeight {

		remainingBlocks = uint32(
			vtxo.BatchExpiry - lastCheckedHeight,
		)
	}

	return a.cfg.RefreshFeeQuoter(
		ctx, vtxo.Amount, remainingBlocks,
	)
}

// Start initializes the actor and subscribes to block epochs. It does not ask
// for the current tip: the spawning manager does that once it no longer owes
// the store a status write for this VTXO, see requestStartTip.
func (a *VTXOActor) Start(ctx context.Context,
	selfRef actor.TellOnlyRef[actormsg.VTXOActorMsg]) error {

	a.selfRef = selfRef

	// Don't subscribe to epochs if already in a terminal state.
	if a.state.IsTerminal() {
		return nil
	}

	return a.subscribeBlockEpochs(ctx)
}

// Stop unsubscribes from block epochs.
func (a *VTXOActor) Stop(ctx context.Context) {
	a.unsubscribeBlockEpochs(ctx)
}

// Receive processes incoming events and returns outbox messages for dispatch.
// The return type is actormsg.VTXOActorResp (interface) which VTXOActorResponse
// implements via the VTXOActorResp() marker method.
func (a *VTXOActor) Receive(ctx context.Context,
	event actormsg.VTXOActorMsg) fn.Result[actormsg.VTXOActorResp] {

	a.logger(ctx).DebugS(ctx, "VTXO actor received event",
		slog.String("event_type", fmt.Sprintf("%T", event)),
		slog.String("outpoint", a.cfg.VTXO.Outpoint.String()),
		slog.String("current_state", fmt.Sprintf("%T", a.state)),
	)

	if sample, ok := event.(*maintenanceTipEvent); ok {
		if sample.Height < a.lastEpochHeight {
			return fn.Ok[actormsg.VTXOActorResp](VTXOActorResponse{
				PriorState: a.state, NewState: a.state,
			})
		}
		event = &sample.BlockEpochEvent
	}

	if startTip, ok := event.(*startTipEvent); ok {
		epoch, ok := a.startTipEpoch(ctx, startTip)
		if !ok {
			return fn.Ok[actormsg.VTXOActorResp](VTXOActorResponse{
				PriorState: a.state,
				NewState:   a.state,
			})
		}

		event = epoch
	}

	vtxoEvent, ok := event.(VTXOEvent)
	if !ok {
		return fn.Err[actormsg.VTXOActorResp](
			fmt.Errorf("unexpected event type: %T", event),
		)
	}
	if epoch, block := vtxoEvent.(*BlockEpochEvent); block {
		a.lastEpochHeight = max(a.lastEpochHeight, epoch.Height)
		a.repairLegacyCreatedHeight(ctx)
	}

	cohortEvent, cohortRefresh := vtxoEvent.(*CohortRefreshEvent)
	release, cohortRelease := vtxoEvent.(*CohortRefreshReleaseEvent)
	if cohortRelease {
		if !a.hasAutoRefreshCohort ||
			a.autoRefreshCohortLeader != release.LeaderOutpoint ||
			a.autoRefreshCohortGeneration != release.Generation {
			return fn.Ok[actormsg.VTXOActorResp](VTXOActorResponse{
				PriorState: a.state,
				NewState:   a.state,
			})
		}

		vtxoEvent = &ForfeitReleasedEvent{}
	}

	if height, automatic := automaticRefreshHeight(vtxoEvent); automatic {
		a.lastObservedHeight = max(a.lastObservedHeight, height)
		if a.deferAutomaticRefresh(ctx, height) {
			return fn.Ok[actormsg.VTXOActorResp](VTXOActorResponse{
				PriorState: a.state,
				NewState:   a.state,
			})
		}
	}

	vtxoEvent = a.preflightCriticalExit(ctx, vtxoEvent)

	var refreshKey *btcec.PublicKey
	if cohortRefresh {
		refreshKey = cohortEvent.OperatorKey
	}
	preflightKey, deferRefresh, err := a.preflightAutoRefresh(
		ctx, vtxoEvent,
	)
	if err != nil {
		a.logger(ctx).WarnS(ctx, "Automatic refresh preflight failed",
			err,
			slog.String("outpoint", a.cfg.VTXO.Outpoint.String()),
		)

		return fn.Err[actormsg.VTXOActorResp](
			fmt.Errorf("preflight automatic refresh: %w", err),
		)
	}
	a.maybeWarnShortAssetFreeWindow(ctx, vtxoEvent)
	if deferRefresh {
		return fn.Ok[actormsg.VTXOActorResp](VTXOActorResponse{
			PriorState: a.state,
			NewState:   a.state,
		})
	}
	if preflightKey != nil {
		refreshKey = preflightKey
	}
	transition, err := a.state.ProcessEvent(ctx, vtxoEvent, a.env)
	if err != nil {
		request, signing := vtxoEvent.(*ForfeitRequestEvent)
		exiting := signing && errors.Is(err, ErrExitInFlight)
		if exiting {
			// Tell acknowledges enqueue only. Return the refusal
			// through the retained signature relay, naming the
			// exact request so a delayed message cannot cancel
			// another round.
			a.tellManager(ctx, &RelayToRoundMsg{
				Payload: &round.ForfeitSignatureRejected{
					VTXOOutpoint: a.cfg.VTXO.Outpoint,
					RoundID:      request.RoundID,
					Reason:       err.Error(),
				},
			})
		}

		// Expected cohort contention is summarized once by the manager.
		// An exit refusing a stale signing request is also expected.
		// Keep real state-machine failures operator-visible.
		if !errors.Is(err, ErrCohortReservationNotOwned) && !exiting {
			a.logger(ctx).ErrorS(
				ctx,
				"VTXO FSM ProcessEvent failed",
				err,
				slog.String(
					"event_type",
					fmt.Sprintf("%T", vtxoEvent),
				),
				slog.String(
					"outpoint",
					a.cfg.VTXO.Outpoint.String(),
				),
			)
		}

		return fn.Err[actormsg.VTXOActorResp](
			fmt.Errorf("process event: %w", err),
		)
	}

	// Log transition details.
	var outboxLen int
	transition.NewEvents.WhenSome(func(emitted VTXOEmittedEvent) {
		outboxLen = len(emitted.Outbox)
	})
	a.logger(ctx).DebugS(ctx, "VTXO FSM transition completed",
		slog.String(
			"next_state", fmt.Sprintf("%T", transition.NextState),
		),
		slog.Int("outbox_len", outboxLen),
	)

	priorState := a.state

	// Type assert the next state to VTXOState.
	nextState, ok := transition.NextState.(VTXOState)
	if !ok {
		return fn.Err[actormsg.VTXOActorResp](
			fmt.Errorf("unexpected state type: %T",
				transition.NextState),
		)
	}
	// Extract outbox messages for caller to dispatch.
	var outbox []VTXOOutMsg
	transition.NewEvents.WhenSome(func(emitted VTXOEmittedEvent) {
		outbox = emitted.Outbox
	})

	// Process persistence updates before publishing the in-memory state
	// transition. If the durable write fails, callers must see an error
	// and retries must re-drive the original state rather than observing
	// a terminal state that never made it to disk.
	roundRequest, err := a.processOutboxWithOperatorKey(
		ctx, outbox, refreshKey,
	)
	if err != nil {
		return fn.Err[actormsg.VTXOActorResp](err)
	}

	a.recordAutomaticRefreshRelease(ctx, priorState, vtxoEvent)
	if cohortRefresh {
		_, wasLive := priorState.(*LiveState)
		_, isPending := nextState.(*PendingForfeitState)
		if wasLive && isPending {
			a.autoRefreshCohortLeader = cohortEvent.LeaderOutpoint
			a.autoRefreshCohortGeneration = cohortEvent.Generation
			a.hasAutoRefreshCohort = true
		}
	}
	if _, released := vtxoEvent.(*ForfeitReleasedEvent); released {
		a.hasAutoRefreshCohort = false
	}

	a.state = nextState

	// Deferred automatic relays must not authorize a later reservation.
	// Invalidate only after persistence and the state transition succeed.
	if a.pendingRefreshDelivery != nil &&
		!isPendingForfeitState(nextState) {

		a.pendingRefreshDelivery.Store(false)
		a.pendingRefreshDelivery = nil
	}

	// Unsubscribe from block epochs when reaching terminal state.
	if a.state.IsTerminal() && !priorState.IsTerminal() {
		a.unsubscribeBlockEpochs(ctx)
	}

	return fn.Ok[actormsg.VTXOActorResp](VTXOActorResponse{
		PriorState:   priorState,
		NewState:     a.state,
		Outbox:       outbox,
		RoundRequest: roundRequest,
	})
}

// automaticRefreshHeight identifies block- and cohort-driven maintenance
// events. Other VTXO events, especially manual reservations, never consult the
// automatic cooldown.
func automaticRefreshHeight(event VTXOEvent) (int32, bool) {
	switch evt := event.(type) {
	case *BlockEpochEvent:
		return evt.Height, true

	case *CohortRefreshEvent:
		return evt.Height, true

	case *criticalRefreshEvent:
		return evt.Height, true

	default:
		return 0, false
	}
}

// deferAutomaticRefresh applies the fixed cooldown only while cooperative
// maintenance remains safe. Critical/expired LiveState decisions bypass it so
// retry throttling can never defer unilateral exit or expiry accounting.
func (a *VTXOActor) deferAutomaticRefresh(ctx context.Context,
	height int32) bool {

	if a.autoRefreshRetryHeight <= 0 {
		return false
	}
	if height >= a.autoRefreshRetryHeight {
		a.autoRefreshRetryHeight = 0

		return false
	}

	switch state := a.state.(type) {
	case *LiveState:
		status := a.env.ExpiryConfig.CheckExpiry(state.VTXO, height)
		if status == ExpiryStatusCritical ||
			status == ExpiryStatusExpired {

			a.autoRefreshRetryHeight = 0

			return false
		}
		state.LastCheckedHeight = height

	case *ExpiredState:
		// Expired recovery is already racing an operator sweep. Never
		// throttle it, even if an earlier live refresh installed a
		// cooldown just before the deadline.
		a.autoRefreshRetryHeight = 0

		return false

	default:
		return false
	}

	a.logger(ctx).DebugS(ctx, "Automatic refresh retry is cooling down",
		slog.String("outpoint", a.cfg.VTXO.Outpoint.String()),
		slog.Int("height", int(height)),
		slog.Int("retry_height", int(a.autoRefreshRetryHeight)),
	)

	return true
}

// recordAutomaticRefreshRelease starts a common cooldown for every member of
// a failed cohort. RequestedAtHeight distinguishes expiry-driven reservations
// from manual ones, so a rejected send/leave never changes this policy.
func (a *VTXOActor) recordAutomaticRefreshRelease(ctx context.Context,
	prior VTXOState, event VTXOEvent) {

	if _, released := event.(*ForfeitReleasedEvent); !released {
		return
	}
	pending, automatic := prior.(*PendingForfeitState)
	if !automatic || pending.RequestedAtHeight <= 0 {
		return
	}

	baseHeight := max(
		pending.RequestedAtHeight, a.lastObservedHeight,
	)
	delay := autoRefreshRetryDelayBlocks
	if pending.VTXO != nil && pending.VTXO.TaprootAssetRoot != nil {
		delay += assetAutoRefreshRetryStaggerBlocks
	}
	a.autoRefreshRetryHeight = baseHeight + delay

	a.logger(ctx).InfoS(
		ctx,
		"Automatic refresh released; applying retry cooldown",
		slog.String("outpoint", a.cfg.VTXO.Outpoint.String()),
		slog.Int("retry_delay_blocks", int(delay)),
		slog.Int("retry_height", int(a.autoRefreshRetryHeight)),
	)
}

// maybeWarnShortAssetFreeWindow logs once at Info when a live asset VTXO
// enters the refresh threshold while the operator's advertised free refresh
// window is non-zero yet at or below the VTXO's critical exit threshold. In
// that configuration unilateral exit fires before the free window opens.
func (a *VTXOActor) maybeWarnShortAssetFreeWindow(ctx context.Context,
	event VTXOEvent) {

	if a.assetWindowTooShortWarned || a.env.ExpiryConfig == nil ||
		a.env.ExpiryConfig.FreeRefreshWindow == nil {
		return
	}
	liveState, ok := a.state.(*LiveState)
	if !ok || liveState.VTXO == nil ||
		liveState.VTXO.TaprootAssetRoot == nil {
		return
	}
	height, automatic := automaticRefreshHeight(event)
	if !automatic {
		return
	}
	if a.env.ExpiryConfig.CheckExpiry(liveState.VTXO, height) !=
		ExpiryStatusNeedsRefresh {
		return
	}

	window := a.env.ExpiryConfig.FreeRefreshWindow()
	if window == 0 {
		return
	}
	crit := a.env.ExpiryConfig.CalculateCriticalThreshold(liveState.VTXO)
	if int64(window) > int64(crit) {
		return
	}

	a.assetWindowTooShortWarned = true
	a.logger(ctx).InfoS(ctx,
		"Operator free refresh window cannot trigger automatic asset "+
			"refresh before critical exit",
		slog.String("outpoint", a.cfg.VTXO.Outpoint.String()),
		slog.Uint64("free_refresh_window_blocks", uint64(window)),
		slog.Int("critical_threshold_blocks", int(crit)),
	)
}

// processOutbox routes outbox messages to their destinations. This includes
// persistence updates, messages to the round actor, chain resolver, and
// manager for cleanup. Status updates are always persisted before any
// notification side effects so persistence failures leave the actor state
// unchanged and retryable.
func (a *VTXOActor) processOutbox(ctx context.Context,
	outbox []VTXOOutMsg) error {

	_, err := a.processOutboxWithOperatorKey(ctx, outbox, nil)

	return err
}

// processOutboxWithOperatorKey routes outbox messages while reusing the key
// fetched immediately before an automatic refresh transition.
func (a *VTXOActor) processOutboxWithOperatorKey(ctx context.Context,
	outbox []VTXOOutMsg, refreshKey *btcec.PublicKey) (
	*round.RefreshVTXORequest, error) {

	var cohortRequest *round.RefreshVTXORequest

	// Persist status updates first so a DB failure causes Receive to
	// return an error before applying the in-memory state transition.
	for _, msg := range outbox {
		statusUpdate, ok := msg.(*VTXOStatusUpdate)
		if !ok {
			continue
		}

		if err := a.processStatusUpdate(ctx, statusUpdate); err != nil {
			return nil, err
		}
	}

	for _, msg := range outbox {
		switch m := msg.(type) {
		case *VTXOStatusUpdate:
			continue

		case *ForfeitRequest:
			// Relay forfeit request through the manager. The
			// manager forwards it to the round actor. We build
			// the round-specific message here since the VTXO
			// actor has the descriptor data needed.
			vtxo := a.cfg.VTXO
			var err error
			if refreshKey == nil && a.cfg.FetchOperatorKey != nil {
				refreshKey, err = a.fetchOperatorKey(ctx)
			}
			var policyTemplate []byte
			if err == nil {
				policyTemplate, err =
					a.refreshOutputTemplateWithKey(
						ctx, vtxo, refreshKey,
					)
			}
			var (
				assetRef    string
				assetAmount uint64
				authSpend   *arkscript.SpendPath
			)
			if err == nil && vtxo.TaprootAssetRoot != nil {
				assetRef, assetAmount, authSpend, err =
					composeAssetAutoRefreshFields(vtxo)
			}
			if err != nil {
				// WarnS, not ErrorS: this can fail because
				// the FetchOperatorKey callback returned an
				// error (operator unreachable, fresh GetInfo
				// timed out) — an external trigger, not an
				// internal bug. Roll the durable reservation
				// back below so the next expiry tick can retry.
				a.logger(ctx).WarnS(
					ctx,
					"Failed to build refresh output "+
						"template",
					err,
					slog.String(
						"outpoint",
						vtxo.Outpoint.String(),
					),
				)

				// Pending cohort adoption did not write a new
				// status; its original leader relay remains
				// authoritative. Do not roll its existing
				// reservation back on a duplicate template
				// failure.
				if m.CohortMember &&
					isPendingForfeitState(a.state) {
					return nil, fmt.Errorf("build refresh "+
						"output template: %w", err)
				}

				rollbackStatus := VTXOStatusLive
				_, expired := a.state.(*ExpiredState)
				if expired {
					rollbackStatus = VTXOStatusExpired
				}

				rollbackErr := a.processStatusUpdate(
					ctx, &VTXOStatusUpdate{
						Outpoint:  vtxo.Outpoint,
						NewStatus: rollbackStatus,
					},
				)
				if rollbackErr != nil {
					return nil, errors.Join(
						err, fmt.Errorf(
							"roll back failed "+
								"automatic "+
								"refresh: %w",
							rollbackErr),
					)
				}

				return nil, fmt.Errorf("build refresh output "+
					"template: %w", err)
			}

			// Quote the operator fee for this VTXO so the
			// RefreshVTXORequest.OperatorFee field carries an
			// advisory hint to downstream emitters under the
			// seal-time fee handshake (#270). The server is the
			// authoritative fee source — it fills the new VTXO
			// amount at seal time via computeSealTimeQuotes —
			// so the value returned here is observability only
			// and is not persisted into the intent shape.
			operatorFee := a.quoteRefreshFee(
				ctx, vtxo, m.LastCheckedHeight,
			)

			refreshReq := &round.RefreshVTXORequest{
				VTXOOutpoint:   m.VTXOOutpoint,
				Amount:         int64(vtxo.Amount),
				OperatorFee:    int64(operatorFee),
				Automatic:      true,
				BatchExpiry:    vtxo.BatchExpiry,
				TriggerHeight:  m.LastCheckedHeight,
				ExpandCohort:   m.ExpandCohort,
				OperatorKey:    refreshKey,
				PolicyTemplate: policyTemplate,
				OwnerKey:       vtxo.ClientKey,
				AssetRef:       assetRef,
				AssetAmount:    assetAmount,
				AuthSpend:      authSpend,
			}
			if m.CohortMember {
				cohortRequest = refreshReq

				continue
			}
			a.tellManager(ctx, &RelayToRoundMsg{
				Payload: refreshReq,
			})

		case *ForfeitSignatureSubmission:
			resp := &round.ForfeitSignatureResponse{
				VTXOOutpoint:        m.VTXOOutpoint,
				RoundID:             m.RoundID,
				ForfeitTx:           m.ForfeitTx,
				Signature:           m.Signature,
				ParticipantVTXOSigs: m.ParticipantVTXOSigs,
				SpendPath:           m.SpendPath,
			}

			// Forfeit signatures are produced after an async
			// round->VTXO handoff. Detach the enqueue context so
			// the manager relay does not depend on the original
			// server-message handler still being live.
			notifyCtx := context.WithoutCancel(ctx)
			a.tellManager(notifyCtx, &RelayToRoundMsg{
				Payload: resp,
			})

		case *ExpiringNotification:
			// Route directly to chain resolver for unilateral
			// exit handling. We strip the FSM transition's
			// per-message processCtx via context.WithoutCancel
			// so the registry handoff outlives this Receive
			// invocation: the processCtx fires its cancel as
			// soon as Receive returns, and a manual
			// ForceUnrollEvent path triggered by an RPC Ask
			// would otherwise have its admission context
			// canceled mid-enqueue and the unroll job
			// silently dropped.
			if a.cfg.ChainResolver != nil {
				notifyCtx := context.WithoutCancel(ctx)
				err := a.cfg.ChainResolver.Tell(notifyCtx, *m)
				if err != nil {
					a.logger(ctx).WarnS(
						ctx,
						"Failed to tell chain resolver",
						err,
						slog.String(
							"outpoint",
							m.VTXO.Outpoint.
								String(),
						))
				}
			}

			// Post the unilateral exit to the ledger. We only
			// know the VTXO value at this point: the on-chain
			// miner fee and confirmation height are determined
			// by the chain resolver later, so ExitCostSat /
			// BlockHeight are posted as 0 here and the chain
			// resolver is expected to book a refining entry
			// (future wiring) when the exit actually confirms.
			// Emitting now gives accounting an immediate
			// "VTXO left off-chain custody via exit" record
			// and keeps vtxo_balance in sync with reality even
			// if the confirmation flow is delayed.
			a.emitExitCost(ctx, m)

		case *VTXOTerminatedNotification:
			// Notify manager to remove this actor from tracking.
			a.tellManager(ctx, &VTXOTerminatedMsg{
				Outpoint:   m.VTXOOutpoint,
				FinalState: m.FinalState,
				Reason:     m.Reason,
			})
		}
	}

	return cohortRequest, nil
}

// isPendingForfeitState reports whether a lifecycle state already owns a
// cooperative forfeit reservation.
func isPendingForfeitState(state VTXOState) bool {
	_, ok := state.(*PendingForfeitState)

	return ok
}

// processStatusUpdate persists a VTXO status transition and returns any write
// error to the actor caller so higher-level durable workflows can retry.
func (a *VTXOActor) processStatusUpdate(ctx context.Context,
	m *VTXOStatusUpdate) error {

	// For forfeiting status with a forfeit tx, use MarkForfeiting to
	// persist both status and the signed tx for crash recovery.
	var err error
	isForfeitingWithTx := m.NewStatus == VTXOStatusForfeiting &&
		m.ForfeitTx != nil

	a.logger(ctx).DebugS(ctx, "Processing VTXOStatusUpdate",
		slog.String("outpoint", m.Outpoint.String()),
		slog.String("new_status", m.NewStatus.String()),
		slog.Bool("has_forfeit_tx", m.ForfeitTx != nil),
		slog.Bool("is_forfeiting_with_tx", isForfeitingWithTx),
	)

	switch {
	case m.ManualExitOptions != nil:
		store, ok := a.cfg.Store.(interface {
			UpdateVTXOStatusWithExitOptions(context.Context,
				wire.OutPoint, *actormsg.ManualExitOptions,
				bool) error
		})
		if !ok {
			return fmt.Errorf("VTXO store cannot persist manual " +
				"exit options")
		}
		err = store.UpdateVTXOStatusWithExitOptions(
			ctx, m.Outpoint, m.ManualExitOptions,
			m.ReleaseSpendReservation,
		)

	case isForfeitingWithTx:
		err = a.cfg.Store.MarkForfeiting(
			ctx, m.Outpoint, m.RoundID, m.ForfeitTx,
		)
		a.logger(ctx).DebugS(ctx, "Called MarkForfeiting",
			slog.String("outpoint", m.Outpoint.String()),
			slog.String("round_id", m.RoundID),
			slog.Bool("error", err != nil),
		)

	case m.ReleaseSpendReservation:
		// Leaving SpendingState: drop the durable reservation row in
		// the same transaction as the status change so a stale row can
		// never mask a future orphan on this outpoint.
		err = a.cfg.Store.UpdateVTXOStatusReleasingReservation(
			ctx, m.Outpoint, m.NewStatus,
		)

	default:
		err = a.cfg.Store.UpdateVTXOStatus(
			ctx, m.Outpoint, m.NewStatus,
		)
	}
	if err != nil {
		a.logger(ctx).ErrorS(ctx, "Failed to update VTXO status",
			err,
			slog.String("outpoint", m.Outpoint.String()),
			slog.String("status", m.NewStatus.String()),
		)

		return fmt.Errorf("persist vtxo status %s to %s: %w",
			m.Outpoint, m.NewStatus, err)
	}

	return nil
}

// subscribeBlockEpochs registers for block notifications with chainsource.
func (a *VTXOActor) subscribeBlockEpochs(ctx context.Context) error {
	callerID := fmt.Sprintf("vtxo.%s", a.cfg.VTXO.Outpoint.String())

	epochRef := chainsource.MapBlockEpoch(a.selfRef,
		func(epoch chainsource.BlockEpoch) actormsg.VTXOActorMsg {
			return &BlockEpochEvent{
				Height:    epoch.Height,
				Hash:      epoch.Hash,
				Timestamp: epoch.Timestamp,
			}
		},
	)

	req := &chainsource.SubscribeBlocksRequest{
		CallerID:    callerID,
		NotifyActor: fn.Some(epochRef),
	}

	future := a.cfg.ChainSource.Ask(ctx, req)
	result := future.Await(ctx)
	if result.IsErr() {
		return fmt.Errorf("subscribe blocks: %w", result.Err())
	}

	a.logger(ctx).DebugS(ctx, "Subscribed to block epochs",
		slog.String("vtxo", a.cfg.VTXO.Outpoint.String()),
	)

	return nil
}

// unsubscribeBlockEpochs cancels the block epoch subscription.
func (a *VTXOActor) unsubscribeBlockEpochs(ctx context.Context) {
	callerID := fmt.Sprintf("vtxo.%s", a.cfg.VTXO.Outpoint.String())

	err := a.cfg.ChainSource.Tell(
		ctx, &chainsource.UnsubscribeBlocksRequest{
			CallerID: callerID,
		},
	)
	if err != nil {
		a.logger(ctx).WarnS(ctx,
			"Failed to unsubscribe from blocks",
			err,
			slog.String(
				"vtxo",
				a.cfg.VTXO.Outpoint.String(),
			))
	}

	a.logger(ctx).DebugS(ctx, "Unsubscribed from block epochs",
		slog.String("vtxo", a.cfg.VTXO.Outpoint.String()),
	)
}

// CurrentState returns the actor's current FSM state.
func (a *VTXOActor) CurrentState() VTXOState {
	return a.state
}

// VTXOActorResponse is returned from processing an event.
type VTXOActorResponse struct {
	PriorState VTXOState
	NewState   VTXOState
	Outbox     []VTXOOutMsg

	// RoundRequest is populated only for a manager-coordinated cohort
	// member. Returning the request to the coordinator avoids re-entering
	// the manager's own bounded mailbox while its discovery turn is active.
	RoundRequest *round.RefreshVTXORequest
}

// VTXOActorResp implements actormsg.VTXOActorResp marker interface.
func (VTXOActorResponse) VTXOActorResp() {}

// statusToState converts a persisted VTXOStatus to the appropriate FSM state.
// For forfeiting state, it fetches the persisted forfeit tx for crash recovery.
func statusToState(ctx context.Context, vtxo *Descriptor, store VTXOStore,
	logger btclog.Logger) VTXOState {

	switch vtxo.Status {
	case VTXOStatusLive:
		return &LiveState{
			VTXO:              vtxo,
			LastCheckedHeight: vtxo.CreatedHeight,
		}

	case VTXOStatusSpending:
		return &SpendingState{
			VTXO:              vtxo,
			LastCheckedHeight: vtxo.CreatedHeight,
		}

	case VTXOStatusExpired:
		// Non-terminal: the actor is restored so the VTXO can still be
		// forfeited into a round to recover its value. The observation
		// height is not persisted; creation height cannot substitute.
		return &ExpiredState{VTXO: vtxo}

	case VTXOStatusPendingForfeit:
		return &PendingForfeitState{VTXO: vtxo, RequestedAtHeight: 0}

	case VTXOStatusForfeiting:
		// Fetch the persisted forfeit tx for crash recovery.
		var forfeitTx *wire.MsgTx
		if store != nil {
			tx, err := store.GetForfeitTx(ctx, vtxo.Outpoint)
			if err != nil && logger != nil {
				logger.WarnS(ctx, "Could not get forfeit tx",
					err,
					slog.String(
						"outpoint",
						vtxo.Outpoint.String(),
					),
				)
			}
			forfeitTx = tx
		}

		return &ForfeitingState{
			VTXO:       vtxo,
			NewRoundID: vtxo.ForfeitRoundID,
			ForfeitTx:  forfeitTx,
		}

	case VTXOStatusForfeited:
		return &ForfeitedState{
			VTXO:       vtxo,
			NewRoundID: vtxo.ForfeitRoundID,
		}

	case VTXOStatusSpent:
		return &SpentState{VTXO: vtxo}

	case VTXOStatusUnilateralExit:
		return &UnilateralExitState{
			VTXO:   vtxo,
			Reason: "recovered from storage",
		}

	case VTXOStatusFailed:
		return &FailedState{
			VTXO:   vtxo,
			Reason: "recovered from storage",
		}

	default:
		return &LiveState{
			VTXO:              vtxo,
			LastCheckedHeight: vtxo.CreatedHeight,
		}
	}
}
