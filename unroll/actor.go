package unroll

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/baselib/protofsm"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/ledger"
	"github.com/lightninglabs/wavelength/lib/recovery"
	"github.com/lightninglabs/wavelength/txconfirm"
	"github.com/lightninglabs/wavelength/unrollplan"
	"github.com/lightninglabs/wavelength/vtxo"
	fn "github.com/lightningnetwork/lnd/fn/v2"
)

// Config configures one durable per-target VTXO unroll actor.
type Config struct {
	// workers belongs to the registry and retains removed terminal
	// children.
	workers *sync.WaitGroup

	// TargetOutpoint is the VTXO being unrolled.
	TargetOutpoint wire.OutPoint

	// ActorID is the durable actor mailbox ID. When empty it
	// falls back to a deterministic ID derived from the target.
	ActorID string

	// DeliveryStore provides durable mailbox and checkpoint persistence.
	DeliveryStore actor.DeliveryStore

	// ProofAssembler resolves the immutable local proof for the target.
	ProofAssembler ProofAssembler

	// VTXOStore loads the descriptor used for final sweep signing.
	VTXOStore vtxo.VTXOStore

	// TxConfirmRef is the shared tx-confirmation actor.
	TxConfirmRef actor.ActorRef[txconfirm.Msg, txconfirm.Resp]

	// ChainSource provides fee estimation for sweep construction.
	ChainSource actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	]

	// ExitSpendPolicyResolver reconstructs the exit policy for the durable
	// kind/ref stored on the unroll job. If nil, the actor uses the
	// built-in standard VTXO timeout resolver.
	ExitSpendPolicyResolver ExitSpendPolicyResolver

	// AssetClaimer claims an asset VTXO in place of the final sweep. If
	// nil, the exit of an asset VTXO stops before its final spend.
	AssetClaimer AssetClaimer

	// Wallet provides sweep destination derivation and
	// timeout-path signing.
	Wallet SweepWallet

	// Log is an optional logger.
	Log fn.Option[btclog.Logger]

	// MaxSweepFeeRateSatPerVByte clamps pathological fee estimates.
	MaxSweepFeeRateSatPerVByte int64

	// SweepFeeRateFallbackSatPerVByte is used only when fee estimation
	// fails. Zero lets the exit policy choose whether to defer or use its
	// own emergency rate. A positive value overrides the policy and is
	// intended for controlled local networks.
	SweepFeeRateFallbackSatPerVByte int64

	// FraudCheckpointSafetyMargin overrides the recipient backstop
	// margin (in blocks) for fraud-triggered unroll jobs. Zero falls
	// back to defaultFraudCheckpointSafetyMargin. Plumbed onto the
	// FSM Environment.
	FraudCheckpointSafetyMargin int32

	// LegacyProofScanFloor is the earliest block at which a supported
	// deployment on the configured public network could have created a
	// compatible commitment transaction. It bounds proof scans for legacy
	// descriptors whose exact commitment height is unavailable. Zero, one,
	// or a value above the current tip falls back to block 1.
	LegacyProofScanFloor uint32

	// RegistryRef receives terminal notifications from this actor when set.
	RegistryRef actor.TellOnlyRef[RegistryMsg]

	// LedgerSink receives the confirmed on-chain exit fee once the
	// final sweep has confirmed.
	LedgerSink fn.Option[ledger.Sink]

	// OwnedWalletScripts identifies which sweep output paid our own
	// wallet. See RegistryConfig.OwnedWalletScripts.
	OwnedWalletScripts fn.Option[OwnedWalletScriptChecker]

	// proofNodeFloorAlerts is shared by every child of one registry so all
	// legacy fallback scans produce one operator alert.
	proofNodeFloorAlerts *proofNodeFloorAlertDeduper

	// cleanupDone closes when the registry stops. Terminal cleanup outlives
	// this child but must not retry after its owning registry has stopped.
	cleanupDone <-chan struct{}
}

// VTXOUnrollActor wraps one durable per-target unroll actor.
type VTXOUnrollActor struct {
	ref      actor.ActorRef[Msg, Resp]
	durable  *actor.DurableActor[Msg, Resp]
	stop     func()
	behavior *behavior
}

// Ref returns the public actor reference.
func (a *VTXOUnrollActor) Ref() actor.ActorRef[Msg, Resp] {
	return a.ref
}

// Stop stops the underlying durable actor.
func (a *VTXOUnrollActor) Stop() {
	if a == nil {
		return
	}

	if a.stop != nil {
		a.stop()

		return
	}

	if a.durable != nil {
		a.durable.Stop()
	}
}

// NewVTXOUnrollActor creates and starts one durable VTXO unroll actor.
func NewVTXOUnrollActor(cfg Config) (*VTXOUnrollActor, error) {
	if cfg.ActorID == "" {
		cfg.ActorID = actorIDForTarget(cfg.TargetOutpoint)
	}
	if cfg.proofNodeFloorAlerts == nil {
		cfg.proofNodeFloorAlerts = newProofNodeFloorAlertDeduper()
	}

	behavior := &behavior{
		cfg: cfg,
		log: cfg.Log.UnwrapOr(btclog.Disabled),
	}
	if err := behavior.restoreCheckpoint(context.Background()); err != nil {
		return nil, err
	}

	durableCfg := actor.DefaultDurableTxActorConfig[Msg, Resp, unrollTx](
		cfg.ActorID, behavior, behavior.bindStores, cfg.DeliveryStore,
		newCodec(),
	)
	if cfg.workers == nil {
		cfg.workers = &sync.WaitGroup{}
		behavior.cfg.workers = cfg.workers
	}
	durableCfg.Wg = cfg.workers
	durableCfg.Log = cfg.Log

	durable, err := actor.NewDurableActor(durableCfg).Unpack()
	if err != nil {
		return nil, err
	}
	behavior.selfRef = durable.TellRef()
	durable.Start()
	var stopOnce sync.Once

	return &VTXOUnrollActor{
		ref:     durable.Ref(),
		durable: durable,
		stop: func() {
			stopOnce.Do(func() {
				cfg.workers.Add(1)
				durable.Stop()
				go func() {
					defer cfg.workers.Done()
					_ = durable.Wait(context.Background())
					// Chain watches use stable target IDs.
					// Preserve their existing registration
					// lifecycle rather than unregister a
					// newer incarnation's watches.
					behavior.stopFSM()
				}()
			})
		},
		behavior: behavior,
	}, nil
}

// behavior is the durable actor behavior for one target outpoint.
type behavior struct {
	cfg     Config
	log     btclog.Logger
	selfRef actor.TellOnlyRef[Msg]

	proof   *recovery.Proof
	planner *unrollplan.Planner
	desc    *vtxo.Descriptor
	session *Session
	pending *actorCheckpoint

	sweepTx *wire.MsgTx

	// sweepWallet retains one destination across unsigned build deferrals.
	// Signed candidates carry their destination in the durable checkpoint.
	sweepWallet SweepWallet

	// cancelledSweep remembers only an acknowledged cancellation. Restart
	// clears it so a persisted rejection always replays its cleanup.
	cancelledSweep fn.Option[chainhash.Hash]

	// replacedSweeps retains signed candidates that can still confirm.
	replacedSweeps []*wire.MsgTx

	// restoredCheckpointPending keeps the first admission message on a
	// newly constructed actor responsible for reissuing restored work, even
	// if an older durable notification reaches the actor first.
	restoredCheckpointPending bool

	blockSubActive           bool
	spendWatchActive         bool
	proofSpendWatches        map[wire.OutPoint]struct{}
	proofNodeFloorWarned     bool
	awaitingAssetDestination bool

	// sourceSpendWatches tracks the external (non-proof) funding outpoints
	// the recovery roots hang off of — the round batch/commitment outputs.
	// A confirmed foreign spend of one of these (an operator sweeping an
	// expired batch) makes the whole proof unbroadcastable, so we watch
	// them to fail the exit terminally instead of materializing forever
	// (wavelength#1050). Membership also lets handleSpendObserved recognise
	// a source conflict and report it distinctly from a generic external
	// spend.
	sourceSpendWatches map[wire.OutPoint]struct{}

	terminalNotified           bool
	exitCostNotified           bool
	proceedsRecorded           bool
	abandonedBroadcastsRemoved bool

	// failedBroadcastTxids records every txid txconfirm has reported as
	// failed during this actor lifetime. It exists because applyFailedEvent
	// strips the failing txid from PlannerState.InFlightTxids before it
	// stamps FailReason, so by the time the terminal cleanup reads planner
	// state the transaction that actually killed the job is no longer
	// listed there — and that is precisely the transaction lnd is still
	// rebroadcasting (wavelength#609). Kept in memory only: the registry
	// restores non-terminal records, so a terminal job never re-runs the
	// cleanup after a restart and has nothing to reload.
	failedBroadcastTxids map[chainhash.Hash]struct{}

	// requiredLockTime caches the exit policy's absolute nLockTime once the
	// policy has been resolved (in startSweep). The standard timeout policy
	// reports zero; a vHTLC refund-without-receiver policy reports the
	// height the sweep must wait for. It feeds the best-case block estimate
	// so a policy-gated sweep is not reported as imminent. None until the
	// sweep phase resolves the policy.
	requiredLockTime fn.Option[uint32]

	// routeRetryPending records that the current FSM state was durably
	// staged before an outbox effect failed. The next turn replays the
	// checkpoint's in-flight work through ResumeEvent before applying its
	// own message. This is in-memory only because process restart already
	// enters through ResumeUnrollRequest.
	routeRetryPending bool
}

// unrollTx is the transaction-scoped store handed to the unroll behavior inside
// each Read/Stage/Commit phase. The unroll actor's only durable write is its
// checkpoint, so the store is thin: it carries the actor ID plus the per-call
// DeliveryStore whose SaveCheckpoint/LoadCheckpoint join the framework
// transaction via the closure context.
type unrollTx struct {
	store   actor.DeliveryStore
	actorID string
}

// bindStores is the StoreFactory for the unroll Read/Stage/Commit path. It must
// thread the per-call DeliveryStore -- the handle SaveCheckpoint reads the
// active *sql.Tx off of -- rather than a captured one, so every checkpoint
// write lands in the transaction the framework opened for that phase.
func (b *behavior) bindStores(_ context.Context,
	ds actor.DeliveryStore) unrollTx {

	return unrollTx{
		store:   ds,
		actorID: b.cfg.ActorID,
	}
}

// behavior runs on the durable actor Read/Commit execution path: it persists
// each checkpoint with a short, lock-releasing Stage ahead of the txconfirm IO
// and consumes the message with one lease-fenced Commit, so the SQLite writer
// is never held across a cross-actor Ask.
var _ actor.TxBehavior[Msg, Resp, unrollTx] = (*behavior)(nil)

// Receive processes one durable actor message. It is the single entry
// point for every input that drives the unroll FSM: admission, restart,
// chain events, txconfirm notifications, external spends, and status
// probes. The job of Receive is purely translation — it maps the durable
// message surface onto the internal FSM [Event] surface and delegates to
// handleEvent, which runs the apply-persist-route-notify pipeline.
//
// Inputs fall into four groups:
//
//   - Admission (StartUnrollRequest, ResumeUnrollRequest): open a new
//     session or continue a restored one. Trigger is propagated so the
//     control-plane knows whether we started manually, near expiry, or
//     on restart.
//
//   - Chain observations (HeightObservedMsg, TxConfirmedMsg, TxFailedMsg,
//     SpendObservedMsg): progress the planner. TxFailedMsg reasons are
//     annotated with proof-vs-sweep context here so FSM terminal reasons
//     read usefully later. SpendObservedMsg has its own handler because
//     it needs to classify the spender before deciding whether to fail.
//
//   - Status probes (GetStateRequest): read-only, bypass the FSM apply
//     path entirely, just snapshot the current state.
//
// Unknown messages are rejected with a typed error rather than silently
// dropped so codec/dispatch mismatches are loud.
func (b *behavior) Receive(ctx context.Context, msg Msg,
	ax actor.Exec[unrollTx]) fn.Result[Resp] {

	// GetStateRequest is a read-only status probe: it drives no FSM
	// transition and writes nothing, so it returns directly without a Stage
	// or a Commit. The framework's non-transactional tail acks the Ask once
	// the behavior returns.
	if _, ok := msg.(*GetStateRequest); ok {
		return fn.Ok[Resp](b.stateResponse(ctx))
	}

	// Run the FSM pipeline. Every checkpoint write inside is a short,
	// lock-releasing Stage and the slow txconfirm IO runs with no writer
	// transaction held; dispatch never commits.
	if b.routeRetryPending {
		if err := b.reissueStagedRoute(ctx, ax); err != nil {
			return fn.Err[Resp](err)
		}

		// The retry just reissued every effect from the restored
		// checkpoint. Do not translate a following Start into a second
		// Resume during the same turn.
		b.restoredCheckpointPending = false
	}

	res := b.dispatch(ctx, ax, msg)
	if res.IsErr() {

		// The behavior did not commit. Durable Tells are nacked for
		// redelivery; Asks return the error to their caller. If route
		// IO failed after Stage, routeRetryPending makes the next live
		// turn reissue the checkpoint's in-flight work before it
		// applies its own message.
		return res
	}

	// Single consume point: fold the lease-fenced ack, the dedup mark, and
	// a final checkpoint re-persist into one short writer transaction. A
	// lost lease surfaces here as actor.ErrLeaseLost and the Staged
	// checkpoints survive for an idempotent replay.
	if err := b.commitAck(ctx, ax); err != nil {
		return fn.Err[Resp](err)
	}
	b.routeRetryPending = false
	switch msg.(type) {
	case *StartUnrollRequest, *ResumeUnrollRequest:
		b.restoredCheckpointPending = false
	}

	return res
}

// reissueStagedRoute replays every outbox effect implied by the current staged
// checkpoint. A failed route has already advanced the FSM state, so applying
// the original event again cannot rediscover work now classified as in-flight;
// ResumeEvent is the explicit reissue path for that state.
func (b *behavior) reissueStagedRoute(ctx context.Context,
	ax actor.Exec[unrollTx]) error {

	state, err := b.currentState()
	if err != nil {
		return err
	}

	return b.driveEvent(ctx, ax, &ResumeEvent{
		Height: stateHeight(state),
	})
}

// dispatch maps one durable message onto the FSM event surface and runs the
// apply-stage-route pipeline (possibly recursively). It performs every Stage
// write and all IO but never commits: Receive owns the single lease-fenced
// Commit so the message is consumed exactly once after the whole pipeline
// settles. Unknown messages are rejected with a typed error rather than
// silently dropped so codec/dispatch mismatches are loud.
func (b *behavior) dispatch(ctx context.Context, ax actor.Exec[unrollTx],
	msg Msg) fn.Result[Resp] {

	switch m := msg.(type) {
	case *StartUnrollRequest:
		// A new actor can receive Start with an existing checkpoint
		// when the registry re-admits a job after an initial route
		// error stopped its prior child. Resume that staged work before
		// treating any later Start as the normal idempotent live-actor
		// duplicate.
		if b.restoredCheckpointPending {
			return b.handleEvent(ctx, ax, &ResumeEvent{
				Height: m.Height,
			})
		}

		return b.handleEvent(ctx, ax, &StartEvent{
			Height:         m.Height,
			Trigger:        m.Trigger,
			ExitPolicyKind: m.ExitPolicyKind,
			ExitPolicyRef:  m.ExitPolicyRef,
		})

	case *ResumeUnrollRequest:
		return b.handleEvent(ctx, ax, &ResumeEvent{
			Height: m.Height,
		})

	case *HeightObservedMsg:
		return b.handleEvent(ctx, ax, &HeightUpdatedEvent{
			Height: m.Height,
		})

	case *TxConfirmedMsg:
		return b.confirmSweepCandidate(ctx, ax, m.Txid, m.Height)

	case *TxFailedMsg:
		// A replaced candidate may have a terminal notification queued
		// before its interest was cancelled. It cannot fail the new
		// one.
		if b.sweepTx != nil && m.Txid != b.sweepTx.TxHash() &&
			b.sweepCandidate(m.Txid) != nil {
			return fn.Ok[Resp](&AckResp{})
		}
		b.recordFailedBroadcast(m.Txid)

		return b.handleEvent(ctx, ax, &TxFailedEvent{
			Txid:      m.Txid,
			Reason:    b.failureReasonForTx(m.Txid, m.Reason),
			Class:     m.Class,
			RetrySame: len(b.replacedSweeps) > 0,
		})

	case *SpendObservedMsg:
		return b.handleSpendObserved(ctx, ax, m)

	default:
		return fn.Err[Resp](
			fmt.Errorf("unknown unroll message: %T", msg),
		)
	}
}

