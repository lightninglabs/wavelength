package unroll

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/ledger"
	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/lightninglabs/wavelength/txconfirm"
	"github.com/lightninglabs/wavelength/vtxo"
	fn "github.com/lightningnetwork/lnd/fn/v2"
)

const (
	// childAdmissionTimeout bounds the background best-height lookup before
	// a newly admitted child starts. It never parks the registry turn.
	childAdmissionTimeout = 30 * time.Second

	// detailedStatusAskTimeout bounds the registry's synchronous Ask to a
	// live child for a detailed status probe. The registry is single-
	// goroutine, so an unbounded Ask against a wedged child would stall
	// every other outpoint; on timeout the probe degrades to the coarse
	// cached record.
	detailedStatusAskTimeout = 3 * time.Second

	// initialPersistRetryDelay is the first delay used when retrying
	// control-plane persistence for a live unroll child.
	initialPersistRetryDelay = 250 * time.Millisecond

	// maxPersistRetryDelay caps the exponential backoff for control-plane
	// persistence retries.
	maxPersistRetryDelay = 5 * time.Second

	// terminalChildDrainTimeout bounds the cleanup probe used before
	// stopping a terminal child actor.
	terminalChildDrainTimeout = 30 * time.Second

	// selfTellRetry is how long the registry waits before re-offering a
	// message to its own mailbox that had no room for it. It is short
	// because the mailbox only stays full for as long as the registry is
	// behind on its own queue.
	selfTellRetry = 50 * time.Millisecond
)

// RegistryRecord stores the coarse control-plane view of one unroll target.
type RegistryRecord struct {
	// TargetOutpoint identifies the target VTXO.
	TargetOutpoint wire.OutPoint

	// ActorID identifies the durable per-target actor.
	ActorID string

	// Trigger records why the target was started.
	Trigger StartTrigger

	// ExitPolicyKind identifies the final spend policy for this target.
	ExitPolicyKind ExitPolicyKind

	// ExitPolicyRef is the policy-specific durable reference.
	ExitPolicyRef string

	// Phase is the last known coarse lifecycle phase.
	Phase Phase

	// FailReason stores the terminal failure when present.
	FailReason string

	// SweepTxid stores the terminal sweep txid when known.
	SweepTxid *chainhash.Hash

	// RecoverableFailure is set on a terminal failure that left no
	// on-chain footprint, so the target VTXO is safe to roll back to
	// live. It is persisted (as a distinct DB status) so boot-time
	// reconciliation can recover a VTXO whose recovery notification was
	// lost before the manager applied it (wavelength#602).
	RecoverableFailure bool

	// ConflictedFailure is set on a terminal failure caused by a confirmed
	// spend conflicting with the recovery tree (the operator swept a source
	// batch commitment output the exit depends on). It is persisted as a
	// distinct DB status so boot-time reconciliation routes standard-policy
	// VTXOs to expired reclaim, rather than leaving them in exit forever or
	// making their old lineage spendable again (wavelength#1050).
	ConflictedFailure bool
}

// IsTerminal reports whether the record reached a terminal phase.
func (r RegistryRecord) IsTerminal() bool {
	return r.Phase == PhaseCompleted || r.Phase == PhaseFailed
}

// RegistryStore is the control-plane persistence surface used by the unroll
// registry.
type RegistryStore interface {
	// UpsertRecord stores the latest control-plane view for one target.
	UpsertRecord(ctx context.Context, record RegistryRecord) error

	// GetRecord returns one target record when present.
	GetRecord(ctx context.Context,
		target wire.OutPoint) (*RegistryRecord, error)

	// ListNonTerminalRecords returns all targets that still need restore.
	ListNonTerminalRecords(ctx context.Context) ([]RegistryRecord, error)

	// MarkTerminal updates only the terminal outcome fields of an existing
	// target. The record carries both failure classifications so boot-time
	// reconciliation can distinguish live recovery from expired reclaim.
	MarkTerminal(ctx context.Context, record RegistryRecord) error
}

// ArmedExitPolicyLookup resolves the exit policy identity of an armed
// recovery obligation for one target outpoint. The boolean reports whether an
// obligation exists for the target.
type ArmedExitPolicyLookup func(ctx context.Context, target wire.OutPoint) (
	ExitPolicyKind, string, bool, error)

// RegistryConfig configures the thin unroll registry actor.
type RegistryConfig struct {
	// Store persists coarse registry records for restore.
	Store RegistryStore

	// DeliveryStore provides durable mailbox and checkpoint persistence for
	// child actors.
	DeliveryStore actor.DeliveryStore

	// ProofAssembler resolves immutable proofs for child actors.
	ProofAssembler ProofAssembler

	// VTXOStore loads target descriptors for child actors.
	VTXOStore vtxo.VTXOStore

	// TxConfirmRef is the shared tx-confirmation actor.
	TxConfirmRef actor.ActorRef[txconfirm.Msg, txconfirm.Resp]

	// ChainSource provides best-height and fee-estimate queries.
	ChainSource actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	]

	// Wallet provides sweep destination derivation and signing.
	Wallet SweepWallet

	// LedgerSink receives confirmed exit-cost events from child unroll
	// actors.
	LedgerSink fn.Option[ledger.Sink]

	// OwnedWalletScripts answers whether a sweep output pays a script this
	// daemon's backing wallet minted. It is what lets a completed exit
	// name its own proceeds output instead of assuming an index. When
	// None, no proceeds row is recorded and a later board of those coins
	// credits them a second time.
	OwnedWalletScripts fn.Option[OwnedWalletScriptChecker]

	// Log is an optional logger.
	Log fn.Option[btclog.Logger]

	// MaxSweepFeeRateSatPerVByte clamps pathological fee estimates.
	MaxSweepFeeRateSatPerVByte int64

	// SweepFeeRateFallbackSatPerVByte is forwarded to child actors as an
	// explicit estimator-error fallback. Zero lets each child's exit policy
	// choose whether to defer or use its own emergency rate.
	SweepFeeRateFallbackSatPerVByte int64

	// ExitSpendPolicyResolver reconstructs the exit policy for each
	// spawned child from the durable (ExitPolicyKind, ExitPolicyRef)
	// identity persisted on the unroll job. If nil, every child uses
	// the built-in standard VTXO timeout resolver and any non-standard
	// kind will fail closed at sweep time. Forwarded verbatim into each
	// spawned VTXOUnrollActor's Config so policy-specific unroll jobs
	// (e.g. vHTLC recovery) reach their custom resolver after restart.
	ExitSpendPolicyResolver ExitSpendPolicyResolver

	// AssetClaimer claims each asset VTXO in place of its final sweep.
	// Forwarded verbatim into each spawned child's Config.
	AssetClaimer AssetClaimer

	// ArmedExitPolicy resolves the exit policy identity of an armed
	// recovery obligation for one target outpoint. It is consulted on
	// every admission: a caller that names no policy (the manual Unroll
	// RPC, the fraud watcher, and critical expiry all submit none)
	// inherits the armed identity instead of binding the target to the
	// standard VTXO timeout policy, and a caller that names a different
	// identity is rejected with ErrExitPolicyMismatch. Nil disables the
	// lookup.
	ArmedExitPolicy ArmedExitPolicyLookup

	// FraudCheckpointSafetyMargin overrides the default backstop
	// margin (in blocks) the recipient subtracts from the relative
	// expiry when deciding to self-broadcast a fraud-triggered
	// checkpoint. Zero applies defaultFraudCheckpointSafetyMargin;
	// the effective margin is always clamped to csvDelay/2 when
	// csvDelay is too small to absorb the configured value. Plumbed
	// into every spawned VTXOUnrollActor and from there into the
	// FSM Environment.
	FraudCheckpointSafetyMargin int32

	// LegacyProofScanFloor is the earliest block where a supported
	// deployment on the configured public network could have created a
	// compatible commitment transaction. It is forwarded to every child
	// unroll actor. Zero preserves the block-1 fallback.
	LegacyProofScanFloor uint32

	// VTXOExitObserver, when set, receives an ExitOutcomeNotification each
	// time a child unroll job reaches a terminal phase: a clean failure
	// (no on-chain footprint) asks the VTXO manager to roll the VTXO back
	// to live, and a completed exit asks it to retire the VTXO to spent.
	// This is the feedback edge that keeps VTXO lifecycle gated on the
	// unroll job's terminal on-chain outcome rather than the user's intent
	// to exit (wavelength#602). When None, terminal outcomes are not
	// forwarded (used by tests that don't exercise the manager).
	VTXOExitObserver fn.Option[actor.TellOnlyRef[vtxo.ManagerMsg]]
}

// UnrollRegistryActor wraps the thin unroll registry actor.
type UnrollRegistryActor struct {
	ref      actor.ActorRef[RegistryMsg, RegistryResp]
	registry *actor.Actor[RegistryMsg, RegistryResp]
	behavior *registryBehavior
}

// Ref returns the public registry actor reference.
func (a *UnrollRegistryActor) Ref() actor.ActorRef[RegistryMsg, RegistryResp] {
	return a.ref
}

// RestoreNonTerminal resumes all non-terminal records from the control store.
//
// The actual restore runs inside the registry actor's goroutine via a
// restoreNonTerminalMsg, so all mutations of r.active and r.pending stay
// serialized with concurrent Receive turns (handleEnsure / handleGetStatus
// can already be running by the time the daemon boot path reaches this
// call, because NewUnrollRegistryActor has already Start()ed the actor).
func (a *UnrollRegistryActor) RestoreNonTerminal(ctx context.Context) error {
	if a == nil || a.ref == nil {
		return fmt.Errorf("registry actor not initialized")
	}

	resp, err := a.ref.Ask(
		ctx, &restoreNonTerminalMsg{},
	).Await(ctx).Unpack()
	if err != nil {
		return err
	}

	result, ok := resp.(*restoreNonTerminalResp)
	if !ok {
		return fmt.Errorf("unexpected restore response %T", resp)
	}

	if result.Err != "" {
		return fmt.Errorf("%s", result.Err)
	}

	return nil
}

// Stop stops the underlying registry actor.
func (a *UnrollRegistryActor) Stop() {
	if a == nil || a.registry == nil {
		return
	}

	a.registry.Stop()
	a.behavior.registryWorkers.Wait()
	a.behavior.workers.Wait()
}

// NewUnrollRegistryActor creates and starts the thin unroll registry actor.
func NewUnrollRegistryActor(cfg RegistryConfig) *UnrollRegistryActor {
	// This root belongs to the registry, not its constructor's caller.
	cleanupCtx, cleanupCancel := context.WithCancel(context.Background())
	behavior := &registryBehavior{
		cleanupCtx:           cleanupCtx,
		cleanupCancel:        cleanupCancel,
		cfg:                  cfg,
		log:                  cfg.Log.UnwrapOr(btclog.Disabled),
		cleanupDone:          cleanupCtx.Done(),
		active:               make(map[wire.OutPoint]*VTXOUnrollActor),
		pending:              make(map[wire.OutPoint]RegistryRecord),
		persisting:           make(map[wire.OutPoint]RegistryRecord),
		proofNodeFloorAlerts: newProofNodeFloorAlertDeduper(),
	}

	registry := actor.NewActor(actor.ActorConfig[RegistryMsg, RegistryResp]{
		ID:          "unroll-registry",
		Behavior:    behavior,
		MailboxSize: 64,
		Wg:          &behavior.registryWorkers,
	})
	behavior.selfRef = registry.TellRef()
	registry.Start()

	return &UnrollRegistryActor{
		ref:      registry.Ref(),
		registry: registry,
		behavior: behavior,
	}
}

// registryBehavior is the thin control-plane actor around per-target unroll
// actors.
type registryBehavior struct {
	// registryWorkers joins the sole producer before workers can reach
	// zero.
	registryWorkers sync.WaitGroup
	workers         sync.WaitGroup

	cfg     RegistryConfig
	log     btclog.Logger
	selfRef actor.TellOnlyRef[RegistryMsg]

	// cleanupCtx owns detached admission waits through registry shutdown.
	cleanupCtx    context.Context //nolint:containedctx // Registry-owned lifecycle.
	cleanupCancel context.CancelFunc
	cleanupDone   <-chan struct{}

	active     map[wire.OutPoint]*VTXOUnrollActor
	pending    map[wire.OutPoint]RegistryRecord
	persisting map[wire.OutPoint]RegistryRecord

	// feeFailureDrains prevents legacy readmission before the old durable
	// mailbox owner has acknowledged its terminal message and stopped.
	feeFailureDrains map[wire.OutPoint]<-chan struct{}

	proofNodeFloorAlerts *proofNodeFloorAlertDeduper

	// Admission workers share one outage report. Their lock never guards
	// the actor-owned pending and active maps.
	heightRetryMu       sync.Mutex
	heightRetryStarts   map[wire.OutPoint]time.Time
	heightRetryReported bool

	spawnFunc func(context.Context, wire.OutPoint) (*VTXOUnrollActor, error)
}

// persistActiveRecordMsg asks the registry to retry persisting one active
// child's control-plane view.
type persistActiveRecordMsg struct {
	actor.BaseMessage

	// Outpoint identifies the active child to persist.
	Outpoint wire.OutPoint

	// Attempt is the zero-based retry attempt number.
	Attempt int
}

// MessageType returns the stable message type identifier.
func (m *persistActiveRecordMsg) MessageType() string {
	return "persistActiveRecordMsg"
}

// registryMsgSealed seals persistActiveRecordMsg into the registry surface.
func (m *persistActiveRecordMsg) registryMsgSealed() {}

// persistRecordResultMsg reports the outcome of one asynchronous control-plane
// persistence attempt.
type persistRecordResultMsg struct {
	actor.BaseMessage

	// Outpoint identifies the target whose record was persisted.
	Outpoint wire.OutPoint

	// Attempt is the zero-based retry attempt number.
	Attempt int

	// Record is the exact snapshot that was written.
	Record RegistryRecord

	// Err is populated when the write failed.
	Err string
}

// MessageType returns the stable message type identifier.
func (m *persistRecordResultMsg) MessageType() string {
	return "persistRecordResultMsg"
}

// registryMsgSealed seals persistRecordResultMsg into the registry surface.
func (m *persistRecordResultMsg) registryMsgSealed() {}

// childAdmissionResultMsg reports the eventual result of admitted startup
// work without blocking the registry on backend IO.
type childAdmissionResultMsg struct {
	actor.BaseMessage

	// Outpoint identifies the target whose start completed late.
	Outpoint wire.OutPoint

	// ActorID identifies the child that produced the late result.
	ActorID string

	// Err is populated when the child start failed.
	Err string

	// Child fences a late result against a replacement with the same ID.
	Child *VTXOUnrollActor

	// Record is a best-effort snapshot after a successful start.
	Record *RegistryRecord
}

// MessageType returns the stable message type identifier.
func (m *childAdmissionResultMsg) MessageType() string {
	return "childAdmissionResultMsg"
}

// registryMsgSealed seals childAdmissionResultMsg into the registry surface.
func (m *childAdmissionResultMsg) registryMsgSealed() {}

// restoreNonTerminalMsg drives the boot-time restore of every non-terminal
// record through the registry actor's goroutine. Sending it via Ask keeps
// all mutations of r.active and r.pending serialized with concurrent
// Receive turns (handleEnsure / handleGetStatus can already be running by
// the time the daemon boot path issues this call).
type restoreNonTerminalMsg struct {
	actor.BaseMessage
}

// MessageType returns the stable message type identifier.
func (m *restoreNonTerminalMsg) MessageType() string {
	return "restoreNonTerminalMsg"
}

// registryMsgSealed seals restoreNonTerminalMsg into the registry surface.
func (m *restoreNonTerminalMsg) registryMsgSealed() {}

// restoreNonTerminalResp carries the outcome of a boot-time restore back
// to the caller of UnrollRegistryActor.RestoreNonTerminal.
type restoreNonTerminalResp struct {
	actor.BaseMessage

	// Err is populated when the restore returned an error.
	Err string
}

// MessageType returns the stable message type identifier.
func (m *restoreNonTerminalResp) MessageType() string {
	return "restoreNonTerminalResp"
}

// registryRespSealed seals restoreNonTerminalResp into the registry surface.
func (m *restoreNonTerminalResp) registryRespSealed() {}

// Receive processes one registry message.
func (r *registryBehavior) Receive(ctx context.Context,
	msg RegistryMsg) fn.Result[RegistryResp] {

	switch req := msg.(type) {
	case *EnsureUnrollRequest:
		return r.handleEnsure(ctx, req)

	case *GetStatusRequest:
		return r.handleGetStatus(ctx, req)

	case *UnrollTerminatedMsg:
		return r.handleTerminated(ctx, req)

	case *persistActiveRecordMsg:
		return r.handlePersistActiveRecord(ctx, req)

	case *persistRecordResultMsg:
		return r.handlePersistRecordResult(ctx, req)

	case *childAdmissionResultMsg:
		return r.handleChildAdmissionResult(ctx, req)

	case *restoreNonTerminalMsg:
		return r.handleRestoreNonTerminal(ctx)

	default:
		return fn.Err[RegistryResp](
			fmt.Errorf("unknown registry message: %T", msg),
		)
	}
}

// OnStop stops all active child actors when the registry shuts down.
func (r *registryBehavior) OnStop(context.Context) error {
	if r.cleanupCancel != nil {
		r.cleanupCancel()
	}
	for _, child := range r.active {
		child.Stop()
	}

	return nil
}

// handleEnsure is the admission gate for new unroll jobs. It runs a
// four-stage check to decide whether the caller is re-asking for an
// already-tracked target or requesting a brand-new unroll, spawns and
// starts the child when needed, and makes the control-plane record durable
// before returning success.
//
// Deduplication trail, in order of cost:
//
//  1. r.active (in-memory): a live child is running right now. Return
//     its ActorID with Created=false.
//
//  2. r.pending (in-memory): a child has terminated but its latest
//     snapshot has not yet flushed to the durable store. Returning the
//     pending ActorID here avoids clobbering a terminal sweep txid or
//     failure reason with a fresh restart record.
//
//  3. Store.GetRecord: the record exists on disk but the child was
//     never restored (e.g. the registry was just started and the caller
//     asked before RestoreNonTerminal completed). Same dedup semantics.
//
// Every dedup path compares the exit policy identity the new admission
// resolves against the identity already bound to the target, but only when
// the admission actually names one: a caller that submits a non-standard
// policy, or one whose policy-less request inherited an armed recovery
// obligation, is rejected with ErrExitPolicyMismatch when the pair differs.
// A caller that simply names nothing and inherits nothing keeps the
// historical dedup: the record already bound to the target drives it, and
// any identity difference is only logged at debug. The manual Unroll RPC,
// critical expiry, the fraud watcher, and the boot scan all submit policy-less
// requests, and dedup is what makes those paths idempotent.
//
// Only if all three miss do we spawn a fresh child and persist a pending
// record. The registry then owns best-height lookup and child startup outside
// its receive turn, refining the coarse record when that work completes.
//
// The pending store write is synchronous on purpose: returning Created=true
// is a promise that RestoreNonTerminal will see this target on the next
// boot. Persisting before the first child message also closes the window
// where a caller-context cancellation could stop the child before any
// durable control-plane row exists. If the sync write fails, we roll back
// the child and surface the error. Subsequent state refinement is best
// effort because the pending record is already enough to restore the job.
func (r *registryBehavior) handleEnsure(ctx context.Context,
	req *EnsureUnrollRequest) fn.Result[RegistryResp] {

	if err := validateExitPolicyIdentity(
		req.ExitPolicyKind, req.ExitPolicyRef,
	); err != nil {
		return fn.Err[RegistryResp](err)
	}

	resp, err := r.dedupActiveAdmission(ctx, req)
	if err != nil || resp != nil {
		return admissionResult(resp, err)
	}

	if err := r.feeReadmissionReady(req.Outpoint); err != nil {
		return fn.Err[RegistryResp](err)
	}

	resp, err = r.dedupPendingAdmission(ctx, req)
	if err != nil || resp != nil {
		return admissionResult(resp, err)
	}

	policy, resp, err := r.dedupDurableAdmission(ctx, req)
	if err != nil || resp != nil {
		return admissionResult(resp, err)
	}

	return r.admitFresh(ctx, req, policy)
}