// OnStop stops any loaded protofsm session.
func (b *behavior) OnStop(ctx context.Context) error {
	b.unsubscribeBlocks(ctx)
	b.unregisterSpendWatch(ctx)
	b.unregisterProofSpendWatches(ctx)
	b.unregisterSourceSpendWatches(ctx)

	b.stopFSM()

	return nil
}

// stopFSM joins the mutable FSM after its native mailbox turn has exited.
// Watch registration has a separate lifetime and is not changed by this join.
func (b *behavior) stopFSM() {
	if b.session != nil && b.session.FSM != nil {
		b.session.FSM.Stop()
	}
}

// handleEvent is the admission wrapper around driveEvent that every
// FSM-driving branch of Receive funnels through. It exists so the lazy
// load of proof / descriptor / planner / session / subscriptions happens
// exactly once per actor lifetime regardless of which event kind arrives
// first, and so the caller sees a uniform AckResp on success.
func (b *behavior) handleEvent(ctx context.Context, ax actor.Exec[unrollTx],
	event Event) fn.Result[Resp] {

	if err := b.ensureLoaded(ctx); err != nil {
		return fn.Err[Resp](err)
	}

	if b.inTerminalState() {
		// The FSM is already terminal — either we reached this
		// state inside the current actor lifetime and have nothing
		// new to do, or we just restored from a terminal checkpoint
		// on boot and the registry's view is still the older
		// non-terminal record. notifyRegistryIfTerminal is a no-op
		// in the first case (terminalNotified short-circuits it)
		// and the load-bearing call in the second: without it, the
		// restored child sits in r.active forever while
		// handleGetStatus serves the stale non-terminal record from
		// r.pending. terminalNotified is in-memory and resets on
		// every restart, so a restored terminal checkpoint always
		// drives one notification through.
		b.notifyRegistryIfTerminal(ctx)

		return fn.Ok[Resp](&AckResp{})
	}

	if err := b.driveEvent(ctx, ax, event); err != nil {
		return fn.Err[Resp](err)
	}

	return fn.Ok[Resp](&AckResp{})
}

// driveEvent runs the core four-step pipeline that every FSM transition
// must go through:
//
//  1. Apply: hand the event to the protofsm, which computes the next
//     state and any actor-boundary OutboxEvents. The FSM itself does no
//     IO; this call returns synchronously with the new state persisted
//     in the FSM session.
//
//  2. Stage: write the resulting checkpoint to the delivery store in a
//     short, non-fenced writer transaction (ax.Stage) BEFORE doing any IO
//     on the outbox. The writer lock is released the moment Stage returns,
//     so the txconfirm IO that follows never holds it. If the process
//     crashes between the Stage and the outbox routing, restart restores
//     the exact same state that was in memory and re-emits the outbox via
//     the reissue path. A live route failure arms the same reissue path for
//     the next turn before the original event is reapplied. No work is lost
//     and no work is duplicated beyond what txconfirm's txid-keyed dedup
//     already collapses. The message itself is acked only once, by the
//     single lease-fenced Commit in Receive after the whole (possibly
//     recursive) pipeline settles.
//
//  3. Route: interpret each OutboxEvent as a real IO effect — submit
//     ready proof nodes to txconfirm, re-arm in-flight subscriptions,
//     build and broadcast the sweep, or reattach a sweep-confirmation
//     watcher. Handler-level errors (and any events driven inside
//     routeOutbox, e.g. TxFailedEvent from an immediate rejection) can
//     recursively re-enter driveEvent.
//
//  4. Notify: if the transition reached Completed or Failed, tell the
//     registry exactly once so it can move the child out of the active
//     map and mark the DB row terminal. Subsequent transitions (e.g. a
//     late TxConfirmed after we already failed) are suppressed by
//     terminalNotified.
//
// Stage-before-route is the invariant that lets the actor lose its
// process mid-operation without corrupting on-chain state — every side
// effect is driven by a checkpoint that is already on disk, durably Staged
// in its own short transaction ahead of the IO.
func (b *behavior) driveEvent(ctx context.Context, ax actor.Exec[unrollTx],
	event Event) error {

	if b.session == nil || b.session.FSM == nil {
		return fmt.Errorf("session not initialized")
	}

	outbox, err := b.session.FSM.AskEvent(ctx, event).Await(ctx).Unpack()
	if err != nil {
		return err
	}

	if err := b.persistCheckpoint(ctx, ax); err != nil {
		return err
	}

	// Fresh starts need the staged height before choosing a historical scan
	// hint. Restored exits also register while loading their checkpoint.
	b.ensureSourceSpendWatches(ctx)

	if err := b.routeOutbox(ctx, ax, outbox); err != nil {
		b.routeRetryPending = true

		return err
	}

	b.notifyRegistryIfTerminal(ctx)

	return nil
}

// startSweep stages the signed final spend before asking txconfirm to submit
// it. Ordinary retries reuse the same bytes. An explicit fee rejection permits
// a higher-fee candidate for the same input and wallet destination. Legacy
// dust candidates instead permit a lower-fee repair of the payout. The old
// candidate remains in the checkpoint so either transaction can fulfill the
// obligation. A staged replacement is reused after restart or a failed route.
//
// Fee-estimator outages defer construction. Repricing waits for a later block
// and a usable estimate without consuming the terminal sweep-attempt budget.
// Other initial build failures retain the existing bounded retry behavior.
func (b *behavior) startSweep(ctx context.Context,
	ax actor.Exec[unrollTx]) error {

	// Check before adopting any staged sweep: a restored Bitcoin sweep
	// must never consume an output now known to carry assets. The asset
	// claim takes the sweep's place and is submitted below like one.
	asset := b.isAssetExit()
	if asset {
		claimed, err := b.prepareAssetClaim(ctx, ax)
		if err != nil || !claimed {
			return err
		}
	}

	// Idempotency guard against a lost-in-memory sweep. Before deriving a
	// fresh sweep -- which burns a new BIP32 wallet address and yields a
	// new txid -- reconcile against the durably Staged checkpoint via a
	// short read-only snapshot. If a previous processing attempt already
	// Staged a sweepTx but crashed before its Commit acked, the message is
	// being replayed; adopting the Staged sweepTx keeps us on a single
	// sweep txid / pkScript instead of racing a freshly-derived sweep on
	// chain. restoreCheckpoint repopulates b.sweepTx at boot, so this only
	// fires on an in-memory/durable desync, but it makes the
	// persist-before-broadcast guarantee robust to in-memory state loss
	// rather than dependent on the boot path alone.
	if b.sweepTx == nil {
		if err := b.adoptStagedSweep(ctx, ax); err != nil {
			return err
		}
	}
	if deferred, err := b.deferDustSweep(ctx, ax); err != nil || deferred {
		return err
	}

	// An explicit rejection keeps the obligation active. Rebuild only if
	// the stored candidate is still the rejected one; a different cached
	// candidate was already prepared before a crash or route retry.
	state, err := b.currentState()
	if err != nil {
		return err
	}
	rejected := stateJob(state).RejectedSweep
	if !asset && rejected.IsSome() && !stateJob(state).RetrySame &&
		b.sweepTx != nil &&
		b.sweepTx.TxHash() == rejected.UnsafeFromSome() {

		improved, err := b.repriceSweep(ctx)
		if err != nil {
			b.log.InfoS(ctx, "Deferring rejected sweep replacement",
				slog.String("err", err.Error()),
			)

			return nil
		}
		if !improved {
			return nil
		}
	}

	// Reuse the sweep tx restored from the checkpoint (or built on a
	// prior attempt inside this actor lifetime) so we converge on a
	// single sweep txid / wallet pkScript across retries.
	if b.sweepTx == nil {
		policy, err := b.resolveExitSpendPolicy(ctx)
		if err != nil {
			return b.driveEvent(ctx, ax, &SweepBuildFailedEvent{
				Reason: err.Error(),
			})
		}

		// Cache the policy's absolute locktime so the read-only status
		// probe can fold it into the best-case block estimate without
		// re-resolving the policy. The value is immutable per job.
		b.requiredLockTime = fn.Some(policy.RequiredLockTime())

		b.log.InfoS(ctx, "Building unroll exit spend",
			slog.String(
				"target_outpoint",
				b.cfg.TargetOutpoint.String(),
			),
			slog.String(
				"exit_policy_kind", policy.Kind().String(),
			),
			slog.Uint64("csv_delay", uint64(policy.CSVDelay())),
		)

		// Defense in depth around the planner: when the policy
		// declares a CSV delay larger than the wrapping proof's
		// descriptor delay, the planner would have signalled
		// NeedSweep too early and the resulting BIP-68 sequence
		// would be rejected as non-final. Surface this as a
		// permanent misconfiguration so the retry budget marks the
		// job Failed instead of looping forever broadcasting an
		// invalid tx.
		if b.proof != nil &&
			policy.CSVDelay() > b.proof.CSVDelay() {
			return b.driveEvent(ctx, ax, &SweepBuildFailedEvent{
				Reason: fmt.Sprintf("policy csv delay %d "+
					"exceeds proof csv delay %d",
					policy.CSVDelay(),
					b.proof.CSVDelay()),
			})
		}

		// Defer the build entirely when the policy requires an
		// absolute locktime the chain has not yet reached. We do
		// NOT drive SweepBuildFailedEvent here: the next
		// HeightObservedMsg re-evaluates the FSM, re-emits
		// RequestSweepBuild, and this branch will pass once
		// height catches up. Returning nil keeps the FSM in
		// AwaitingSweepBroadcast without burning a retry attempt
		// or a wallet pkScript that the not-yet-final tx would
		// otherwise consume.
		if locktime := policy.RequiredLockTime(); locktime > 0 &&
			uint32(b.currentHeight()) < locktime {

			b.log.DebugS(ctx,
				"Deferring exit spend build: locktime "+
					"not matured",
				slog.String(
					"target_outpoint",
					b.cfg.TargetOutpoint.String(),
				),
				slog.Uint64(
					"required_locktime", uint64(locktime),
				),
				slog.Int64(
					"current_height",
					int64(
						b.currentHeight(),
					),
				),
			)

			return nil
		}

		sweepTx, err := buildSweepTx(
			ctx, b.sweepBuildWallet(), b.cfg.ChainSource, b.proof,
			b.desc, b.cfg.MaxSweepFeeRateSatPerVByte,
			b.sweepFeeRateFallback(policy), b.currentHeight(),
			policy,
		)
		if err != nil {
			// ErrExitSpendNotMatured can still surface here as
			// defense in depth if a future policy path bypasses
			// the early gate above. Treat it the same way: stall
			// without burning the retry budget so the next height
			// observation triggers a clean retry.
			if errors.Is(err, ErrExitSpendNotMatured) {
				b.log.DebugS(ctx,
					"Deferring exit spend build: "+
						"policy reports not matured",
					slog.String(
						"target_outpoint",
						b.cfg.TargetOutpoint.
							String(),
					),
					slog.String("err", err.Error()),
				)

				return nil
			}

			// An unavailable estimate or dust payout cannot be
			// repaired by retrying signed bytes. Keep the exit
			// pending so the next height asks for a usable quote.
			var feeEstimateErr *sweepFeeEstimateUnavailableError
			if errors.As(err, &feeEstimateErr) ||
				errors.Is(err, ErrExitSpendDust) {

				b.log.InfoS(ctx, "Deferring unroll exit spend: "+
					"fee estimate unavailable or payout "+
					"below dust threshold",
					slog.String(
						"target_outpoint",
						b.cfg.TargetOutpoint.String(),
					),
					slog.String("err", err.Error()),
				)

				return nil
			}

			return b.driveEvent(ctx, ax, &SweepBuildFailedEvent{
				Reason: err.Error(),
			})
		}

		b.sweepTx = sweepTx
	} else {
		sweepTxid := b.sweepTx.TxHash()
		b.log.DebugS(ctx, "Reusing persisted unroll exit spend",
			slog.String(
				"target_outpoint",
				b.cfg.TargetOutpoint.String(),
			),
			slog.String(
				"exit_policy_kind", b.exitPolicyKind().String(),
			),
			slog.String("txid", sweepTxid.String()),
		)
	}

	// Stage the built sweep before asking txconfirm to broadcast, so on any
	// retry the same sweepTx is restored and re-submitted under txconfirm's
	// dedup rather than a freshly-derived sweep racing it. Stage commits
	// this in its own short writer transaction and releases the lock, so
	// the EnsureConfirmedReq Ask below runs with no writer held.
	if err := b.persistCheckpoint(ctx, ax); err != nil {
		return err
	}

	if rejected.IsSome() &&
		b.sweepTx.TxHash() != rejected.UnsafeFromSome() {

		if err := b.stopRejectedSweep(
			ctx, rejected.UnsafeFromSome(),
		); err != nil {
			return err
		}
	}

	sweepPkScript, err := safeTxOutPkScript(b.sweepTx, 0)
	if err != nil {
		return fmt.Errorf("sweep tx malformed: %w", err)
	}

	sweepLabel := "unroll-sweep-" + b.cfg.TargetOutpoint.String()
	sweepTxid := b.sweepTx.TxHash()

	b.log.InfoS(ctx, "Submitting unroll exit spend",
		slog.String("target_outpoint", b.cfg.TargetOutpoint.String()),
		slog.String(
			"exit_policy_kind", b.exitPolicyKind().String(),
		),
		slog.String("txid", sweepTxid.String()),
	)

	_, err = b.cfg.TxConfirmRef.Ask(ctx, &txconfirm.EnsureConfirmedReq{
		Tx:                   b.sweepTx,
		RetryUntilAccepted:   true,
		ConfirmationPkScript: sweepPkScript,
		Label:                sweepLabel,
		TargetConfs:          b.sweepTargetConfs(),
		Subscriber:           b.notificationRef(),
	}).Await(ctx).Unpack()
	if err != nil {
		return err
	}

	return b.driveEvent(ctx, ax, &SweepBroadcastedEvent{Txid: sweepTxid})
}

// prepareAssetClaim invokes claimAsset and routes deterministic permanent
// failures through SweepBuildFailedEvent so the bounded retry budget surfaces
// them in last_error and terminates the job instead of deferring forever.
func (b *behavior) prepareAssetClaim(ctx context.Context,
	ax actor.Exec[unrollTx]) (bool, error) {

	claimed, err := b.claimAsset(ctx)
	if errors.Is(err, ErrAssetClaimPermanent) {
		return false, b.driveEvent(ctx, ax, &SweepBuildFailedEvent{
			Reason: err.Error(),
		})
	}

	return claimed, err
}