// admissionResult packages a dedup outcome as a registry response.
func admissionResult(resp *EnsureUnrollResp,
	err error) fn.Result[RegistryResp] {

	if err != nil {
		return fn.Err[RegistryResp](err)
	}

	return fn.Ok[RegistryResp](resp)
}

// dedupActiveAdmission answers a request for a target that has a live child.
// A nil response without an error means no child is live and admission
// continues.
func (r *registryBehavior) dedupActiveAdmission(ctx context.Context,
	req *EnsureUnrollRequest) (*EnsureUnrollResp, error) {

	child, ok := r.active[req.Outpoint]
	if !ok {
		return nil, nil
	}

	existing, err := r.boundPolicyRecord(ctx, req.Outpoint)
	if err != nil {
		return nil, err
	}

	// With no record bound to the target there is no identity to agree
	// with, and the live child keeps driving it either way, so the reply
	// must not depend on the recovery bookkeeping being readable.
	if existing != nil {
		_, err = r.checkAdmissionPolicy(ctx, req, existing)
		if err != nil {
			return nil, err
		}
	}

	return &EnsureUnrollResp{
		ActorID: child.Ref().ID(),
		Created: false,
	}, nil
}

// dedupPendingAdmission answers a request for a target whose child terminated
// but whose latest snapshot has not flushed to the durable store, so a fresh
// start would clobber a terminal sweep txid or failure reason.
//
// A recoverable failure falls through to the spawn path instead: the prior
// exit failed cleanly with no on-chain footprint and the VTXO was rolled back
// to live (wavelength#602), so a fresh exit must be admittable rather than
// deduped against the dead attempt. The spawn path's UpsertRecord overwrites
// the stale row.
func (r *registryBehavior) dedupPendingAdmission(ctx context.Context,
	req *EnsureUnrollRequest) (*EnsureUnrollResp, error) {

	record, ok := r.pending[req.Outpoint]
	if !ok || record.RecoverableFailure {
		return nil, nil
	}

	_, err := r.checkAdmissionPolicy(ctx, req, &record)
	if err != nil {
		return nil, err
	}

	return &EnsureUnrollResp{
		ActorID: record.ActorID,
		Created: false,
	}, nil
}

// dedupDurableAdmission answers a request for a target that has a durable
// record but no live child. It also returns the exit policy identity the
// admission resolved, so the spawn path binds exactly what dedup compared.
// A nil response without an error means the caller may spawn a fresh child.
func (r *registryBehavior) dedupDurableAdmission(ctx context.Context,
	req *EnsureUnrollRequest) (admissionPolicy, *EnsureUnrollResp, error) {

	existing, err := r.cfg.Store.GetRecord(ctx, req.Outpoint)
	if err != nil {
		return admissionPolicy{}, nil, fmt.Errorf("lookup existing "+
			"record: %w", err)
	}

	policy, err := r.checkAdmissionPolicy(ctx, req, existing)
	if err != nil {
		return admissionPolicy{}, nil, err
	}
	if existing == nil {
		return policy, nil, nil
	}

	// The admission agrees with the record bound to the target, so a legacy
	// terminal fee rejection may now be revived in place. The ordering
	// matters: prepareFeeReadmission rewrites the durable row, which must
	// not happen for an admission that was about to be rejected above.
	if feeRejectedRecord(*existing) {
		err := r.prepareFeeReadmission(ctx, existing, req)
		if err != nil {
			return admissionPolicy{}, nil, err
		}
	}

	resp, err := r.dedupExistingRecord(ctx, req.Outpoint, *existing)
	if err != nil {
		return admissionPolicy{}, nil, err
	}

	return policy, resp, nil
}

// dedupExistingRecord answers an admission whose durable record is not backed
// by a live child, or returns nil when the record may be replaced by a fresh
// admission.
func (r *registryBehavior) dedupExistingRecord(ctx context.Context,
	target wire.OutPoint, existing RegistryRecord) (*EnsureUnrollResp,
	error) {

	// A non-terminal record means the actor was admitted in a previous boot
	// but never resumed (e.g. RestoreNonTerminal hit a transient
	// ChainSource error). Attempt an inline restore so a fresh Ensure from
	// the chain resolver or RPC layer can recover from a transient failure
	// on the previous boot. If restore fails again, surface the error so
	// the caller can retry; the durable record stays non-terminal and will
	// be retried on the next Ensure / next daemon restart.
	if !existing.IsTerminal() {
		return r.restoreExistingRecord(ctx, target, existing)
	}

	// Terminal record. A recoverable failure (clean, no on-chain
	// footprint) means the VTXO was rolled back to live, so a new exit is
	// allowed: a nil response lets admission fall through to the spawn
	// path, whose UpsertRecord overwrites the stale record. Any other
	// terminal record (Completed, or a footprint-bearing Failed) is a real
	// end state -- dedup against it and return the historical ActorID so
	// the recorded sweep txid / failure reason are never clobbered.
	if existing.RecoverableFailure {
		return nil, nil
	}

	return &EnsureUnrollResp{
		ActorID: existing.ActorID,
		Created: false,
	}, nil
}

// restoreExistingRecord brings a non-terminal record back under a live child
// and mirrors it into the in-memory maps.
func (r *registryBehavior) restoreExistingRecord(ctx context.Context,
	target wire.OutPoint, existing RegistryRecord) (*EnsureUnrollResp,
	error) {

	if err := r.validateRestorableRecords(
		[]RegistryRecord{existing},
	); err != nil {
		return nil, fmt.Errorf("validate existing record for "+
			"restore: %w", err)
	}

	height, err := r.queryBestHeight(ctx)
	if err != nil {
		return nil, fmt.Errorf("best height for restore: %w", err)
	}

	child, err := r.tryRestoreOne(ctx, existing, height)
	if err != nil {
		return nil, fmt.Errorf("restore existing record: %w", err)
	}

	r.active[target] = child

	// Mirror the historical record into r.pending so handleTerminated can
	// carry over Trigger / ActorID without an extra store lookup, and so
	// handleGetStatus answers from cache while the child runs.
	r.pending[target] = cloneRegistryRecord(existing)

	return &EnsureUnrollResp{
		ActorID: child.Ref().ID(),
		Created: false,
	}, nil
}

// admitFresh spawns the child for a target with no live record and makes the
// admission durable under the resolved exit policy identity.
func (r *registryBehavior) admitFresh(ctx context.Context,
	req *EnsureUnrollRequest,
	policy admissionPolicy) fn.Result[RegistryResp] {

	child, err := r.spawn(ctx, req.Outpoint)
	if err != nil {
		return fn.Err[RegistryResp](fmt.Errorf("spawn child: %w", err))
	}

	record := RegistryRecord{
		TargetOutpoint: req.Outpoint,
		ActorID:        child.Ref().ID(),
		Trigger:        req.Trigger,
		ExitPolicyKind: policy.Kind,
		ExitPolicyRef:  policy.Ref,
		Phase:          PhasePending,
	}

	err = r.cfg.Store.UpsertRecord(ctx, cloneRegistryRecord(record))
	if err != nil {
		child.Stop()

		return fn.Err[RegistryResp](
			fmt.Errorf("persist unroll record: %w", err),
		)
	}

	r.active[req.Outpoint] = child
	r.pending[req.Outpoint] = cloneRegistryRecord(record)

	// The pending row is the admission boundary. Backend work belongs to
	// the child, so neither height lookup nor its reply can hold status
	// queries and terminal notifications behind an unrelated exit.
	//nolint:contextcheck // Registry-owned startup.
	r.startAdmittedChild(req, child)

	return fn.Ok[RegistryResp](&EnsureUnrollResp{
		ActorID: child.Ref().ID(),
		Created: true,
	})
}

// startAdmittedChild starts durable admitted work outside the registry turn.
// Its owner is the registry lifetime, not the RPC that requested the exit.
func (r *registryBehavior) startAdmittedChild(req *EnsureUnrollRequest,
	child *VTXOUnrollActor) {

	ownerCtx := r.cleanupCtx
	target := req.Outpoint
	startReq := &StartUnrollRequest{
		Trigger:        req.Trigger,
		ExitPolicyKind: r.pending[target].ExitPolicyKind,
		ExitPolicyRef:  r.pending[target].ExitPolicyRef,
	}
	r.workers.Add(1)
	go func() {
		defer r.workers.Done()
		height, err := r.queryAdmissionHeight(ownerCtx, target)
		if err != nil {
			return
		}
		startReq.Height = height
		future := child.Ref().Ask(ownerCtx, startReq)
		r.watchChildAdmissionResult(ownerCtx, target, child, future)
	}()
}

// queryAdmissionHeight retains accepted work across transient backend errors.
// Each lookup is bounded; retries use the registry's capped backoff and end
// when shutdown cancels the admission owner.
func (r *registryBehavior) queryAdmissionHeight(ctx context.Context,
	target wire.OutPoint) (int32, error) {

	started := time.Now()
	for attempt := 0; ; attempt++ {
		lookupCtx, cancel := context.WithTimeout(
			ctx, childAdmissionTimeout,
		)
		height, err := r.queryBestHeight(lookupCtx)
		cancel()
		if err == nil {
			return height, nil
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		// Track only workers that actually retry. A successful first
		// lookup must not clear another exit's outage.
		if attempt == 0 {
			defer r.finishHeightRetry(ctx, target)
		}

		delay := persistRetryDelay(attempt)
		r.log.DebugS(ctx, "Retrying unroll admission height lookup",
			slog.String("outpoint", target.String()),
			slog.String("actor_id", actorIDForTarget(target)),
			slog.Int("attempt", attempt+1),
			slog.Duration("retry_delay", delay),
			slog.String("err", err.Error()),
		)
		r.recordHeightRetry(ctx, target, started, delay, err)

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()

			return 0, ctx.Err()

		case <-timer.C:
		}
	}
}