// claimAsset sets the asset claimer's claim of a matured asset VTXO as the
// exit spend, replacing any staged sweep. The claimer returns the same claim
// on every call, so a restart or route retry submits the same transaction. A
// claim the claimer cannot produce yet is retried at the next block, and
// claimAsset then reports false.
func (b *behavior) claimAsset(ctx context.Context) (bool, error) {
	if b.cfg.AssetClaimer == nil {
		return false, vtxo.ErrAssetVTXORequiresTransition
	}

	target := b.cfg.TargetOutpoint
	claimTx, err := b.cfg.AssetClaimer.ClaimAssetVTXO(
		ctx, AssetClaimRequest{
			VTXO: b.desc,
			HeightHint: b.proofNodeConfHeightHint(
				ctx, target.Hash,
			),
			CurrentHeight:  b.currentHeight(),
			ExitPolicyKind: b.exitPolicyKind(),
			ExitPolicyRef:  b.exitPolicyRef(),
		},
	)
	if err != nil {
		if errors.Is(err, ErrAssetClaimPermanent) {
			b.awaitingAssetDestination = false

			return false, err
		}
		if errors.Is(err, ErrAssetDestinationRequired) {
			b.awaitingAssetDestination = true
			b.log.InfoS(
				ctx,
				"Asset VTXO exit waiting for destination "+
					"address",
				slog.String("target_outpoint", target.String()),
				slog.String("err", err.Error()),
			)

			return false, nil
		}
		b.awaitingAssetDestination = false
		if errors.Is(err, ErrExitSpendNotMatured) {
			b.log.DebugS(
				ctx,
				"Asset VTXO exit locktime not matured",
				slog.String("target_outpoint", target.String()),
				slog.String("err", err.Error()),
			)

			return false, nil
		}

		b.log.InfoS(ctx, "Deferring asset VTXO claim",
			slog.String("target_outpoint", target.String()),
			slog.String("err", err.Error()),
		)

		return false, nil
	}
	b.awaitingAssetDestination = false
	b.sweepTx = claimTx

	return true, nil
}

// sweepTargetConfs is the depth at which txconfirm reports the exit spend
// confirmed, which completes the job. The asset backend leaves the relay of an
// asset claim to this job, so the job keeps tracking the claim, and relays it
// again after a reorganization or restart, until it is final. Zero asks for one
// confirmation.
func (b *behavior) sweepTargetConfs() uint32 {
	if b.isAssetExit() {
		return chainsource.DefaultFinalityDepth
	}

	return 0
}

// isAssetExit reports whether the job exits an asset VTXO, whose final spend
// is an asset claim rather than a Bitcoin sweep.
func (b *behavior) isAssetExit() bool {
	return b.desc != nil && b.desc.TaprootAssetRoot != nil
}

// sweepFeeRateFallback prefers the daemon-level local-network fallback, then
// lets a race-sensitive exit policy declare its own emergency rate.
func (b *behavior) sweepFeeRateFallback(policy ExitSpendPolicy) int64 {
	if b.cfg.SweepFeeRateFallbackSatPerVByte > 0 {
		return b.cfg.SweepFeeRateFallbackSatPerVByte
	}

	return policy.FeeEstimateFallbackSatPerVByte()
}

// exitPolicyKind returns the durable policy kind for the current job.
func (b *behavior) exitPolicyKind() ExitPolicyKind {
	if b.pending == nil {
		return StandardVTXOTimeoutExitPolicyKind
	}

	return exitPolicyKind(b.pending.ExitPolicyKind)
}

// exitPolicyRef returns the durable policy ref for the current job.
func (b *behavior) exitPolicyRef() string {
	if b.pending == nil {
		return ""
	}

	return b.pending.ExitPolicyRef
}

// currentHeight returns the last persisted height for policy construction.
func (b *behavior) currentHeight() int32 {
	if b.pending == nil {
		return 0
	}

	return b.pending.Height
}

// currentHeightHint returns the actor's last observed best height as an
// unsigned value suitable for a confirmation-watch height hint, clamping any
// non-positive height (e.g. an uninitialized job) to zero.
func (b *behavior) currentHeightHint() uint32 {
	h := b.currentHeight()
	if h <= 0 {
		return 0
	}

	return uint32(h)
}

// resolveExitSpendPolicy reconstructs the exit policy for this job.
func (b *behavior) resolveExitSpendPolicy(ctx context.Context) (ExitSpendPolicy,
	error) {

	if b.desc != nil && b.desc.TaprootAssetRoot != nil {
		return nil, vtxo.ErrAssetVTXORequiresTransition
	}

	req := ExitSpendPolicyRequest{
		Kind:               b.exitPolicyKind(),
		Ref:                b.exitPolicyRef(),
		StandardDescriptor: b.desc,
	}
	if req.Kind == StandardVTXOTimeoutExitPolicyKind {
		resolver := standardExitSpendPolicyResolver{}

		return resolver.ResolveExitSpendPolicy(
			ctx,
			req,
		)
	}

	if b.cfg.ExitSpendPolicyResolver == nil {
		return nil, fmt.Errorf("exit spend policy resolver is " +
			"required for non-standard unroll policy")
	}

	return b.cfg.ExitSpendPolicyResolver.ResolveExitSpendPolicy(ctx, req)
}

// safeTxOutPkScript returns a defensive copy of tx.TxOut[index].PkScript.
// It reports an error instead of panicking when tx is nil, has no outputs,
// or index is out of range, so malformed proof artifacts surface as a
// retryable error rather than a goroutine panic that terminates the
// actor.
func safeTxOutPkScript(tx *wire.MsgTx, index uint32) ([]byte, error) {
	if tx == nil {
		return nil, fmt.Errorf("tx is nil")
	}

	if index >= uint32(len(tx.TxOut)) {
		return nil, fmt.Errorf("output index %d out of range (tx has "+
			"%d outputs)", index, len(tx.TxOut))
	}

	return append([]byte(nil), tx.TxOut[index].PkScript...), nil
}

// removeAbandonedBroadcastTimeout bounds each cancellation or wallet-removal
// attempt on the terminal cleanup path. A timeout is ambiguous, so the
// registry-owned worker retries until acknowledged or shutdown.
const removeAbandonedBroadcastTimeout = 30 * time.Second

// abandonedBroadcastRetryDelay keeps a busy shared actor from receiving a
// tight loop of duplicate cancellation requests.
const abandonedBroadcastRetryDelay = 5 * time.Second

// abandonedBroadcastRemovalAttempts bounds wallet housekeeping after
// cancellation has already stopped the broadcaster's fee-bump work.
const abandonedBroadcastRemovalAttempts = 3

// legacyProofScanFloor returns the configured public-network deployment floor
// when it is usable at the current chain tip. Supported public-network floors
// are independent of operator identity: no compatible deployment existed on
// those networks before the configured floor. Local and unknown networks set
// the floor to 1.
func (b *behavior) legacyProofScanFloor(currentHeight uint32) uint32 {
	floor := b.cfg.LegacyProofScanFloor
	if floor <= 1 || floor > currentHeight {
		return 1
	}

	return floor
}

// commitmentHeightFloor returns the tight, provable confirmation-watch floor
// derived from the target descriptor's ancestry: the minimum commitment
// confirmation height across ALL fragments. It returns 0 (meaning "unknown,
// use the fallback floor") unless every fragment carries a known positive
// height.
//
// The all-or-nothing requirement is a soundness one. Nothing in a VTXO's proof
// graph confirms before its commitment tx, so once every fragment's commitment
// height is known their minimum is a provable lower bound for every proof
// ancestor. But a min taken over only the known fragments would not bound an
// unknown fragment, whose ancestor could have confirmed below that min and be
// missed by the rescan. So a single unknown fragment defers the whole target
// to the fallback. We take the min, never the max: a lower floor only widens
// the (safe) rescan window; too high a floor can miss an ancestor.
func (b *behavior) commitmentHeightFloor() int32 {
	if b.desc == nil || len(b.desc.Ancestry) == 0 {
		return 0
	}

	var lowest int32
	for i := range b.desc.Ancestry {
		h := b.desc.Ancestry[i].CommitmentHeight
		if h <= 0 {
			return 0
		}

		if lowest == 0 || h < lowest {
			lowest = h
		}
	}

	return lowest
}

// proofNodeConfHeightHint returns the confirmation-watch height floor for one
// proof-graph node. When the target descriptor carries a known commitment
// height it uses min(commitment height) across fragments as a tight, provable
// floor (clamped to at least block 1). Otherwise it uses the configured
// public-network deployment floor. CreatedHeight is not a safe substitute: an
// OOR target can be created long after its commitment ancestor confirmed, and
// the descriptor carries no maximum bound on that gap. Local and unknown
// networks, and an absent, invalid, or future deployment floor, use block 1.
// The wider scan is expensive but cannot skip an already-confirmed ancestor
// and silently stall the exit.
func (b *behavior) proofNodeConfHeightHint(ctx context.Context,
	txid chainhash.Hash) uint32 {

	// The floor is a per-target property (min over the whole ancestry), not
	// per-node, so it is the same for every proof node. txid is used only
	// for the fallback-path breadcrumb below, not to select a floor.

	// Primary path: a known commitment height is the tightest sound floor.
	// commitmentHeightFloor only returns positive values, so it is already
	// clamped to at least block 1 (we never hand the notifier a zero
	// height).
	if floor := b.commitmentHeightFloor(); floor > 0 {
		return uint32(floor)
	}

	// Fallback path: no commitment height is known. Scan from the earliest
	// block where a supported deployment on this public network could have
	// created a compatible commitment. CreatedHeight cannot narrow this
	// floor because an OOR descendant may have been created arbitrarily
	// later than its on-chain commitment ancestor.
	//
	// currentHeightHint returns 0 only for an uninitialized job. That is
	// not reachable on the real path: a proof watch is registered only
	// while handling a Start/Resume/HeightUpdated event, all of which set
	// b.pending.Height first.
	currentHeight := b.currentHeightHint()
	legacyFloor := b.legacyProofScanFloor(currentHeight)

	createdHeight := int32(0)
	ancestryFragments := 0
	if b.desc != nil {
		createdHeight = b.desc.CreatedHeight
		ancestryFragments = len(b.desc.Ancestry)
	}
	age := int64(-1)
	if createdHeight > 0 {
		age = int64(currentHeight) - int64(createdHeight)
	}
	if b.proofNodeFloorWarned {
		return legacyFloor
	}

	b.proofNodeFloorWarned = true
	firstAlert := legacyFloor > 1 || b.cfg.proofNodeFloorAlerts == nil ||
		b.cfg.proofNodeFloorAlerts.first()
	if firstAlert {
		attrs := []any{
			slog.String(
				"target_outpoint",
				b.cfg.TargetOutpoint.String(),
			),
			slog.String("proof_txid", txid.String()),
			slog.Int64("vtxo_age_blocks", age),
			slog.Uint64(
				"configured_floor",
				uint64(b.cfg.LegacyProofScanFloor),
			),
			slog.Uint64(
				"current_height", uint64(currentHeight),
			),
			slog.Uint64("height_hint", uint64(legacyFloor)),
			slog.Int64(
				"created_height", int64(createdHeight),
			),
			slog.Int(
				"ancestry_fragment_count", ancestryFragments,
			),
		}
		msg := "Legacy proof commitment height unavailable; " +
			"using safe fallback floor"
		if legacyFloor == 1 {
			b.log.WarnS(ctx, msg, nil, attrs...)
		} else {
			b.log.InfoS(ctx, msg, attrs...)
		}
	}

	b.log.DebugS(ctx, "Legacy proof fallback-scan target",
		slog.String(
			"target_outpoint", b.cfg.TargetOutpoint.String(),
		),
		slog.String("proof_txid", txid.String()),
		slog.Int64("vtxo_age_blocks", age),
		slog.Uint64(
			"configured_floor", uint64(
				b.cfg.LegacyProofScanFloor,
			),
		),
		slog.Uint64("current_height", uint64(currentHeight)),
		slog.Uint64("height_hint", uint64(legacyFloor)),
		slog.Int64("created_height", int64(createdHeight)),
		slog.Int("ancestry_fragment_count", ancestryFragments),
	)

	return legacyFloor
}

// ensureNodeConfirmed hands one ready proof-graph node to txconfirm and
// threads any immediate rejection back through the FSM.
//
// txconfirm is idempotent on txid, so calling this for a node that is
// already broadcast or confirmed is a cheap no-op. That is why both the
// "first time ready" path and the "reissue after restart" path can funnel
// through here without coordination: the shared actor absorbs the
// duplicate.
//
// One subtlety: EnsureConfirmedReq can return an EnsureConfirmedResp with
// State=TxStateFailed synchronously (for example, mempool rejected the
// tx). We translate that into a TxFailedEvent driven right back into the
// FSM so the usual terminal path runs, rather than propagating the error
// up and leaving the actor waiting on a subscription that will never
// fire.
func (b *behavior) ensureNodeConfirmed(ctx context.Context,
	ax actor.Exec[unrollTx], txid chainhash.Hash,
	node *recovery.Node) error {

	if node == nil {
		return fmt.Errorf("proof node %s missing", txid)
	}

	pkScript, err := safeTxOutPkScript(node.Tx, 0)
	if err != nil {
		return fmt.Errorf("proof node %s: %w", txid, err)
	}

	heightHint := b.proofNodeConfHeightHint(ctx, txid)
	if err := b.ensureProofSpendWatches(
		ctx, txid, node, heightHint,
	); err != nil {
		return err
	}

	var initialFeeRate int64
	if b.desc != nil && b.desc.ManualExitOptions != nil {
		initialFeeRate = b.desc.ManualExitOptions.FeeRateSatPerVByte
	}

	resp, err := b.cfg.TxConfirmRef.Ask(ctx, &txconfirm.EnsureConfirmedReq{
		Tx:                        node.Tx,
		InitialFeeRateSatPerVByte: initialFeeRate,
		ConfirmationPkScript:      pkScript,
		Label:                     "unroll-node-" + txid.String(),
		HeightHint:                heightHint,
		Subscriber:                b.notificationRef(),
	}).Await(ctx).Unpack()
	if err != nil {
		return err
	}

	ensureResp, ok := resp.(*txconfirm.EnsureConfirmedResp)
	if !ok {
		return fmt.Errorf("unexpected txconfirm response %T", resp)
	}

	if ensureResp.State == txconfirm.TxStateFailed {
		b.recordFailedBroadcast(txid)

		return b.driveEvent(ctx, ax, &TxFailedEvent{
			Txid: txid,
			Reason: b.failureReasonForTx(
				txid, "txconfirm returned failed state",
			),
		})
	}

	return nil
}

// watchDeferredCheckpoint registers a confirmation watch for a ready
// fraud-triggered checkpoint while the actor waits for the operator to confirm
// it first.
func (b *behavior) watchDeferredCheckpoint(ctx context.Context,
	txid chainhash.Hash, node *recovery.Node) error {

	if node == nil {
		return fmt.Errorf("proof node %s missing", txid)
	}

	pkScript, err := safeTxOutPkScript(node.Tx, 0)
	if err != nil {
		return fmt.Errorf("proof node %s: %w", txid, err)
	}

	notifyRef := chainsource.MapConfirmationEvent(
		b.selfRef, func(event chainsource.ConfirmationEvent) Msg {
			return &TxConfirmedMsg{
				Txid:     event.Txid,
				Height:   event.BlockHeight,
				NumConfs: event.NumConfs,
			}
		},
	)

	txidCopy := txid
	_, err = b.cfg.ChainSource.Ask(ctx, &chainsource.RegisterConfRequest{
		CallerID:    b.deferredCheckpointCallerID(),
		Txid:        &txidCopy,
		PkScript:    append([]byte(nil), pkScript...),
		TargetConfs: 1,
		HeightHint:  b.proofNodeConfHeightHint(ctx, txid),
		NotifyActor: fn.Some(notifyRef),
	}).Await(ctx).Unpack()
	if err != nil {
		return err
	}

	return nil
}

// deferredCheckpointCallerID returns the stable confirmation-watch caller ID
// used for all deferred checkpoints in this actor.
func (b *behavior) deferredCheckpointCallerID() string {
	return b.cfg.ActorID + "-deferred-checkpoint"
}

// stateResponse builds the current state response for callers and tests. The
// context is threaded through to the progress derivation so any diagnostic
// logging on that read-only path stays tied to the caller's request scope.
func (b *behavior) stateResponse(ctx context.Context) *GetStateResp {
	state, err := b.currentState()
	if err != nil {
		return &GetStateResp{
			Phase:      PhaseFailed,
			FailReason: err.Error(),
		}
	}

	job := stateJob(state)
	sweepTxid := effectiveSweepTxid(job.PlannerState, b.sweepTx)
	resp := &GetStateResp{
		Started:        !isIdleState(state),
		Trigger:        stateTrigger(state),
		ExitPolicyKind: exitPolicyKind(job.ExitPolicyKind),
		ExitPolicyRef:  job.ExitPolicyRef,
		Height:         stateHeight(state),
		Phase:          phaseFromState(state),
		PlannerState:   copyPlannerState(job.PlannerState),
		FailReason:     job.FailReason,
	}

	if sweepTxid != nil {
		txid := *sweepTxid
		resp.SweepTxid = &txid
	}

	resp.Progress = b.exitProgress(ctx, state, job)

	return resp
}

// exitProgress derives the human-facing progress summary from the planner
// snapshot at the actor's current best height. It returns nil when the planner
// or proof is not yet loaded (e.g. a status probe that races actor startup) so
// callers fall back to the coarse phase view rather than a misleading zero
// snapshot.
func (b *behavior) exitProgress(ctx context.Context, state State,
	job *JobState) *ExitProgress {

	if b.planner == nil || b.proof == nil || isIdleState(state) {
		return nil
	}

	plannerState := copyPlannerState(job.PlannerState)
	snapshot, err := b.planner.Plan(job.Height, &plannerState)
	if err != nil {
		// A snapshot failure is not fatal to a read-only status probe;
		// the coarse phase still describes the job. Trace it and
		// degrade to nil.
		b.log.DebugS(ctx, "exit progress plan failed",
			slog.String("err", err.Error()),
		)

		return nil
	}

	layers := b.proof.Layers()
	totalTxs := 0
	for _, layer := range layers {
		totalTxs += len(layer)
	}

	readyTxs := len(snapshot.Ready)
	inFlightTxs := len(snapshot.InFlight)
	blockedTxs := len(snapshot.Blocked)
	unconfirmed := readyTxs + inFlightTxs + blockedTxs

	totalLayers := len(layers)
	currentLayer := frontierLayer(snapshot, totalLayers)

	// The sweep also cannot broadcast before the exit policy's absolute
	// locktime (a vHTLC refund-without-receiver gates on one; the standard
	// timeout policy reports zero). Fold the remaining locktime window into
	// the best-case estimate so a policy-gated sweep is not reported as
	// imminent. It stays zero until the sweep phase resolves the policy.
	var lockTimeBlocks int32
	b.requiredLockTime.WhenSome(func(lockTime uint32) {
		if remaining := int32(lockTime) - job.Height; remaining > 0 {
			lockTimeBlocks = remaining
		}
	})

	progress := &ExitProgress{
		ConfirmedTxs:      totalTxs - unconfirmed,
		InFlightTxs:       inFlightTxs,
		ReadyTxs:          readyTxs,
		BlockedTxs:        blockedTxs,
		TotalTxs:          totalTxs,
		CurrentLayer:      currentLayer,
		TotalLayers:       totalLayers,
		TargetConfirmed:   snapshot.TargetConfirmed,
		AllProofConfirmed: snapshot.AllProofConfirmed,
		CSV:               snapshot.CSV,
		BestCaseBlocksRemaining: bestCaseBlocksRemaining(
			snapshot, b.proof.CSVDelay(), currentLayer, totalLayers,
			lockTimeBlocks,
		),
		AwaitingAssetDestination: b.awaitingAssetDestination,
	}

	// The exact sweep fee is the value of the target output the sweep
	// actually spends, minus the swept output value. Read the input value
	// from the proof (what the exit spend policy spends) rather than the
	// descriptor amount, which may differ from the materialized target
	// output.
	if b.sweepTx != nil {
		if targetOut, err := b.proof.TargetOutput(); err == nil {
			fee, ok := actualSweepFeeSat(b.sweepTx, targetOut.Value)
			if ok {
				progress.ActualSweepFeeSat = fn.Some(fee)
			}
		}
	}

	return progress
}

// frontierLayer returns the shallowest topological layer that still holds an
// unconfirmed transaction (ready, in-flight, or blocked). When every proof node
// has confirmed there is no frontier, so it returns totalLayers to signal that
// materialization is complete.
func frontierLayer(snapshot *unrollplan.Snapshot, totalLayers int) int {
	frontier := totalLayers
	consider := func(layer int) {
		if layer < frontier {
			frontier = layer
		}
	}

	for _, tx := range snapshot.Ready {
		consider(tx.Layer)
	}
	for _, tx := range snapshot.InFlight {
		consider(tx.Layer)
	}
	for _, tx := range snapshot.Blocked {
		consider(tx.Layer)
	}

	return frontier
}

// bestCaseBlocksRemaining is the optimistic block count until a confirmed
// sweep. It assumes one confirmation per remaining proof layer, then the wait
// for the sweep to become broadcastable, then one sweep confirmation. Before
// the target confirms the CSV wait is the full descriptor delay; afterwards the
// planner's live BlocksRemaining is used, which shrinks each block. The sweep
// can only broadcast once BOTH the CSV timeout and the exit policy's absolute
// locktime have passed, so the post-target wait is the longer of the two.
func bestCaseBlocksRemaining(snapshot *unrollplan.Snapshot, csvDelay uint32,
	currentLayer, totalLayers int, lockTimeBlocks int32) int32 {

	// A confirmed sweep is done; a broadcast sweep is one confirmation
	// away.
	if snapshot.Done {
		return 0
	}
	if snapshot.Sweep.Status == unrollplan.SweepStatusBroadcasted {
		return 1
	}

	// Each proof layer from the frontier through the target layer needs at
	// least one confirmation. Once the target confirms this term is zero.
	matBlocks := int32(totalLayers - currentLayer)
	if matBlocks < 0 {
		matBlocks = 0
	}

	// The sweep is gated only on the target's CSV maturity, not on any
	// straggler proof transaction, so once the target has confirmed the
	// materialization term must not be added on top of the live CSV
	// countdown. A multi-transaction layer can still hold an unconfirmed
	// sibling after the target confirms, which would otherwise inflate the
	// estimate.
	if snapshot.TargetConfirmed {
		matBlocks = 0
	}

	// The CSV wait is the full descriptor delay until the target confirms,
	// after which the planner reports the exact remaining window.
	csvBlocks := int32(csvDelay)
	snapshot.CSV.WhenSome(func(csv unrollplan.CSVInfo) {
		csvBlocks = csv.BlocksRemaining
	})

	// The policy's absolute locktime is an independent gate on the sweep,
	// so the effective wait is the longer of the CSV and locktime windows.
	sweepGate := csvBlocks
	if lockTimeBlocks > sweepGate {
		sweepGate = lockTimeBlocks
	}

	// Add one confirmation for the final sweep itself.
	return matBlocks + sweepGate + 1
}

// actualSweepFeeSat derives the real fee the built sweep pays: the value of the
// single target input the sweep spends (inputValueSat) minus the swept output
// value. The input value must be the proof's target output value, which is what
// the exit spend policy actually spends. It returns false until a sweep
// transaction has been built, or if the numbers do not yield a sane positive
// fee (a defensive guard against a malformed tx).
func actualSweepFeeSat(sweepTx *wire.MsgTx, inputValueSat int64) (int64, bool) {
	if sweepTx == nil {
		return 0, false
	}

	var outputSat int64
	for _, out := range sweepTx.TxOut {
		outputSat += out.Value
	}

	fee := inputValueSat - outputSat
	if fee <= 0 {
		return 0, false
	}

	return fee, true
}

// ensureLoaded lazily constructs every piece of actor-lifetime state the
// FSM needs to make progress: the immutable recovery proof, the VTXO
// descriptor, the pure planner, the protofsm session, the block epoch
// subscription, and the target-outpoint spend watch.
//
// The load is lazy (not done in NewVTXOUnrollActor) for two reasons:
//
//   - On restore, the checkpoint has already been pulled from the
//     delivery store but the chain subscription and FSM session should
//     only spin up once the first real event arrives. Booting the actor
//     must not fail if chainsource is momentarily unresponsive.
//
//   - Subsequent Receive invocations reuse the cached fields so every
//     step (proof assembly, planner construction, subscription) happens
//     exactly once per actor lifetime.
//
// Order matters: the planner validates against the proof, the FSM
// session validates against the planner, and the spend watch needs the
// proof + descriptor to derive the target pkScript. The final
// PlannerState.Validate call catches checkpoint/proof drift (e.g. an
// InFlightTxids entry that no longer resolves in the proof) loudly
// instead of letting the FSM silently desync.
func (b *behavior) ensureLoaded(ctx context.Context) error {
	if b.proof == nil {
		proof, err := b.cfg.ProofAssembler.EnsureProof(
			ctx, b.cfg.TargetOutpoint,
		)
		if err != nil {
			return err
		}

		b.proof = proof
	}

	if b.desc == nil {
		desc, err := b.cfg.VTXOStore.GetVTXO(ctx, b.cfg.TargetOutpoint)
		if err != nil {
			return err
		}

		b.desc = desc
	}

	if b.planner == nil {
		planner, err := unrollplan.NewPlanner(b.proof)
		if err != nil {
			return err
		}

		b.planner = planner
	}

	if b.session == nil {
		initialState := State(&Idle{})
		if b.pending != nil && b.pending.Started {
			initialState = stateFromCheckpoint(b.pending)
		}

		session, err := NewSession(
			ctx, b.proof, b.planner, initialState, b.log,
			b.cfg.FraudCheckpointSafetyMargin,
		)
		if err != nil {
			return err
		}

		b.session = session
	}

	if err := b.ensureBlockSubscription(ctx); err != nil {
		return err
	}

	if err := b.ensureSpendWatch(ctx); err != nil {
		return err
	}

	// Arming the source-commitment watches is best-effort and never blocks
	// loading: the exit still materializes without them, they only add the
	// swept-source conflict detection on top, so a registration failure is
	// logged inside rather than surfaced here.
	b.ensureSourceSpendWatches(ctx)

	state, err := b.currentState()
	if err != nil {
		return err
	}

	return stateJob(state).PlannerState.Validate(b.proof)
}

// notificationRef builds the subscriber ref the actor hands to txconfirm.
//
// txconfirm delivers notifications in its own type space
// ([txconfirm.Notification]) but our durable mailbox only accepts [Msg]
// variants so the delivery store can codec them. This helper threads a
// filtering adapter: every txconfirm notification is synchronously
// re-wrapped into the matching mailbox message and forwarded to our
// self-ref for durable enqueue, or dropped when the lifecycle event has
// no unroll-side meaning (see mapTxconfirmNotification).
func (b *behavior) notificationRef() actor.TellOnlyRef[txconfirm.Notification] {
	return txconfirm.FilterMapNotification(
		b.selfRef, mapTxconfirmNotification,
	)
}

// mapTxconfirmNotification re-wraps one txconfirm lifecycle event into
// the unroll actor's durable mailbox message space. Subscribers receive
// the FULL reorg-aware lifecycle, so every variant needs an explicit
// disposition:
//
//   - TxConfirmed marks the proof node (or sweep) confirmed.
//
//   - TxFinalized re-plays the authoritative confirmation numbers once
//     the tx is past the backend's reorg-safety depth. The FSM's
//     confirmation handling is idempotent (appendUniqueSorted et al),
//     so mapping it to a second TxConfirmedMsg is a safe no-op when the
//     original TxConfirmed already landed and a recovery when it was
//     dropped. Treating it as anything else is a live bug: it used to
//     fall into the unknown-notification arm below and terminally
//     failed the whole unroll job the moment a backend synthesized
//     finality.
//
//   - TxReorged is best-effort and superseded by the next reliable
//     event (re-TxConfirmed / TxFinalized / TxFailed), and the planner
//     has no un-confirm transition; drop it and let the follow-up event
//     re-establish state.
//
//   - TxFailed, and any unknown future variant, terminate loudly.
func mapTxconfirmNotification(msg txconfirm.Notification) (Msg, bool) {
	switch m := msg.(type) {
	case *txconfirm.TxConfirmed:
		return &TxConfirmedMsg{
			Txid:     m.Txid,
			Height:   m.BlockHeight,
			NumConfs: m.NumConfs,
		}, true

	case *txconfirm.TxFinalized:
		return &TxConfirmedMsg{
			Txid:     m.Txid,
			Height:   m.BlockHeight,
			NumConfs: m.NumConfs,
		}, true

	case *txconfirm.TxReorged:
		return nil, false

	case *txconfirm.TxFailed:
		return &TxFailedMsg{
			Txid:   m.Txid,
			Reason: m.Reason,
			Class:  m.Class,
		}, true

	default:
		return &TxFailedMsg{
			Reason: fmt.Sprintf(
				"unknown txconfirm notification %T", msg,
			),
		}, true
	}
}

// restoreCheckpoint restores durable state from the delivery store.
func (b *behavior) restoreCheckpoint(ctx context.Context) error {
	if b.cfg.DeliveryStore == nil {
		return fmt.Errorf("delivery store must be provided")
	}

	checkpoint, err := b.cfg.DeliveryStore.LoadCheckpoint(
		ctx, b.cfg.ActorID,
	)
	if err != nil {
		return err
	}

	if checkpoint == nil {
		return nil
	}

	decoded, err := decodeCheckpoint(checkpoint.StateData)
	if err != nil {
		return err
	}

	if decoded.Version != checkpointVersion &&
		decoded.Version != 1 {
		return fmt.Errorf("unknown checkpoint version %d",
			decoded.Version)
	}

	reviveRejectedSweep(decoded)
	b.pending = decoded
	b.sweepTx = copyTx(decoded.SweepTx)
	b.replacedSweeps = copySweepCandidates(decoded.ReplacedSweeps)
	b.restoredCheckpointPending = decoded.Started

	return nil
}

// ensureBlockSubscription starts the actor's shared block epoch subscription on
// first use so CSV waits advance in the live daemon.
func (b *behavior) ensureBlockSubscription(ctx context.Context) error {
	if b.blockSubActive {
		return nil
	}

	notifyRef := chainsource.MapBlockEpoch(
		b.selfRef,
		func(epoch chainsource.BlockEpoch) Msg {
			return &HeightObservedMsg{
				Height: epoch.Height,
			}
		},
	)

	_, err := b.cfg.ChainSource.Ask(
		ctx, &chainsource.SubscribeBlocksRequest{
			CallerID:    b.blockCallerID(),
			NotifyActor: fn.Some(notifyRef),
		},
	).Await(ctx).Unpack()
	if err != nil {
		return fmt.Errorf("subscribe blocks: %w", err)
	}

	b.blockSubActive = true

	return nil
}

// unsubscribeBlocks cancels the actor's block subscription when it stops.
func (b *behavior) unsubscribeBlocks(ctx context.Context) {
	if !b.blockSubActive {
		return
	}

	err := b.cfg.ChainSource.Tell(
		ctx, &chainsource.UnsubscribeBlocksRequest{
			CallerID: b.blockCallerID(),
		},
	)
	if err == nil {
		b.blockSubActive = false
	}
}