// recordHeightRetry reports the first worker to reach the backoff cap.
// Count only exits waiting for height, excluding other pending startup work.
func (r *registryBehavior) recordHeightRetry(ctx context.Context,
	target wire.OutPoint, started time.Time, delay time.Duration,
	err error) {

	r.heightRetryMu.Lock()
	defer r.heightRetryMu.Unlock()

	if r.heightRetryStarts == nil {
		r.heightRetryStarts = make(map[wire.OutPoint]time.Time)
	}
	r.heightRetryStarts[target] = started
	if delay < maxPersistRetryDelay || r.heightRetryReported {
		return
	}

	// Scan once per outage so an earlier, recovered exit cannot inflate
	// the oldest wait.
	oldest := started
	for _, start := range r.heightRetryStarts {
		if start.Before(oldest) {
			oldest = start
		}
	}
	r.heightRetryReported = true
	r.log.InfoS(ctx, "Unroll exits waiting for chain height",
		slog.Int("pending_count", len(r.heightRetryStarts)),
		slog.Duration("oldest_wait", time.Since(oldest)),
		slog.String("err", err.Error()),
	)
}

// finishHeightRetry rearms the report once all retries drain. Shutdown also
// drains the workers, but says nothing about backend recovery.
func (r *registryBehavior) finishHeightRetry(ctx context.Context,
	target wire.OutPoint) {

	r.heightRetryMu.Lock()
	defer r.heightRetryMu.Unlock()

	delete(r.heightRetryStarts, target)
	if len(r.heightRetryStarts) != 0 || !r.heightRetryReported {
		return
	}

	r.heightRetryReported = false
	if ctx.Err() == nil {
		r.log.InfoS(ctx, "Unroll admission height lookups recovered")
	}
}