// blockCallerID returns the stable chain subscription ID for this actor.
func (b *behavior) blockCallerID() string {
	return fmt.Sprintf("unroll.%s", b.cfg.TargetOutpoint.String())
}

// ensureSpendWatch registers a one-shot spend watch on the target outpoint so
// the actor detects external spends early.
func (b *behavior) ensureSpendWatch(ctx context.Context) error {
	if b.spendWatchActive {
		return nil
	}

	if b.proof == nil || b.desc == nil {
		return nil
	}

	targetOutpoint := b.proof.TargetOutpoint()
	targetNode, ok := b.proof.Node(targetOutpoint.Hash)
	if !ok {
		return fmt.Errorf("target tx %s not in proof",
			targetOutpoint.Hash)
	}

	pkScript, err := safeTxOutPkScript(targetNode.Tx, targetOutpoint.Index)
	if err != nil {
		return fmt.Errorf("target tx %s: %w", targetOutpoint.Hash, err)
	}

	notifyRef := chainsource.MapSpendEvent(
		b.selfRef,
		func(event chainsource.SpendEvent) Msg {
			return &SpendObservedMsg{
				Outpoint:       event.Outpoint,
				SpendingTxid:   event.SpendingTxid,
				SpendingHeight: event.SpendingHeight,
			}
		},
	)

	_, err = b.cfg.ChainSource.Ask(
		ctx, &chainsource.RegisterSpendRequest{
			CallerID:    b.spendCallerID(),
			Outpoint:    &targetOutpoint,
			PkScript:    pkScript,
			HeightHint:  uint32(b.desc.CreatedHeight),
			NotifyActor: fn.Some(notifyRef),
		},
	).Await(ctx).Unpack()
	if err != nil {
		return fmt.Errorf("register spend watch: %w", err)
	}

	b.spendWatchActive = true

	return nil
}

// unregisterSpendWatch cancels the actor's target spend watch on stop.
func (b *behavior) unregisterSpendWatch(ctx context.Context) {
	if !b.spendWatchActive {
		return
	}

	targetOutpoint := b.cfg.TargetOutpoint
	err := b.cfg.ChainSource.Tell(
		ctx, &chainsource.UnregisterSpendRequest{
			CallerID: b.spendCallerID(),
			Outpoint: &targetOutpoint,
		},
	)
	if err == nil {
		b.spendWatchActive = false
	}
}

// spendCallerID returns the stable spend-watch registration ID.
func (b *behavior) spendCallerID() string {
	return fmt.Sprintf("unroll-spend.%s", b.cfg.TargetOutpoint.String())
}

// ensureProofSpendWatches registers spend watches on proof node outputs that
// later in-proof child nodes consume. Neutrino can miss the direct
// confirmation notification under load, but a spend of one of these outputs
// still proves the parent proof transaction confirmed.
func (b *behavior) ensureProofSpendWatches(ctx context.Context,
	txid chainhash.Hash, node *recovery.Node, heightHint uint32) error {

	if node == nil {
		return fmt.Errorf("proof node %s missing", txid)
	}
	if b.proof == nil {
		return fmt.Errorf("proof required for spend watches")
	}

	outpoints, err := b.proofChildInputOutpoints(txid)
	if err != nil {
		return err
	}
	if len(outpoints) > 0 && b.proofSpendWatches == nil {
		b.proofSpendWatches = make(map[wire.OutPoint]struct{})
	}

	for _, outpoint := range outpoints {
		if outpoint == b.cfg.TargetOutpoint {
			continue
		}
		if _, ok := b.proofSpendWatches[outpoint]; ok {
			continue
		}

		pkScript, err := safeTxOutPkScript(node.Tx, outpoint.Index)
		if err != nil {
			return fmt.Errorf("proof node %s: %w", txid, err)
		}

		notifyRef := chainsource.MapSpendEvent(
			b.selfRef,
			func(event chainsource.SpendEvent) Msg {
				return &SpendObservedMsg{
					Outpoint:       event.Outpoint,
					SpendingTxid:   event.SpendingTxid,
					SpendingHeight: event.SpendingHeight,
				}
			},
		)

		_, err = b.cfg.ChainSource.Ask(
			ctx, &chainsource.RegisterSpendRequest{
				CallerID:    b.proofSpendCallerID(outpoint),
				Outpoint:    &outpoint,
				PkScript:    pkScript,
				HeightHint:  heightHint,
				NotifyActor: fn.Some(notifyRef),
			},
		).Await(ctx).Unpack()
		if err != nil {
			return fmt.Errorf("register proof spend watch: %w", err)
		}

		b.proofSpendWatches[outpoint] = struct{}{}
	}

	return nil
}

// proofChildInputOutpoints returns the proof-node outputs that are consumed by
// in-proof children of txid. Recovery proofs can include Ark transactions that
// create several sibling outputs; only the output actually referenced by a
// child belongs to this target's materialization path.
func (b *behavior) proofChildInputOutpoints(txid chainhash.Hash) (
	[]wire.OutPoint, error) {

	children, err := b.proof.ChildTxids(txid)
	if err != nil {
		return nil, err
	}

	seen := make(map[wire.OutPoint]struct{})
	outpoints := make([]wire.OutPoint, 0, len(children))

	for _, childTxid := range children {
		child, ok := b.proof.Node(childTxid)
		if !ok {
			return nil, fmt.Errorf("child proof node %s missing",
				childTxid)
		}
		if child.Tx == nil {
			return nil, fmt.Errorf("child proof node %s has nil tx",
				childTxid)
		}

		for _, txIn := range child.Tx.TxIn {
			if txIn == nil || txIn.PreviousOutPoint.Hash != txid {
				continue
			}

			outpoint := txIn.PreviousOutPoint
			if _, ok := seen[outpoint]; ok {
				continue
			}

			seen[outpoint] = struct{}{}
			outpoints = append(outpoints, outpoint)
		}
	}

	sort.Slice(outpoints, func(i, j int) bool {
		return outpoints[i].Index < outpoints[j].Index
	})

	return outpoints, nil
}

// unregisterProofSpendWatches cancels all proof-node spend watches on stop.
func (b *behavior) unregisterProofSpendWatches(ctx context.Context) {
	for outpoint := range b.proofSpendWatches {
		err := b.cfg.ChainSource.Tell(
			ctx, &chainsource.UnregisterSpendRequest{
				CallerID: b.proofSpendCallerID(outpoint),
				Outpoint: &outpoint,
			},
		)
		if err != nil {
			b.log.WarnS(
				ctx,
				"Failed to unregister proof spend watch",
				err,
				slog.String("outpoint", outpoint.String()),
			)

			continue
		}

		delete(b.proofSpendWatches, outpoint)
	}
}

// proofSpendCallerID returns the stable proof-node spend-watch registration
// ID.
func (b *behavior) proofSpendCallerID(outpoint wire.OutPoint) string {
	return fmt.Sprintf("unroll-proof-spend.%s.%s",
		b.cfg.TargetOutpoint.String(), outpoint.String())
}

// sourceSpendHeightHint bounds source-input spend scans independently of the
// proof-node fallback alert. These watches also detect our own root confirming,
// which may happen before batch expiry; using expiry would miss that evidence.
// The commitment floor, or the supported network's deployment floor, covers
// both spends without attributing a proof-node alert to a commitment txid.
func (b *behavior) sourceSpendHeightHint() uint32 {
	if floor := b.commitmentHeightFloor(); floor > 0 {
		return uint32(floor)
	}

	return b.legacyProofScanFloor(b.currentHeightHint())
}

// ensureSourceSpendWatches registers spend watches on the external funding
// inputs of the recovery roots — the round batch/commitment outputs the whole
// proof hangs off of. Unlike the proof-node watches (which watch outputs
// consumed by in-proof children to catch a parent confirmation), these watch
// the outpoints an adversary can consume out from under us: once the operator
// sweeps an expired batch commitment output, every recovery transaction that
// spends it is permanently invalid, so the exit can never complete. Without a
// watch the job would sit in materialization forever because txconfirm never
// gives up on a no-mempool transaction (wavelength#1050).
//
// A foreign spend of one of these routes through handleSpendObserved case 4
// and fails the job; a spend by our own root routes through case 2 as a
// benign parent-confirmation signal, so watching them is safe in both
// outcomes. Arming is best-effort: a per-outpoint registration failure is
// logged and skipped rather than failing the whole load, since the exit still
// functions (just without swept-source detection for that outpoint).
func (b *behavior) ensureSourceSpendWatches(ctx context.Context) {
	if b.proof == nil || b.currentHeightHint() == 0 {
		return
	}

	external := b.proof.RootExternalInputs()
	if len(external) == 0 {
		return
	}

	if b.sourceSpendWatches == nil {
		b.sourceSpendWatches = make(map[wire.OutPoint]struct{})
	}

	// The batch outputs carry the pkScript that neutrino needs to match a
	// spend in the BIP-158 block filter (lwwallet detects by outpoint
	// alone). It rides along on the descriptor ancestry when known; an
	// unknown script still arms an outpoint-only watch, which covers the
	// Esplora backend.
	scripts := b.sourcePkScripts()

	for _, outpoint := range external {
		if outpoint == b.cfg.TargetOutpoint {
			continue
		}
		if _, ok := b.sourceSpendWatches[outpoint]; ok {
			continue
		}

		notifyRef := chainsource.MapSpendEvent(
			b.selfRef,
			func(event chainsource.SpendEvent) Msg {
				return &SpendObservedMsg{
					Outpoint:       event.Outpoint,
					SpendingTxid:   event.SpendingTxid,
					SpendingHeight: event.SpendingHeight,
				}
			},
		)

		// Use the source-specific floor without consuming a proof-node
		// fallback alert or mislabeling this commitment as a proof tx.
		req := &chainsource.RegisterSpendRequest{
			CallerID:    b.sourceSpendCallerID(outpoint),
			Outpoint:    &outpoint,
			HeightHint:  b.sourceSpendHeightHint(),
			NotifyActor: fn.Some(notifyRef),
		}
		if script := scripts[outpoint]; len(script) > 0 {
			req.PkScript = script
		} else {
			// No batch output script resolved for this source
			// outpoint, so the watch is outpoint-only. That is fine
			// for Esplora/lwwallet (they match a spend by
			// outpoint), but a neutrino backend matches spends via
			// the prevout script in the BIP-158 block filter, so it
			// cannot detect this sweep -- the swept-source conflict
			// would go undetected on neutrino. Leave a breadcrumb
			// so a stuck exit is diagnosable rather than silently
			// degraded.
			b.log.DebugS(ctx, "Source spend watch armed without a "+
				"pkScript; swept-source detection is "+
				"outpoint-only and will not match on a "+
				"neutrino backend",
				slog.String(
					"source_outpoint", outpoint.String(),
				),
			)
		}

		_, err := b.cfg.ChainSource.Ask(ctx, req).Await(ctx).Unpack()
		if err != nil {
			b.log.WarnS(ctx, "Failed to arm source-commitment "+
				"spend watch; swept-source conflict may go "+
				"undetected", err,
				slog.String(
					"source_outpoint", outpoint.String(),
				),
			)

			continue
		}

		b.sourceSpendWatches[outpoint] = struct{}{}
	}
}

// sourcePkScripts maps each known batch/commitment outpoint to its output
// script, drawn from the target descriptor's ancestry. The batch output is the
// tree root's external input, so its script is exactly what a source spend
// watch needs. Fragments without a resolved tree path (e.g. an empty-ancestry
// legacy descriptor) simply contribute no entry, leaving those watches
// outpoint-only.
func (b *behavior) sourcePkScripts() map[wire.OutPoint][]byte {
	if b.desc == nil {
		return nil
	}

	scripts := make(map[wire.OutPoint][]byte)
	for i := range b.desc.Ancestry {
		tp := b.desc.Ancestry[i].TreePath
		if tp == nil || tp.BatchOutput == nil {
			continue
		}

		scripts[tp.BatchOutpoint] = tp.BatchOutput.PkScript
	}

	return scripts
}

// unregisterSourceSpendWatches cancels all source-commitment spend watches on
// stop.
func (b *behavior) unregisterSourceSpendWatches(ctx context.Context) {
	for outpoint := range b.sourceSpendWatches {
		err := b.cfg.ChainSource.Tell(
			ctx, &chainsource.UnregisterSpendRequest{
				CallerID: b.sourceSpendCallerID(outpoint),
				Outpoint: &outpoint,
			},
		)
		if err != nil {
			b.log.WarnS(ctx, "Failed to unregister source spend "+
				"watch", err,
				slog.String("outpoint", outpoint.String()),
			)

			continue
		}

		delete(b.sourceSpendWatches, outpoint)
	}
}

// sourceSpendCallerID returns the stable source-commitment spend-watch
// registration ID.
func (b *behavior) sourceSpendCallerID(outpoint wire.OutPoint) string {
	return fmt.Sprintf("unroll-source-spend.%s.%s",
		b.cfg.TargetOutpoint.String(), outpoint.String())
}

// handleSpendObserved processes a chainsource spend notification on the
// target or proof-node outpoint. Spend watches are a safety net — they fire
// when a proof output is consumed on chain, and we have to classify what we
// are looking at before deciding whether the unroll job is dead.
//
// Five cases:
//
//  1. The spent output belongs to a known node in our recovery proof.
//     That proves the parent transaction confirmed, even if txconfirm's
//     direct confirmation notification was missed or delayed.
//
//  2. The spender is a known node in our recovery proof. That means an
//     ancestor just confirmed; this is normal materialization traffic.
//
//  3. The spender is a retained signed sweep candidate. Select its exact
//     transaction for fee accounting and complete the exit, including when
//     an earlier candidate wins the replacement race.
//
//  4. The exit policy has an immutable pre-signed final spend and that exact
//     transaction spent the target. This is success even when the peer won
//     the publication race.
//
//  5. Anything else: the watched output was spent by someone else. This can
//     happen if the operator cooperatively claims it, if a fraud party
//     beats us to a signed spend, or if a reorg replays a different
//     history. In all cases the unroll job cannot finish; drive FailEvent
//     with a reason that identifies the spending txid and height so
//     operators can triage the cause off-line.
func (b *behavior) handleSpendObserved(ctx context.Context,
	ax actor.Exec[unrollTx], msg *SpendObservedMsg) fn.Result[Resp] {

	if err := b.ensureLoaded(ctx); err != nil {
		return fn.Err[Resp](err)
	}

	if b.inTerminalState() {
		return fn.Ok[Resp](&AckResp{})
	}

	if b.proof != nil {
		acked, err := b.ackProofOutputSpend(ctx, ax, msg)
		if err != nil {
			return fn.Err[Resp](err)
		}
		if acked {
			return fn.Ok[Resp](&AckResp{})
		}

		// Case 2: the spender is a proof-graph node. That means an
		// ancestor of our target just confirmed on chain.
		if _, ok := b.proof.Node(msg.SpendingTxid); ok {
			return b.handleEvent(ctx, ax, &TxConfirmedEvent{
				Txid:   msg.SpendingTxid,
				Height: msg.SpendingHeight,
			})
		}
	}

	// Any retained candidate can win the replacement race. The spend
	// notification is confirmed-chain evidence, so select its exact bytes
	// for terminal accounting before completing the obligation. An asset
	// claim instead completes on txconfirm's report at its finality depth,
	// since its first confirmation can still be reorganized away.
	if b.sweepCandidate(msg.SpendingTxid) != nil {
		if b.isAssetExit() {
			return fn.Ok[Resp](&AckResp{})
		}

		return b.confirmSweepCandidate(
			ctx, ax, msg.SpendingTxid, msg.SpendingHeight,
		)
	}

	// Case 4: some policies, such as Ark channel materialization, bind the
	// final transaction before the unroll starts. Either authorized party
	// may publish it after CSV maturity. Recognize the exact pre-signed
	// txid and record both its broadcast and confirmation so the durable
	// actor converges regardless of which participant reached the chain
	// first.
	matched, err := b.ackPreSignedExitSpend(ctx, ax, msg)
	if err != nil {
		return fn.Err[Resp](err)
	}
	if matched {
		return fn.Ok[Resp](&AckResp{})
	}

	// Case 5: neither of the above. Someone else spent the watched output.
	// This happens if the operator cooperatively claimed the VTXO,
	// if a reorg replaced history, or in fraud scenarios. There is
	// no way for this unroll to proceed, so terminate with a
	// reason string that identifies the spender for operator
	// triage.
	spentOutpoint := b.cfg.TargetOutpoint
	if msg.Outpoint != (wire.OutPoint{}) {
		spentOutpoint = msg.Outpoint
	}

	// A spend of one of the roots' external funding inputs is a
	// source-batch conflict: the operator swept the commitment output our
	// recovery tree depends on, so the exit is provably impossible rather
	// than merely slow. Report it with a message the user can act on
	// (wavelength#1050).
	if _, isSource := b.sourceSpendWatches[spentOutpoint]; isSource {
		reason := fmt.Sprintf("source batch %s was swept by the "+
			"operator (tx %s at height %d); unilateral exit is no "+
			"longer possible", spentOutpoint, msg.SpendingTxid,
			msg.SpendingHeight)

		return b.handleEvent(ctx, ax, &FailEvent{
			Reason:   reason,
			Conflict: true,
		})
	}

	// The operator can also sweep an expired tree branch after its root
	// materialized. This kills the same target lineage as a root sweep:
	// retain the conflict signal so the VTXO can reclaim cooperatively.
	// Only watched edges on this target's proof qualify. A foreign spend
	// of the target itself keeps the distinct generic-spend outcome below.
	// Reclaim requires positive expiry evidence: an unknown or early
	// foreign spend must not enter ExpiredState and later relive a dead
	// lineage when expiry checking still considers it unexpired.
	// Classify from the immutable proof, not this process's watch set:
	// a durable spend may replay before restart has re-armed that watch.
	isBranch := false
	if _, ok := b.proof.Node(spentOutpoint.Hash); ok &&
		spentOutpoint != b.cfg.TargetOutpoint {

		outpoints, err := b.proofChildInputOutpoints(spentOutpoint.Hash)
		if err != nil {
			return fn.Err[Resp](err)
		}
		isBranch = slices.Contains(outpoints, spentOutpoint)
	}
	if isBranch && b.desc != nil && b.desc.BatchExpiry > 0 &&
		msg.SpendingHeight >= b.desc.BatchExpiry {

		reason := fmt.Sprintf("proof branch %s spent externally by tx "+
			"%s at height %d; unilateral exit is no longer "+
			"possible", spentOutpoint, msg.SpendingTxid,
			msg.SpendingHeight)

		return b.handleEvent(ctx, ax, &FailEvent{
			Reason: reason, Conflict: true,
		})
	}

	reason := fmt.Sprintf("watched outpoint %s spent externally by tx %s "+
		"at height %d", spentOutpoint, msg.SpendingTxid,
		msg.SpendingHeight)

	return b.handleEvent(ctx, ax, &FailEvent{Reason: reason})
}

// ackPreSignedExitSpend completes an unroll when another authorized party
// publishes the exact immutable final spend supplied by the exit policy.
func (b *behavior) ackPreSignedExitSpend(ctx context.Context,
	ax actor.Exec[unrollTx], msg *SpendObservedMsg) (bool, error) {

	// Standard timeout exits have no immutable pre-signed final spend.
	// Avoid policy resolution so asset sweep safety cannot prevent a
	// foreign spend from terminalizing the job.
	if b.exitPolicyKind() == StandardVTXOTimeoutExitPolicyKind {
		return false, nil
	}

	spentOutpoint := msg.Outpoint
	if spentOutpoint == (wire.OutPoint{}) {
		spentOutpoint = b.cfg.TargetOutpoint
	}
	if spentOutpoint != b.cfg.TargetOutpoint {
		return false, nil
	}

	policy, err := b.resolveExitSpendPolicy(ctx)
	if err != nil {
		return false, err
	}
	preSigned, ok := policy.(PreSignedExitSpendPolicy)
	if !ok {
		return false, nil
	}

	tx, err := preSigned.PreSignedSpendTx()
	if err != nil {
		return false, fmt.Errorf("load pre-signed exit spend: %w", err)
	}
	if tx == nil || tx.TxHash() != msg.SpendingTxid {
		return false, nil
	}
	if !transactionSpendsOutpoint(tx, b.cfg.TargetOutpoint) {
		return false, fmt.Errorf("pre-signed exit spend %s does not "+
			"spend target %s", msg.SpendingTxid,
			b.cfg.TargetOutpoint)
	}

	// Preserve the transaction itself, not only its txid. Checkpoint replay
	// and exit-cost accounting both require the exact final transaction.
	b.sweepTx = tx

	state, err := b.currentState()
	if err != nil {
		return false, err
	}
	job := stateJob(state)
	if !containsHash(
		job.PlannerState.ConfirmedTxids, b.cfg.TargetOutpoint.Hash,
	) {

		// A CSV-delayed spend confirmed at H proves its parent
		// confirmed no later than H-CSV. Record that conservative upper
		// bound instead of H, which would make the already-confirmed
		// spend appear immature.
		parentHeight := int64(msg.SpendingHeight) -
			int64(policy.CSVDelay())
		if parentHeight < 0 {
			return false, fmt.Errorf("pre-signed exit spend "+
				"height %d cannot satisfy CSV delay %d",
				msg.SpendingHeight, policy.CSVDelay())
		}

		err := b.driveEvent(ctx, ax, &TxConfirmedEvent{
			Txid:   b.cfg.TargetOutpoint.Hash,
			Height: int32(parentHeight),
		})
		if err != nil {
			return false, err
		}
	}

	state, err = b.currentState()
	if err != nil {
		return false, err
	}
	job = stateJob(state)
	if job.PlannerState.Sweep.Txid.IsSome() {
		if job.PlannerState.Sweep.Txid.UnsafeFromSome() !=
			msg.SpendingTxid {
			return false, fmt.Errorf("pre-signed exit spend %s "+
				"conflicts with recorded sweep %s",
				msg.SpendingTxid,
				job.PlannerState.Sweep.Txid.UnsafeFromSome())
		}
	} else {
		if err := b.driveEvent(ctx, ax, &SweepBroadcastedEvent{
			Txid: msg.SpendingTxid,
		}); err != nil {
			return false, err
		}
	}

	state, err = b.currentState()
	if err != nil {
		return false, err
	}
	job = stateJob(state)
	if job.PlannerState.Sweep.Status !=
		unrollplan.SweepStatusConfirmed {

		if err := b.driveEvent(ctx, ax, &TxConfirmedEvent{
			Txid:   msg.SpendingTxid,
			Height: msg.SpendingHeight,
		}); err != nil {
			return false, err
		}
	}

	return true, nil
}

// transactionSpendsOutpoint reports whether tx consumes the exact outpoint.
func transactionSpendsOutpoint(tx *wire.MsgTx, outpoint wire.OutPoint) bool {
	if tx == nil {
		return false
	}

	for _, txIn := range tx.TxIn {
		if txIn != nil && txIn.PreviousOutPoint == outpoint {
			return true
		}
	}

	return false
}

// ackProofOutputSpend records proof-output spend evidence and reports whether
// the observation is fully handled. If a proof output is spent by an unknown
// transaction, the parent proof tx is still confirmed, but the caller must
// continue into the external-spend failure path.
func (b *behavior) ackProofOutputSpend(ctx context.Context,
	ax actor.Exec[unrollTx], msg *SpendObservedMsg) (bool, error) {

	if msg.Outpoint == (wire.OutPoint{}) ||
		msg.Outpoint == b.cfg.TargetOutpoint {
		return false, nil
	}

	if _, ok := b.proof.Node(msg.Outpoint.Hash); !ok {
		return false, nil
	}

	err := b.driveEvent(ctx, ax, &TxConfirmedEvent{
		Txid:   msg.Outpoint.Hash,
		Height: msg.SpendingHeight,
	})
	if err != nil {
		return false, err
	}

	if msg.SpendingTxid == msg.Outpoint.Hash {
		return true, nil
	}

	if _, ok := b.proof.Node(msg.SpendingTxid); !ok {
		return false, nil
	}

	event := &TxConfirmedEvent{
		Txid:   msg.SpendingTxid,
		Height: msg.SpendingHeight,
	}

	return true, b.driveEvent(ctx, ax, event)
}

// inTerminalState reports whether the FSM has already reached a terminal
// phase. Late chain notifications can arrive after completion while the
// registry is draining the child for cleanup; those observations are already
// reflected in the terminal checkpoint and should ack as idempotent no-ops.
func (b *behavior) inTerminalState() bool {
	state, err := b.currentState()
	if err != nil {
		return false
	}

	return state.IsTerminal()
}

// checkpointWrite snapshots the current FSM state into a durable checkpoint and
// returns it alongside a closure that persists it through a transaction-scoped
// store. The closure is shared verbatim by the Stage path (persistCheckpoint)
// and the lease-fenced Commit path (commitAck) so both write identical bytes;
// only the transaction they run in differs.
func (b *behavior) checkpointWrite() (*actorCheckpoint,
	func(context.Context, unrollTx) error, error) {

	state, err := b.currentState()
	if err != nil {
		return nil, nil, err
	}

	checkpoint := checkpointFromState(state, b.sweepTx)
	checkpoint.ReplacedSweeps = copySweepCandidates(b.replacedSweeps)
	raw, err := encodeCheckpoint(checkpoint)
	if err != nil {
		return nil, nil, err
	}

	write := func(txCtx context.Context, tx unrollTx) error {
		return tx.store.SaveCheckpoint(txCtx, actor.CheckpointParams{
			ActorID:   tx.actorID,
			StateType: checkpointStateType,
			StateData: raw,
			Version:   checkpointVersion,
		})
	}

	return checkpoint, write, nil
}

// persistCheckpoint durably advances the actor checkpoint with a short,
// non-fenced Stage write ahead of the outbox IO. Stage runs the write in its
// own writer transaction and releases the SQLite writer the moment it returns,
// so the txconfirm round-trips that follow never hold the lock. The message is
// not consumed here -- it is acked once, later, by commitAck.
func (b *behavior) persistCheckpoint(ctx context.Context,
	ax actor.Exec[unrollTx]) error {

	checkpoint, write, err := b.checkpointWrite()
	if err != nil {
		return err
	}

	if err := ax.Stage(ctx, write); err != nil {
		return err
	}

	b.pending = checkpoint

	return nil
}

// commitAck is the single consume point for a message. It folds the
// lease-fenced ack and the dedup mark into one short writer transaction and
// re-persists the final checkpoint so the last state advance is atomic with
// consumption. Every intermediate checkpoint was already durably Staged ahead
// of the IO, so this Commit is short and never wraps a txconfirm round-trip. A
// lost lease surfaces here as actor.ErrLeaseLost: the ack rolls back, the
// Staged checkpoints survive, and the framework redelivers the message for an
// idempotent replay against the advanced state.
func (b *behavior) commitAck(ctx context.Context,
	ax actor.Exec[unrollTx]) error {

	checkpoint, write, err := b.checkpointWrite()
	if err != nil {
		return err
	}

	if err := ax.Commit(ctx, write); err != nil {
		return err
	}

	b.pending = checkpoint

	return nil
}

// adoptStagedSweep reconciles the in-memory sweep cache with the durable
// checkpoint through a short read-only snapshot (ax.Read). It exists so a
// replay after a Staged-but-uncommitted sweep build reuses the persisted sweep
// transaction instead of building -- and broadcasting -- a second one with a
// fresh wallet address and a new txid. It only adopts the sweep transaction,
// never b.pending, so it cannot regress the FSM-derived state; it is a no-op
// when no sweep has been staged yet.
func (b *behavior) adoptStagedSweep(ctx context.Context,
	ax actor.Exec[unrollTx]) error {

	return ax.Read(ctx, func(rCtx context.Context, tx unrollTx) error {
		checkpoint, err := tx.store.LoadCheckpoint(rCtx, tx.actorID)
		if err != nil {
			return err
		}

		if checkpoint == nil {
			return nil
		}

		decoded, err := decodeCheckpoint(checkpoint.StateData)
		if err != nil {
			return err
		}

		if decoded.Version != checkpointVersion &&
			decoded.Version != 1 {
			return fmt.Errorf("unknown checkpoint version %d",
				decoded.Version)
		}

		if decoded.SweepTx != nil {
			b.sweepTx = copyTx(decoded.SweepTx)
			b.replacedSweeps = copySweepCandidates(
				decoded.ReplacedSweeps,
			)
		}

		return nil
	})
}