// isCancellationRace identifies a startup result that cannot prove absence
// of side effects. A durable handler can time out after staging or publishing
// work; keep its pending job for reconciliation instead of reliving the VTXO.
func isCancellationRace(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

// watchChildAdmissionResult observes startup without blocking the registry.
// The child or registry lifetime ends this wait; caller cancellation cannot
// discard an admitted start or its eventual deterministic failure.
func (r *registryBehavior) watchChildAdmissionResult(ctx context.Context,
	target wire.OutPoint, child *VTXOUnrollActor,
	future actor.Future[Resp]) {

	actorID := child.Ref().ID()
	_, err := future.Await(ctx).Unpack()
	// Shutdown cancels the registry context first. While it is live,
	// an already stopped child rejects Ask before durable enqueue.
	if ctx.Err() != nil || isCancellationRace(err) {
		return
	}
	result := &childAdmissionResultMsg{
		Outpoint: target, ActorID: actorID, Child: child,
	}
	if err != nil {
		result.Err = err.Error()
	} else {
		// A coarse pending record already survives restart. A
		// busy child may defer this optional refinement without
		// paging.
		stateCtx, cancel := context.WithTimeout(
			ctx, detailedStatusAskTimeout,
		)
		state, stateErr := r.childState(stateCtx, child)
		cancel()
		if stateErr == nil {
			record := recordFromChildState(
				target, actorID, state,
			)
			result.Record = &record
		}
	}
	if ctx.Err() == nil {
		//nolint:contextcheck // Registry-owned handoff.
		r.tellSelf(result)
	}
}

// handleChildAdmissionResult serializes startup results with terminal
// notifications and records deterministic failures under their owning child.
func (r *registryBehavior) handleChildAdmissionResult(ctx context.Context,
	req *childAdmissionResultMsg) fn.Result[RegistryResp] {

	child, ok := r.active[req.Outpoint]
	if !ok || child != req.Child || child.Ref().ID() != req.ActorID {
		return fn.Ok[RegistryResp](&RegistryAckResp{})
	}

	if req.Err != "" {
		r.failAdmittedChild(
			ctx, req.Outpoint, child, fmt.Errorf("start child: %s",
				req.Err),
		)
	} else if req.Record != nil {
		// Terminal notifications may win the race with this refinement.
		// Never overwrite their stronger outcome with a stale snapshot.
		if pending := r.pending[req.Outpoint]; !pending.IsTerminal() {
			r.pending[req.Outpoint] = cloneRegistryRecord(
				*req.Record,
			)
			//nolint:contextcheck // Registry-owned persistence.
			r.requestPersist(req.Outpoint, 0)
		}
	}

	return fn.Ok[RegistryResp](&RegistryAckResp{})
}

// failAdmittedChild records a terminal failure for a child that already has
// a durable pending row. This keeps GetUnrollStatus from falling back to
// "not found" after VTXO ownership has moved to unilateral exit.
//
// These failures (start / proof-assembly / restore errors) all occur before
// the child broadcasts anything, so the VTXO has no on-chain footprint and is
// recoverable to live. The record is persisted as a recoverable failure and
// the VTXO manager is notified so the VTXO is rolled back rather than
// stranded in unilateral exit (wavelength#602).
func (r *registryBehavior) failAdmittedChild(ctx context.Context,
	target wire.OutPoint, child *VTXOUnrollActor, err error) {

	child.Stop()
	delete(r.active, target)

	record := RegistryRecord{
		TargetOutpoint:     target,
		ActorID:            child.Ref().ID(),
		Phase:              PhaseFailed,
		FailReason:         err.Error(),
		RecoverableFailure: true,
	}
	if pending, ok := r.pending[target]; ok {
		record = cloneRegistryRecord(pending)
		record.Phase = PhaseFailed
		record.FailReason = err.Error()
		record.RecoverableFailure = true
	}

	r.pending[target] = cloneRegistryRecord(record)

	// Roll the VTXO back to live. The terminal record below is the durable
	// backstop if this best-effort notification is lost. A recovery-only
	// target is held in exit instead (see notifyVTXOExit / the manager),
	// so its policy rides along.
	r.notifyVTXOExit(context.WithoutCancel(ctx), &UnrollTerminatedMsg{
		Outpoint:            target,
		ActorID:             record.ActorID,
		Phase:               PhaseFailed,
		FailReason:          err.Error(),
		HadOnChainFootprint: false,
	}, record.ExitPolicyKind)

	markErr := r.cfg.Store.MarkTerminal(
		context.WithoutCancel(ctx), record,
	)
	if markErr != nil {
		r.log.WarnS(ctx, "Failed to mark admitted unroll child "+
			"terminal", markErr,
			slog.String("outpoint", target.String()),
			slog.String("actor_id", child.Ref().ID()),
		)
		// Registry persistence retries are actor-owned follow-up work.
		//nolint:contextcheck
		r.requestPersist(target, 0)
	}
}

// handleGetStatus answers a status probe from the registry's cached
// control-plane view instead of asking the child actor.
//
// The child state request is read-only, but on a durable child actor it still
// becomes a durable mailbox message. Polling clients can therefore leave stale
// GetStateRequest rows behind after their RPC context expires, and those rows
// can starve progress notifications during block-mining-heavy tests. The
// registry's pending/store record is intentionally coarse, but it is enough for
// external status: admission records Pending, which may also mean started
// work whose optional refinement was busy. Successful refinement records the
// child phase; terminal notifications update Completed/Failed. Active children
// are identified by ActorID. Detailed probes can still query current progress.
//
// Read order:
//
//  1. r.active + r.pending/store: report the cached phase with Active=true.
//
//  2. r.pending: child has terminated but async persist has not flushed.
//     Report the cached terminal phase.
//
//  3. Store.GetRecord: neither of the above applies, so report whatever the
//     store says.
//
// Found=false is returned only when all three layers say nothing is
// known about the outpoint, letting callers distinguish "never
// requested" from "requested and in progress/terminal".
func (r *registryBehavior) handleGetStatus(ctx context.Context,
	req *GetStatusRequest) fn.Result[RegistryResp] {

	if child, ok := r.active[req.Outpoint]; ok {
		// A detailed probe enriches the coarse record with the live
		// child's planner-derived progress. The child Ask is
		// best-effort: on failure we fall through to the coarse record
		// so status never hard-fails on the detail path.
		detail := r.detailedChildState(ctx, req, child)

		if record, ok := r.pending[req.Outpoint]; ok {
			cached := cloneRegistryRecord(record)
			if cached.ActorID == "" {
				cached.ActorID = child.Ref().ID()
			}

			resp := statusFromRegistryRecord(cached, true)
			resp.State = detail

			return fn.Ok[RegistryResp](resp)
		}

		record, err := r.cfg.Store.GetRecord(ctx, req.Outpoint)
		if err != nil {
			return fn.Err[RegistryResp](
				fmt.Errorf("get record: %w", err),
			)
		}

		if record != nil {
			cached := cloneRegistryRecord(*record)
			if cached.ActorID == "" {
				cached.ActorID = child.Ref().ID()
			}

			resp := statusFromRegistryRecord(cached, true)
			resp.State = detail

			return fn.Ok[RegistryResp](resp)
		}

		return fn.Ok[RegistryResp](&GetStatusResp{
			Found:   true,
			Active:  true,
			ActorID: child.Ref().ID(),
			Phase:   PhasePending,
			State:   detail,
		})
	}

	if record, ok := r.pending[req.Outpoint]; ok {
		cached := cloneRegistryRecord(record)

		return fn.Ok[RegistryResp](
			statusFromRegistryRecord(cached, false),
		)
	}

	record, err := r.cfg.Store.GetRecord(ctx, req.Outpoint)
	if err != nil {
		return fn.Err[RegistryResp](fmt.Errorf("get record: %w", err))
	}

	if record == nil {
		return fn.Ok[RegistryResp](&GetStatusResp{})
	}

	return fn.Ok[RegistryResp](
		statusFromRegistryRecord(*record, false),
	)
}

// handleTerminated moves the child out of the active map and schedules
// the terminal snapshot for persistence.
//
// The terminal snapshot is assembled from two sources:
//
//  1. The inbound notification itself (Phase, FailReason, SweepTxid).
//
//  2. The cached r.pending record (if any) — same fields overwritten
//     from the notification, but Trigger and ActorID survive so we do
//     not drop the known history.
//
// After the snapshot is built, the child is removed from active and
// stopped only after a queued state probe has drained through it. That
// keeps the registry from synchronously cancelling the child while the
// child is still acking the terminal durable message that notified us.
// The snapshot is then enqueued for async persistence via requestPersist.
// Terminal writes intentionally stay on the async retry path — unlike
// admission, a failed terminal write does not orphan the job (the
// in-memory pending record keeps answering GetStatus), so there is no
// reason to block the registry goroutine on a flaky store.
func (r *registryBehavior) handleTerminated(ctx context.Context,
	req *UnrollTerminatedMsg) fn.Result[RegistryResp] {

	// A terminal failure with no on-chain footprint is recoverable: the
	// VTXO never left off-chain custody, so it can be rolled back to live.
	// A source-batch conflict instead requires expired reclaim: the old
	// lineage cannot be spent, even if none of our exit transactions
	// confirmed. Conflict therefore takes precedence over live recovery.
	conflicted := req.Phase == PhaseFailed && req.Conflicted
	recoverable := req.Phase == PhaseFailed && !req.HadOnChainFootprint &&
		!conflicted

	record := RegistryRecord{
		TargetOutpoint:     req.Outpoint,
		ActorID:            req.ActorID,
		Phase:              req.Phase,
		FailReason:         req.FailReason,
		SweepTxid:          copyHash(req.SweepTxid),
		RecoverableFailure: recoverable,
		ConflictedFailure:  conflicted,
	}

	if cached, ok := r.pending[req.Outpoint]; ok {
		record = cloneRegistryRecord(cached)
		record.Phase = req.Phase
		record.FailReason = req.FailReason
		record.SweepTxid = copyHash(req.SweepTxid)
		record.RecoverableFailure = recoverable
		record.ConflictedFailure = conflicted
		if record.ActorID == "" {
			record.ActorID = req.ActorID
		}
	}

	if child, ok := r.active[req.Outpoint]; ok {
		if record.ActorID == "" {
			record.ActorID = child.Ref().ID()
		}

		// Terminal child drain uses its own bounded cleanup context.
		//nolint:contextcheck
		drained := stopChildAfterDrain(child, &r.workers)
		if feeRejectedRecord(record) {
			if r.feeFailureDrains == nil {
				r.feeFailureDrains = make(
					map[wire.OutPoint]<-chan struct{},
				)
			}
			r.feeFailureDrains[req.Outpoint] = drained
		}
		delete(r.active, req.Outpoint)
	}

	r.pending[req.Outpoint] = cloneRegistryRecord(record)
	// Registry persistence retries are actor-owned follow-up work.
	//nolint:contextcheck
	r.requestPersist(req.Outpoint, 0)

	// The child's terminal message carries its durable exit policy, which
	// outlives r.pending: a completed async persist can evict the cached
	// record before this terminal handoff. Prefer the message's kind so a
	// recovery-only target is still held in exit rather than relived as a
	// live coin (wavelength#602). We only feed it to the manager, not
	// the persisted record: the message has no policy ref, so stamping its
	// kind onto the record would drop the store's (kind, ref) identity.
	policyKind := req.ExitPolicyKind
	if policyKind == "" {
		policyKind = record.ExitPolicyKind
	}

	// Forward the terminal outcome to the VTXO manager so the VTXO's
	// lifecycle tracks the unroll job's terminal on-chain result rather
	// than the user's intent to exit (wavelength#602). The handoff must
	// survive caller-context cancellation, so detach the context. The exit
	// policy rides along so the manager can hold a recovery-only target in
	// exit rather than relive it as a live coin.
	r.notifyVTXOExit(context.WithoutCancel(ctx), req, policyKind)

	return fn.Ok[RegistryResp](&RegistryAckResp{})
}

// notifyVTXOExit forwards a child's terminal outcome to the VTXO manager.
//
//   - PhaseFailed with no on-chain footprint: the unroll never broadcast,
//     so the VTXO is still live from the operator's perspective. Ask the
//     manager to roll it back to live (ExitOutcomeRecoverable).
//   - PhaseFailed from a source-batch conflict: a confirmed spend consumed a
//     commitment output the exit depends on. Ask the manager to route a
//     standard-policy coin to expired reclaim (ExitOutcomeConflicted).
//   - PhaseCompleted: the exit was swept and confirmed on-chain, so ask the
//     manager to retire the VTXO to spent (ExitOutcomeConfirmed).
//   - PhaseFailed with an on-chain footprint but no conflict: the exit has
//     begun on-chain; leave the VTXO in unilateral-exit (no notification).
//
// Delivery is best-effort: a failed Tell is logged, not retried. This is the
// fast runtime path; the durable backstop is the VTXO manager's startup
// reconciliation, which re-derives the same outcome from the persisted unroll
// record. The VTXO manager is in-process and the durable unroll record remains
// terminal, so a dropped notification only delays re-convergence until the next
// restart's reconciliation rather than losing funds.
func (r *registryBehavior) notifyVTXOExit(ctx context.Context,
	req *UnrollTerminatedMsg, policyKind ExitPolicyKind) {

	if r.cfg.VTXOExitObserver.IsNone() {
		return
	}
	observer := r.cfg.VTXOExitObserver.UnsafeFromSome()

	var outcome vtxo.ExitOutcome
	switch {
	case req.Phase == PhaseCompleted:
		outcome = vtxo.ExitOutcomeConfirmed

	case req.Phase == PhaseFailed && req.Conflicted:
		// A confirmed conflicting spend defeated the exit (the operator
		// swept a source batch commitment output). Reclaim through a
		// refresh rather than reliving the old lineage
		// (wavelength#1050).
		outcome = vtxo.ExitOutcomeConflicted

	case req.Phase == PhaseFailed && !req.HadOnChainFootprint:
		outcome = vtxo.ExitOutcomeRecoverable

	default:
		return
	}

	// Carry the exit policy so the manager can tell a recovery-only target
	// (a non-standard policy such as a vHTLC refund) apart from a normal
	// coin and refuse to relive the former on a recoverable failure.
	err := observer.Tell(ctx, &vtxo.ExitOutcomeNotification{
		Outpoint:       req.Outpoint,
		Outcome:        outcome,
		Reason:         req.FailReason,
		ExitPolicyKind: actormsg.ExitPolicyKind(policyKind),
	})
	if err != nil {
		r.log.WarnS(ctx, "Failed to notify VTXO manager of exit "+
			"outcome", err,
			slog.String("outpoint", req.Outpoint.String()),
			slog.String("outcome", outcome.String()),
		)
	}
}

// stopChildAfterDrain stops a terminal child only after a queued status probe
// has had a chance to run behind the currently-processing terminal message.
func stopChildAfterDrain(child *VTXOUnrollActor,
	workers *sync.WaitGroup) <-chan struct{} {

	drained := make(chan struct{})
	if child == nil || child.Ref() == nil {
		close(drained)

		return drained
	}

	workers.Add(1)
	go func() {
		defer workers.Done()
		defer close(drained)
		defer child.Stop()

		ctx, cancel := context.WithTimeout(
			context.Background(), terminalChildDrainTimeout,
		)
		defer cancel()

		// The probe is intentionally best-effort. If the child is
		// already stopped or stuck, the timeout still guarantees
		// cleanup; when it succeeds, Stop runs after the terminal
		// durable message has committed and the probe itself has
		// been acked.
		_ = child.Ref().Ask(ctx, &GetStateRequest{}).Await(ctx)
	}()

	return drained
}

// handleRestoreNonTerminal is the daemon's boot entry point for the
// unroll subsystem, dispatched through the registry actor's Receive loop
// so it shares the same goroutine as handleEnsure / handleGetStatus.
//
// Running inside the actor turn is what makes the r.active / r.pending
// mutations below race-free: NewUnrollRegistryActor calls Start() before
// the boot path issues the first restore, so by the time we get here the
// actor may already have processed concurrent Ensure / GetStatus
// messages from the chain resolver or RPC layer.
//
// It reads every record from the durable store that is not already
// Completed or Failed, spawns a fresh VTXOUnrollActor per target, and
// resumes each child. Pending records use Start with their saved identity
// because admission may have completed before any child checkpoint existed.
//
// The per-target behavior then loads its checkpoint (proof, planner
// state, sweep tx, last height), reconstructs the FSM in the same state
// it left off, and re-arms txconfirm subscriptions for every in-flight
// node and for the sweep (see routeOutbox's Reissue* branches). Thanks
// to txconfirm's txid-keyed dedup, none of this produces on-chain
// duplicates — already-broadcast transactions are absorbed and
// already-confirmed ones return immediately with their status.
//
// When restore fails for an individual target (spawn fails, or the
// resume Ask fails), we leave the durable record non-terminal so that:
//
//   - the next daemon restart will retry the restore from a clean
//     slate when the transient cause is gone (e.g. a chain backend
//     outage that prevented SubscribeBlocks / RegisterSpend on the
//     previous boot), and
//
//   - a fresh EnsureUnrollRequest for the same outpoint within the
//     current boot will attempt an inline restore via handleEnsure
//     (which detects "non-terminal record, no active child" and calls
//     tryRestoreOne).
//
// Marking the record terminal on a transient restore failure would
// strand a recovery-critical job: ListNonTerminalRecords would skip it
// on every subsequent boot and handleEnsure would short-circuit on the
// terminal record. For a VTXO that is in unilateral_exit and near
// expiry, that translates into locked or lost funds — see issue #381.
func (r *registryBehavior) handleRestoreNonTerminal(
	ctx context.Context) fn.Result[RegistryResp] {

	records, err := r.cfg.Store.ListNonTerminalRecords(ctx)
	if err != nil {
		return fn.Ok[RegistryResp](&restoreNonTerminalResp{
			Err: fmt.
				Errorf("list non-terminal records: %w", err).
				Error(),
		})
	}

	if len(records) == 0 {
		return fn.Ok[RegistryResp](&restoreNonTerminalResp{})
	}

	// Fail-secure admission gate: refuse to boot when a persisted
	// non-terminal job names a policy kind no resolver covers. Without
	// this check the registry would silently spawn each affected child,
	// and the first sweep attempt would fail closed with `unknown exit
	// policy kind` — looping every block until an operator notices. The
	// supports check applies only when the configured resolver opts into
	// ResolverKindSupport; resolvers that do not implement the optional
	// interface keep the legacy behaviour for backwards compatibility.
	if err := r.validateRestorableRecords(records); err != nil {
		return fn.Ok[RegistryResp](&restoreNonTerminalResp{
			Err: err.Error(),
		})
	}

	height, err := r.queryBestHeight(ctx)
	if err != nil {
		return fn.Ok[RegistryResp](&restoreNonTerminalResp{
			Err: fmt.
				Errorf("best height for restore: %w", err).
				Error(),
		})
	}

	var restoreErrs []error
	for i := range records {
		record := records[i]
		if _, ok := r.active[record.TargetOutpoint]; ok {
			continue
		}

		child, err := r.tryRestoreOne(ctx, record, height)
		if err != nil {
			// Leave the record non-terminal so the next boot
			// or the next EnsureUnrollRequest can retry. Log
			// loudly: a persistent restore failure is a real
			// problem even though it is recoverable.
			r.log.WarnS(ctx, "Failed to restore unroll job; "+
				"record left non-terminal for retry", err,
				slog.String(
					"outpoint",
					record.TargetOutpoint.String(),
				),
				slog.String("actor_id", record.ActorID),
			)

			restoreErrs = append(
				restoreErrs,
				fmt.Errorf(
					"%s: %w",
					record.TargetOutpoint.String(), err,
				),
			)

			continue
		}

		r.active[record.TargetOutpoint] = child

		// Mirror the historical record into r.pending so
		// handleTerminated can carry over Trigger / ActorID
		// without an extra store lookup, and so handleGetStatus
		// answers from cache while the restored child runs.
		r.pending[record.TargetOutpoint] = cloneRegistryRecord(record)
	}

	if len(restoreErrs) > 0 {
		return fn.Ok[RegistryResp](&restoreNonTerminalResp{
			Err: fmt.Errorf("restore %d unroll job(s): %w",
				len(restoreErrs), errors.Join(restoreErrs...)).
				Error(),
		})
	}

	return fn.Ok[RegistryResp](&restoreNonTerminalResp{})
}

// tryRestoreOne spawns a fresh per-target actor for one non-terminal
// record. Pending admission may not have a child checkpoint yet, so it
// starts with the saved policy identity. Start resumes an existing checkpoint
// idempotently; later phases retain the explicit Resume path. On error the
// child is stopped and the durable record is left untouched so the
// caller can retry (either via a future EnsureUnrollRequest or on the
// next daemon restart).
func (r *registryBehavior) tryRestoreOne(ctx context.Context,
	record RegistryRecord, height int32) (*VTXOUnrollActor, error) {

	child, err := r.spawn(ctx, record.TargetOutpoint)
	if err != nil {
		return nil, fmt.Errorf("spawn failed on restore: %w", err)
	}

	var request Msg = &ResumeUnrollRequest{Height: height}
	if record.Phase == PhasePending {
		request = &StartUnrollRequest{
			Height:         height,
			Trigger:        record.Trigger,
			ExitPolicyKind: record.ExitPolicyKind,
			ExitPolicyRef:  record.ExitPolicyRef,
		}
	}
	_, err = child.Ref().Ask(ctx, request).Await(ctx).Unpack()
	if err != nil {
		child.Stop()

		return nil, fmt.Errorf("resume failed on restore: %w", err)
	}

	return child, nil
}

// handlePersistActiveRecord is half of the two-message pair that drives
// async writes to the control-plane store (the other half is
// handlePersistRecordResult).
//
// The flow exists so the registry goroutine never blocks on a slow
// store: requestPersist Tells the registry a
// persistActiveRecordMsg, which snapshots the latest r.pending view
// synchronously, hands the write off to a goroutine, and returns
// immediately. The goroutine Tells back a persistRecordResultMsg when
// it's done.
//
// Concurrency is controlled by r.persisting, which tracks the exact
// record currently being written for each outpoint. If a new snapshot
// arrives while a write is already in flight, we drop this message: the
// completion handler will see that r.pending has diverged from
// r.persisting and automatically re-enqueue a fresh attempt. This keeps
// the write path strictly serial per outpoint (never overlapping writes
// for the same target) without requiring a lock on the store.
func (r *registryBehavior) handlePersistActiveRecord(ctx context.Context,
	req *persistActiveRecordMsg) fn.Result[RegistryResp] {

	record, ok, err := r.recordForPersistence(ctx, req.Outpoint)
	if err != nil {
		r.log.WarnS(ctx, "Failed to snapshot unroll record for "+
			"persistence", err,
			slog.String("outpoint", req.Outpoint.String()),
			slog.Int("attempt", req.Attempt+1),
		)
		// Store retry timers are owned by the registry after this turn.
		//nolint:contextcheck
		r.schedulePersistRetry(req.Outpoint, req.Attempt+1)

		return fn.Ok[RegistryResp](&RegistryAckResp{})
	}

	if !ok {
		delete(r.persisting, req.Outpoint)

		return fn.Ok[RegistryResp](&RegistryAckResp{})
	}

	// If a persist is already in flight for this outpoint, drop this
	// snapshot; handlePersistRecordResult will re-enqueue from r.pending
	// on completion if the record has diverged in the meantime.
	if _, ok := r.persisting[req.Outpoint]; ok {
		return fn.Ok[RegistryResp](&RegistryAckResp{})
	}

	r.persisting[req.Outpoint] = cloneRegistryRecord(record)
	// Async store writes outlive the registry receive turn by design.
	//nolint:contextcheck
	r.persistRecordAsync(req.Outpoint, req.Attempt, record)

	return fn.Ok[RegistryResp](&RegistryAckResp{})
}

// handlePersistRecordResult reconciles an async store write with the
// current r.pending view. Four cases play out:
//
//   - Write succeeded AND r.pending matches what we wrote: the in-memory
//     cache is now redundant with the store, so drop it. Subsequent
//     GetStatus calls read from the store or from an active child.
//
//   - Write succeeded but r.pending has diverged (a new update came in
//     while the write was in flight): re-enqueue an immediate retry so
//     the newer view catches up.
//
//   - Write failed AND r.pending matches what we tried: schedule a
//     backoff retry (see persistRetryDelay) rather than hot-looping.
//
//   - Write failed but r.pending has already diverged: the newer view
//     is about to try anyway, so just re-enqueue immediately with
//     attempt=0 to reset the backoff.
func (r *registryBehavior) handlePersistRecordResult(ctx context.Context,
	req *persistRecordResultMsg) fn.Result[RegistryResp] {

	delete(r.persisting, req.Outpoint)

	if req.Err == "" {
		record, ok := r.pending[req.Outpoint]
		if ok && sameRegistryRecord(record, req.Record) {
			delete(r.pending, req.Outpoint)
		} else if ok {
			// Registry persistence retries are actor-owned work.
			//nolint:contextcheck
			r.requestPersist(req.Outpoint, 0)
		}

		return fn.Ok[RegistryResp](&RegistryAckResp{})
	}

	err := fmt.Errorf("%s", req.Err)
	r.log.WarnS(ctx, "Failed to persist unroll record",
		err,
		slog.String("outpoint", req.Outpoint.String()),
		slog.Int("attempt", req.Attempt+1),
		slog.String("phase", string(req.Record.Phase)),
	)

	record, ok := r.pending[req.Outpoint]
	if ok && sameRegistryRecord(record, req.Record) {
		// Store retry timers are owned by the registry after this turn.
		//nolint:contextcheck
		r.schedulePersistRetry(req.Outpoint, req.Attempt+1)
	} else if ok {
		// Registry persistence retries are actor-owned follow-up work.
		//nolint:contextcheck
		r.requestPersist(req.Outpoint, 0)
	}

	return fn.Ok[RegistryResp](&RegistryAckResp{})
}

// spawn creates one per-target unroll actor.
func (r *registryBehavior) spawn(ctx context.Context, target wire.OutPoint) (
	*VTXOUnrollActor, error) {

	if r.spawnFunc != nil {
		return r.spawnFunc(ctx, target)
	}

	//nolint:contextcheck // child actor owns its own durable lifecycle
	return NewVTXOUnrollActor(r.childConfig(target))
}

// ErrExitPolicyMismatch is returned when an admission names a different exit
// policy than the identity already bound to the target. Unroll records are
// deduplicated by outpoint, so silently accepting a second identity would
// leave the first one in force while the caller believes otherwise.
var ErrExitPolicyMismatch = errors.New("unroll exit policy mismatch")

// ExitPolicyMismatchError reports one admission whose exit policy identity
// disagrees with the identity already bound to the target, either by an
// existing unroll record or by an armed recovery obligation.
type ExitPolicyMismatchError struct {
	// Target is the outpoint being admitted.
	Target wire.OutPoint

	// BoundKind and BoundRef are the identity already bound to the
	// target.
	BoundKind ExitPolicyKind
	BoundRef  string

	// RequestedKind and RequestedRef are the identity on the admission.
	RequestedKind ExitPolicyKind
	RequestedRef  string
}

// Error implements the error interface.
func (e *ExitPolicyMismatchError) Error() string {
	return fmt.Sprintf("%v: target %s is already bound to exit policy "+
		"(kind=%q, ref=%q), requested (kind=%q, ref=%q)",
		ErrExitPolicyMismatch, e.Target, e.BoundKind, e.BoundRef,
		e.RequestedKind, e.RequestedRef)
}

// Unwrap makes errors.Is(err, ErrExitPolicyMismatch) match every mismatch.
func (e *ExitPolicyMismatchError) Unwrap() error {
	return ErrExitPolicyMismatch
}

// logAdmissionPolicyError records an admission-time exit policy rejection.
// The error itself is only loud when the caller uses Ask. The writers that
// reach the registry through a Tell-routed notification path -- the fraud
// watcher, critical expiry, the manual Unroll RPC's notification mapper, and
// the recovery coordinator's ensureUnroll -- drop it, so this warning is the
// only signal those paths produce.
func (r *registryBehavior) logAdmissionPolicyError(ctx context.Context,
	target wire.OutPoint, err error) {

	var mismatch *ExitPolicyMismatchError
	if !errors.As(err, &mismatch) {
		r.log.WarnS(ctx, "Unroll admission rejected: exit policy "+
			"binding could not be resolved", err,
			slog.String("outpoint", target.String()),
		)

		return
	}

	r.log.WarnS(ctx, "Unroll admission rejected: exit policy mismatch",
		err,
		slog.String("outpoint", mismatch.Target.String()),
		slog.String("bound_policy_kind", string(mismatch.BoundKind)),
		slog.String("bound_policy_ref", mismatch.BoundRef),
		slog.String(
			"requested_policy_kind", string(mismatch.RequestedKind),
		),
		slog.String("requested_policy_ref", mismatch.RequestedRef),
	)
}

// checkExitPolicyBinding rejects a duplicate admission that names a different
// exit policy identity than the one already bound to the target. A duplicate
// carrying the same identity stays idempotent.
func checkExitPolicyBinding(target wire.OutPoint, boundKind ExitPolicyKind,
	boundRef string, reqKind ExitPolicyKind, reqRef string) error {

	bound := exitPolicyKind(boundKind)
	requested := exitPolicyKind(reqKind)
	if bound == requested && boundRef == reqRef {
		return nil
	}

	return &ExitPolicyMismatchError{
		Target:        target,
		BoundKind:     bound,
		BoundRef:      boundRef,
		RequestedKind: requested,
		RequestedRef:  reqRef,
	}
}

// admissionPolicy is the exit policy identity one admission resolves to,
// together with how it arrived there.
type admissionPolicy struct {
	// Kind and Ref form the (ExitPolicyKind, ExitPolicyRef) pair the
	// admission binds to its target.
	Kind ExitPolicyKind
	Ref  string

	// Named reports whether the caller named a non-standard identity
	// itself instead of leaving the policy to the registry.
	Named bool

	// Inherited reports whether the identity came from an armed recovery
	// obligation for the target rather than from the request.
	Inherited bool
}

// binds reports whether the admission's identity is the pair already bound to
// a record.
func (p admissionPolicy) binds(record *RegistryRecord) bool {
	return exitPolicyKind(record.ExitPolicyKind) ==
		exitPolicyKind(p.Kind) &&
		record.ExitPolicyRef == p.Ref
}

// checkAdmissionPolicy resolves the exit policy identity the request binds to
// its target and enforces the binding already in force, if any.
//
// A request that names a policy, and a policy-less request that inherited an
// armed recovery obligation, must agree with the identity bound to the
// existing record: a disagreement is the conflict admission exists to catch,
// so it returns ErrExitPolicyMismatch. A request that names nothing and
// inherits nothing is a plain standard-policy caller (the manual Unroll RPC,
// critical expiry, the fraud watcher, the boot scan). Those callers are
// idempotent by contract, so a differing record is deduped as before and the
// bound record keeps driving the target; the difference is only worth a debug
// line. This is also what lets the inline restore of a non-terminal record
// run for such a caller rather than failing it outright.
func (r *registryBehavior) checkAdmissionPolicy(ctx context.Context,
	req *EnsureUnrollRequest, existing *RegistryRecord) (admissionPolicy,
	error) {

	policy, err := r.resolveAdmissionPolicy(ctx, req, existing)
	if err != nil {
		r.logAdmissionPolicyError(ctx, req.Outpoint, err)

		return admissionPolicy{}, err
	}

	// A recoverable terminal failure left no on-chain footprint and the
	// VTXO was rolled back to live, so its binding is dead and the target
	// may be admitted afresh.
	if existing == nil || existing.RecoverableFailure {
		return policy, nil
	}

	if !policy.Named && !policy.Inherited {
		r.logPolicyLessDedup(ctx, req.Outpoint, policy, existing)

		return policy, nil
	}

	err = checkExitPolicyBinding(
		req.Outpoint, existing.ExitPolicyKind, existing.ExitPolicyRef,
		policy.Kind, policy.Ref,
	)
	if err != nil {
		r.logAdmissionPolicyError(ctx, req.Outpoint, err)

		return admissionPolicy{}, err
	}

	return policy, nil
}

// logPolicyLessDedup records, at debug, that a policy-less admission was
// deduped against a record bound to a different identity. The caller asked for
// no binding of its own, so the record already on disk wins by design; the
// line exists so the divergence is still observable.
func (r *registryBehavior) logPolicyLessDedup(ctx context.Context,
	target wire.OutPoint, policy admissionPolicy,
	existing *RegistryRecord) {

	if policy.binds(existing) {
		return
	}

	r.log.DebugS(ctx, "Unroll admission keeps the exit policy already "+
		"bound to the target",
		slog.String("outpoint", target.String()),
		slog.String(
			"bound_policy_kind",
			string(
				exitPolicyKind(existing.ExitPolicyKind),
			),
		),
		slog.String("bound_policy_ref", existing.ExitPolicyRef),
	)
}

// resolveAdmissionPolicy resolves the durable exit policy identity an
// admission binds to its target.
//
// A caller that names no policy inherits the identity of an armed recovery
// obligation for the same target. The three policy-less writers -- the manual
// Unroll RPC, the fraud watcher, and critical expiry -- converge here, and a
// target held by a recovery obligation can only be spent through that
// obligation's leaf, so inheriting the armed identity is what keeps the
// admitted exit spendable. The lookup is fail-closed: a caller that names a
// different identity is rejected, and a store error aborts admission rather
// than falling back to the standard policy.
//
// An explicit request that already names the identity bound to the target is
// answered without the lookup: that duplicate leaves the binding unchanged
// either way, and a bookkeeping failure on the recovery side must not turn an
// idempotent repeat into an error. A recoverable failure has no live binding:
// its replacement is a fresh admission and must consult the armed obligation.
func (r *registryBehavior) resolveAdmissionPolicy(ctx context.Context,
	req *EnsureUnrollRequest, existing *RegistryRecord) (admissionPolicy,
	error) {

	policy := admissionPolicy{
		Kind: exitPolicyKind(req.ExitPolicyKind),
		Ref:  req.ExitPolicyRef,
		Named: exitPolicyKind(req.ExitPolicyKind) !=
			StandardVTXOTimeoutExitPolicyKind,
	}
	if policy.Named && existing != nil && !existing.RecoverableFailure &&
		policy.binds(existing) {
		return policy, nil
	}

	armed, err := r.armedExitPolicy(ctx, req)
	if err != nil {
		return admissionPolicy{}, err
	}
	if armed == nil {
		return policy, nil
	}

	return *armed, nil
}

// armedExitPolicy returns the identity of the armed recovery obligation that
// owns a policy-less target, or nil when the caller names the identity itself
// or no obligation is armed.
func (r *registryBehavior) armedExitPolicy(ctx context.Context,
	req *EnsureUnrollRequest) (*admissionPolicy, error) {

	if r.cfg.ArmedExitPolicy == nil {
		return nil, nil
	}

	armedKind, armedRef, armed, err := r.cfg.ArmedExitPolicy(
		ctx, req.Outpoint,
	)
	if err != nil {
		return nil, fmt.Errorf("resolve armed exit policy for %s: %w",
			req.Outpoint, err)
	}
	if !armed {
		return nil, nil
	}

	armedKind = exitPolicyKind(armedKind)
	if err := validateExitPolicyIdentity(armedKind, armedRef); err != nil {
		return nil, fmt.Errorf("armed exit policy for %s: %w",
			req.Outpoint, err)
	}

	named := exitPolicyKind(req.ExitPolicyKind)
	if named != StandardVTXOTimeoutExitPolicyKind {
		err := checkExitPolicyBinding(
			req.Outpoint, armedKind, armedRef, named,
			req.ExitPolicyRef,
		)
		if err != nil {
			return nil, err
		}

		return nil, nil
	}

	return &admissionPolicy{
		Kind:      armedKind,
		Ref:       armedRef,
		Inherited: true,
	}, nil
}

// boundPolicyRecord returns the control-plane record currently bound to an
// already-admitted target. The registry caches that record in r.pending until
// its durable write completes and evicts it afterwards, so an active target
// falls back to the store exactly like handleGetStatus does. A nil record
// means no identity is available to compare; admission always persists one
// before publishing the child in r.active.
func (r *registryBehavior) boundPolicyRecord(ctx context.Context,
	target wire.OutPoint) (*RegistryRecord, error) {

	if record, ok := r.pending[target]; ok {
		clone := cloneRegistryRecord(record)

		return &clone, nil
	}

	record, err := r.cfg.Store.GetRecord(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("lookup active record: %w", err)
	}

	return record, nil
}

// validateExitPolicyIdentity enforces the kind/ref pair invariant at the
// registry admission boundary so a confused caller (a recovery row pointing
// at a stale ref, or an in-tree caller forgetting to pass either half of the
// pair) is rejected before any durable record is written. Standard timeout
// jobs must have an empty ref; non-standard kinds must have a non-empty ref
// so the resolver has something to load.
func validateExitPolicyIdentity(kind ExitPolicyKind, ref string) error {
	normalised := exitPolicyKind(kind)
	if normalised == StandardVTXOTimeoutExitPolicyKind {
		if ref != "" {
			return fmt.Errorf("standard exit policy kind %q must "+
				"have an empty ref, got %q", normalised, ref)
		}

		return nil
	}

	if ref == "" {
		return fmt.Errorf("non-standard exit policy kind %q requires "+
			"a non-empty ref", normalised)
	}

	return nil
}

// validateRestorableRecords enforces all durable policy identity checks before
// respawning previously admitted records. Admission already validates new
// EnsureUnrollRequest messages, but records loaded from storage may be legacy,
// externally edited, or from a branch that persisted an unsupported custom
// kind.
func (r *registryBehavior) validateRestorableRecords(
	records []RegistryRecord) error {

	for i := range records {
		if err := validateExitPolicyIdentity(
			records[i].ExitPolicyKind, records[i].ExitPolicyRef,
		); err != nil {
			return fmt.Errorf("invalid persisted exit policy "+
				"identity for record %s: %w",
				records[i].TargetOutpoint, err)
		}
	}

	return r.validateResolverCoversRecords(records)
}

// validateResolverCoversRecords refuses to restore non-terminal records when
// the configured resolver cannot reconstruct one of the persisted policy
// kinds. Standard timeout jobs are always handled by the built-in fallback so
// they pass through this check regardless of the configured resolver.
func (r *registryBehavior) validateResolverCoversRecords(
	records []RegistryRecord) error {

	resolver := r.cfg.ExitSpendPolicyResolver
	if resolver == nil {
		resolver = standardExitSpendPolicyResolver{}
	}
	support, ok := resolver.(ResolverKindSupport)
	if !ok {
		return nil
	}

	seen := make(map[ExitPolicyKind]struct{}, len(records))
	for i := range records {
		kind := exitPolicyKind(records[i].ExitPolicyKind)
		if kind == StandardVTXOTimeoutExitPolicyKind {
			continue
		}
		if _, ok := seen[kind]; ok {
			continue
		}
		seen[kind] = struct{}{}

		if support.SupportsKind(kind) {
			continue
		}

		return fmt.Errorf("no resolver registered for persisted exit "+
			"policy kind %q (record %s)", kind,
			records[i].TargetOutpoint)
	}

	return nil
}

// childConfig builds the Config a freshly spawned VTXOUnrollActor will run
// with. Factored out of spawn() so callers can verify the resolver and other
// per-target wiring are forwarded from RegistryConfig without having to stand
// up a durable mailbox.
func (r *registryBehavior) childConfig(target wire.OutPoint) Config {
	return Config{
		workers:                    &r.workers,
		TargetOutpoint:             target,
		DeliveryStore:              r.cfg.DeliveryStore,
		ProofAssembler:             r.cfg.ProofAssembler,
		VTXOStore:                  r.cfg.VTXOStore,
		TxConfirmRef:               r.cfg.TxConfirmRef,
		ChainSource:                r.cfg.ChainSource,
		Wallet:                     r.cfg.Wallet,
		LedgerSink:                 r.cfg.LedgerSink,
		OwnedWalletScripts:         r.cfg.OwnedWalletScripts,
		Log:                        r.cfg.Log,
		MaxSweepFeeRateSatPerVByte: r.cfg.MaxSweepFeeRateSatPerVByte,
		SweepFeeRateFallbackSatPerVByte: r.cfg.
			SweepFeeRateFallbackSatPerVByte,
		ExitSpendPolicyResolver:     r.cfg.ExitSpendPolicyResolver,
		AssetClaimer:                r.cfg.AssetClaimer,
		FraudCheckpointSafetyMargin: r.cfg.FraudCheckpointSafetyMargin,
		LegacyProofScanFloor:        r.cfg.LegacyProofScanFloor,
		RegistryRef:                 r.selfRef,
		cleanupDone:                 r.cleanupDone,
		proofNodeFloorAlerts:        r.proofNodeFloorAlerts,
	}
}

// queryBestHeight queries the current best height from chainsource.
func (r *registryBehavior) queryBestHeight(ctx context.Context) (int32, error) {
	resp, err := r.cfg.ChainSource.Ask(
		ctx, &chainsource.BestHeightRequest{},
	).Await(ctx).Unpack()
	if err != nil {
		return 0, err
	}

	bestHeight, ok := resp.(*chainsource.BestHeightResponse)
	if !ok {
		return 0, fmt.Errorf("unexpected best height response %T", resp)
	}

	return bestHeight.Height, nil
}

// detailedChildState returns the live child's planner-derived state for a
// detailed status probe, or nil for a coarse probe or on any child-Ask
// failure. It is deliberately best-effort: the caller always has the coarse
// registry record to fall back on, and a status probe must never fail just
// because the child was momentarily busy. Only a detailed probe Asks the
// child, so the common polling path never writes a read-only mailbox row.
func (r *registryBehavior) detailedChildState(ctx context.Context,
	req *GetStatusRequest, child *VTXOUnrollActor) *GetStateResp {

	if !req.Detailed {
		return nil
	}

	// Bound the child Ask with a local timeout. The registry runs on a
	// single goroutine, and the caller's context is the (possibly
	// deadline-free) RPC context, so a child wedged in a redelivery-retry
	// loop would otherwise stall the whole registry -- admission,
	// persistence, and every other outpoint's status -- for as long as the
	// caller waits. On timeout we fall back to the coarse record.
	askCtx, cancel := context.WithTimeout(ctx, detailedStatusAskTimeout)
	defer cancel()

	state, err := r.childState(askCtx, child)
	if err != nil {
		r.log.DebugS(ctx, "detailed child state unavailable",
			slog.String("outpoint", req.Outpoint.String()),
			slog.String("err", err.Error()),
		)

		return nil
	}

	return state
}

// childState reads the detailed state from one active child actor.
func (r *registryBehavior) childState(ctx context.Context,
	child *VTXOUnrollActor) (*GetStateResp, error) {

	resp, err := child.Ref().Ask(
		ctx, &GetStateRequest{},
	).Await(ctx).Unpack()
	if err != nil {
		return nil, err
	}

	state, ok := resp.(*GetStateResp)
	if !ok {
		return nil, fmt.Errorf("unexpected child state response %T",
			resp)
	}

	return state, nil
}

// recordForPersistence snapshots the latest control-plane view for one target.
func (r *registryBehavior) recordForPersistence(ctx context.Context,
	target wire.OutPoint) (RegistryRecord, bool, error) {

	if record, ok := r.pending[target]; ok {
		return cloneRegistryRecord(record), true, nil
	}

	child, ok := r.active[target]
	if !ok {
		return RegistryRecord{}, false, nil
	}

	state, err := r.childState(ctx, child)
	if err != nil {
		return RegistryRecord{}, false, fmt.Errorf("read child "+
			"state: %w", err)
	}

	record := recordFromChildState(target, child.Ref().ID(), state)

	return record, true, nil
}

// persistRecordAsync writes one record on a background goroutine and reports
// the result back to the registry actor.
func (r *registryBehavior) persistRecordAsync(target wire.OutPoint, attempt int,
	record RegistryRecord) {

	r.workers.Add(1)
	go func() {
		defer r.workers.Done()
		cloned := cloneRegistryRecord(record)
		err := r.cfg.Store.UpsertRecord(
			context.Background(), cloned,
		)

		result := &persistRecordResultMsg{
			Outpoint: target,
			Attempt:  attempt,
			Record:   cloned,
		}
		if err != nil {
			result.Err = err.Error()
		}

		r.tellSelf(result)
	}()
}

// tellSelf hands a message to the registry's own mailbox without ever parking
// the caller.
//
// A blocking send here is a deadlock waiting to happen, because most callers
// are the registry's own receive goroutine: with the mailbox full, the send
// waits for room that only the sender itself could make. The rest are
// detached goroutines, where a blocking send instead parks one goroutine per
// event for as long as the registry stays behind.
//
// A mailbox with no room therefore re-arms the send on a short delay. This is
// all the registry's own follow-up work, so deferring beats dropping, and a
// stopped registry ends the chain since no delay repairs a closed mailbox.
func (r *registryBehavior) tellSelf(msg RegistryMsg) {
	err := r.selfRef.TryTell(context.Background(), msg)
	if err == nil {
		return
	}

	if errors.Is(err, actor.ErrActorTerminated) ||
		errors.Is(err, actor.ErrMailboxClosed) {
		return
	}

	// The retry runs off the registry goroutine, so it must not touch
	// registry state; re-offering the same message is the whole of it.
	time.AfterFunc(selfTellRetry, func() {
		r.tellSelf(msg)
	})
}

// requestPersist enqueues one immediate persistence attempt for the target.
func (r *registryBehavior) requestPersist(target wire.OutPoint, attempt int) {
	r.tellSelf(&persistActiveRecordMsg{
		Outpoint: target,
		Attempt:  attempt,
	})
}

// schedulePersistRetry enqueues one delayed retry for record persistence.
func (r *registryBehavior) schedulePersistRetry(target wire.OutPoint,
	attempt int) {

	delay := persistRetryDelay(attempt)

	time.AfterFunc(delay, func() {
		r.tellSelf(&persistActiveRecordMsg{
			Outpoint: target,
			Attempt:  attempt,
		})
	})
}

// persistRetryDelay computes exponential backoff for persistence
// retries, clamped at maxPersistRetryDelay. The first retry waits
// initialPersistRetryDelay (250ms) and each subsequent attempt doubles
// up to the cap (5s). This is deliberately conservative: terminal
// records are idempotent and not time-sensitive, so we favor low store
// pressure over fast convergence.
func persistRetryDelay(attempt int) time.Duration {
	delay := initialPersistRetryDelay
	for i := 0; i < attempt; i++ {
		if delay >= maxPersistRetryDelay/2 {
			return maxPersistRetryDelay
		}

		delay *= 2
	}

	return delay
}

// recordFromChildState converts one live child snapshot into a registry
// record.
func recordFromChildState(target wire.OutPoint, actorID string,
	state *GetStateResp) RegistryRecord {

	return RegistryRecord{
		TargetOutpoint: target,
		ActorID:        actorID,
		Trigger:        state.Trigger,
		ExitPolicyKind: exitPolicyKind(state.ExitPolicyKind),
		ExitPolicyRef:  state.ExitPolicyRef,
		Phase:          state.Phase,
		FailReason:     state.FailReason,
		SweepTxid:      copyHash(state.SweepTxid),
	}
}

// statusFromRegistryRecord converts one cached registry record into a status
// response.
func statusFromRegistryRecord(record RegistryRecord,
	active bool) *GetStatusResp {

	return &GetStatusResp{
		Found:          true,
		Active:         active,
		ActorID:        record.ActorID,
		Phase:          record.Phase,
		Trigger:        record.Trigger,
		ExitPolicyKind: record.ExitPolicyKind,
		ExitPolicyRef:  record.ExitPolicyRef,
		FailReason:     record.FailReason,
		SweepTxid:      copyHash(record.SweepTxid),
	}
}

// cloneRegistryRecord deep-copies one registry record.
func cloneRegistryRecord(record RegistryRecord) RegistryRecord {
	record.SweepTxid = copyHash(record.SweepTxid)

	return record
}

// sameRegistryRecord reports whether two registry records carry the same
// control-plane snapshot.
func sameRegistryRecord(a, b RegistryRecord) bool {
	if a.TargetOutpoint != b.TargetOutpoint ||
		a.ActorID != b.ActorID ||
		a.Trigger != b.Trigger ||
		a.ExitPolicyKind != b.ExitPolicyKind ||
		a.ExitPolicyRef != b.ExitPolicyRef ||
		a.Phase != b.Phase ||
		a.FailReason != b.FailReason ||
		a.RecoverableFailure != b.RecoverableFailure ||
		a.ConflictedFailure != b.ConflictedFailure {
		return false
	}

	switch {
	case a.SweepTxid == nil && b.SweepTxid == nil:
		return true

	case a.SweepTxid == nil || b.SweepTxid == nil:
		return false

	default:
		return *a.SweepTxid == *b.SweepTxid
	}
}