// routeOutbox interprets each [OutboxEvent] emitted by the FSM as a real
// actor-boundary IO effect. The FSM itself is a pure state function — it
// never talks to txconfirm, never persists anything, never broadcasts —
// so this router is where "what to do next" turns into "do it."
//
// Outbox event semantics:
//
//   - EnsureReadyTransactions: newly-unblocked proof nodes. Look each up
//     in the immutable proof graph, then submit to txconfirm. A missing
//     node is a bug in the proof-vs-checkpoint alignment (not a runtime
//     condition) so it surfaces as a hard error instead of being
//     silently skipped.
//
//   - ReissueInFlightTransactions: restart path. The FSM restored
//     InFlightTxids from the checkpoint and needs each one re-submitted
//     to txconfirm so the shared actor re-attaches its subscription.
//     Same node-missing rule applies — a silent skip would leave the FSM
//     permanently waiting on a confirmation that was never re-armed.
//
//   - RequestSweepBuild: the planner says the target has matured and the
//     final sweep can be constructed. Delegates to startSweep for the
//     persist-then-broadcast dance.
//
//   - ReissueSweepConfirmation: restart path for a sweep that was
//     already broadcast before the crash. The checkpoint carried the
//     sweep tx, so we re-submit it to txconfirm (idempotent via dedup)
//     to re-attach the confirmation subscription. A nil sweepTx here
//     means the checkpoint is corrupt and we fail loudly rather than
//     silently losing the job.
func (b *behavior) routeOutbox(ctx context.Context, ax actor.Exec[unrollTx],
	outbox []OutboxEvent) error {

	// Routing follows checkpoint persistence. Retry dust cancellation even
	// with an empty outbox: a same-height resume must stop the old
	// broadcast loop without waiting for the next block's fee-repair
	// attempt.
	if !b.isAssetExit() && sweepHasDustOutput(b.sweepTx) {
		state, err := b.currentState()
		if err != nil {
			return err
		}
		rejected := stateJob(state).RejectedSweep
		if rejected.IsSome() &&
			rejected.UnsafeFromSome() == b.sweepTx.TxHash() {

			if err := b.cancelSweepInterest(
				ctx, rejected.UnsafeFromSome(),
			); err != nil {
				return err
			}
		}
	}

	for i := range outbox {
		switch evt := outbox[i].(type) {
		case *EnsureReadyTransactions:
			// Newly-unblocked proof ancestors that the planner
			// has determined are ready to broadcast. Look each
			// up in the immutable proof graph so we can submit
			// the actual wire.MsgTx to txconfirm.
			for _, txid := range evt.Txids {
				node, ok := b.proof.Node(txid)
				if !ok {

					// This is a bug, not a runtime
					// condition: the FSM told us a txid
					// is ready, but our proof graph no
					// longer carries it. Silent skip
					// would strand the FSM waiting on a
					// subscription that never gets armed.
					return fmt.Errorf("proof node "+
						"%s missing", txid)
				}

				err := b.ensureNodeConfirmed(
					ctx, ax, txid, node,
				)
				if err != nil {
					return err
				}
			}

		case *ReissueInFlightTransactions:
			for _, txid := range evt.Txids {
				node, ok := b.proof.Node(txid)
				if !ok {

					// A missing node on reissue means
					// the checkpoint referenced a
					// transaction our current proof no
					// longer knows about; silently
					// skipping would leave the FSM
					// waiting on a txconfirm
					// subscription that was never
					// re-registered.
					return fmt.Errorf("proof node %s "+
						"missing on reissue", txid)
				}

				err := b.ensureNodeConfirmed(
					ctx, ax, txid, node,
				)
				if err != nil {
					return err
				}
			}

		case *WatchDeferredCheckpoints:
			for _, txid := range evt.Txids {
				node, ok := b.proof.Node(txid)
				if !ok {
					return fmt.Errorf("proof node %s "+
						"missing for deferred "+
						"checkpoint watch", txid)
				}

				err := b.watchDeferredCheckpoint(
					ctx, txid, node,
				)
				if err != nil {
					return err
				}
			}

		case *RequestSweepBuild:
			if err := b.startSweep(ctx, ax); err != nil {
				return err
			}

		case *ReissueSweepConfirmation:
			if b.sweepTx == nil {

				// The FSM asked us to re-arm the sweep
				// confirmation watcher, so the checkpoint
				// must have carried a sweep transaction;
				// a nil sweepTx here signals corrupted
				// state rather than a recoverable race.
				return fmt.Errorf("sweep tx missing on reissue")
			}
			if !b.isAssetExit() && sweepHasDustOutput(b.sweepTx) {
				if err := b.startSweep(ctx, ax); err != nil {
					return err
				}

				continue
			}

			sweepPkScript, err := safeTxOutPkScript(b.sweepTx, 0)
			if err != nil {
				return fmt.Errorf("sweep tx malformed: %w", err)
			}

			_, err = b.cfg.TxConfirmRef.Ask(
				ctx, &txconfirm.EnsureConfirmedReq{
					Tx:                   b.sweepTx,
					RetryUntilAccepted:   true,
					ConfirmationPkScript: sweepPkScript,
					Label: "unroll-sweep-" +
						b.cfg.TargetOutpoint.String(),
					TargetConfs: b.sweepTargetConfs(),
					Subscriber:  b.notificationRef(),
				},
			).Await(ctx).Unpack()
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// currentState returns the current concrete protofsm state.
func (b *behavior) currentState() (State, error) {
	if b.session != nil && b.session.FSM != nil {
		rawState, err := b.session.FSM.CurrentState()
		if err != nil {
			if errors.Is(err, protofsm.ErrStateMachineShutdown) &&
				b.pending != nil {
				return stateFromCheckpoint(b.pending), nil
			}

			return nil, err
		}

		state, ok := rawState.(State)
		if !ok {
			return nil, fmt.Errorf("unexpected unroll state %T",
				rawState)
		}

		return state, nil
	}

	if b.pending != nil && b.pending.Started {
		return stateFromCheckpoint(b.pending), nil
	}

	return &Idle{}, nil
}

// failureReasonForTx turns a raw txconfirm failure reason into a string
// that identifies whether the failed transaction was a proof-graph node
// or our sweep.
//
// When a failure crosses the boundary into the FSM it becomes the
// terminal FailReason on the control-plane record, and operators reading
// that reason need to know which transaction the mempool or node
// rejected. Rather than exposing planner internals at every call site,
// this helper checks the recorded sweep txid (in either the pending
// checkpoint or the current FSM state) and annotates accordingly.
func (b *behavior) failureReasonForTx(txid chainhash.Hash,
	reason string) string {

	if b.pending != nil && b.pending.State.Sweep.Txid.IsSome() &&
		b.pending.State.Sweep.Txid.UnsafeFromSome() == txid {
		return fmt.Sprintf("sweep tx %s failed: %s", txid, reason)
	}

	state, err := b.currentState()
	if err == nil {
		job := stateJob(state)
		if job.PlannerState.Sweep.Txid.IsSome() &&
			job.PlannerState.Sweep.Txid.UnsafeFromSome() == txid {
			return fmt.Sprintf("sweep tx %s failed: %s", txid,
				reason)
		}
	}

	return fmt.Sprintf("proof tx %s failed: %s", txid, reason)
}

// notifyRegistryIfTerminal forwards one UnrollTerminatedMsg to the
// registry when the FSM reaches Completed or Failed, at most once per
// actor lifetime.
//
// The registry uses this to move the outpoint out of its active map and
// mark the durable store terminal. If the FSM receives additional events
// after reaching terminal (e.g. a late TxConfirmed for a proof node that
// materialized before we failed for other reasons) terminalNotified
// keeps us from spamming the registry with repeats.
//
// Failure to Tell is warned but not fatal — the registry will rediscover
// the terminal phase the next time it queries child state, and it holds
// its own persistence retry loop for the control-plane record.
func (b *behavior) notifyRegistryIfTerminal(ctx context.Context) {
	state, err := b.currentState()
	if err != nil {
		b.log.WarnS(ctx, "Failed to inspect unroll terminal state", err)

		return
	}

	phase := phaseFromState(state)
	if phase != PhaseCompleted && phase != PhaseFailed {
		return
	}

	job := stateJob(state)
	if !b.emitExitCostIfCompleted(ctx, phase, job) {

		// The exit-cost leg has not yet been durably handed to the
		// ledger. Defer the terminal handoff — which would stop this
		// child and retire the VTXO — so a later height tick retries
		// the emission. VTXO retirement has its own
		// startup-reconciliation backstop, so deferring it is safe.
		return
	}

	// On a terminal failure, ask the wallet backend to drop the job's
	// broadcast-but-unconfirmed transactions so a full-node wallet stops
	// perpetually rebroadcasting a proof (or sweep) tx that can never
	// confirm now that the exit has failed (wavelength#609). Gated by its
	// own once-flag so it is independent of the registry handoff below and
	// does not re-issue removals on every subsequent terminal tick.
	if phase == PhaseFailed && !b.abandonedBroadcastsRemoved {
		b.removeAbandonedBroadcasts(ctx, job)
		b.abandonedBroadcastsRemoved = true
	}

	if b.cfg.RegistryRef == nil || b.terminalNotified {
		return
	}

	msg := &UnrollTerminatedMsg{
		Outpoint:            b.cfg.TargetOutpoint,
		ActorID:             b.cfg.ActorID,
		Phase:               phase,
		FailReason:          job.FailReason,
		HadOnChainFootprint: jobHadOnChainFootprint(job),
		ExitPolicyKind:      b.exitPolicyKind(),
		Conflicted:          job.Conflicted,
	}

	if sweepTxid := effectiveSweepTxid(
		job.PlannerState, b.sweepTx,
	); sweepTxid != nil {

		msg.SweepTxid = sweepTxid
	}

	// Registry persistence is independent of the child transaction.
	// The durable child has already committed its local state before
	// this handoff, while the registry is a separate in-memory actor
	// that records terminal state from its own handler. Propagating
	// this tx cannot make the two actor updates atomic; it only hands
	// the registry a transaction handle that may be used after the
	// child's ExecTx closure commits or rolls back. Strip cancellation
	// too, so a caller disconnect cannot suppress the terminal handoff.
	notifyCtx := actor.WithoutTx(context.WithoutCancel(ctx))
	if err := b.cfg.RegistryRef.Tell(notifyCtx, msg); err != nil {
		b.log.WarnS(ctx, "Failed to notify unroll registry", err)

		return
	}

	b.terminalNotified = true
}

// recordFailedBroadcast notes that txconfirm reported txid as failed, so the
// terminal cleanup can still ask the wallet to drop it. The FSM removes a
// failing txid from PlannerState.InFlightTxids as it stamps the failure, which
// would otherwise hide the one transaction most in need of removal
// (wavelength#609).
//
// A proof-node failure is terminal by construction: an operator-signed proof
// node cannot be rebuilt or replaced, and txconfirm has already evicted the
// transaction (TxStateFailed is terminal) and released its fee-input lease. So
// the transaction is provably dead and nothing else is still working on it.
func (b *behavior) recordFailedBroadcast(txid chainhash.Hash) {
	if b.failedBroadcastTxids == nil {
		b.failedBroadcastTxids = make(map[chainhash.Hash]struct{})
	}

	b.failedBroadcastTxids[txid] = struct{}{}
}

// removeAbandonedBroadcasts asks the chain backend to drop the job's
// broadcast-but-unconfirmed transactions from the wallet after a terminal
// failure, so a full-node wallet stops perpetually rebroadcasting a proof (or
// sweep) transaction that can never confirm now that the exit has failed
// (wavelength#609). Only in-flight (submitted, not yet confirmed) transactions
// are removed; confirmed transactions are on-chain and are never rebroadcast.
// The removal is best-effort: a failure is logged and does not affect the
// terminal handoff, and a backend without the wallet-removal capability
// (chainsource.TxRemover) treats the request as a no-op.
func (b *behavior) removeAbandonedBroadcasts(ctx context.Context,
	job *JobState) {

	if b.cfg.ChainSource == nil || job == nil {
		return
	}

	seen := make(map[chainhash.Hash]struct{})
	txids := make(
		[]chainhash.Hash, 0, len(job.PlannerState.InFlightTxids)+1,
	)
	for _, txid := range job.PlannerState.InFlightTxids {
		if _, dup := seen[txid]; dup {
			continue
		}
		seen[txid] = struct{}{}
		txids = append(txids, txid)
	}

	// Include the sweep tx if it was broadcast (advanced past pending); a
	// materialization failure leaves the sweep pending, so this is nil
	// then.
	if sweepTxid := effectiveSweepTxid(
		job.PlannerState, b.sweepTx,
	); sweepTxid != nil {

		if _, dup := seen[*sweepTxid]; !dup {
			seen[*sweepTxid] = struct{}{}
			txids = append(txids, *sweepTxid)
		}
	}

	// Finally, include every transaction txconfirm reported as failed. The
	// FSM drops a failing txid from InFlightTxids as it stamps the failure,
	// so this is the only place the rejected transaction — the one lnd is
	// still rebroadcasting — reappears (wavelength#609). A confirmed
	// transaction is still excluded: it is on-chain, never rebroadcast, and
	// lnd refuses to remove it.
	for txid := range b.failedBroadcastTxids {
		if _, dup := seen[txid]; dup {
			continue
		}
		if containsHash(job.PlannerState.ConfirmedTxids, txid) {
			continue
		}

		seen[txid] = struct{}{}
		txids = append(txids, txid)
	}

	if len(txids) == 0 {
		return
	}

	// Map iteration is unordered; launch workers in a stable order.
	sortHashes(txids)

	// Cleanup runs after this terminal child leaves the registry. The
	// registry owns its lifetime, so a slow broadcaster cannot stall the
	// terminal handoff and a timed-out Ask can be retried after the child
	// stops. Independent transactions do not block one another.
	cleanupCtx := actor.WithoutTurn(
		actor.WithoutTx(
			context.WithoutCancel(ctx),
		),
	)
	for _, txid := range txids {
		// The registry owns this cleanup after the current turn ends.
		if b.cfg.workers != nil {
			b.cfg.workers.Add(1)
		}
		go func() {
			if b.cfg.workers != nil {
				defer b.cfg.workers.Done()
			}
			cleanupAbandonedBroadcast(
				cleanupCtx, b.cfg.cleanupDone,
				b.cfg.TxConfirmRef, b.cfg.ChainSource,
				b.notificationRef().ID(), txid, job.Conflicted,
				removeAbandonedBroadcastTimeout,
				abandonedBroadcastRetryDelay, b.log,
			)
		}()
	}
}

// cleanupAbandonedBroadcast retries ambiguous actor calls until they are
// acknowledged or the registry stops. A timed-out Ask may still run later, so
// every retry uses the same subscriber ID and cancellation remains idempotent.
func cleanupAbandonedBroadcast(ctx context.Context, stop <-chan struct{},
	txConfirmRef actor.ActorRef[txconfirm.Msg, txconfirm.Resp],
	chainSource actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	], subscriberID string, txid chainhash.Hash, conflicted bool,
	attemptTimeout, retryDelay time.Duration, log btclog.Logger) {

	var cancelFailures, removeFailures int
	for !abandonedBroadcastCleanupStopped(ctx, stop) {
		if conflicted {
			opCtx, cancel := context.WithTimeout(
				ctx, attemptTimeout,
			)
			resp, err := txConfirmRef.Ask(
				opCtx, &txconfirm.CancelInterestReq{
					Txid: txid, SubscriberID: subscriberID,
				},
			).Await(opCtx).Unpack()
			cancel()
			if err != nil {
				if cleanupActorStopped(ctx, stop, err) {
					return
				}
				cancelFailures++
				logAbandonedBroadcastRetry(
					log, ctx, txid, err, cancelFailures,
					"Failed to cancel conflicted exit "+
						"broadcast interest; retrying",
				)
				if !waitAbandonedBroadcastRetry(
					ctx, stop, retryDelay,
				) {
					return
				}

				continue
			}
			res, ok := resp.(*txconfirm.CancelInterestResp)
			if !ok {
				cancelFailures++
				logAbandonedBroadcastRetry(
					log, ctx, txid,
					fmt.Errorf("response %T", resp),
					cancelFailures, "Unexpected cancel "+
						"interest response; retrying",
				)
				if !waitAbandonedBroadcastRetry(
					ctx, stop, retryDelay,
				) {
					return
				}

				continue
			}
			if res.RemainingSubscribers != 0 {
				return
			}
		}
		if abandonedBroadcastCleanupStopped(ctx, stop) {
			return
		}

		opCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		_, err := chainSource.Ask(
			opCtx, &chainsource.RemoveTxRequest{Txid: txid},
		).Await(opCtx).Unpack()
		cancel()
		if err == nil || cleanupActorStopped(ctx, stop, err) {
			return
		}
		removeFailures++
		if removeFailures >= abandonedBroadcastRemovalAttempts {
			log.WarnS(ctx, "Failed to remove abandoned broadcast "+
				"after bounded retries", err,
				slog.String("txid", txid.String()))

			return
		}
		logAbandonedBroadcastRetry(
			log, ctx, txid, err, removeFailures,
			"Failed to remove abandoned broadcast; retrying",
		)
		if !waitAbandonedBroadcastRetry(ctx, stop, retryDelay) {
			return
		}
	}
}

// logAbandonedBroadcastRetry keeps a persistent failure visible without
// emitting a warning for every bounded retry attempt.
func logAbandonedBroadcastRetry(log btclog.Logger, ctx context.Context,
	txid chainhash.Hash, err error, failures int, msg string) {

	if failures == 1 || failures%12 == 0 {
		log.WarnS(ctx, msg, err, slog.String("txid", txid.String()))

		return
	}
	log.DebugS(
		ctx, msg,
		slog.String("txid", txid.String()), slog.Any("err", err),
	)
}

// cleanupActorStopped reports when cleanup cannot make further progress.
func cleanupActorStopped(ctx context.Context, stop <-chan struct{},
	err error) bool {

	return abandonedBroadcastCleanupStopped(ctx, stop) ||
		errors.Is(err, actor.ErrActorTerminated) ||
		errors.Is(err, actor.ErrMailboxClosed)
}

// abandonedBroadcastCleanupStopped checks both the caller context and the
// registry's lifecycle signal.
func abandonedBroadcastCleanupStopped(ctx context.Context,
	stop <-chan struct{}) bool {

	select {
	case <-stop:
		return true

	default:
		return ctx.Err() != nil
	}
}

// waitAbandonedBroadcastRetry waits without retaining a timer after shutdown.
func waitAbandonedBroadcastRetry(ctx context.Context,
	stop <-chan struct{}, delay time.Duration) bool {

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-stop:
		return false

	case <-ctx.Done():
		return false

	case <-timer.C:
		return true
	}
}

// emitExitCostIfCompleted sends the final unilateral exit miner fee to the
// ledger once the unroll sweep confirms. The ledger sink is a durable
// mailbox: a Tell that returns nil is durably accepted and processed
// at-least-once, and the ledger handler dedups by target outpoint so a
// post-crash or post-restart replay is a safe no-op.
//
// It returns false only when a transient delivery failure means the caller
// must defer the terminal registry handoff. Without that deferral a Tell
// that errors (e.g. mailbox backpressure) would be lost: the registry stops
// this child right after the handoff and terminal records are not restored
// on boot, so there would be no later opportunity to retry. Returning false
// keeps the child alive and subscribed, so the next height tick re-enters
// notifyRegistryIfTerminal and retries the emission.
//
// It returns true when there is nothing to defer for: the exit cost is not
// applicable (non-completed phase, already emitted, or no sink), it was
// delivered, or it is deterministically un-buildable. A completed actor
// restores its proof and sweep tx from the checkpoint, so a build failure is
// an internal inconsistency that retrying cannot fix — it is surfaced at
// error level and then allowed through so the terminal handoff is not wedged
// on every future block.
func (b *behavior) emitExitCostIfCompleted(ctx context.Context, phase Phase,
	job *JobState) bool {

	if phase != PhaseCompleted || b.cfg.LedgerSink.IsNone() {
		return true
	}
	if b.exitCostNotified && b.proceedsRecorded {
		return true
	}

	// An asset claim pays no fee and moves the carrier's satoshis to the
	// asset wallet, which the ledger does not track.
	if b.desc != nil && b.desc.TaprootAssetRoot != nil {
		b.log.DebugS(ctx, "Asset VTXO claim books no exit cost",
			slog.String(
				"target_outpoint",
				b.cfg.TargetOutpoint.String(),
			),
		)
		b.exitCostNotified = true
		b.proceedsRecorded = true

		return true
	}

	notifyCtx := actor.WithoutTx(context.WithoutCancel(ctx))
	sink := b.cfg.LedgerSink.UnsafeFromSome()

	if !b.exitCostNotified {
		ownWallet, err := b.exitPaysWallet(ctx)
		if err != nil {
			b.log.WarnS(
				ctx,
				"Deferring exit accounting; payout ownership "+
					"lookup failed",
				err,
			)

			return false
		}
		msg, err := b.exitCostMsg(job, ownWallet)
		if err != nil {
			b.log.ErrorS(ctx, "Unbuildable unroll exit cost on "+
				"completed actor", err)
			b.exitCostNotified = true
			b.proceedsRecorded = true

			return true
		}

		if err := sink.Tell(notifyCtx, msg); err != nil {
			b.log.WarnS(ctx, "Deferring unroll terminal handoff; "+
				"ledger exit-cost tell failed", err)

			return false
		}

		b.exitCostNotified = true
		if !ownWallet {
			b.proceedsRecorded = true
		}
	}

	return b.recordExitProceedsUTXO(ctx, notifyCtx, sink, job)
}

// exitPaysWallet preserves the default wallet-owned sweep and checks whether
// an explicitly chosen destination is also owned before crediting proceeds.
func (b *behavior) exitPaysWallet(ctx context.Context) (bool, error) {
	if b.desc == nil || b.desc.ManualExitOptions == nil ||
		len(b.desc.ManualExitOptions.SweepScript) == 0 {
		return true, nil
	}
	if b.cfg.OwnedWalletScripts.IsNone() {
		return false, nil
	}

	script, err := safeTxOutPkScript(b.sweepTx, 0)
	if err != nil {
		return false, err
	}

	return b.cfg.OwnedWalletScripts.UnsafeFromSome().IsOwnedWalletScript(
		ctx, script,
	)
}

// recordExitProceedsUTXO records the sweep output the exit paid into the
// wallet UTXO audit log. It carries its own once-flag rather than sharing the
// exit cost's, so a transient failure here retries only this message and does
// not re-send the cost leg.
//
// The row is audit-only by classification: handleUTXOCreated books no ledger
// leg for exit proceeds, because the ExitCostMsg proceeds leg already
// credited wallet_balance for exactly this value. What the row buys is
// recognition later. These proceeds pay a plain wallet script, not a boarding
// address, so nothing else in the client ever records them; if the user then
// spends them into a boarding address, that deposit credits wallet_balance a
// second time for the same coins. The audit row is how the ledger recognises
// that funding input and books the reversing leg.
//
// Failing to build the message is not an error worth retrying -- the sweep is
// confirmed and the registry will not learn about the script later -- so the
// once-flag is set and the handoff proceeds.
func (b *behavior) recordExitProceedsUTXO(ctx, notifyCtx context.Context,
	sink ledger.Sink, job *JobState) bool {

	if b.proceedsRecorded {
		return true
	}

	msg, err := b.exitProceedsMsg(ctx, job)
	if err != nil {
		b.log.WarnS(ctx, "Unable to identify the sweep output paying "+
			"our wallet; recording no exit-proceeds row, so "+
			"boarding these coins later will credit them twice",
			err)
		b.proceedsRecorded = true

		return true
	}

	if err := sink.Tell(notifyCtx, msg); err != nil {
		b.log.WarnS(ctx, "Deferring unroll terminal handoff; ledger "+
			"exit-proceeds tell failed", err)

		return false
	}

	b.proceedsRecorded = true

	return true
}

// exitProceedsMsg describes the sweep output that paid the client's wallet.
//
// The output is selected, not assumed: every candidate is checked against the
// owned-script registry the daemon writes when it mints a destination. This
// used to hardcode index 0 on the strength of an invariant about how the exit
// spend policy lays out its outputs, which is a fragile thing to key an
// accounting record to.
//
// buildSweepTx gives the sweep exactly one output today, so the selected
// output's value equals the sum of the outputs that exitCostMsg credits as
// proceeds. The two agree only because of that invariant, which
// TestBuildSweepTxSingleOutput pins: an anchor output added to the sweep
// would make the credited proceeds exceed this audit row's amount, and the
// later reversal would under-reverse by the anchor value.
//
// Selection fails closed. No registry, no match, or more than one match all
// return an error, and the caller then records nothing. That loses the later
// reversal for these coins, which overstates the client, but naming the wrong
// output would reverse a credit against a stranger's satoshis.
func (b *behavior) exitProceedsMsg(ctx context.Context, job *JobState) (
	*ledger.UTXOCreatedMsg, error) {

	if b.sweepTx == nil {
		return nil, fmt.Errorf("missing sweep transaction")
	}
	if b.cfg.OwnedWalletScripts.IsNone() {
		return nil, fmt.Errorf("owned wallet script registry is not " +
			"configured")
	}
	scripts := b.cfg.OwnedWalletScripts.UnsafeFromSome()

	var (
		found bool
		vout  uint32
		value int64
	)
	for i, txOut := range b.sweepTx.TxOut {
		if txOut == nil || txOut.Value <= 0 {
			continue
		}

		owned, err := scripts.IsOwnedWalletScript(ctx, txOut.PkScript)
		if err != nil {
			return nil, fmt.Errorf("check sweep output %d "+
				"ownership: %w", i, err)
		}
		if !owned {
			continue
		}

		if found {
			return nil, fmt.Errorf("sweep transaction has more "+
				"than one output paying our wallet (%d and %d)",
				vout, i)
		}

		found = true
		vout = uint32(i)
		value = txOut.Value
	}
	if !found {
		return nil, fmt.Errorf("sweep transaction has no output " +
			"paying a script this daemon minted")
	}

	// Zero is a sentinel for "not known", not block 0: the sweep's confirm
	// height is an Option and this path can run before it is filled in.
	// Readers deriving a ledger-era floor from audit heights must exclude
	// it -- see ListBoardingIntentsWithoutDepositLeg.
	height := uint32(0)
	confirmHeight := job.PlannerState.Sweep.ConfirmHeight
	if confirmHeight.IsSome() && confirmHeight.UnsafeFromSome() > 0 {
		height = uint32(confirmHeight.UnsafeFromSome())
	}

	return &ledger.UTXOCreatedMsg{
		OutpointHash:   [32]byte(b.sweepTx.TxHash()),
		OutpointIndex:  vout,
		AmountSat:      value,
		BlockHeight:    height,
		Classification: ledger.ClassificationExitProceeds,
	}, nil
}

// exitCostMsg derives the ledger event from the proof target output and the
// persisted final sweep transaction.
func (b *behavior) exitCostMsg(job *JobState, ownWallet bool) (
	*ledger.ExitCostMsg, error) {

	if b.proof == nil {
		return nil, fmt.Errorf("missing proof")
	}

	if b.sweepTx == nil {
		return nil, fmt.Errorf("missing sweep transaction")
	}

	targetOutput, err := b.proof.TargetOutput()
	if err != nil {
		return nil, err
	}
	if targetOutput == nil || targetOutput.Value <= 0 {
		return nil, fmt.Errorf("invalid target output value %d",
			targetOutputValue(targetOutput))
	}

	outputValue := int64(0)
	for _, txOut := range b.sweepTx.TxOut {
		if txOut == nil || txOut.Value <= 0 {
			continue
		}

		outputValue += txOut.Value
	}

	exitCost := targetOutput.Value - outputValue
	if exitCost <= 0 {
		return nil, fmt.Errorf("non-positive exit cost %d", exitCost)
	}

	height := uint32(0)
	sweepState := job.PlannerState.Sweep
	if sweepState.ConfirmHeight.IsSome() {
		confirmHeight := sweepState.ConfirmHeight.UnsafeFromSome()
		if confirmHeight > 0 {
			height = uint32(confirmHeight)
		}
	}

	target := b.proof.TargetOutpoint()

	return &ledger.ExitCostMsg{
		OutpointHash:         target.Hash,
		OutpointIndex:        target.Index,
		AmountSat:            targetOutput.Value,
		ExitCostSat:          exitCost,
		BlockHeight:          height,
		DestinationOwnWallet: ownWallet,
	}, nil
}

// targetOutputValue returns the output value while tolerating nil pointers for
// error reporting.
func targetOutputValue(targetOutput *wire.TxOut) int64 {
	if targetOutput == nil {
		return 0
	}

	return targetOutput.Value
}

// actorIDForTarget derives a deterministic actor ID for one target outpoint.
func actorIDForTarget(target wire.OutPoint) string {
	return "unroll-" + target.String()
}

// ActorIDForTarget derives the durable actor ID for one target outpoint.
func ActorIDForTarget(target wire.OutPoint) string {
	return actorIDForTarget(target)
}

// copyPlannerState deep-copies one planner state for durable use. Option
// fields and SweepState are value types, so a struct assignment already
// produces an independent copy; only the slices need explicit copies.
func copyPlannerState(state unrollplan.State) unrollplan.State {
	copyState := unrollplan.State{
		ConfirmedTxids: append(
			[]chainhash.Hash(nil), state.ConfirmedTxids...,
		),
		InFlightTxids: append(
			[]chainhash.Hash(nil), state.InFlightTxids...,
		),
		TargetConfirmHeight: state.TargetConfirmHeight,
		Sweep:               state.Sweep,
	}

	sortHashes(copyState.ConfirmedTxids)
	sortHashes(copyState.InFlightTxids)

	return copyState
}

// copyDeferredCheckpoints deep-copies and sorts deferred checkpoint state.
func copyDeferredCheckpoints(
	checkpoints []DeferredCheckpoint) []DeferredCheckpoint {

	copyCheckpoints := append([]DeferredCheckpoint(nil), checkpoints...)
	sortDeferredCheckpoints(copyCheckpoints)

	return copyCheckpoints
}

// copyTx deep-copies one transaction when present.
func copyTx(tx *wire.MsgTx) *wire.MsgTx {
	if tx == nil {
		return nil
	}

	return tx.Copy()
}

// removeDeferredCheckpoint removes one deferred checkpoint when present.
func removeDeferredCheckpoint(checkpoints []DeferredCheckpoint,
	txid chainhash.Hash) []DeferredCheckpoint {

	result := make([]DeferredCheckpoint, 0, len(checkpoints))
	for _, checkpoint := range checkpoints {
		if checkpoint.Txid == txid {
			continue
		}

		result = append(result, checkpoint)
	}

	return result
}

// findDeferredCheckpoint returns the deferred checkpoint for txid if present.
func findDeferredCheckpoint(checkpoints []DeferredCheckpoint,
	txid chainhash.Hash) (DeferredCheckpoint, bool) {

	for _, checkpoint := range checkpoints {
		if checkpoint.Txid == txid {
			return checkpoint, true
		}
	}

	return DeferredCheckpoint{}, false
}

// appendDeferredCheckpoint appends a deferred checkpoint when absent.
func appendDeferredCheckpoint(checkpoints []DeferredCheckpoint,
	checkpoint DeferredCheckpoint) []DeferredCheckpoint {

	if _, ok := findDeferredCheckpoint(checkpoints, checkpoint.Txid); ok {
		return copyDeferredCheckpoints(checkpoints)
	}

	checkpoints = append(
		append(
			[]DeferredCheckpoint(nil), checkpoints...,
		),
		checkpoint,
	)
	sortDeferredCheckpoints(checkpoints)

	return checkpoints
}

// removeHash removes one hash when present.
func removeHash(hashes []chainhash.Hash, hash chainhash.Hash) []chainhash.Hash {
	result := make([]chainhash.Hash, 0, len(hashes))
	for _, current := range hashes {
		if current == hash {
			continue
		}

		result = append(result, current)
	}

	return result
}

// containsHash reports whether one hash is present in the slice.
func containsHash(hashes []chainhash.Hash, hash chainhash.Hash) bool {
	for _, current := range hashes {
		if current == hash {
			return true
		}
	}

	return false
}

// sortHashes sorts hashes deterministically by string form.
func sortHashes(hashes []chainhash.Hash) {
	sort.Slice(hashes, func(i, j int) bool {
		return hashes[i].String() < hashes[j].String()
	})
}

// sortDeferredCheckpoints sorts deferred checkpoints deterministically.
func sortDeferredCheckpoints(checkpoints []DeferredCheckpoint) {
	sort.Slice(checkpoints, func(i, j int) bool {
		iDeadline := checkpoints[i].DeadlineHeight
		jDeadline := checkpoints[j].DeadlineHeight
		if iDeadline != jDeadline {
			return iDeadline < jDeadline
		}

		iTxid := checkpoints[i].Txid.String()
		jTxid := checkpoints[j].Txid.String()

		return iTxid < jTxid
	})
}

// copyHash returns a heap-independent pointer copy of one hash.
func copyHash(hash *chainhash.Hash) *chainhash.Hash {
	if hash == nil {
		return nil
	}

	hashCopy := *hash

	return &hashCopy
}

// appendUniqueSorted appends missing hashes and returns deterministic order.
func appendUniqueSorted(hashes []chainhash.Hash,
	newHashes ...chainhash.Hash) []chainhash.Hash {

	result := append([]chainhash.Hash(nil), hashes...)
	for _, hash := range newHashes {
		if containsHash(result, hash) {
			continue
		}

		result = append(result, hash)
	}

	sortHashes(result)

	return result
}
