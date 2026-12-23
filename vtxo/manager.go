package vtxo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/build"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/coinselect"
	"github.com/lightninglabs/wavelength/ledger"
	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/lightninglabs/wavelength/round"
	"github.com/lightninglabs/wavelength/timeout"
	fn "github.com/lightningnetwork/lnd/fn/v2"
)

// defaultForfeitVTXOActorAskTimeout bounds one stalled refresh/forfeit child
// actor turn without making healthy child work race an overly short deadline.
const defaultForfeitVTXOActorAskTimeout = 5 * time.Second

// maxAutoRefreshCohortSize keeps coordinated fanout well below the default
// actor mailbox capacity. Larger same-expiry sets are picked up by later
// threshold leaders instead of monopolizing the manager admission turn.
const maxAutoRefreshCohortSize = 32

// autoRefreshCohortMember is a sibling whose VTXO actor completed its local
// reservation and returned a round request to the active manager turn.
type autoRefreshCohortMember struct {
	outpoint wire.OutPoint
	ref      VTXOActorRef
	request  *round.RefreshVTXORequest

	// adopted is true when the sibling had already self-transitioned and
	// queued its own leader relay. On aggregate handoff failure that relay
	// is unsuppressed instead of releasing a reservation we did not create.
	adopted    bool
	generation uint64
}

type autoRefreshCandidate struct {
	descriptor *Descriptor
	pending    bool
}

// ExitOutcomeResolution is the persisted terminal result for an exiting VTXO,
// as resolved from the subsystem that owns unilateral-exit jobs.
type ExitOutcomeResolution struct {
	// Outcome classifies the terminal exit result to apply.
	Outcome ExitOutcome

	// Reason carries the terminal failure reason when Outcome is
	// ExitOutcomeRecoverable.
	Reason string

	// ExitPolicyKind is the exit-spend policy the unroll job ran under, so
	// boot reconciliation can tell a recovery-only target apart from a
	// normal coin and avoid reliving the former (see recoverExitedVTXO).
	ExitPolicyKind actormsg.ExitPolicyKind
}

// ExitOutcomeResolver resolves the terminal unilateral-exit outcome, if any,
// for a VTXO that is still persisted as VTXOStatusUnilateralExit.
type ExitOutcomeResolver func(
	context.Context, wire.OutPoint,
) (fn.Option[ExitOutcomeResolution], error)

// ForfeitRoundCheckpointLookup reports whether a forfeit round reached its
// durable InputSigSent checkpoint and was not later retired as dead. A false
// result is positive proof that no collected forfeit signatures were handed to
// the operator, or that the operator declared the round dead.
type ForfeitRoundCheckpointLookup func(context.Context, string) (bool, error)

// VTXOActorRef is the actor reference type for VTXO actors. Uses
// actormsg.VTXOActorMsg as the message type to enable both round and vtxo
// packages to use the same service key for registration and lookup.
type VTXOActorRef = actor.ActorRef[
	actormsg.VTXOActorMsg, actormsg.VTXOActorResp,
]

// ManagerConfig holds configuration for the VTXO Manager.
type ManagerConfig struct {
	Store       VTXOStore
	Wallet      VTXOWallet
	ChainSource actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	]
	ActorSystem  *actor.ActorSystem
	ChainParams  *chaincfg.Params
	ExpiryConfig *ExpiryConfig

	// RepairCreatedHeight restores expiry monitoring for legacy rows using
	// confirmed evidence. Passed through to each VTXO actor.
	RepairCreatedHeight CreatedHeightRepairer

	// Log is an optional logger for this manager instance. If None, the
	// manager falls back to extracting a logger from context via
	// LoggerFromContext, or uses btclog.Disabled if no logger is found.
	Log fn.Option[btclog.Logger]

	// RoundActor receives forfeit requests and signatures relayed from VTXO
	// actors through the manager. Uses actormsg.RoundReceivable to avoid
	// import cycles.
	RoundActor actor.TellOnlyRef[actormsg.RoundReceivable]

	// DeferAutomaticRefreshUntilRoundReady closes the startup window where
	// recovered VTXO actors can emit automatic refresh work before the
	// round actor has registered. ReconcileExpiryRequest opens the gate
	// once the server has started the round actor. Manual relays and every
	// relay after that handshake keep the ordinary routing-failure
	// behavior.
	DeferAutomaticRefreshUntilRoundReady bool

	// ChainResolver receives expiring notifications for unilateral exit.
	// Passed through to spawned VTXO actors.
	ChainResolver actor.TellOnlyRef[ExpiringNotification]

	// TimeoutActor is the non-blocking callback scheduler shared by child
	// actors for manager notifications. It must start before manager
	// recovery.
	TimeoutActor actor.TellOnlyRef[timeout.Msg]

	// ForfeitVTXOActorAskTimeout bounds manager-to-VTXO Ask calls on
	// forfeit admission paths. The manager actor is a shared admission
	// point, so a slow or blocked refresh/forfeit child actor must fail
	// that request instead of monopolizing the manager until the outer
	// RPC deadline. Zero uses the default timeout; negative disables the
	// timeout.
	ForfeitVTXOActorAskTimeout time.Duration

	// LedgerSink is an optional reference to the client-side
	// ledger accounting actor, propagated to each spawned VTXOActor.
	// Confirmed unilateral-exit costs are emitted by unroll once the
	// final sweep confirms.
	LedgerSink fn.Option[ledger.Sink]

	// RefreshFeeQuoter is propagated to each spawned VTXOActor so
	// auto-refresh emissions stamp an advisory hint on the relayed
	// RefreshVTXORequest.OperatorFee field for observability. Under
	// the seal-time fee handshake (#270) the server is the
	// authoritative fee source at seal time; this value is not
	// subtracted from the new VTXO amount or otherwise persisted
	// into the intent. When nil, spawned actors emit with
	// OperatorFee=0, which is harmless because the server still
	// fills in the residual via the JoinRoundQuote.
	RefreshFeeQuoter RefreshFeeQuoter

	// CriticalExitAssessor is propagated to each spawned VTXOActor. It
	// lets automatic critical-expiry handling prefer cooperative refresh
	// only while the unilateral package is not viable.
	CriticalExitAssessor CriticalExitAssessor

	// FetchOperatorKey is propagated to each spawned VTXOActor so
	// the auto-refresh emission can fetch the operator's current
	// long-term key at join time and rebuild the NEW VTXO output's
	// policy template against it. A fresh fetch is used — rather
	// than a daemon-startup cache — because VTXOs commit to their
	// operator key for life and the new output's key is chosen at
	// join time. Nil leaves the spawned actors falling back to the
	// descriptor's stored bytes (the pre-fix behavior).
	FetchOperatorKey func(context.Context) (*btcec.PublicKey, error)

	// AssetTransferRoom refuses asset VTXOs the out-of-round transfer
	// builder cannot spend, so asset selection skips them. Nil admits
	// every asset VTXO.
	AssetTransferRoom AssetTransferRoom

	// ForfeitParticipantSigner is propagated to each spawned VTXOActor
	// so custom VTXO policies can collect non-local participant
	// signatures after the round assigns connector outputs.
	ForfeitParticipantSigner ForfeitParticipantSigner

	// TerminalVTXOObserver receives the outpoint of VTXOs that leave the
	// manager's active set so daemon-local observers can clean up related
	// actor-owned work.
	TerminalVTXOObserver func(context.Context, wire.OutPoint) error

	// ExitOutcomeResolver resolves terminal unilateral-exit job outcomes
	// for VTXOs that remain persisted in VTXOStatusUnilateralExit at
	// manager startup. When set, Start uses it to re-converge VTXO status
	// with the exit job's terminal result.
	ExitOutcomeResolver ExitOutcomeResolver

	// HasForfeitRoundCheckpoint lets startup distinguish a Forfeiting VTXO
	// stranded before signature handoff from one owned by a persisted
	// round. Missing bindings, lookup errors, and a nil callback fail
	// closed: the VTXO remains Forfeiting. Only an explicit false result is
	// releasable.
	HasForfeitRoundCheckpoint ForfeitRoundCheckpointLookup

	// LookupForfeitSettlement reads the local consuming round bound to a
	// persisted VTXO. A confirmed settlement retires that input before
	// startup or exit recovery can make it reclaimable again. Nil retains
	// legacy behavior for callers without round persistence.
	LookupForfeitSettlement func(context.Context, string) (
		fn.Option[Settlement], error)

	// ReservationStore is the durable spending-reservation index. When set,
	// the manager runs a startup sweep that releases orphaned Spending
	// VTXOs (those with no reservation row) and deletes reservations as
	// VTXOs leave SpendingState. When nil, the reservation index is not
	// maintained and the startup sweep is skipped.
	ReservationStore SpendingReservationStore
}

// Manager coordinates VTXO actor lifecycle - spawning new actors when VTXOs
// are created and recovering persisted actors on startup. Each VTXO actor
// manages its own block epoch subscription and communicates directly with the
// round actor via service keys.
type Manager struct {
	cfg *ManagerConfig

	// managerRef is the manager's own actor ref, used for creating mapped
	// refs that VTXO actors can use to send termination notifications.
	managerRef actor.TellOnlyRef[ManagerMsg]

	// actors tracks active VTXO actors by outpoint.
	actors map[wire.OutPoint]VTXOActorRef

	// customForfeitSynthetic marks custom forfeit signer actors whose VTXO
	// descriptor was created only for the temporary signer. Rollback
	// deletes those descriptors, while signer actors for already-known swap
	// VTXOs only need to be stopped.
	customForfeitSynthetic map[wire.OutPoint]bool

	// reserved is the manager-goroutine-owned admission gate for spend
	// reservations. An entry means the outpoint was handed to a spend
	// session this process lifetime and must not be selected again, even
	// though the VTXO actor's durable Spending status write may still be
	// in flight: the spend reserve is delivered tell-style (an Ask whose
	// future is observed via OnComplete rather than awaited), so the
	// manager turn no longer blocks on the per-input FSM write
	// transaction. Entries are dropped on release, completion, terminal
	// notification, or an asynchronous reservation failure. Only the
	// manager goroutine touches the map.
	//
	// The value is a monotonic reservation epoch stamped by markReserved.
	// The asynchronous failure hop-back carries the epoch it observed and
	// only drops the mark when it still matches, so a stale failure from a
	// released-then-re-reserved outpoint (ABA) cannot un-gate a mark a
	// newer reservation owns.
	reserved map[wire.OutPoint]uint64

	// reserveEpoch is the monotonic counter stamped into the reserved map
	// on each markReserved. Seeded per process with random bits so epochs
	// minted after a restart cannot collide with persisted epochs from a
	// prior process. Manager-goroutine-owned, like the map.
	reserveEpoch uint64

	// autoRefreshCohortGeneration is a manager-goroutine-owned monotonic
	// token that prevents rollback from one coordination attempt releasing
	// a later attempt led by the same VTXO.
	autoRefreshCohortGeneration uint64

	// adoptedAutoRefreshRelays records every same-block automatic handoff,
	// including adopted pending leaders. Keep it until a later trigger or
	// terminal cleanup so another cohort cannot adopt an already relayed
	// reservation and release it while the first round still owns it.
	adoptedAutoRefreshRelays map[wire.OutPoint]int32

	// roundStartupPending is true only between manager recovery and the
	// post-round-start ReconcileExpiryRequest handshake. During this
	// window, automatic refresh reservations are rolled back for the
	// reconcile pass to retry instead of being sent to an unregistered
	// service key.
	roundStartupPending bool

	// liveDescriptors snapshots the live VTXO descriptors recovered
	// from the store during Start. The list is the source of truth for
	// daemon-local subsystems that need to re-arm per-VTXO state on
	// restart (notably the recipient fraud watcher) and is not kept
	// in sync after Start; runtime updates flow through the materialize
	// and terminate hooks instead.
	liveDescriptors []*Descriptor
}

// newReserveEpochSeed returns a random per-process starting value for the
// reservation epoch counter, so an epoch persisted by an earlier process
// cannot match one minted by this process. Clearing the top two bits leaves
// enough headroom that sequential increments within a process stay strictly
// monotonic without wrapping to the reserved zero value.
func newReserveEpochSeed() uint64 {
	var raw [8]byte

	// Read never returns an error on supported Go runtimes; it aborts the
	// process instead.
	_, _ = rand.Read(raw[:])

	return binary.BigEndian.Uint64(raw[:]) >> 2
}

// NewManager creates a new VTXO Manager.
func NewManager(cfg *ManagerConfig) *Manager {
	if cfg.ExpiryConfig == nil {
		cfg.ExpiryConfig = DefaultExpiryConfig()
	}
	roundStartupPending := cfg.DeferAutomaticRefreshUntilRoundReady

	return &Manager{
		cfg:                    cfg,
		actors:                 make(map[wire.OutPoint]VTXOActorRef),
		customForfeitSynthetic: make(map[wire.OutPoint]bool),
		reserved:               make(map[wire.OutPoint]uint64),
		reserveEpoch:           newReserveEpochSeed(),
		roundStartupPending:    roundStartupPending,
	}
}

// markReserved records an in-memory spend reservation and returns the
// epoch stamped for it. Epochs are strictly monotonic within one process and
// compared for equality only; an asynchronous failure hop-back
// (dropReservedEpoch) or a stale release against an owner reserved in this
// process (handleReleaseSpend) can distinguish the reservation it observed
// from a later one on the same outpoint. Nil-safe so test fixtures that build
// a Manager literal without NewManager keep working.
func (m *Manager) markReserved(op wire.OutPoint) uint64 {
	if m.reserved == nil {
		m.reserved = make(map[wire.OutPoint]uint64)
	}

	m.reserveEpoch++
	m.reserved[op] = m.reserveEpoch

	return m.reserveEpoch
}

// markReservedUnknown records an in-memory reservation with an unknown epoch
// (0). The startup sweep uses it because a fresh manager cannot reconstruct
// the epoch a resumed session holds from the persisted Spending status alone;
// a zero mark keeps the coin out of admission (isReserved tests presence)
// without letting the release guard refuse the resumed session's release.
// Nil-safe for test fixtures that build a Manager literal.
func (m *Manager) markReservedUnknown(op wire.OutPoint) {
	if m.reserved == nil {
		m.reserved = make(map[wire.OutPoint]uint64)
	}

	m.reserved[op] = 0
}

// dropReserved clears an in-memory spend reservation, if present. Used by the
// synchronous, in-turn paths (rollback, release, completion, terminal
// notification) where no concurrent re-reservation can have intervened.
func (m *Manager) dropReserved(op wire.OutPoint) {
	delete(m.reserved, op)
}

// dropReservedEpoch clears an in-memory spend reservation only if its current
// epoch still matches the one the caller observed. The asynchronous reserve
// failure hop-back uses this so a stale failure (the outpoint was released and
// re-reserved by a newer session before the failure landed) cannot drop the
// newer reservation's mark.
func (m *Manager) dropReservedEpoch(op wire.OutPoint, epoch uint64) bool {
	if cur, ok := m.reserved[op]; !ok || cur != epoch {
		return false
	}

	delete(m.reserved, op)

	return true
}

// isReserved reports whether the outpoint holds an in-memory spend
// reservation.
func (m *Manager) isReserved(op wire.OutPoint) bool {
	_, ok := m.reserved[op]

	return ok
}

// logger returns the configured logger or falls back to extracting from
// context. If no logger is found in either location, returns btclog.Disabled.
func (m *Manager) logger(ctx context.Context) btclog.Logger {
	return m.cfg.Log.UnwrapOr(build.LoggerFromContext(ctx))
}

// forfeitVTXOActorAskTimeout returns the timeout used for refresh/forfeit
// manager-to-child VTXO actor asks. Spend paths keep the caller's context so
// healthy OOR payments are not failed by an artificial shorter deadline.
func (m *Manager) forfeitVTXOActorAskTimeout() time.Duration {
	timeout := m.cfg.ForfeitVTXOActorAskTimeout
	switch {
	case timeout < 0:
		return 0

	case timeout == 0:
		return defaultForfeitVTXOActorAskTimeout

	default:
		return timeout
	}
}

// askVTXOActor asks a child VTXO actor with the caller's context.
func (m *Manager) askVTXOActor(ctx context.Context, ref VTXOActorRef,
	msg actormsg.VTXOActorMsg) fn.Result[actormsg.VTXOActorResp] {

	return ref.Ask(ctx, msg).Await(ctx)
}

// detachedReserveTimeout bounds the asynchronous observation of a detached
// spend reservation's outcome. Generous on purpose: it only has to outlive a
// loaded child actor's FSM turn plus its write transaction.
const detachedReserveTimeout = 30 * time.Second

// detachedReserve hands a spend reservation to a child VTXO actor without
// blocking the manager turn on the child's FSM write transaction. The Ask
// enqueues and returns a future immediately; the outcome is observed on a
// detached goroutine via OnComplete. A failure (the candidate raced out of
// LiveState, or the child died) hops back to the manager goroutine as a
// spendReservationFailedMsg so the in-memory reservation mark is dropped
// where the map is owned. The observation context is daemon-owned: the turn
// context must not cancel the outcome watch. The epoch is the reservation
// generation observed at mark time; it rides the failure hop-back so the
// manager only drops a mark this reservation still owns.
func (m *Manager) detachedReserve(ctx context.Context, ref VTXOActorRef,
	op wire.OutPoint, epoch uint64, event actormsg.VTXOActorMsg,
	label string) {

	log := m.logger(ctx)
	managerRef := m.managerRef

	// The observation context is daemon-owned: the turn context must not
	// cancel the outcome watch. askCtx bounds how long the OnComplete
	// goroutine waits on the child's outcome so a wedged child cannot leak
	// the watcher. The failure report, however, runs on a fresh bounded
	// context derived from the same detached root rather than askCtx:
	// reporting on askCtx would drop the spendReservationFailedMsg the
	// instant the wait exhausted askCtx's budget, stranding the in-memory
	// reservation mark until restart.
	detachedCtx := context.WithoutCancel(ctx)
	askCtx, cancel := context.WithTimeout(
		detachedCtx, detachedReserveTimeout,
	)

	future := ref.Ask(askCtx, event)
	future.OnComplete(
		askCtx, func(res fn.Result[actormsg.VTXOActorResp]) {
			defer cancel()

			_, err := res.Unpack()
			if err == nil {
				return
			}

			// A watch timeout is ambiguous: the child's FSM write
			// may still be in flight (and about to commit Spending)
			// rather than having failed. Reporting a failure here
			// would drop a mark whose durable Spending write then
			// lands, briefly re-opening the in-flight window the
			// mark exists to cover. Re-confirm the durable status
			// before treating a timeout as a failure: only a
			// still-Live row means the reserve never took effect. A
			// read error or a still-Live row falls through to
			// report the failure so the mark cannot leak.
			if errors.Is(err, context.DeadlineExceeded) ||
				errors.Is(err, context.Canceled) {

				desc, gErr := m.cfg.Store.GetVTXO(
					detachedCtx, op,
				)
				if gErr == nil &&
					desc.Status != VTXOStatusLive {

					log.DebugS(detachedCtx, "Detached reserve "+
						"watch timed out but VTXO advanced "+
						"past Live; keeping reservation",
						slog.String(
							"outpoint", op.String(),
						),
						slog.String(
							"status",
							desc.Status.String(),
						),
					)

					return
				}
			}

			log.WarnS(
				detachedCtx,
				label+" detached reserve failed",
				err,
				slog.String("outpoint", op.String()),
			)

			if managerRef == nil {
				return
			}

			reportCtx, reportCancel := context.WithTimeout(
				detachedCtx, detachedReserveTimeout,
			)
			defer reportCancel()

			tellErr := managerRef.Tell(
				reportCtx, &spendReservationFailedMsg{
					Outpoint: op,
					Epoch:    epoch,
				},
			)
			if tellErr != nil {
				log.WarnS(detachedCtx, "Failed to report "+
					"detached reserve failure", tellErr,
					slog.String("outpoint", op.String()),
				)
			}
		},
	)
}

// askForfeitVTXOActor asks a child VTXO actor with the manager's bounded
// forfeit timeout. The parent context is still honored, but a blocked
// refresh/forfeit child actor can only hold the shared manager admission point
// for a short window.
func (m *Manager) askForfeitVTXOActor(ctx context.Context, ref VTXOActorRef,
	msg actormsg.VTXOActorMsg) fn.Result[actormsg.VTXOActorResp] {

	return askVTXOActor(ctx, ref, msg, m.forfeitVTXOActorAskTimeout())
}

// askVTXOActor bounds both enqueue and response waiting while preserving the
// caller's cancellation. Startup reconciliation uses it outside manager turns.
func askVTXOActor(ctx context.Context, ref VTXOActorRef,
	msg actormsg.VTXOActorMsg,
	timeout time.Duration) fn.Result[actormsg.VTXOActorResp] {

	askCtx := ctx
	cancel := func() {}
	if timeout > 0 {
		askCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()

	return ref.Ask(askCtx, msg).Await(askCtx)
}

// rollbackContext returns a bounded context for best-effort local rollback.
// Rollback should not inherit a canceled RPC context, because admission may
// have partially reserved child VTXOs before the caller timed out.
//
// A negative ForfeitVTXOActorAskTimeout intentionally disables both the
// admission ask deadline and this rollback deadline for tests/diagnostics.
func (m *Manager) rollbackContext(ctx context.Context) (context.Context,
	context.CancelFunc) {

	rollbackCtx := context.WithoutCancel(ctx)
	if timeout := m.forfeitVTXOActorAskTimeout(); timeout > 0 {
		return context.WithTimeout(rollbackCtx, timeout)
	}

	return rollbackCtx, func() {}
}

// Start initializes the manager by recovering persisted VTXOs. The selfRef
// parameter is the manager's own actor reference, used for VTXO actors to
// send termination notifications.
func (m *Manager) Start(ctx context.Context,
	selfRef actor.TellOnlyRef[ManagerMsg]) error {

	m.managerRef = selfRef

	// Recover actors for expired VTXOs too, not just spendable ones: an
	// expired VTXO's value is still reclaimable by forfeiting it in a
	// round, and the actor is what holds the material that forfeit needs.
	vtxos, err := m.cfg.Store.ListRecoverableVTXOs(ctx)
	if err != nil {
		return fmt.Errorf("list recoverable vtxos: %w", err)
	}

	for _, vtxo := range vtxos {
		consumed, err := m.reconcileConsumedVTXO(ctx, vtxo)
		if err != nil {
			return fmt.Errorf("reconcile consumed vtxo: %w", err)
		}
		if consumed {
			continue
		}

		ref, err := m.spawnVTXOActor(ctx, vtxo)
		if err != nil {
			m.logger(ctx).ErrorS(
				ctx,
				"Failed to recover VTXO actor",
				err,
				slog.String("outpoint", vtxo.Outpoint.String()),
			)

			continue
		}

		m.actors[vtxo.Outpoint] = ref
		m.liveDescriptors = append(m.liveDescriptors, vtxo)

		m.logger(ctx).InfoS(ctx, "Recovered VTXO actor",
			slog.String("outpoint", vtxo.Outpoint.String()),
			slog.String("status", vtxo.Status.String()),
		)
	}

	m.logger(ctx).InfoS(ctx, "VTXO manager started",
		slog.Int("recovered", len(m.actors)),
	)

	m.reconcileUnilateralExits(ctx)

	// With all actors recovered, release any Spending VTXOs whose owning
	// spend died before its reservation was durably recorded (orphans).
	m.sweepOrphanedReservations(ctx)

	// Likewise, return any VTXOs stranded in PendingForfeitState to Live:
	// their owning round FSM is in-memory only and cannot have survived the
	// restart to release the reservation itself.
	m.releaseOrphanedForfeits(ctx)

	return nil
}

// reconcileUnilateralExits re-converges VTXOs still persisted in
// unilateral-exit with their terminal exit job outcome. A recoverable
// no-footprint failure rolls the VTXO back to live; a completed exit retires
// it to spent. Non-terminal jobs and footprint-bearing failures are left in
// unilateral-exit.
func (m *Manager) reconcileUnilateralExits(ctx context.Context) {
	if m.cfg.ExitOutcomeResolver == nil {
		return
	}

	log := m.logger(ctx)
	exiting, err := m.cfg.Store.ListVTXOsByStatus(
		ctx, VTXOStatusUnilateralExit,
	)
	if err != nil {
		log.WarnS(ctx, "List unilateral-exit VTXOs failed", err)

		return
	}

	for _, desc := range exiting {
		resolution, err := m.cfg.ExitOutcomeResolver(
			ctx, desc.Outpoint,
		)
		if err != nil {
			log.WarnS(ctx, "Resolve exit outcome failed",
				err,
				slog.String("outpoint", desc.Outpoint.String()),
			)

			continue
		}
		if resolution.IsNone() {
			continue
		}

		outcome := resolution.UnsafeFromSome()
		req := &ExitOutcomeNotification{
			Outpoint:       desc.Outpoint,
			Outcome:        outcome.Outcome,
			Reason:         outcome.Reason,
			ExitPolicyKind: outcome.ExitPolicyKind,
		}

		_, err = m.handleExitOutcome(ctx, req).Unpack()
		if err != nil {
			log.WarnS(ctx, "Reconcile exit VTXO failed",
				err,
				slog.String("outpoint", desc.Outpoint.String()),
				slog.String("outcome",
					outcome.Outcome.String()),
			)

			continue
		}

		log.InfoS(ctx, "Reconciled unilateral-exit VTXO",
			slog.String("outpoint", desc.Outpoint.String()),
			slog.String("outcome", outcome.Outcome.String()),
		)
	}
}

// Stop gracefully shuts down the manager.
func (m *Manager) Stop(ctx context.Context) {
	m.logger(ctx).InfoS(ctx, "VTXO manager stopped")
}

// Receive processes incoming messages.
func (m *Manager) Receive(ctx context.Context,
	msg ManagerMsg) fn.Result[ManagerResp] {

	switch req := msg.(type) {
	case *deferredRefreshRelay:
		if !req.active.Load() {
			return fn.Ok[ManagerResp](&RelayToRoundResp{})
		}

		return m.handleRelayToRound(ctx, req.relay)

	case *round.VTXOCreatedNotification:
		return m.handleVTXOCreated(ctx, req)

	case *VTXOsMaterializedNotification:
		return m.handleVTXOsMaterialized(ctx, req)

	case *round.VTXOTerminatedMsg:
		return m.handleVTXOTerminated(ctx, req)

	case *spendReservationFailedMsg:
		// The detached reserve's outcome watcher reports a failed
		// reservation; drop the in-memory mark on the goroutine that
		// owns the map so the liquidity becomes selectable again. The
		// drop is epoch-guarded: a stale failure whose outpoint was
		// released and re-reserved by a newer session before the report
		// landed must not un-gate the newer reservation's mark.
		dropped := m.dropReservedEpoch(req.Outpoint, req.Epoch)

		m.logger(ctx).InfoS(ctx, "Released failed spend reservation",
			slog.String("outpoint", req.Outpoint.String()),
			slog.Bool("dropped", dropped),
		)

		return fn.Ok[ManagerResp](&ReleaseSpendResponse{})

	case *RelayToRoundMsg:
		return m.handleRelayToRound(ctx, req)

	case *SelectAndReserveSpendRequest:
		return m.handleSelectAndReserveSpend(ctx, req)

	case *SelectAndReserveAssetSpendRequest:
		return m.handleSelectAndReserveAssetSpend(ctx, req)

	case *ReleaseSpendRequest:
		return m.handleReleaseSpend(ctx, req)

	case *CompleteSpendRequest:
		return m.handleCompleteSpend(ctx, req)

	case *ReserveForfeitRequest:
		return m.handleReserveForfeit(ctx, req)

	case *ReleaseForfeitRequest:
		return m.handleReleaseForfeit(ctx, req)

	case *ActivateCustomForfeitInputsRequest:
		return m.handleActivateCustomForfeitInputs(ctx, req)

	case *DropCustomForfeitInputsRequest:
		return m.handleDropCustomForfeitInputs(ctx, req)

	case *SelectAndReserveForfeitRequest:
		return m.handleSelectAndReserveForfeit(ctx, req)

	case *GetActiveVTXOCountRequest:
		return fn.Ok[ManagerResp](&GetActiveVTXOCountResponse{
			Count: len(m.actors),
		})

	case *ListLiveDescriptorsRequest:
		descs := make([]*Descriptor, len(m.liveDescriptors))
		copy(descs, m.liveDescriptors)

		return fn.Ok[ManagerResp](&ListLiveDescriptorsResponse{
			Descriptors: descs,
		})

	case *ResolveMaintenanceActorsRequest:
		return m.resolveMaintenanceActors(req)

	case *ReconcileExpiryRequest:
		return m.handleReconcileExpiry(ctx)

	case *ForceUnrollRequest:
		return m.handleForceUnroll(ctx, req)

	case *ExitOutcomeNotification:
		return m.handleExitOutcome(ctx, req)

	default:
		return fn.Err[ManagerResp](
			fmt.Errorf("unknown message: %T", msg),
		)
	}
}

// handleReconcileExpiry prepares a startup pass after round registration.
// Orphan release and the actor-reference snapshot stay serialized here, but
// the caller must drive child actors outside this turn: their outboxes can
// send back to this manager and need its mailbox to keep draining.
func (m *Manager) handleReconcileExpiry(
	ctx context.Context) fn.Result[ManagerResp] {

	// The server sends this request only after the round actor has
	// registered and started. Open the gate before any fallible reconcile
	// work so a best height lookup failure cannot leave later relays
	// classified as startup.
	m.roundStartupPending = false

	// A recovered Expired actor may have received a subscription epoch
	// while the round actor was still starting. Release that startup
	// reservation before driving the now-ready refresh path.
	m.releaseOrphanedForfeits(ctx)

	result := m.cfg.ChainSource.Ask(
		ctx, &chainsource.BestHeightRequest{},
	).Await(ctx)
	response, err := result.Unpack()
	if err != nil {
		return fn.Err[ManagerResp](
			fmt.Errorf("get best height for expiry reconcile: %w",
				err),
		)
	}

	tip, ok := response.(*chainsource.BestHeightResponse)
	if !ok {
		return fn.Err[ManagerResp](
			fmt.Errorf("unexpected best height response: %T",
				response),
		)
	}

	return fn.Ok[ManagerResp](&expiryReconcilePlan{
		actors:  maps.Clone(m.actors),
		store:   m.cfg.Store,
		log:     m.logger(ctx),
		timeout: m.forfeitVTXOActorAskTimeout(),
		epoch:   BlockEpochEvent{Height: tip.Height, Hash: tip.Hash},
	})
}

// run applies the startup tip sequentially without occupying the manager's
// receive loop. A newly expired VTXO needs a second event to begin refresh.
// The caller owns this pass and waits for it; no detached work survives it.
func (p *expiryReconcilePlan) run(
	ctx context.Context) fn.Result[*ReconcileExpiryResponse] {

	confirmedForfeits := p.reconcileConfirmedForfeits(ctx)
	epoch := &p.epoch

	var checked int
	for outpoint, ref := range p.actors {
		if err := ctx.Err(); err != nil {
			return fn.Err[*ReconcileExpiryResponse](err)
		}
		if _, confirmed := confirmedForfeits[outpoint]; confirmed {
			continue
		}

		actorResult := askVTXOActor(ctx, ref, epoch, p.timeout)
		actorResponse, err := actorResult.Unpack()
		if err != nil {
			p.log.WarnS(ctx, "Startup VTXO expiry check failed",
				err,
				slog.String("outpoint", outpoint.String()),
			)

			continue
		}

		checked++
		transition, ok := actorResponse.(VTXOActorResponse)
		if !ok {
			p.log.WarnS(
				ctx, "Unexpected startup VTXO response", nil,
				slog.String("outpoint", outpoint.String()),
				slog.String(
					"response_type", fmt.Sprintf("%T",
						actorResponse),
				),
			)

			continue
		}

		_, becameExpired := transition.NewState.(*ExpiredState)
		_, wasExpired := transition.PriorState.(*ExpiredState)
		if !becameExpired || wasExpired {
			continue
		}

		_, err = askVTXOActor(ctx, ref, epoch, p.timeout).Unpack()
		if err != nil {
			p.log.WarnS(ctx, "Startup expired VTXO refresh failed",
				err,
				slog.String("outpoint", outpoint.String()),
			)
		}
	}

	if err := ctx.Err(); err != nil {
		return fn.Err[*ReconcileExpiryResponse](err)
	}
	p.log.InfoS(ctx, "Startup VTXO expiry check complete",
		slog.Int("checked", checked),
		slog.Int("height", int(epoch.Height)),
	)

	return fn.Ok(&ReconcileExpiryResponse{
		Checked: checked,
	})
}

// reconcileConfirmedForfeits closes the crash gap between round finalization
// and the best-effort ForfeitConfirmedEvent Tell to each old VTXO actor. A
// joined settlement with a positive confirmation height is durable proof that
// the consuming round confirmed; absent or incomplete settlement data and all
// lookup/actor errors fail closed in Forfeiting.
func (p *expiryReconcilePlan) reconcileConfirmedForfeits(
	ctx context.Context,
) map[wire.OutPoint]struct{} {

	reconciled := make(map[wire.OutPoint]struct{})
	forfeiting, err := p.store.ListVTXOsByStatus(
		ctx, VTXOStatusForfeiting,
	)
	if err != nil {
		p.log.WarnS(ctx, "Confirmed forfeit reconcile: list failed",
			err,
		)

		return reconciled
	}

	for _, desc := range forfeiting {
		if ctx.Err() != nil {
			return reconciled
		}
		if desc == nil || desc.Settlement.IsNone() {
			continue
		}

		settlement := desc.Settlement.UnsafeFromSome()
		if desc.ForfeitRoundID == "" || settlement.Height <= 0 ||
			settlement.TxID == (chainhash.Hash{}) {

			continue
		}

		ref, ok := p.actors[desc.Outpoint]
		if !ok {
			p.log.WarnS(
				ctx,
				"Confirmed forfeit reconcile: actor missing",
				nil,
				slog.String("outpoint", desc.Outpoint.String()),
				slog.String(
					"commitment_txid",
					settlement.TxID.String(),
				),
			)

			continue
		}

		response, err := askVTXOActor(
			ctx, ref, &round.ForfeitConfirmedEvent{
				CommitmentTxID: settlement.TxID,
				BlockHeight:    settlement.Height,
			}, p.timeout,
		).Unpack()
		if err != nil {
			p.log.WarnS(
				ctx,
				"Confirmed forfeit reconcile: actor failed",
				err,
				slog.String("outpoint", desc.Outpoint.String()),
			)

			continue
		}

		transition, ok := response.(VTXOActorResponse)
		if !ok {
			p.log.WarnS(
				ctx,
				"Confirmed forfeit reconcile: bad response",
				nil,
				slog.String("outpoint", desc.Outpoint.String()),
				slog.String(
					"response_type",
					fmt.Sprintf("%T", response),
				),
			)

			continue
		}
		if _, ok := transition.NewState.(*ForfeitedState); !ok {
			p.log.WarnS(
				ctx,
				"Confirmed forfeit reconcile: not terminal",
				nil,
				slog.String("outpoint", desc.Outpoint.String()),
				slog.String(
					"state", fmt.Sprintf("%T",
						transition.NewState),
				),
			)

			continue
		}

		reconciled[desc.Outpoint] = struct{}{}
	}

	p.log.InfoS(ctx, "Confirmed forfeit reconcile complete",
		slog.Int("forfeiting", len(forfeiting)),
		slog.Int("reconciled", len(reconciled)),
	)

	return reconciled
}

// handleVTXOCreated spawns a new VTXO actor for each created VTXO.
func (m *Manager) handleVTXOCreated(ctx context.Context,
	msg *round.VTXOCreatedNotification) fn.Result[ManagerResp] {

	for _, clientVTXO := range msg.VTXOs {
		outpoint := clientVTXO.Outpoint

		if _, exists := m.actors[outpoint]; exists {
			m.logger(ctx).DebugS(ctx, "VTXO actor already exists",
				slog.String("outpoint", outpoint.String()),
			)

			continue
		}

		result := clientVTXOToDescriptor(clientVTXO, msg)
		descriptor, err := result.Unpack()
		if err != nil {
			m.logger(ctx).ErrorS(ctx, "Failed to build descriptor",
				err,
				slog.String("outpoint", outpoint.String()),
			)

			continue
		}

		if err := m.cfg.Store.SaveVTXO(ctx, descriptor); err != nil {
			m.logger(ctx).ErrorS(ctx, "Failed to save VTXO",
				err,
				slog.String("outpoint", outpoint.String()),
			)

			continue
		}

		ref, err := m.spawnVTXOActor(ctx, descriptor)
		if err != nil {
			m.logger(ctx).ErrorS(ctx, "Failed to spawn VTXO actor",
				err,
				slog.String("outpoint", outpoint.String()),
			)

			continue
		}

		m.actors[outpoint] = ref

		m.logger(ctx).InfoS(ctx, "Spawned VTXO actor",
			slog.String("outpoint", outpoint.String()),
			slog.Int64("amount", int64(clientVTXO.Amount)),
			slog.Int("batch_expiry", int(msg.BatchExpiry)),
		)
	}

	return fn.Ok[ManagerResp](&VTXOCreatedResp{})
}

// handleVTXOsMaterialized spawns VTXO actors for descriptors that were already
// persisted by another actor, such as the OOR receive flow.
func (m *Manager) handleVTXOsMaterialized(ctx context.Context,
	msg *VTXOsMaterializedNotification) fn.Result[ManagerResp] {

	for _, descriptor := range msg.VTXOs {
		if descriptor == nil {
			continue
		}
		if descriptor.Status.IsTerminal() {
			continue
		}

		outpoint := descriptor.Outpoint
		if _, exists := m.actors[outpoint]; exists {
			m.logger(ctx).DebugS(ctx, "VTXO actor already exists",
				slog.String("outpoint", outpoint.String()),
			)

			continue
		}

		// Re-check the authoritative store before spawning a live
		// actor so a replayed materialization notification can never
		// resurrect an already-spent or otherwise terminal VTXO.
		if m.cfg.Store != nil {
			stored, getErr := m.cfg.Store.GetVTXO(ctx, outpoint)
			if getErr == nil && stored != nil &&
				stored.Status.IsTerminal() {

				m.logger(ctx).DebugS(
					ctx, "Skipping terminal VTXO "+
						"materialization notification",
					slog.String(
						"outpoint", outpoint.String(),
					),
					slog.String(
						"status",
						stored.Status.String(),
					),
				)

				continue
			}
		}

		ref, err := m.spawnVTXOActor(ctx, descriptor)
		if err != nil {
			m.logger(ctx).ErrorS(ctx, "Failed to spawn VTXO actor",
				err,
				slog.String("outpoint", outpoint.String()),
			)

			continue
		}

		m.actors[outpoint] = ref

		m.logger(ctx).InfoS(ctx, "Spawned VTXO actor",
			slog.String("outpoint", outpoint.String()),
			slog.Int64("amount", int64(descriptor.Amount)),
			slog.Int("batch_expiry", int(descriptor.BatchExpiry)),
		)
	}

	return fn.Ok[ManagerResp](&VTXOsMaterializedResp{})
}

// handleForceUnroll transitions a VTXO into UnilateralExitState via the
// VTXO actor's FSM, then lets the outbox handler emit
// ExpiringNotification through the chain resolver seam. This ensures
// manual and automatic unroll converge on the same ownership/state
// transition path. The actor is driven via Ask (not Tell) so the caller
// can distinguish "accepted and transitioning", "already terminal", and
// "no such vtxo" rather than observing a uniform Accepted:true even when
// the FSM silently self-looped on a terminal state.
func (m *Manager) handleForceUnroll(ctx context.Context,
	req *ForceUnrollRequest) fn.Result[ManagerResp] {

	actorRef, ok := m.actors[req.Outpoint]
	if !ok {
		// No live actor. This is the common shape for the vHTLC
		// recovery target and any exiting VTXO that a restart left out
		// of the live-recovery set (UnilateralExit is excluded from
		// ListLiveVTXOs). Re-materialize an actor from the persisted
		// descriptor so the manager owns the exit for these triggers
		// too, rather than letting the caller admit the unroll behind
		// the manager's back.
		spawned, res := m.spawnForceUnrollActor(ctx, req.Outpoint)
		if res != nil {
			return *res
		}

		actorRef = spawned
	}

	reason := req.Reason
	if reason == "" {
		reason = "manual unroll"
	}

	resp, err := actorRef.Ask(ctx, &ForceUnrollEvent{
		Reason:        reason,
		Trigger:       req.Trigger,
		ExitPolicy:    req.ExitPolicy,
		ManualOptions: req.ManualOptions,
	}).Await(ctx).Unpack()
	if err != nil {
		return fn.Err[ManagerResp](
			fmt.Errorf("ask force-unroll: %w", err),
		)
	}

	actorResp, ok := resp.(VTXOActorResponse)
	if !ok {
		return fn.Err[ManagerResp](
			fmt.Errorf("unexpected force-unroll response type: %T",
				resp),
		)
	}

	// Terminal states self-loop on ForceUnrollEvent. Detect the
	// PriorState == NewState case on a terminal state and report a
	// clear Reason so the caller sees a no-op explicitly rather than
	// Accepted:true on work that was never scheduled.
	priorTerminal := actorResp.PriorState != nil &&
		actorResp.PriorState.IsTerminal()
	newTerminal := actorResp.NewState != nil &&
		actorResp.NewState.IsTerminal()

	if priorTerminal && newTerminal {
		m.logger(ctx).InfoS(ctx, "Force-unroll no-op on terminal VTXO",
			slog.String("outpoint", req.Outpoint.String()),
			slog.String(
				"state", fmt.Sprintf("%T", actorResp.NewState),
			),
		)

		return fn.Ok[ManagerResp](&ForceUnrollResponse{
			Accepted: false,
			Reason:   "already terminal",
		})
	}

	// An expired VTXO also refuses the unroll, but it is not terminal, so
	// the check above does not catch it and the caller would be told the
	// exit was accepted when nothing was scheduled. Past the deadline an
	// exit cannot complete: it would have to confirm the whole ancestry
	// and then wait out the exit CSV while racing an operator sweep that
	// is already spendable. Recovery goes through a cooperative forfeit
	// instead, so say so.
	if _, expired := actorResp.NewState.(*ExpiredState); expired {
		m.logger(ctx).InfoS(ctx, "Force-unroll refused on expired VTXO",
			slog.String("outpoint", req.Outpoint.String()),
		)

		return fn.Ok[ManagerResp](&ForceUnrollResponse{
			Accepted: false,
			Reason: "batch expired; recover by refreshing this " +
				"VTXO into a round",
		})
	}

	// ForfeitingState suppresses the admission once the forfeit signature
	// has left, because the operator can spend the coin into a connector
	// immediately and the exit would race a transaction that has already
	// won. That refusal is also a self-loop on a non-terminal state, so
	// neither check above catches it and the caller would again be told
	// an exit was accepted for a job that was never scheduled.
	//
	// Prior and new state both being ForfeitingState is exactly that
	// suppression: every other ForceUnrollEvent handler leaves this state
	// for UnilateralExitState.
	_, priorForfeiting := actorResp.PriorState.(*ForfeitingState)
	_, newForfeiting := actorResp.NewState.(*ForfeitingState)

	if priorForfeiting && newForfeiting {
		m.logger(ctx).InfoS(ctx, "Force-unroll refused on issued "+
			"forfeit signature",
			slog.String("outpoint", req.Outpoint.String()),
		)

		return fn.Ok[ManagerResp](&ForceUnrollResponse{
			Accepted: false,
			Reason: "forfeit signature already issued; recover " +
				"via the round holding this VTXO",
		})
	}

	m.logger(ctx).InfoS(ctx, "Force-unroll accepted by VTXO actor",
		slog.String("outpoint", req.Outpoint.String()),
		slog.String("reason", reason),
		slog.String("new_state", fmt.Sprintf("%T", actorResp.NewState)),
	)

	return fn.Ok[ManagerResp](&ForceUnrollResponse{
		Accepted: true,
	})
}

// spawnForceUnrollActor re-materializes a VTXO actor from its persisted
// descriptor so handleForceUnroll can drive a force-unroll for a VTXO that has
// no live actor. This covers the vHTLC recovery target (materialized directly
// in the store, never admitted through the manager) and any exiting VTXO that
// a restart left out of the live-recovery set. It returns the spawned actor
// ref on success; on a miss (no descriptor) or a terminal descriptor it
// returns a non-nil *fn.Result carrying the ForceUnrollResponse the caller
// should return verbatim, so the transition is never attempted on a coin the
// manager cannot own.
func (m *Manager) spawnForceUnrollActor(ctx context.Context,
	outpoint wire.OutPoint) (VTXOActorRef, *fn.Result[ManagerResp]) {

	descriptor, err := m.cfg.Store.GetVTXO(ctx, outpoint)
	if err != nil {
		// The store returns ErrVTXONotFound when the wallet no longer
		// tracks the outpoint. That is a declined force-unroll, not an
		// internal failure: report it the same as a nil descriptor so
		// the caller reads "no such vtxo" rather than a hard error for
		// an outpoint that simply is not ours to unroll.
		if errors.Is(err, ErrVTXONotFound) {
			res := fn.Ok[ManagerResp](&ForceUnrollResponse{
				Accepted: false,
				Reason:   "no such vtxo",
			})

			return nil, &res
		}

		res := fn.Err[ManagerResp](
			fmt.Errorf("load vtxo for force-unroll: %w", err),
		)

		return nil, &res
	}
	if descriptor == nil {
		// A store that signals a miss with a nil descriptor rather than
		// ErrVTXONotFound lands here: the same declined force-unroll,
		// reported so it reads apart from "accepted but self-looped".
		res := fn.Ok[ManagerResp](&ForceUnrollResponse{
			Accepted: false,
			Reason:   "no such vtxo",
		})

		return nil, &res
	}

	// A terminal descriptor (already Spent/Forfeited/Failed) has nothing
	// left to unroll. Do not spawn an actor that would immediately reap
	// itself; report the no-op so the caller sees it explicitly.
	if statusToState(
		ctx, descriptor, m.cfg.Store, m.logger(ctx),
	).IsTerminal() {

		res := fn.Ok[ManagerResp](&ForceUnrollResponse{
			Accepted: false,
			Reason:   "already terminal",
		})

		return nil, &res
	}

	ref, err := m.spawnVTXOActor(ctx, descriptor)
	if err != nil {
		res := fn.Err[ManagerResp](
			fmt.Errorf("respawn vtxo actor for force-unroll: %w",
				err),
		)

		return nil, &res
	}
	m.actors[outpoint] = ref

	m.logger(ctx).InfoS(ctx, "Re-materialized VTXO actor for force-unroll",
		slog.String("outpoint", outpoint.String()),
		slog.String("status", descriptor.Status.String()),
	)

	return ref, nil
}

// handleExitOutcome applies the terminal outcome of a unilateral-exit job
// reported by the unroll subsystem. A recoverable failure (no on-chain
// footprint) rolls the VTXO back to LiveState; a confirmed exit retires it
// to the terminal SpentState. Both are driven through the VTXO actor's FSM
// when the actor is still alive, with a store-level fallback when it is not
// (e.g. the actor was never restored after a daemon restart, since exiting
// VTXOs are excluded from the live-recovery set).
func (m *Manager) handleExitOutcome(ctx context.Context,
	req *ExitOutcomeNotification) fn.Result[ManagerResp] {

	m.logger(ctx).InfoS(ctx, "Applying unroll exit outcome",
		slog.String("outpoint", req.Outpoint.String()),
		slog.String("outcome", req.Outcome.String()),
		slog.String("reason", req.Reason),
	)

	if m.cfg.LookupForfeitSettlement != nil &&
		!req.ExitPolicyKind.Valid() &&
		(req.Outcome == ExitOutcomeRecoverable ||
			req.Outcome == ExitOutcomeConflicted) {

		desc, err := m.cfg.Store.GetVTXO(ctx, req.Outpoint)
		if err != nil {
			return fn.Err[ManagerResp](err)
		}
		if desc != nil && desc.Status == VTXOStatusUnilateralExit {
			consumed, err := m.reconcileConsumedVTXO(ctx, desc)
			if err != nil {
				return fn.Err[ManagerResp](err)
			}
			if consumed {
				return fn.Ok[ManagerResp](&ExitOutcomeResp{})
			}
		}
	}

	switch req.Outcome {
	case ExitOutcomeRecoverable:
		return m.recoverExitedVTXO(ctx, req)

	case ExitOutcomeConfirmed:
		return m.confirmExitedVTXO(ctx, req)

	case ExitOutcomeConflicted:
		return m.conflictExitedVTXO(ctx, req)

	default:
		return fn.Err[ManagerResp](
			fmt.Errorf("unknown exit outcome: %d", req.Outcome),
		)
	}
}

// recoverExitedVTXO rolls a VTXO back to LiveState after a failed unroll that
// left no on-chain footprint. When the actor is still alive it drives the
// ExitFailedEvent through the FSM; otherwise it re-materializes a live actor
// from the persisted descriptor so a daemon that restarted mid-exit still
// recovers the coin.
func (m *Manager) recoverExitedVTXO(ctx context.Context,
	req *ExitOutcomeNotification) fn.Result[ManagerResp] {

	// A recovery-only target (a non-standard exit policy, e.g. a vHTLC
	// refund) must never be relived into the live coin set: it is a
	// swap-contract output, not spendable wallet liquidity, so reliving it
	// would inflate balance, feed coin selection and sweep-all, and
	// re-poison cooperative consumption. A clean (no-footprint) failure of
	// such a job means the refund attempt failed; the owning recovery
	// subsystem is responsible for retrying or terminal-failing it. We hold
	// the coin in UnilateralExit rather than resurrect it as spendable.
	if req.ExitPolicyKind.Valid() {
		m.logger(ctx).InfoS(ctx, "Holding recovery-only VTXO in exit "+
			"after recoverable unroll failure",
			slog.String("outpoint", req.Outpoint.String()),
			slog.String(
				"exit_policy_kind", string(req.ExitPolicyKind),
			),
			slog.String("reason", req.Reason),
		)

		return fn.Ok[ManagerResp](&ExitOutcomeResp{})
	}

	if actorRef, ok := m.actors[req.Outpoint]; ok {
		_, err := m.askVTXOActor(ctx, actorRef, &ExitFailedEvent{
			Reason: req.Reason,
		}).Unpack()
		if err != nil {
			return fn.Err[ManagerResp](
				fmt.Errorf("ask exit-failed: %w", err),
			)
		}

		return fn.Ok[ManagerResp](&ExitOutcomeResp{})
	}

	// No live actor: re-materialize one in LiveState from the persisted
	// descriptor. This covers the restart case where an exiting VTXO was
	// not part of the live-recovery set, so no actor was spawned at Start.
	descriptor, err := m.cfg.Store.GetVTXO(ctx, req.Outpoint)
	if err != nil {
		return fn.Err[ManagerResp](
			fmt.Errorf("load vtxo for recovery: %w", err),
		)
	}
	if descriptor == nil {
		m.logger(ctx).WarnS(ctx, "No descriptor to recover exited VTXO",
			nil,
			slog.String("outpoint", req.Outpoint.String()),
		)

		return fn.Ok[ManagerResp](&ExitOutcomeResp{})
	}

	// Idempotency guard: only relive a VTXO that is still in the exit
	// state. Boot reconciliation can re-deliver a recovery whose previous
	// attempt already succeeded (status now Live) or whose VTXO has since
	// moved on; reliving again would spawn a duplicate actor or clobber a
	// later state.
	if descriptor.Status != VTXOStatusUnilateralExit {
		m.logger(ctx).DebugS(ctx, "Skipping exit recovery for "+
			"non-exiting VTXO",
			slog.String("outpoint", req.Outpoint.String()),
			slog.String("status", descriptor.Status.String()),
		)

		return fn.Ok[ManagerResp](&ExitOutcomeResp{})
	}

	// Spawn the live actor BEFORE persisting the status flip. The actor is
	// what monitors the coin (expiry, re-exit); if we persisted Live first
	// and the spawn then failed, the VTXO would be live in the DB with
	// nothing watching it until the next restart. Spawning first guarantees
	// the coin is always monitored the moment its status is recoverable,
	// and a failed status write is re-converged by boot reconciliation (the
	// VTXO stays in unilateral-exit on disk, so the next boot re-drives
	// recovery).
	//
	// The actor classifies its expiry only once our write is done. An
	// expired coin would otherwise persist Expired before we persist
	// Live, and the store would count its value as spendable while the
	// actor, already past Live, never writes again. A failed write leaves
	// nothing to overwrite, so the ask goes out either way.
	descriptor.Status = VTXOStatusLive

	ref, requestStartTip, err := m.spawnUnclassifiedVTXOActor(
		ctx, descriptor,
	)
	if err != nil {
		return fn.Err[ManagerResp](
			fmt.Errorf("respawn recovered vtxo actor: %w", err),
		)
	}
	m.actors[req.Outpoint] = ref

	err = m.cfg.Store.UpdateVTXOStatus(ctx, req.Outpoint, VTXOStatusLive)
	requestStartTip(ctx)
	if err != nil {
		return fn.Err[ManagerResp](
			fmt.Errorf("restore vtxo status: %w", err),
		)
	}

	m.logger(ctx).InfoS(ctx, "Recovered exited VTXO to live",
		slog.String("outpoint", req.Outpoint.String()),
	)

	return fn.Ok[ManagerResp](&ExitOutcomeResp{})
}

// confirmExitedVTXO retires a VTXO to the terminal SpentState after its
// unilateral exit confirmed on-chain. When the actor is alive it drives the
// ExitConfirmedEvent through the FSM (which emits the terminated
// notification that reaps the actor); otherwise it persists the terminal
// status directly.
func (m *Manager) confirmExitedVTXO(ctx context.Context,
	req *ExitOutcomeNotification) fn.Result[ManagerResp] {

	if actorRef, ok := m.actors[req.Outpoint]; ok {
		_, err := m.askVTXOActor(
			ctx, actorRef, &ExitConfirmedEvent{},
		).Unpack()
		if err != nil {
			return fn.Err[ManagerResp](
				fmt.Errorf("ask exit-confirmed: %w", err),
			)
		}

		return fn.Ok[ManagerResp](&ExitOutcomeResp{})
	}

	// No live actor: persist the terminal spent status directly so a
	// restarted daemon still records the on-chain spend. Recovery-only
	// descriptors are also eligible when a non-standard policy completed;
	// they deliberately have no VTXO actor because their owning application
	// FSM controls admission. The policy check prevents an ordinary timeout
	// job from retiring an application-owned row.
	descriptor, err := m.cfg.Store.GetVTXO(ctx, req.Outpoint)
	if err != nil {
		return fn.Err[ManagerResp](
			fmt.Errorf("load vtxo for confirm: %w", err),
		)
	}
	if descriptor == nil {
		return fn.Ok[ManagerResp](&ExitOutcomeResp{})
	}
	isOrdinaryExit := descriptor.Status == VTXOStatusUnilateralExit
	isRecoveryOnly := descriptor.Status == VTXOStatusRecoveryOnly &&
		req.ExitPolicyKind.Valid()
	if !isOrdinaryExit && !isRecoveryOnly {
		return fn.Ok[ManagerResp](&ExitOutcomeResp{})
	}

	if err := m.cfg.Store.UpdateVTXOStatus(
		ctx, req.Outpoint, VTXOStatusSpent,
	); err != nil {
		return fn.Err[ManagerResp](
			fmt.Errorf("persist spent status: %w", err),
		)
	}

	return fn.Ok[ManagerResp](&ExitOutcomeResp{})
}

// conflictExitedVTXO routes a VTXO to expired reclaim after its
// unilateral exit was defeated by a confirmed conflicting spend — the operator
// swept a source batch commitment output the recovery tree depends on, so the
// unilateral exit is provably impossible (wavelength#1050). The operator can
// only sweep that output past batch expiry, so the coin is expired, not lost:
// its value is still recoverable through the ordinary refresh path
// (wavelength#1000). Unlike confirmExitedVTXO the exit did NOT succeed, and
// unlike a terminal failure the value is NOT gone — so the VTXO is routed to
// the non-terminal ExpiredState (quarantined from coin selection, reclaimed by
// the next block epoch) rather than the terminal FailedState. When the actor is
// alive it drives the ExitConflictedEvent through the FSM; otherwise it
// re-materializes an expired actor from the persisted descriptor so a daemon
// that restarted mid-exit still reclaims the coin.
func (m *Manager) conflictExitedVTXO(ctx context.Context,
	req *ExitOutcomeNotification) fn.Result[ManagerResp] {

	// A recovery-only target (a non-standard exit policy, e.g. a vHTLC
	// refund) must never be reclaimed into the live coin set: it is a
	// swap-contract output, not spendable wallet liquidity, so refreshing
	// it into a round would be wrong. Hold it in UnilateralExit and let the
	// owning recovery subsystem decide the terminal outcome, mirroring
	// recoverExitedVTXO's recovery-only guard.
	if req.ExitPolicyKind.Valid() {
		m.logger(ctx).InfoS(ctx, "Holding recovery-only VTXO in exit "+
			"after source-batch conflict",
			slog.String("outpoint", req.Outpoint.String()),
			slog.String(
				"exit_policy_kind", string(req.ExitPolicyKind),
			),
			slog.String("reason", req.Reason),
		)

		return fn.Ok[ManagerResp](&ExitOutcomeResp{})
	}

	if actorRef, ok := m.actors[req.Outpoint]; ok {
		_, err := m.askVTXOActor(ctx, actorRef, &ExitConflictedEvent{
			Reason: req.Reason,
		}).Unpack()
		if err != nil {
			return fn.Err[ManagerResp](
				fmt.Errorf("ask exit-conflicted: %w", err),
			)
		}

		return fn.Ok[ManagerResp](&ExitOutcomeResp{})
	}

	// No live actor: re-materialize one in ExpiredState from the persisted
	// descriptor. This covers the restart case where an exiting VTXO was
	// not part of the live-recovery set, so no actor was spawned at Start.
	// Only act on a VTXO still in the exit state so a re-delivered conflict
	// cannot stomp a VTXO that has since been reissued or recovered.
	descriptor, err := m.cfg.Store.GetVTXO(ctx, req.Outpoint)
	if err != nil {
		return fn.Err[ManagerResp](
			fmt.Errorf("load vtxo for conflict: %w", err),
		)
	}
	if descriptor == nil || descriptor.Status != VTXOStatusUnilateralExit {
		return fn.Ok[ManagerResp](&ExitOutcomeResp{})
	}

	// Spawn the expired actor BEFORE persisting the status flip, mirroring
	// recoverExitedVTXO: the actor is what drives the reclaim, so if we
	// persisted Expired first and the spawn then failed, the VTXO would be
	// expired in the DB with nothing reclaiming it until the next restart.
	// A failed status write is re-converged by boot reconciliation (the
	// VTXO stays in unilateral-exit on disk, so the next boot re-drives
	// this).
	//
	// As in recoverExitedVTXO, the actor sees the current tip only once
	// our write is done, so a reclaim it starts on that tip cannot have
	// its status overwritten with Expired.
	descriptor.Status = VTXOStatusExpired

	ref, requestStartTip, err := m.spawnUnclassifiedVTXOActor(
		ctx, descriptor,
	)
	if err != nil {
		return fn.Err[ManagerResp](
			fmt.Errorf("respawn conflicted vtxo actor: %w", err),
		)
	}
	m.actors[req.Outpoint] = ref

	err = m.cfg.Store.UpdateVTXOStatus(
		ctx, req.Outpoint, VTXOStatusExpired,
	)
	requestStartTip(ctx)
	if err != nil {
		return fn.Err[ManagerResp](
			fmt.Errorf("persist expired status: %w", err),
		)
	}

	m.logger(ctx).InfoS(ctx, "Routed conflicted exit to expired reclaim",
		slog.String("outpoint", req.Outpoint.String()),
		slog.String("reason", req.Reason),
	)

	return fn.Ok[ManagerResp](&ExitOutcomeResp{})
}

// handleVTXOTerminated removes a VTXO actor from tracking when it reaches
// a terminal state (Forfeited, Failed, etc.).
func (m *Manager) handleVTXOTerminated(ctx context.Context,
	msg *round.VTXOTerminatedMsg) fn.Result[ManagerResp] {

	delete(m.actors, msg.Outpoint)
	delete(m.adoptedAutoRefreshRelays, msg.Outpoint)
	m.dropReserved(msg.Outpoint)

	m.logger(ctx).InfoS(ctx, "VTXO actor terminated",
		slog.String("outpoint", msg.Outpoint.String()),
		slog.String("final_state", msg.FinalState),
		slog.String("reason", msg.Reason),
	)

	if m.cfg.TerminalVTXOObserver != nil {
		err := m.cfg.TerminalVTXOObserver(ctx, msg.Outpoint)
		if err != nil {
			m.logger(ctx).WarnS(
				ctx,
				"Failed to notify terminal VTXO observer",
				err,
				slog.String("outpoint", msg.Outpoint.String()),
			)
		}
	}

	return fn.Ok[ManagerResp](&VTXOTerminatedResp{})
}

// handleRelayToRound forwards a VTXO actor's message to the round actor.
// The VTXO actor pre-builds the round-specific message
// (RefreshVTXORequest for the auto-expiry path, or
// ForfeitSignatureResponse during forfeit signing) and wraps it in
// RelayToRoundMsg. The manager just unwraps and forwards.
//
// Liveness guarantee: when a VTXO approaches expiry, the VTXO actor
// autonomously emits a ForfeitRequest (wrapped in RelayToRoundMsg) without
// requiring wallet input. The manager relays this immediately, ensuring
// cooperative action is attempted before critical expiry and remains the
// fallback at critical expiry while the backing wallet cannot execute the
// unilateral package. This default policy means safety does not depend on
// wallet reaction time or on entering an exit that cannot make progress.
// Auto-expiry forfeits intentionally bypass admission gating because
// the VTXO actor has already determined that cooperative action is
// urgent. The only deferral is during round-actor startup: the manager rolls
// back the reservation and the post-start reconcile re-drives urgent expiry
// work. Non-critical live refreshes retain their bounded retry cooldown.
func (m *Manager) handleRelayToRound(ctx context.Context,
	msg *RelayToRoundMsg) fn.Result[ManagerResp] {

	payload := msg.Payload
	var cohortMembers []autoRefreshCohortMember
	req, refresh := msg.Payload.(*round.RefreshVTXORequest)
	if refresh && req.Automatic && m.consumeAdoptedAutoRefreshRelay(req) {
		m.logger(ctx).DebugS(
			ctx,
			"Suppressed adopted automatic refresh leader relay",
			slog.String("outpoint", req.VTXOOutpoint.String()),
			slog.Int("trigger_height", int(req.TriggerHeight)),
		)

		return fn.Ok[ManagerResp](&RelayToRoundResp{})
	}
	if refresh && req.Automatic && m.roundStartupPending {
		m.rollbackForfeit(ctx, []wire.OutPoint{req.VTXOOutpoint})
		m.logger(ctx).DebugS(
			ctx,
			"Deferred automatic refresh until round actor startup "+
				"completes",
			slog.String("outpoint", req.VTXOOutpoint.String()),
			slog.Int("trigger_height", int(req.TriggerHeight)),
		)

		return fn.Ok[ManagerResp](&RelayToRoundResp{})
	}
	if refresh && req.Automatic && req.ExpandCohort {
		cohortMembers = m.coordinateAutoRefreshCohort(ctx, req)
		requests := make(
			[]*round.RefreshVTXORequest, 0, len(cohortMembers)+1,
		)
		for i := range cohortMembers {
			requests = append(requests, cohortMembers[i].request)
		}
		requests = append(requests, req)
		sort.Slice(requests, func(i, j int) bool {
			left := requests[i].VTXOOutpoint
			right := requests[j].VTXOOutpoint
			if cmp := bytes.Compare(
				left.Hash[:], right.Hash[:],
			); cmp != 0 {
				return cmp < 0
			}

			return left.Index < right.Index
		})
		payload = &round.RefreshVTXOCohortRequest{
			Requests: requests,
		}
	}

	// Relay messages can originate from async VTXO outbox work. The caller
	// context is only useful for enqueue cancellation, so detach before the
	// final round-actor handoff and let the destination actor lifecycle
	// decide whether the message can be accepted.
	notifyCtx := context.WithoutCancel(ctx)
	if err := m.cfg.RoundActor.Tell(notifyCtx, payload); err != nil {
		for i := range cohortMembers {
			member := cohortMembers[i]
			if member.adopted {
				m.forgetAdoptedAutoRefreshRelay(member.request)

				continue
			}
			m.releaseAutoRefreshCohortMember(
				ctx, member.ref, member.outpoint,
				req.VTXOOutpoint, member.generation,
			)
		}
		if refresh && req.Automatic {
			m.rollbackForfeit(
				ctx, []wire.OutPoint{req.VTXOOutpoint},
			)
		}
		m.logger(ctx).WarnS(ctx, "Failed to relay to round",
			err,
			slog.String(
				"payload_type", fmt.Sprintf("%T", payload),
			),
		)

		return fn.Err[ManagerResp](
			fmt.Errorf("relay to round: %w", err),
		)
	}

	// A successful handoff owns every member, not just pending leaders.
	// Retain the marker after consuming queued leader relays as well: later
	// cohorts can still observe these VTXOs in PendingForfeit at this
	// height.
	if refresh && req.Automatic {
		m.rememberAdoptedAutoRefreshRelay(req)
		for _, member := range cohortMembers {
			m.rememberAdoptedAutoRefreshRelay(member.request)
		}
	}

	return fn.Ok[ManagerResp](&RelayToRoundResp{})
}

// coordinateAutoRefreshCohort pulls eligible live siblings from the same
// batch into the initiating automatic refresh. Child transitions are driven
// with sequential Asks under one aggregate deadline before the leader reaches
// the round actor. Cohort members return their constructed request directly
// in the Ask response, avoiding recursive manager-mailbox re-entry.
//
// Cohort expansion is best-effort. A store or child failure must not delay the
// initiating VTXO's own maintenance attempt, and each child independently
// refuses stale, critical, reserved, or non-live requests.
//
//nolint:funlen
func (m *Manager) coordinateAutoRefreshCohort(ctx context.Context,
	req *round.RefreshVTXORequest) []autoRefreshCohortMember {

	if m.cfg.Store == nil || req.BatchExpiry <= 0 ||
		req.TriggerHeight <= 0 {
		return nil
	}

	m.autoRefreshCohortGeneration++
	generation := m.autoRefreshCohortGeneration

	cohortCtx := ctx
	cancel := func() {}
	if timeout := m.forfeitVTXOActorAskTimeout(); timeout > 0 {
		cohortCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()

	operatorKey, keyOK := m.autoRefreshCohortOperatorKey(
		cohortCtx, req,
	)
	if !keyOK {
		return nil
	}

	liveCandidates, err := m.cfg.Store.ListVTXOsByStatus(
		cohortCtx, VTXOStatusLive,
	)
	if err != nil {
		m.logger(ctx).WarnS(
			ctx,
			"Failed to list automatic refresh cohort",
			err,
			slog.String(
				"leader_outpoint", req.VTXOOutpoint.String(),
			),
			slog.Int("batch_expiry", int(req.BatchExpiry)),
		)

		return nil
	}
	pendingCandidates, pendingErr := m.cfg.Store.ListVTXOsByStatus(
		cohortCtx, VTXOStatusPendingForfeit,
	)
	if pendingErr != nil {
		m.logger(ctx).WarnS(
			ctx,
			"Failed to list pending automatic refresh cohort",
			pendingErr,
			slog.String(
				"leader_outpoint", req.VTXOOutpoint.String(),
			),
			slog.Int("batch_expiry", int(req.BatchExpiry)),
		)
	}

	eligible := make(
		[]autoRefreshCandidate, 0,
		len(liveCandidates)+len(pendingCandidates),
	)
	seen := make(map[wire.OutPoint]struct{}, cap(eligible))
	expiryConfig := m.cfg.ExpiryConfig
	relayed := m.adoptedAutoRefreshRelays
	height := req.TriggerHeight
	isAssetLeader := req.AssetRef != ""
	addCandidates := func(candidates []*Descriptor, pending bool) {
		for _, candidate := range candidates {
			if candidate == nil ||
				candidate.Outpoint == req.VTXOOutpoint ||
				candidate.BatchExpiry != req.BatchExpiry ||
				m.isReserved(candidate.Outpoint) {

				continue
			}
			isAssetCandidate := candidate.TaprootAssetRoot != nil
			if isAssetCandidate != isAssetLeader {
				continue
			}
			if isAssetCandidate && (expiryConfig == nil ||
				!expiryConfig.canAutoRefreshAsset(candidate) ||
				!strings.EqualFold(
					candidate.TaprootAssetRef, req.AssetRef,
				)) {

				continue
			}
			if pending && relayed[candidate.Outpoint] == height {
				continue
			}
			waitForFreeWindow := !pending &&
				expiryConfig.ShouldWaitForFreeRefreshWindow(
					candidate, req.TriggerHeight,
				)
			if waitForFreeWindow {
				continue
			}
			if _, ok := m.actors[candidate.Outpoint]; !ok {
				continue
			}
			if _, ok := seen[candidate.Outpoint]; ok {
				continue
			}
			seen[candidate.Outpoint] = struct{}{}

			eligible = append(eligible, autoRefreshCandidate{
				descriptor: candidate,
				pending:    pending,
			})
		}
	}
	addCandidates(pendingCandidates, true)
	addCandidates(liveCandidates, false)

	// Store iteration order must not choose which siblings fit the bounded
	// cohort or influence equal-value output ordering in the round.
	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].pending != eligible[j].pending {
			return eligible[i].pending
		}
		left := eligible[i].descriptor.Outpoint
		right := eligible[j].descriptor.Outpoint
		if cmp := bytes.Compare(left.Hash[:], right.Hash[:]); cmp != 0 {
			return cmp < 0
		}

		return left.Index < right.Index
	})

	// The leader consumes one slot. Overflow is deliberately left Live so
	// later threshold ticks can form another bounded cohort.
	declinedReservations := 0
	remaining := maxAutoRefreshCohortSize - 1
	members := make([]autoRefreshCohortMember, 0, remaining)
	for _, candidate := range eligible {
		if remaining <= 0 {
			break
		}
		if cohortCtx.Err() != nil {
			break
		}

		descriptor := candidate.descriptor
		ref := m.actors[descriptor.Outpoint]

		response, err := m.askForfeitVTXOActor(
			cohortCtx, ref, &CohortRefreshEvent{
				Height:         req.TriggerHeight,
				BatchExpiry:    req.BatchExpiry,
				LeaderOutpoint: req.VTXOOutpoint,
				Generation:     generation,
				OperatorKey:    operatorKey,
			},
		).Unpack()
		if err != nil {
			if errors.Is(err, ErrCohortReservationNotOwned) {
				declinedReservations++
			} else {
				m.logger(ctx).WarnS(
					ctx,
					"Automatic refresh cohort member "+
						"declined",
					err,
					slog.String(
						"outpoint",
						descriptor.Outpoint.String(),
					),
					slog.String(
						"leader_outpoint",
						req.VTXOOutpoint.String(),
					),
				)
			}
			m.releaseAutoRefreshCohortMember(
				ctx, ref, descriptor.Outpoint, req.VTXOOutpoint,
				generation,
			)

			if cohortCtx.Err() != nil {
				break
			}

			continue
		}

		transition, ok := response.(VTXOActorResponse)
		if !ok {
			continue
		}
		_, wasLive := transition.PriorState.(*LiveState)
		_, wasPending := transition.PriorState.(*PendingForfeitState)
		_, isPending := transition.NewState.(*PendingForfeitState)
		if (!wasLive && !wasPending) || !isPending {
			continue
		}
		if transition.RoundRequest == nil {
			m.releaseAutoRefreshCohortMember(
				ctx, ref, descriptor.Outpoint, req.VTXOOutpoint,
				generation,
			)

			continue
		}

		members = append(members, autoRefreshCohortMember{
			outpoint:   descriptor.Outpoint,
			ref:        ref,
			request:    transition.RoundRequest,
			adopted:    wasPending,
			generation: generation,
		})
		if wasPending {
			m.rememberAdoptedAutoRefreshRelay(
				transition.RoundRequest,
			)
		}
		remaining--
	}

	m.logger(ctx).InfoS(ctx, "Coordinated automatic refresh cohort",
		slog.String("leader_outpoint", req.VTXOOutpoint.String()),
		slog.Int("batch_expiry", int(req.BatchExpiry)),
		slog.Int("trigger_height", int(req.TriggerHeight)),
		slog.Int("cohort_members_reserved", len(members)),
		slog.Int("cohort_size", len(members)+1),
		slog.Int("cohort_limit", maxAutoRefreshCohortSize),
		slog.Bool("deadline_exhausted", cohortCtx.Err() != nil),
	)

	if declinedReservations > 0 {
		m.logger(ctx).DebugS(
			ctx,
			"Automatic refresh cohort skipped reserved candidates",
			slog.Int("skipped", declinedReservations),
			slog.String(
				"leader_outpoint", req.VTXOOutpoint.String(),
			),
		)
	}

	return members
}

// autoRefreshCohortOperatorKey returns one operator-key snapshot for every
// sibling in a cohort. A leader normally carries the key used to build its
// own replacement policy; the fallback covers direct and legacy callers.
func (m *Manager) autoRefreshCohortOperatorKey(ctx context.Context,
	req *round.RefreshVTXORequest) (*btcec.PublicKey, bool) {

	if req.OperatorKey != nil || m.cfg.FetchOperatorKey == nil {
		return req.OperatorKey, true
	}

	operatorKey, err := m.cfg.FetchOperatorKey(ctx)
	if err == nil && operatorKey != nil {
		return operatorKey, true
	}
	if err == nil {
		err = fmt.Errorf("nil operator key returned")
	}
	m.logger(ctx).WarnS(
		ctx,
		"Failed to snapshot automatic refresh cohort terms",
		err,
		slog.String("leader_outpoint", req.VTXOOutpoint.String()),
	)

	return nil, false
}

// rememberAdoptedAutoRefreshRelay records a same-block leader relay that is
// already represented in the atomic cohort about to reach the round actor.
func (m *Manager) rememberAdoptedAutoRefreshRelay(
	req *round.RefreshVTXORequest) {

	if m.adoptedAutoRefreshRelays == nil {
		m.adoptedAutoRefreshRelays = make(map[wire.OutPoint]int32)
	}
	m.adoptedAutoRefreshRelays[req.VTXOOutpoint] = req.TriggerHeight
}

// forgetAdoptedAutoRefreshRelay lets the original queued leader relay retry
// when the aggregate manager-to-round handoff itself failed.
func (m *Manager) forgetAdoptedAutoRefreshRelay(req *round.RefreshVTXORequest) {
	if trigger, ok := m.adoptedAutoRefreshRelays[req.VTXOOutpoint]; ok &&
		trigger == req.TriggerHeight {

		delete(m.adoptedAutoRefreshRelays, req.VTXOOutpoint)
	}
}

// consumeAdoptedAutoRefreshRelay suppresses a same-height delivery already
// represented by an earlier handoff. Keep the marker to prevent re-adoption;
// a later trigger height and restart can retry a released claim.
func (m *Manager) consumeAdoptedAutoRefreshRelay(
	req *round.RefreshVTXORequest) bool {

	trigger, ok := m.adoptedAutoRefreshRelays[req.VTXOOutpoint]
	if !ok || trigger != req.TriggerHeight {
		return false
	}

	return true
}

// releaseAutoRefreshCohortMember queues a sibling rollback after an ambiguous
// Ask result or failed round relay. Per-actor mailbox FIFO makes the release
// land after any timed-out cohort transition that may still finish. The
// enqueue gets a fresh bounded context because the aggregate discovery
// deadline may already have expired.
func (m *Manager) releaseAutoRefreshCohortMember(ctx context.Context,
	ref VTXOActorRef, outpoint, leaderOutpoint wire.OutPoint,
	generation uint64) {

	rollbackCtx, cancel := m.rollbackContext(ctx)
	defer cancel()

	err := ref.Tell(rollbackCtx, &CohortRefreshReleaseEvent{
		LeaderOutpoint: leaderOutpoint,
		Generation:     generation,
	})
	if err == nil {
		return
	}

	m.logger(ctx).WarnS(
		ctx,
		"Failed to release automatic refresh cohort member",
		err,
		slog.String("outpoint", outpoint.String()),
	)
}

// spawnVTXOActor creates a new VTXO FSM actor.
// respawnActorFromStore self-heals a live-in-DB but actorless VTXO by
// spawning its actor from the persisted descriptor. The materialized-VTXO
// notification that normally spawns the actor is delivered asynchronously
// after the producing session's commit, so a coin selection racing that
// window (or a notification lost to a crash before the next restart) can
// observe the committed row before the actor exists. The row is the source
// of truth; a missing actor must never make the liquidity unusable. Runs on
// the manager goroutine, so the actors map mutation is safe.
func (m *Manager) respawnActorFromStore(ctx context.Context,
	outpoint wire.OutPoint) (VTXOActorRef, error) {

	desc, err := m.cfg.Store.GetVTXO(ctx, outpoint)
	if err != nil {
		return nil, fmt.Errorf("load descriptor: %w", err)
	}

	// Only a Live row is a valid selection candidate; anything else means
	// the candidate list went stale between the listing and this reserve,
	// which the caller handles as a normal reservation failure.
	if desc.Status != VTXOStatusLive {
		return nil, fmt.Errorf("descriptor status %v is not live",
			desc.Status)
	}

	ref, err := m.spawnVTXOActor(ctx, desc)
	if err != nil {
		return nil, fmt.Errorf("respawn actor: %w", err)
	}

	m.actors[outpoint] = ref

	m.logger(ctx).InfoS(ctx, "Respawned VTXO actor from store during "+
		"selection",
		slog.String("outpoint", outpoint.String()),
		slog.Int64("amount", int64(desc.Amount)),
	)

	return ref, nil
}

// spawnVTXOActor creates and starts the per-outpoint actor with the manager's
// shared expiry, funding-assessment, round, wallet, and persistence seams,
// then has it classify its expiry at the current tip. A start failure
// removes the actor registration before returning.
func (m *Manager) spawnVTXOActor(ctx context.Context, vtxo *Descriptor) (
	VTXOActorRef, error) {

	ref, requestStartTip, err := m.spawnUnclassifiedVTXOActor(ctx, vtxo)
	if err != nil {
		return ref, err
	}

	requestStartTip(ctx)

	return ref, nil
}

// spawnUnclassifiedVTXOActor is spawnVTXOActor without the current tip ask,
// which it returns for the caller to send instead. A caller that persists
// the VTXO's status after spawning its actor must send the ask only once
// that write is done: the answer can make the actor persist a status of its
// own, and a later manager write would overwrite it, leaving the store
// disagreeing with an actor that will not write again.
func (m *Manager) spawnUnclassifiedVTXOActor(ctx context.Context,
	vtxo *Descriptor) (VTXOActorRef, func(context.Context), error) {

	if !m.cfg.ExpiryConfig.CanReserveMaxPaymentCLTV(vtxo) {
		logger := m.logger(ctx)
		logger.InfoS(ctx, "Payment CLTV reserve exceeds useful "+
			"batch lifetime; using base refresh policy",
			slog.String("outpoint", vtxo.Outpoint.String()),
			slog.Int(
				"max_payment_cltv",
				int(m.cfg.ExpiryConfig.MaxPaymentCLTV),
			),
			slog.Int(
				"batch_lifetime", int(
					vtxo.BatchExpiry-vtxo.CreatedHeight,
				),
			),
		)
	}

	actorID := fmt.Sprintf("vtxo.%s", vtxo.Outpoint.String())
	serviceKey := VTXOActorServiceKey(vtxo.Outpoint)

	actorCfg := &VTXOActorConfig{
		VTXO:                     vtxo,
		Store:                    m.cfg.Store,
		Wallet:                   m.cfg.Wallet,
		ChainSource:              m.cfg.ChainSource,
		ChainParams:              m.cfg.ChainParams,
		ExpiryConfig:             m.cfg.ExpiryConfig,
		RepairCreatedHeight:      m.cfg.RepairCreatedHeight,
		Log:                      m.cfg.Log,
		ChainResolver:            m.cfg.ChainResolver,
		Manager:                  m.managerRef,
		TimeoutActor:             m.cfg.TimeoutActor,
		LedgerSink:               m.cfg.LedgerSink,
		RefreshFeeQuoter:         m.cfg.RefreshFeeQuoter,
		CriticalExitAssessor:     m.cfg.CriticalExitAssessor,
		FetchOperatorKey:         m.cfg.FetchOperatorKey,
		ForfeitParticipantSigner: m.cfg.ForfeitParticipantSigner,
	}

	vtxoActor := NewVTXOActor(ctx, actorCfg)

	// A terminal actor has no expiry left to classify. Read its state
	// before spawning, while the actor's goroutine cannot touch it yet.
	requestStartTip := vtxoActor.requestStartTip
	if vtxoActor.state.IsTerminal() {
		requestStartTip = func(context.Context) {}
	}

	ref := serviceKey.Spawn(m.cfg.ActorSystem, actorID, vtxoActor)

	// Start the actor to subscribe to block epochs. ActorRef embeds
	// TellOnlyRef so we can use it directly.
	if err := vtxoActor.Start(ctx, ref); err != nil {
		// Stop the spawned actor to prevent a zombie actor in the
		// system.
		m.cfg.ActorSystem.StopAndRemoveActor(actorID)

		return ref, nil, fmt.Errorf("start vtxo actor: %w", err)
	}

	return ref, requestStartTip, nil
}

// =============================================================================
// Spend admission handlers
// =============================================================================

// reserveParams bundles the per-caller differences for
// selectAndReserveVTXOs so the shared coin-selection + reservation
// logic does not need to be duplicated.
type reserveParams struct {
	targetAmount    btcutil.Amount
	minChangeAmount btcutil.Amount
	exactOutpoints  []wire.OutPoint
	reserveEvent    actormsg.VTXOActorMsg
	rollback        func(ctx context.Context, ops []wire.OutPoint)
	ask             func(context.Context, VTXOActorRef,
		actormsg.VTXOActorMsg) fn.Result[actormsg.VTXOActorResp]
	label string

	// detached delivers the reservation tell-style: the manager marks
	// the outpoint in its in-memory reservation map, issues the Ask, and
	// observes the child's future via OnComplete instead of awaiting it,
	// so the manager turn never blocks on the per-input FSM write
	// transaction. The spend path enables this; the forfeit path keeps
	// the synchronous ask because round participation wants the durable
	// state settled before it proceeds.
	detached bool
}

// selectAndReserveVTXOs selects the requested liquidity and reserves each VTXO
// by sending reserveEvent to its actor. On partial failure the rollback
// function is called for already-reserved outpoints.
func (m *Manager) selectAndReserveVTXOs(ctx context.Context, p reserveParams) (
	[]SelectedVTXO, btcutil.Amount, error) {

	if p.targetAmount <= 0 {
		return nil, 0, fmt.Errorf("target amount must be positive")
	}

	// List live candidates from the store via the lightweight selection
	// projection: selection only consumes outpoint, amount, and pkScript,
	// so there is no reason to decode full descriptors (taproot script
	// reconstruction, policy decode, ancestry load) on this per-payment
	// path. The projection rows are wrapped as minimal descriptors so the
	// shared largest-first machinery below stays unchanged; these partial
	// descriptors never escape this function (the response carries
	// SelectedVTXO projections built from the same three fields).
	rows, err := m.cfg.Store.ListSelectionCandidatesByStatus(
		ctx, VTXOStatusLive,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list live vtxos: %w", err)
	}

	// Wrap the lightweight projection rows as minimal descriptors so the
	// shared largest-first selector can consume them without decoding full
	// descriptors. These partial descriptors never escape this function.
	//
	// The in-memory reservation map gates admission ahead of the durable
	// status: a detached spend reservation's Spending write may still be
	// in flight, so a row can read Live here while the outpoint is
	// already owned by a spend session. Both the spend and the forfeit
	// selection paths funnel through this filter.
	candidates := make([]*Descriptor, 0, len(rows))
	for _, row := range rows {
		if m.isReserved(row.Outpoint) {
			continue
		}

		candidates = append(candidates, &Descriptor{
			Outpoint: row.Outpoint,
			Amount:   row.Amount,
			PkScript: row.PkScript,
			Status:   VTXOStatusLive,
		})
	}

	selected, err := m.selectReservationCandidates(ctx, candidates, p)
	if err != nil {
		return nil, 0, err
	}

	// Reserve each selected VTXO via its actor. Track successfully
	// reserved outpoints so we can roll back on partial failure, and the
	// per-outpoint reservation epoch so the response can echo it (the
	// spend that owns it later presents it on release; see
	// handleReleaseSpend).
	var reserved []wire.OutPoint
	epochs := make(map[wire.OutPoint]uint64)
	for _, vtxo := range selected {
		ref, ok := m.actors[vtxo.Outpoint]
		if !ok {
			// The row is committed Live but the actor is not
			// resident yet: the materialized-VTXO notification is
			// delivered asynchronously after the OOR session's
			// commit, so a selection racing that window (or a
			// notification lost to a crash) sees the row before
			// the actor. The store row is the source of truth, so
			// self-heal by spawning the actor from it instead of
			// failing the payment.
			lazyRef, err := m.respawnActorFromStore(
				ctx, vtxo.Outpoint,
			)
			if err != nil {
				p.rollback(ctx, reserved)

				return nil, 0, fmt.Errorf("no actor for "+
					"outpoint %s: %w", vtxo.Outpoint, err)
			}

			ref = lazyRef
		}

		// Detached (spend) path: mark the in-memory reservation and
		// hand the FSM event to the child without awaiting its write
		// transaction. The outcome is observed asynchronously; a
		// failed reservation hops back as a manager message that
		// drops the mark, and the owning session's spend then fails
		// at signing/submit and retries through the normal machinery.
		if p.detached {
			epoch := m.markReserved(vtxo.Outpoint)
			epochs[vtxo.Outpoint] = epoch
			m.detachedReserve(
				ctx, ref, vtxo.Outpoint, epoch, p.reserveEvent,
				p.label,
			)

			reserved = append(reserved, vtxo.Outpoint)

			continue
		}

		result := p.ask(ctx, ref, p.reserveEvent)
		if _, err := result.Unpack(); err != nil {
			m.logger(ctx).WarnS(
				ctx, p.label+" reserve failed", err,
				slog.String(
					"outpoint", vtxo.Outpoint.String(),
				),
			)
			p.rollback(ctx, reserved)

			// The common post-selection failure is that another
			// actor turn already moved this candidate out of
			// LiveState while the store view was stale. Treat it as
			// locked liquidity so callers can retry; unexpected
			// actor/infrastructure errors remain wrapped inside the
			// returned error for logs.
			return nil, 0, fmt.Errorf("%w: reserve %s %s: %w",
				ErrVTXOLiquidityLocked, p.label, vtxo.Outpoint,
				err)
		}

		reserved = append(reserved, vtxo.Outpoint)
	}

	// Build the result with selected VTXO details.
	var (
		selectedVTXOs []SelectedVTXO
		totalSelected btcutil.Amount
	)
	for _, vtxo := range selected {
		selectedVTXOs = append(selectedVTXOs, SelectedVTXO{
			Outpoint:     vtxo.Outpoint,
			Amount:       vtxo.Amount,
			PkScript:     vtxo.PkScript,
			ReserveEpoch: epochs[vtxo.Outpoint],
		})
		totalSelected += vtxo.Amount
	}

	m.logger(ctx).InfoS(ctx, "Reserved VTXOs for "+p.label,
		slog.Int("count", len(selected)),
		slog.Int64("total", int64(totalSelected)),
		slog.Int64("target", int64(p.targetAmount)),
	)

	return selectedVTXOs, totalSelected, nil
}

// selectReservationCandidates returns either the caller's exact managed
// VTXOs or a largest-first selection that covers the requested amount.
func (m *Manager) selectReservationCandidates(ctx context.Context,
	candidates []*Descriptor, p reserveParams) ([]*Descriptor, error) {

	if len(p.exactOutpoints) > 0 {
		return m.selectExactReservationCandidates(ctx, candidates, p)
	}

	// Run largest-first selection through the shared selector. Map its
	// typed outcomes back onto the manager's liquidity diagnostics: a
	// dust-change rejection is reported verbatim, while any shortfall
	// (including an empty candidate set) is refined into the
	// locked-vs-absent distinction.
	res, err := coinselect.LargestFirst(
		candidates, func(d *Descriptor) btcutil.Amount {
			return d.Amount
		}, coinselect.Request{
			Target:    p.targetAmount,
			MinChange: p.minChangeAmount,
		},
	)
	switch {
	case errors.Is(err, coinselect.ErrChangeBelowMin):
		change := res.Total - p.targetAmount

		return nil, fmt.Errorf("%w: change %d is below minimum change "+
			"amount %d", ErrChangeBelowMin, change,
			p.minChangeAmount)

	case errors.Is(err, coinselect.ErrSelectionShortfall),
		errors.Is(err, coinselect.ErrNoCandidates):
		return nil, m.insufficientLiquidityError(ctx, candidates, p)

	case err != nil:
		return nil, err
	}

	return res.Selected, nil
}

// selectExactReservationCandidates validates and returns exact managed inputs
// without substituting other wallet liquidity.
func (m *Manager) selectExactReservationCandidates(ctx context.Context,
	candidates []*Descriptor, p reserveParams) ([]*Descriptor, error) {

	byOutpoint := make(map[wire.OutPoint]*Descriptor, len(candidates))
	for _, candidate := range candidates {
		byOutpoint[candidate.Outpoint] = candidate
	}

	selected := make([]*Descriptor, 0, len(p.exactOutpoints))
	seen := make(map[wire.OutPoint]struct{}, len(p.exactOutpoints))
	var total btcutil.Amount
	for _, op := range p.exactOutpoints {
		if _, ok := seen[op]; ok {
			return nil, fmt.Errorf("duplicate exact spend "+
				"outpoint %s", op)
		}
		seen[op] = struct{}{}

		if m.isReserved(op) {
			return nil, fmt.Errorf("%w: exact spend outpoint %s "+
				"is already reserved", ErrVTXOLiquidityLocked,
				op)
		}

		candidate, ok := byOutpoint[op]
		if !ok {
			return nil, m.exactSpendUnavailableError(ctx, op)
		}

		selected = append(selected, candidate)
		total += candidate.Amount
	}

	if total < p.targetAmount {
		return nil, fmt.Errorf("%w: exact inputs total %d, need %d",
			ErrInsufficientSpendableFunds, total, p.targetAmount)
	}

	change := total - p.targetAmount
	if change > 0 && change < p.minChangeAmount {
		return nil, fmt.Errorf("%w: change %d is below minimum change "+
			"amount %d", ErrChangeBelowMin, change,
			p.minChangeAmount)
	}

	return selected, nil
}

// exactSpendUnavailableError distinguishes a temporarily locked exact input
// from one that is terminal, expired, or unknown. The live selection
// projection cannot make that distinction because it excludes every non-live
// status before exact-input matching.
func (m *Manager) exactSpendUnavailableError(ctx context.Context,
	op wire.OutPoint) error {

	desc, err := m.cfg.Store.GetVTXO(ctx, op)
	switch {
	case errors.Is(err, ErrVTXONotFound), desc == nil && err == nil:
		return fmt.Errorf("%w: exact spend outpoint %s is unknown",
			ErrInsufficientSpendableFunds, op)

	case err != nil:
		return fmt.Errorf("look up exact spend outpoint %s: %w", op,
			err)
	}

	if desc.TaprootAssetRoot != nil {
		return ErrAssetVTXORequiresTransition
	}

	switch desc.Status {
	case VTXOStatusLive, VTXOStatusPendingForfeit,
		VTXOStatusForfeiting, VTXOStatusSpending:
		return fmt.Errorf("%w: exact spend outpoint %s has status %s",
			ErrVTXOLiquidityLocked, op, desc.Status)

	case VTXOStatusForfeited, VTXOStatusSpent,
		VTXOStatusUnilateralExit, VTXOStatusFailed,
		VTXOStatusExpired, VTXOStatusRecoveryOnly:
		return fmt.Errorf("%w: exact spend outpoint %s has status %s",
			ErrInsufficientSpendableFunds, op, desc.Status)
	}

	return fmt.Errorf("%w: exact spend outpoint %s has unknown status %d",
		ErrInsufficientSpendableFunds, op, desc.Status)
}

// insufficientLiquidityError distinguishes a true spendable-funds shortfall
// from liquidity that is present but unavailable because another operation has
// already moved it out of LiveState.
func (m *Manager) insufficientLiquidityError(ctx context.Context,
	liveCandidates []*Descriptor, p reserveParams) error {

	liveTotal := SumBalance(liveCandidates)

	nonTerminal, err := m.cfg.Store.ListLiveVTXOs(ctx)
	if err != nil {
		return fmt.Errorf("classify liquidity: %w", err)
	}

	var lockedTotal btcutil.Amount
	for _, desc := range nonTerminal {
		if desc == nil || desc.TaprootAssetRoot != nil {
			continue
		}

		if desc.Status == VTXOStatusLive {
			continue
		}

		lockedTotal += desc.Amount
	}

	if lockedTotal > 0 && liveTotal+lockedTotal >= p.targetAmount {
		return fmt.Errorf("%w: need %d, spendable %d, locked %d",
			ErrVTXOLiquidityLocked, p.targetAmount, liveTotal,
			lockedTotal)
	}

	return fmt.Errorf("%w: need %d, spendable %d",
		ErrInsufficientSpendableFunds, p.targetAmount, liveTotal)
}

// handleSelectAndReserveSpend selects or resolves exact VTXOs and reserves
// them for an OOR spend by sending each actor SpendReserveEvent.
func (m *Manager) handleSelectAndReserveSpend(ctx context.Context,
	req *SelectAndReserveSpendRequest) fn.Result[ManagerResp] {

	vtxos, total, err := m.selectAndReserveVTXOs(ctx, reserveParams{
		targetAmount:    req.TargetAmount,
		minChangeAmount: req.MinChangeAmount,
		exactOutpoints:  req.Outpoints,
		reserveEvent:    &SpendReserveEvent{},
		rollback:        m.rollbackSpend,
		ask:             m.askVTXOActor,
		label:           "spend",
		detached:        true,
	})
	if err != nil {
		return fn.Err[ManagerResp](err)
	}

	return fn.Ok[ManagerResp](&SelectAndReserveSpendResponse{
		SelectedVTXOs: vtxos,
		TotalSelected: total,
	})
}

// rollbackSpend sends SpendReleasedEvent to all previously reserved VTXOs.
// This is best-effort: errors are logged but do not propagate.
func (m *Manager) rollbackSpend(ctx context.Context,
	outpoints []wire.OutPoint) {

	rollbackCtx, cancel := m.rollbackContext(ctx)
	defer cancel()

	for _, op := range outpoints {
		// Per-actor mailbox FIFO guarantees the release lands after
		// any detached reserve already queued for the same actor, so
		// dropping the in-memory mark here cannot resurrect a
		// half-reserved outpoint.
		m.dropReserved(op)

		ref, ok := m.actors[op]
		if !ok {
			continue
		}

		result := m.askVTXOActor(
			rollbackCtx, ref, &SpendReleasedEvent{},
		)
		if _, err := result.Unpack(); err != nil {
			m.logger(ctx).WarnS(ctx, "Spend rollback failed",
				err,
				slog.String("outpoint", op.String()),
			)
		}
	}
}

// sweepOrphanedReservations releases Spending VTXOs that have no live
// reservation row. A reservation row exists IFF the owning spend session was
// durably checkpointed, and a checkpointed session is always restored+resumed
// on restart; so a Spending VTXO with no row is provably orphaned (its spend
// died before checkpointing) and is safe to release back to LiveState.
//
// The sweep is conservative: if the reservation list cannot be read it aborts
// without releasing anything, because releasing on incomplete information could
// free a VTXO that an in-flight spend still owns.
func (m *Manager) sweepOrphanedReservations(ctx context.Context) {
	if m.cfg.ReservationStore == nil {
		return
	}

	spending, err := m.cfg.Store.ListVTXOsByStatus(
		ctx, VTXOStatusSpending,
	)
	if err != nil {
		m.logger(ctx).ErrorS(
			ctx,
			"Reservation sweep: list Spending VTXOs failed",
			err,
		)

		return
	}

	// Note: do not early-return when there are no Spending VTXOs. The
	// reverse-direction recovery below re-drives reservation rows whose
	// VTXO is still Live (the owning session checkpointed its reservation
	// but the detached SpendingState write never landed before the
	// shutdown). In exactly that case the spending set is empty, so a
	// len(spending) == 0 short-circuit here would skip recovery and leave
	// the live input selectable by another spend.
	reserved, err := m.cfg.ReservationStore.ListReservedOutpoints(ctx)
	if err != nil {
		// Never release on incomplete info: an unreadable reservation
		// list could otherwise free a VTXO an in-flight spend owns.
		m.logger(ctx).ErrorS(
			ctx,
			"Reservation sweep aborted: list reservations failed",
			err,
		)

		return
	}

	reservedSet := fn.NewSet(reserved...)

	var released int
	for _, desc := range spending {
		op := desc.Outpoint
		if reservedSet.Contains(op) {
			continue
		}

		ref, ok := m.actors[op]
		if !ok {
			m.logger(ctx).WarnS(ctx,
				"Reservation sweep: no actor for orphaned "+
					"Spending VTXO", nil,
				slog.String("outpoint", op.String()),
			)

			continue
		}

		result := m.askVTXOActor(ctx, ref, &SpendReleasedEvent{})
		if _, err := result.Unpack(); err != nil {
			m.logger(ctx).WarnS(
				ctx,
				"Reservation sweep: release failed",
				err,
				slog.String("outpoint", op.String()),
			)

			continue
		}

		// Refresh the recovery-time liveDescriptors snapshot so the
		// released VTXO no longer reads as Spending (see
		// markDescriptorLive).
		m.markDescriptorLive(op)

		released++
	}

	// Reverse direction: a reservation row whose VTXO row is NOT in
	// SpendingState means the owning session checkpointed but the
	// detached Spending status write never landed before the shutdown.
	// The session resumes on this boot and still owns the input, so
	// re-mark the in-memory reservation and re-drive the reserve event
	// to converge the durable status. Without this, a restarted daemon
	// could select an input an in-flight session owns.
	spendingSet := fn.NewSet[wire.OutPoint]()
	for _, desc := range spending {
		spendingSet.Add(desc.Outpoint)
	}

	var redriven int
	for _, op := range reserved {
		if spendingSet.Contains(op) {
			continue
		}

		ref, ok := m.actors[op]
		if !ok {
			// Terminal row (the spend completed) or unknown; the
			// owning session's completion path reconciles it.
			continue
		}

		// Re-mark with an UNKNOWN epoch (0), not a fresh one. The sweep
		// cannot recover the epoch the resumed session persisted, so a
		// fresh mark would not match it, and the session's later
		// release would be wrongly refused as superseded and the coin
		// stranded. Admission only tests presence (isReserved), and the
		// sweep's Tell carries no failure hop-back, so nothing needs
		// the real epoch here; the release guard treats a zero mark as
		// "owner unknown, do not refuse" (while durable cross-restart
		// ownership is checked against spending_reservations before
		// calling into the manager).
		m.markReservedUnknown(op)

		reserveEvt := &SpendReserveEvent{AllowAssetTransition: true}
		if err := ref.Tell(ctx, reserveEvt); err != nil {
			m.logger(ctx).WarnS(
				ctx,
				"Reservation sweep: re-drive reserve failed",
				err,
				slog.String("outpoint", op.String()),
			)
		}

		redriven++
	}

	m.logger(ctx).InfoS(ctx, "Reservation sweep complete",
		slog.Int("spending", len(spending)),
		slog.Int("reserved", len(reserved)),
		slog.Int("released", released),
		slog.Int("redriven", redriven),
	)
}

// releaseOrphanedForfeits returns VTXOs stranded before the durable round
// checkpoint back to LiveState at startup. A VTXO enters PendingForfeitState
// when an in-flight cooperative round (refresh, leave, or directed send)
// reserves it as a forfeit input. That reservation is owned by the round FSM,
// which is in-memory only: temp rounds are never persisted, and the rounds
// table is not written until InputSigSentState, the point of no return. A
// daemon that restarts while a round sits in any pre-signing state therefore
// loses the FSM that would have released the reservation on failure
// (round.releaseForfeitsOnFailure), leaving the VTXO orphaned in
// PendingForfeitState with no path back to Live.
//
// Any VTXO found in PendingForfeitState at startup is provably orphaned.
// Forfeit signatures are only submitted on the PendingForfeit -> Forfeiting
// transition, so a still-PendingForfeit VTXO has leaked no signature and the
// operator cannot broadcast a forfeit; returning it to LiveState is safe and
// cannot double-spend. A Forfeiting VTXO may also be pre-checkpoint: actors
// persist that state while collecting signatures, before the round persists
// InputSigSent and hands the signatures to the operator. Such a VTXO is
// released only when its forfeit-round binding is present and the durable
// lookup explicitly proves that no checkpoint row exists. Missing bindings
// and lookup errors retain the VTXO, as do all checkpointed rounds.
func (m *Manager) releaseOrphanedForfeits(ctx context.Context) {
	pending, err := m.cfg.Store.ListVTXOsByStatus(
		ctx, VTXOStatusPendingForfeit,
	)
	if err != nil {
		m.logger(ctx).ErrorS(
			ctx,
			"Forfeit sweep: list PendingForfeit VTXOs failed",
			err,
		)

		return
	}

	var released int
	for _, desc := range pending {
		op := desc.Outpoint

		ref, ok := m.actors[op]
		if !ok {
			m.logger(ctx).WarnS(ctx,
				"Forfeit sweep: no actor for orphaned "+
					"PendingForfeit VTXO", nil,
				slog.String("outpoint", op.String()),
			)

			continue
		}

		// Bound the ask so a single wedged child actor cannot stall the
		// daemon's startup critical path indefinitely; this matches
		// every other forfeit-path ask in the manager.
		result := m.askForfeitVTXOActor(
			ctx, ref, &ForfeitReleasedEvent{},
		)
		if _, err := result.Unpack(); err != nil {
			m.logger(ctx).WarnS(
				ctx,
				"Forfeit sweep: release failed",
				err,
				slog.String("outpoint", op.String()),
			)

			continue
		}

		// The release flipped the actor and DB status to Live, but the
		// liveDescriptors snapshot was captured during actor recovery
		// before this sweep ran. Refresh it so downstream consumers
		// such as the fraud-watch restore do not see the stale
		// PendingForfeit status and skip the now-live VTXO.
		m.markDescriptorLive(op)

		released++
	}

	m.logger(ctx).InfoS(ctx, "Forfeit sweep complete",
		slog.Int("pending_forfeit", len(pending)),
		slog.Int("released", released),
	)

	m.releasePreCheckpointForfeits(ctx)
}

// releasePreCheckpointForfeits releases recovered Forfeiting VTXOs only when
// durable storage positively proves their consuming round never reached the
// InputSigSent checkpoint or was retired as dead. Every ambiguous case is
// retained.
func (m *Manager) releasePreCheckpointForfeits(ctx context.Context) {
	lookup := m.cfg.HasForfeitRoundCheckpoint
	if lookup == nil {
		return
	}

	forfeiting, err := m.cfg.Store.ListVTXOsByStatus(
		ctx, VTXOStatusForfeiting,
	)
	if err != nil {
		m.logger(ctx).WarnS(
			ctx,
			"Forfeit sweep: list Forfeiting VTXOs failed",
			err,
		)

		return
	}

	var released int
	for _, desc := range forfeiting {
		op := desc.Outpoint
		if desc.ForfeitRoundID == "" {
			m.logger(ctx).WarnS(
				ctx,
				"Forfeit sweep: missing forfeit round binding",
				nil,
				slog.String("outpoint", op.String()),
			)

			continue
		}

		checkpointed, err := lookup(ctx, desc.ForfeitRoundID)
		if err != nil {
			m.logger(ctx).WarnS(
				ctx,
				"Forfeit sweep: checkpoint lookup failed",
				err,
				slog.String("outpoint", op.String()),
				slog.String("round_id", desc.ForfeitRoundID),
			)

			continue
		}
		if checkpointed {
			continue
		}

		ref, ok := m.actors[op]
		if !ok {
			m.logger(ctx).WarnS(
				ctx,
				"Forfeit sweep: no actor for pre-checkpoint "+
					"Forfeiting VTXO", nil,
				slog.String("outpoint", op.String()),
			)

			continue
		}

		result := m.askForfeitVTXOActor(
			ctx, ref, &ForfeitReleasedEvent{
				RoundID: desc.ForfeitRoundID,
			},
		)
		if _, err := result.Unpack(); err != nil {
			m.logger(ctx).WarnS(
				ctx,
				"Forfeit sweep: pre-checkpoint release failed",
				err,
				slog.String("outpoint", op.String()),
			)

			continue
		}

		m.markDescriptorLive(op)
		released++
	}

	m.logger(ctx).InfoS(ctx, "Pre-checkpoint forfeit sweep complete",
		slog.Int("forfeiting", len(forfeiting)),
		slog.Int("released", released),
	)
}

// markDescriptorLive updates the cached liveDescriptors snapshot so a VTXO that
// a startup sweep returned to LiveState is reported with its true status. The
// snapshot is captured during actor recovery, before the sweeps run, so without
// this refresh a released VTXO would still read with its pre-sweep status
// (PendingForfeit or Spending). Consumers that key on status would then act on
// stale data: the fraud-watch restore, for one, skips any descriptor whose
// status is not Live and would leave a swept OOR VTXO's ancestor spend watches
// un-armed. The entries are pointers into the same descriptors the snapshot
// shares, so mutating Status in place is visible to every reader.
func (m *Manager) markDescriptorLive(op wire.OutPoint) {
	for _, desc := range m.liveDescriptors {
		if desc.Outpoint == op {
			desc.Status = VTXOStatusLive

			return
		}
	}
}

// handleReleaseSpend releases ordinary VTXOs back to LiveState and leaves
// application-owned outputs recovery-only. All outpoints are attempted even
// if some fail, and errors are aggregated. This prevents a single
// failure from leaving the remaining VTXOs permanently locked.
func (m *Manager) handleReleaseSpend(ctx context.Context,
	req *ReleaseSpendRequest) fn.Result[ManagerResp] {

	outpoints := dedupOutpoints(req.Outpoints)

	var (
		released int
		errs     []error
	)
	for _, op := range outpoints {
		// Refuse a release only when a LIVE in-memory reservation names
		// a DIFFERENT epoch than the one the caller held: that means
		// this reservation was superseded by a newer owner that
		// reserved the coin in the current process (including when a
		// stale release carries an epoch persisted by a prior process),
		// so honouring the stale release would return a coin the newer
		// owner is spending to the live set. Everything else releases:
		//
		//   - a zero epoch is "unknown" (a pre-upgrade snapshot with no
		//     epoch record, or a manual unlock), so it releases
		//     unconditionally, matching the pre-epoch behaviour;
		//   - no live reservation (!ok) means the manager restarted and
		//     the in-memory map has not been repopulated for this coin
		//     (the orphan sweep skips Spending rows), so a legitimate
		//     resumed session's release must still be honoured rather
		//     than stranding the coin in Spending forever.
		if epoch := req.ReserveEpochs[op]; epoch != 0 {
			if cur, ok := m.reserved[op]; ok && cur != 0 &&
				cur != epoch {

				m.logger(ctx).InfoS(ctx, "Refusing "+
					"stale spend release; "+
					"reservation superseded",
					slog.String(
						"outpoint", op.String(),
					),
					slog.Uint64(
						"release_epoch", epoch,
					),
					slog.Uint64("current_epoch", cur),
				)

				continue
			}
		}

		ref, ok := m.actors[op]
		if !ok {
			err := m.finishPersistedSpend(
				ctx, op, VTXOStatusRecoveryOnly,
			)
			if err != nil {
				errs = append(errs, err)
				continue
			}

			m.dropReserved(op)
			released++

			continue
		}

		result := m.askVTXOActor(ctx, ref, &SpendReleasedEvent{})
		if _, err := result.Unpack(); err != nil {
			m.logger(ctx).WarnS(ctx, "Spend release failed",
				err,
				slog.String("outpoint", op.String()),
			)
			errs = append(
				errs, fmt.Errorf("release %s: %w", op, err),
			)

			continue
		}

		// The SpendReleasedEvent above moved the VTXO out of
		// SpendingState, which deletes its durable reservation row in
		// the same transaction as the status change (see the VTXO
		// actor's processStatusUpdate), so no separate delete is needed
		// here.
		m.dropReserved(op)
		released++
	}

	if len(errs) > 0 {
		return fn.Err[ManagerResp](
			fmt.Errorf(
				"release spend: %d/%d failed: %w", len(errs),
				len(outpoints), errors.Join(errs...),
			),
		)
	}

	return fn.Ok[ManagerResp](&ReleaseSpendResponse{
		ReleasedCount: released,
	})
}

// handleCompleteSpend marks VTXOs as fully spent via SpendCompletedEvent.
func (m *Manager) handleCompleteSpend(ctx context.Context,
	req *CompleteSpendRequest) fn.Result[ManagerResp] {

	outpoints := dedupOutpoints(req.Outpoints)

	var completed int
	for _, op := range outpoints {
		ref, ok := m.actors[op]
		if !ok {
			err := m.finishPersistedSpend(ctx, op, VTXOStatusSpent)
			if err != nil {
				return fn.Err[ManagerResp](err)
			}

			m.dropReserved(op)
			completed++

			continue
		}

		result := m.askVTXOActor(ctx, ref, &SpendCompletedEvent{})
		if _, err := result.Unpack(); err != nil {
			return fn.Err[ManagerResp](
				fmt.Errorf("complete %s: %w", op, err),
			)
		}

		// The SpendCompletedEvent above moved the VTXO out of
		// SpendingState, which deletes its durable reservation row in
		// the same transaction as the status change (see the VTXO
		// actor's processStatusUpdate), so no separate delete is needed
		// here.
		m.dropReserved(op)
		completed++
	}

	m.logger(ctx).InfoS(ctx, "Completed OOR spend",
		slog.Int("count", completed),
	)

	return fn.Ok[ManagerResp](&CompleteSpendResponse{
		CompletedCount: completed,
	})
}

// finishPersistedSpend handles application-owned outputs without an actor.
// An abort preserves RecoveryOnly while completion retires the output. Both
// remove the reservation atomically, and neither can revive a spent output.
func (m *Manager) finishPersistedSpend(ctx context.Context, op wire.OutPoint,
	next VTXOStatus) error {

	noActor := fmt.Errorf("no actor for outpoint %s", op)
	if m.cfg.Store == nil {
		return noActor
	}

	desc, err := m.cfg.Store.GetVTXO(ctx, op)
	if err != nil {
		if errors.Is(err, ErrVTXONotFound) {
			return noActor
		}

		action := "completion"
		if next == VTXOStatusRecoveryOnly {
			action = "release"
		}

		return fmt.Errorf("load vtxo for %s %s: %w", action, op, err)
	}

	if desc == nil {
		return noActor
	}

	// Completion may replay after the status commit but before the OOR
	// session checkpoints Completed.
	if desc.Status == VTXOStatusSpent && next == VTXOStatusSpent {
		return nil
	}
	if desc.Status != VTXOStatusRecoveryOnly {
		return noActor
	}

	err = m.cfg.Store.UpdateVTXOStatusReleasingReservation(ctx, op, next)
	if err != nil {
		return fmt.Errorf("finish recovery-only spend %s: %w", op, err)
	}

	return nil
}

// =============================================================================
// Forfeit admission handlers
// =============================================================================

// handleReserveForfeit reserves specific VTXOs for cooperative consumption
// by Asking each actor to process PendingForfeitEvent. If any reservation
// fails, already-claimed VTXOs are rolled back via ForfeitReleasedEvent.
func (m *Manager) handleReserveForfeit(ctx context.Context,
	req *ReserveForfeitRequest) fn.Result[ManagerResp] {

	outpoints := dedupOutpoints(req.Outpoints)

	// Validate all outpoints are known before attempting reservation,
	// and refuse outpoints holding an in-memory spend reservation whose
	// durable Spending write may still be in flight: the child's FSM
	// would otherwise still read LiveState and accept a conflicting
	// forfeit reservation.
	for _, op := range outpoints {
		if _, ok := m.actors[op]; !ok {
			return fn.Err[ManagerResp](
				fmt.Errorf("no actor for outpoint %s", op),
			)
		}

		if m.isReserved(op) {
			return fn.Err[ManagerResp](
				fmt.Errorf("%w: outpoint %s is spend-reserved",
					ErrVTXOLiquidityLocked, op),
			)
		}
	}

	// Reserve each VTXO. Track successes for rollback on failure.
	var reserved []wire.OutPoint
	for _, op := range outpoints {
		ref := m.actors[op]
		result := m.askForfeitVTXOActor(
			ctx, ref, &PendingForfeitEvent{
				AllowAssetTransition: req.AllowAssetTransition,
			},
		)
		if _, err := result.Unpack(); err != nil {
			m.logger(ctx).WarnS(ctx, "Forfeit reserve failed",
				err,
				slog.String("outpoint", op.String()),
			)
			m.rollbackForfeit(ctx, reserved)

			return fn.Err[ManagerResp](
				fmt.Errorf("reserve forfeit %s: %w", op, err),
			)
		}

		reserved = append(reserved, op)
	}

	m.logger(ctx).InfoS(ctx, "Reserved VTXOs for forfeit",
		slog.Int("count", len(reserved)),
	)

	return fn.Ok[ManagerResp](&ReserveForfeitResponse{})
}

// rollbackForfeit sends ForfeitReleasedEvent to previously reserved VTXOs.
// Best-effort: errors are logged but do not propagate.
func (m *Manager) rollbackForfeit(ctx context.Context,
	outpoints []wire.OutPoint) {

	rollbackCtx, cancel := m.rollbackContext(ctx)
	defer cancel()

	for _, op := range outpoints {
		ref, ok := m.actors[op]
		if !ok {
			continue
		}

		result := m.askForfeitVTXOActor(
			rollbackCtx, ref, &ForfeitReleasedEvent{},
		)
		if _, err := result.Unpack(); err != nil {
			m.logger(ctx).WarnS(ctx, "Forfeit rollback failed",
				err,
				slog.String("outpoint", op.String()),
			)
		}
	}
}

// handleReleaseForfeit releases VTXOs from pending forfeit back to
// LiveState. Release is best-effort: all outpoints are attempted even
// if some fail, and errors are aggregated. This prevents a single
// failure from leaving the remaining VTXOs permanently locked.
func (m *Manager) handleReleaseForfeit(ctx context.Context,
	req *ReleaseForfeitRequest) fn.Result[ManagerResp] {

	outpoints := dedupOutpoints(req.Outpoints)

	var (
		released int
		errs     []error
	)
	for _, op := range outpoints {
		ref, ok := m.actors[op]
		if !ok {
			errs = append(
				errs, fmt.Errorf("no actor for outpoint %s",
					op),
			)

			continue
		}

		result := m.askForfeitVTXOActor(
			ctx, ref, &ForfeitReleasedEvent{
				RoundID:          req.RoundID,
				ReplacedRoundIDs: req.ReplacedRoundIDs,
			},
		)
		if _, err := result.Unpack(); err != nil {
			m.logger(ctx).WarnS(ctx, "Forfeit release failed",
				err,
				slog.String("outpoint", op.String()),
			)
			errs = append(
				errs, fmt.Errorf("release forfeit %s: %w", op,
					err),
			)

			continue
		}

		released++
	}

	if len(errs) > 0 {
		return fn.Err[ManagerResp](
			fmt.Errorf(
				"release forfeit: %d/%d failed: %w", len(errs),
				len(outpoints), errors.Join(errs...),
			),
		)
	}

	return fn.Ok[ManagerResp](&ReleaseForfeitResponse{
		ReleasedCount: released,
	})
}

// handleActivateCustomForfeitInputs starts temporary PendingForfeit actors for
// custom-policy VTXOs. If the input is not already in the store, activation
// persists a synthetic descriptor for the temporary signer. If the durable row
// already exists, activation overlays the normal actor without changing the
// row, so rollback can restore the ordinary VTXO actor from storage.
func (m *Manager) handleActivateCustomForfeitInputs(ctx context.Context,
	req *ActivateCustomForfeitInputsRequest) fn.Result[ManagerResp] {

	if len(req.Inputs) == 0 {
		return fn.Err[ManagerResp](
			fmt.Errorf("custom forfeit inputs are empty"),
		)
	}

	var (
		activated          int
		activatedOutpoints []wire.OutPoint
	)
	fail := func(err error) fn.Result[ManagerResp] {
		rollbackErr := m.rollbackActivatedCustomForfeitInputs(
			ctx, activatedOutpoints,
		)
		if rollbackErr != nil {
			err = errors.Join(
				err, fmt.Errorf("rollback activated custom "+
					"forfeit inputs: %w", rollbackErr),
			)
		}

		return fn.Err[ManagerResp](err)
	}

	storedMatch := m.customForfeitInputStoredMatch
	for _, input := range req.Inputs {
		if input.OperatorKey == nil {
			return fail(
				fmt.Errorf("custom forfeit input %s missing "+
					"operator key", input.Outpoint),
			)
		}
		if input.ClientKey.PubKey == nil {
			return fail(
				fmt.Errorf("custom forfeit input %s missing "+
					"client key", input.Outpoint),
			)
		}

		var (
			synthetic      bool
			syntheticKnown bool
		)

		if _, exists := m.actors[input.Outpoint]; exists {
			if m.customForfeitActorActive(input.Outpoint) {
				ok, err := m.customForfeitInputAlreadyActive(
					ctx, input,
				)
				if err != nil {
					return fail(err)
				}
				if !ok {
					err := fmt.Errorf("custom forfeit "+
						"input %s conflicts with "+
						"active custom signer",
						input.Outpoint)

					return fail(err)
				}

				activated++

				continue
			}

			ok, storedSynthetic, err := storedMatch(ctx, input)
			if err != nil {
				return fail(err)
			}
			if !ok {
				err := fmt.Errorf("custom forfeit input %s "+
					"conflicts with existing VTXO actor",
					input.Outpoint)

				return fail(err)
			}

			actorID := fmt.Sprintf("vtxo.%s",
				input.Outpoint.String())
			m.cfg.ActorSystem.StopAndRemoveActor(actorID)
			delete(m.actors, input.Outpoint)
			synthetic = storedSynthetic
			syntheticKnown = true
		}

		if !syntheticKnown {
			var err error
			synthetic, err = m.customForfeitInputIsSynthetic(
				ctx, input.Outpoint,
			)
			if err != nil {
				return fail(err)
			}
		}
		if !synthetic {
			ok, storedSynthetic, err := storedMatch(ctx, input)
			if err != nil {
				return fail(err)
			}
			if !ok {
				err := fmt.Errorf("custom forfeit input %s "+
					"does not match existing VTXO row",
					input.Outpoint)

				return fail(err)
			}
			synthetic = storedSynthetic
		}

		descriptor := customForfeitInputDescriptor(input)

		if synthetic {
			if err := m.cfg.Store.SaveVTXO(
				ctx, descriptor,
			); err != nil {
				return fail(
					fmt.Errorf("save custom forfeit "+
						"input %s: %w", input.Outpoint,
						err),
				)
			}
			if err := m.cfg.Store.UpdateVTXOStatus(
				ctx, input.Outpoint, VTXOStatusPendingForfeit,
			); err != nil {

				_ = m.cfg.Store.DeleteVTXO(ctx, input.Outpoint)

				return fail(
					fmt.Errorf("mark custom forfeit "+
						"input %s pending: %w",
						input.Outpoint, err),
				)
			}
		}

		ref, err := m.spawnVTXOActor(ctx, descriptor)
		if err != nil {
			if synthetic {
				_ = m.cfg.Store.DeleteVTXO(ctx, input.Outpoint)
			} else {
				_ = m.respawnCustomForfeitBaseActor(
					ctx, input.Outpoint,
				)
			}

			return fail(
				fmt.Errorf("spawn custom forfeit input %s: %w",
					input.Outpoint, err),
			)
		}

		m.actors[input.Outpoint] = ref
		m.markCustomForfeitSynthetic(input.Outpoint, synthetic)
		activatedOutpoints = append(activatedOutpoints, input.Outpoint)
		activated++
	}

	m.logger(ctx).InfoS(ctx, "Activated custom forfeit inputs",
		slog.Int("count", activated),
	)

	return fn.Ok[ManagerResp](&ActivateCustomForfeitInputsResponse{
		ActivatedCount: activated,
	})
}

// customForfeitInputDescriptor converts one caller-supplied custom refresh
// input into the temporary PendingForfeit descriptor used by the signer actor.
func customForfeitInputDescriptor(input CustomForfeitInput) *Descriptor {
	return &Descriptor{
		Outpoint:       input.Outpoint,
		Amount:         input.Amount,
		PkScript:       append([]byte(nil), input.PkScript...),
		PolicyTemplate: bytes.Clone(input.PolicyTemplate),
		ClientKey:      input.ClientKey,
		OperatorKey:    input.OperatorKey,
		RelativeExpiry: input.RelativeExpiry,
		RoundID:        input.RoundID,
		CommitmentTxID: input.CommitmentTxID,
		BatchExpiry:    input.BatchExpiry,
		ChainDepth:     input.ChainDepth,
		CreatedHeight:  input.CreatedHeight,
		Ancestry:       input.Ancestry,
		Status:         VTXOStatusPendingForfeit,
	}
}

// customForfeitInputIsSynthetic reports whether activating a custom forfeit
// input must create a throw-away descriptor. Already-known VTXOs can still use
// temporary custom signer actors, but rollback must leave their durable row
// intact because other tables, such as OOR package bindings, may reference it.
func (m *Manager) customForfeitInputIsSynthetic(ctx context.Context,
	outpoint wire.OutPoint) (bool, error) {

	desc, err := m.cfg.Store.GetVTXO(ctx, outpoint)
	switch {
	case err == nil:
		if desc == nil {
			return false, fmt.Errorf("check custom forfeit input "+
				"%s: nil descriptor", outpoint)
		}

		return false, nil

	case errors.Is(err, ErrVTXONotFound):
		return true, nil

	default:
		return false, fmt.Errorf("check custom forfeit input %s: %w",
			outpoint, err)
	}
}

// customForfeitActorActive reports whether the current actor for outpoint is a
// temporary custom signer managed by the custom refresh overlay map.
func (m *Manager) customForfeitActorActive(outpoint wire.OutPoint) bool {
	if m.customForfeitSynthetic == nil {
		return false
	}

	_, ok := m.customForfeitSynthetic[outpoint]

	return ok
}

// markCustomForfeitSynthetic records whether a custom signer owns a synthetic
// descriptor. Nil-safe so tests that construct Manager literals without
// NewManager preserve their existing setup style.
func (m *Manager) markCustomForfeitSynthetic(op wire.OutPoint, synthetic bool) {
	if m.customForfeitSynthetic == nil {
		m.customForfeitSynthetic = make(map[wire.OutPoint]bool)
	}

	m.customForfeitSynthetic[op] = synthetic
}

// customForfeitInputAlreadyActive reports whether the durable input identity
// matches an actor that may already own the custom forfeit request.
func (m *Manager) customForfeitInputAlreadyActive(ctx context.Context,
	input CustomForfeitInput) (bool, error) {

	return m.customForfeitInputMatchesStored(ctx, input)
}

// customForfeitInputMatchesStored reports whether the durable row for input's
// outpoint has the same immutable vHTLC identity as the custom signer request.
// The status is intentionally ignored: existing swap/recovery rows can be Live
// or Spending, while synthetic signer rows are persisted as PendingForfeit.
func (m *Manager) customForfeitInputMatchesStored(ctx context.Context,
	input CustomForfeitInput) (bool, error) {

	matches, _, err := m.customForfeitInputStoredMatch(ctx, input)

	return matches, err
}

// customForfeitInputStoredMatch reports whether the durable row for input's
// outpoint matches the custom signer request, and whether that row looks like a
// synthetic custom signer row recovered after a restart.
// Creation height and chain depth are derived metadata, not signer-request
// identity. Chain depth can become more conservative when authenticated package
// evidence becomes available after the durable row was first written.
func (m *Manager) customForfeitInputStoredMatch(ctx context.Context,
	input CustomForfeitInput) (bool, bool, error) {

	desc, err := m.cfg.Store.GetVTXO(ctx, input.Outpoint)
	if err != nil {
		return false, false, fmt.Errorf("load existing custom forfeit "+
			"input %s: %w", input.Outpoint, err)
	}
	if desc == nil {
		return false, false, fmt.Errorf("load existing custom forfeit "+
			"input %s: nil descriptor", input.Outpoint)
	}
	if desc.TaprootAssetRoot != nil {
		return false, false, ErrAssetVTXORequiresTransition
	}
	synthetic := desc.Status == VTXOStatusPendingForfeit
	if desc.Amount != input.Amount {
		return false, synthetic, nil
	}
	if !bytes.Equal(desc.PkScript, input.PkScript) {
		return false, synthetic, nil
	}
	if !bytes.Equal(desc.PolicyTemplate, input.PolicyTemplate) {
		return false, synthetic, nil
	}
	if desc.ClientKey.PubKey == nil || !desc.ClientKey.PubKey.IsEqual(
		input.ClientKey.PubKey,
	) {
		return false, synthetic, nil
	}
	if !sameTaprootKey(desc.OperatorKey, input.OperatorKey) {
		return false, synthetic, nil
	}
	if desc.RoundID != input.RoundID {
		return false, synthetic, nil
	}
	if desc.CommitmentTxID != input.CommitmentTxID {
		return false, synthetic, nil
	}
	if desc.BatchExpiry != input.BatchExpiry {
		return false, synthetic, nil
	}

	return true, synthetic, nil
}

// sameTaprootKey reports whether two public keys encode the same x-only
// Taproot key. Nil keys never match.
func sameTaprootKey(a, b *btcec.PublicKey) bool {
	if a == nil || b == nil {
		return false
	}

	return bytes.Equal(
		schnorr.SerializePubKey(a), schnorr.SerializePubKey(b),
	)
}

// respawnCustomForfeitBaseActor restores the normal actor for a pre-existing
// VTXO after a temporary custom signer has been stopped or failed to start.
func (m *Manager) respawnCustomForfeitBaseActor(ctx context.Context,
	outpoint wire.OutPoint) error {

	desc, err := m.cfg.Store.GetVTXO(ctx, outpoint)
	if err != nil {
		return fmt.Errorf("load base custom forfeit input %s: %w",
			outpoint, err)
	}
	if desc == nil {
		return fmt.Errorf("load base custom forfeit input %s: nil "+
			"descriptor", outpoint)
	}

	if statusToState(ctx, desc, m.cfg.Store, m.logger(ctx)).IsTerminal() {
		return nil
	}

	ref, err := m.spawnVTXOActor(ctx, desc)
	if err != nil {
		return fmt.Errorf("respawn base custom forfeit actor %s: %w",
			outpoint, err)
	}

	m.actors[outpoint] = ref

	return nil
}

// dropCustomForfeitSynthetic forgets and returns the synthetic-descriptor bit
// for a custom signer actor, together with whether this manager tracked the
// outpoint in memory.
func (m *Manager) dropCustomForfeitSynthetic(op wire.OutPoint) (bool, bool) {
	if m.customForfeitSynthetic == nil {
		return false, false
	}

	synthetic, ok := m.customForfeitSynthetic[op]
	delete(m.customForfeitSynthetic, op)

	return synthetic, ok
}

// rollbackActivatedCustomForfeitInputs drops custom signer overlays created by
// a failed activation request.
func (m *Manager) rollbackActivatedCustomForfeitInputs(ctx context.Context,
	outpoints []wire.OutPoint) error {

	if len(outpoints) == 0 {
		return nil
	}

	result := m.handleDropCustomForfeitInputs(
		ctx, &DropCustomForfeitInputsRequest{
			Outpoints: outpoints,
		},
	)
	_, err := result.Unpack()
	if err != nil {
		return err
	}

	return nil
}

// handleDropCustomForfeitInputs removes custom PendingForfeit signer overlays
// created for a round intent that did not register. Unlike
// ReleaseForfeitRequest, this must not return synthetic descriptors to
// LiveState because custom swap vHTLCs are not normal wallet coins.
// Pre-existing VTXO rows are retained and their ordinary actors are restored
// from storage.
func (m *Manager) handleDropCustomForfeitInputs(ctx context.Context,
	req *DropCustomForfeitInputsRequest) fn.Result[ManagerResp] {

	outpoints := dedupOutpoints(req.Outpoints)

	var (
		dropped int
		errs    []error
	)
	for _, op := range outpoints {
		if _, ok := m.actors[op]; ok {
			actorID := fmt.Sprintf("vtxo.%s", op.String())
			m.cfg.ActorSystem.StopAndRemoveActor(actorID)
			delete(m.actors, op)
		}

		synthetic, tracked := m.dropCustomForfeitSynthetic(op)
		if !tracked {
			// After a restart the in-memory synthetic map is empty.
			// Preserve legacy custom-swap teardown (deleting the
			// temporary swap row) while refusing to delete any row
			// carrying a Taproot Asset commitment.
			desc, err := m.cfg.Store.GetVTXO(ctx, op)
			switch {
			case err == nil && desc != nil &&
				desc.TaprootAssetRoot != nil:

				synthetic = false

			case err == nil, errors.Is(err, ErrVTXONotFound):
				synthetic = true

			default:
				errs = append(
					errs, fmt.Errorf("inspect custom "+
						"forfeit input %s: %w", op,
						err),
				)

				continue
			}
		}
		if !synthetic {
			if err := m.respawnCustomForfeitBaseActor(
				ctx, op,
			); err != nil {

				errs = append(
					errs, fmt.Errorf("restore custom "+
						"forfeit base actor %s: %w",
						op, err),
				)

				continue
			}

			dropped++

			continue
		}

		if err := m.cfg.Store.DeleteVTXO(ctx, op); err != nil {
			errs = append(
				errs, fmt.Errorf("delete custom forfeit "+
					"input %s: %w", op, err),
			)

			continue
		}

		dropped++
	}

	if len(errs) > 0 {
		return fn.Err[ManagerResp](
			fmt.Errorf(
				"drop custom forfeit inputs: %w",
				errors.Join(errs...),
			),
		)
	}

	m.logger(ctx).InfoS(ctx, "Dropped custom forfeit inputs",
		slog.Int("count", dropped),
	)

	return fn.Ok[ManagerResp](&DropCustomForfeitInputsResponse{
		DroppedCount: dropped,
	})
}

// handleSelectAndReserveForfeit selects VTXOs covering the target amount
// using largest-first coin selection, then atomically reserves them for
// cooperative consumption by Asking each VTXO actor to process
// PendingForfeitEvent. If any reservation fails, already-reserved VTXOs
// are rolled back. This is the directed-send counterpart of
// handleSelectAndReserveSpend.
func (m *Manager) handleSelectAndReserveForfeit(ctx context.Context,
	req *SelectAndReserveForfeitRequest) fn.Result[ManagerResp] {

	vtxos, total, err := m.selectAndReserveVTXOs(ctx, reserveParams{
		targetAmount: req.TargetAmount,
		reserveEvent: &PendingForfeitEvent{},
		rollback:     m.rollbackForfeit,
		ask:          m.askForfeitVTXOActor,
		label:        "forfeit",
	})
	if err != nil {
		return fn.Err[ManagerResp](err)
	}

	return fn.Ok[ManagerResp](
		&SelectAndReserveForfeitResponse{
			SelectedVTXOs: vtxos,
			TotalSelected: total,
		},
	)
}

// dedupOutpoints returns a copy of the slice with duplicate outpoints
// removed, preserving the order of first occurrence. This prevents the same
// VTXO actor from receiving the same event twice in a single request, which
// would cause an invalid state-transition error on the second pass.
func dedupOutpoints(ops []wire.OutPoint) []wire.OutPoint {
	seen := make(map[wire.OutPoint]struct{}, len(ops))
	out := make([]wire.OutPoint, 0, len(ops))

	for _, op := range ops {
		if _, dup := seen[op]; dup {
			continue
		}

		seen[op] = struct{}{}
		out = append(out, op)
	}

	return out
}

// clientVTXOToDescriptor converts a round.ClientVTXO to a Descriptor using
// metadata from the VTXOCreatedNotification. The single round-direct
// ancestry path is materialized into Descriptor.Ancestry as a length-1
// slice; cross-round multi-input cases are constructed elsewhere from
// indexer responses, not from a single client VTXO.
func clientVTXOToDescriptor(cv *round.ClientVTXO,
	msg *round.VTXOCreatedNotification) fn.Result[*Descriptor] {

	// Reconstruct the standard tapscript only when the round
	// output uses the default Ark policy shape. Custom policies
	// carry their semantic template and explicit spend paths
	// instead of a derived standard tapscript.
	var tapscript *waddrmgr.Tapscript
	if len(cv.PolicyTemplate) > 0 && cv.TaprootAssetRoot == nil {
		desc := &Descriptor{PolicyTemplate: cv.PolicyTemplate}
		ts, err := desc.StandardTapScript()
		if err == nil {
			tapscript = ts
		}
	}

	// The round path stamps a length-1 Ancestry on the ClientVTXO at
	// build time (TreePath/TreeDepth) and fills in the per-fragment
	// CommitmentTxID once the round confirms, so we just clone the
	// slice through here. We do NOT overwrite per-fragment CommitmentTxIDs
	// from msg.CommitmentTxID because that conflates the parent-descriptor
	// commitment with each fragment's anchoring commitment, which only
	// agree for round-direct VTXOs.
	ancestry := make([]Ancestry, len(cv.Ancestry))
	copy(ancestry, cv.Ancestry)

	var assetRoot *chainhash.Hash
	if cv.TaprootAssetRoot != nil {
		root := *cv.TaprootAssetRoot
		assetRoot = &root
	}

	return fn.Ok(&Descriptor{
		Outpoint:           cv.Outpoint,
		Amount:             cv.Amount,
		PolicyTemplate:     cv.PolicyTemplate,
		PkScript:           cv.PkScript,
		TaprootAssetRoot:   assetRoot,
		TaprootAssetRef:    cv.TaprootAssetRef,
		TaprootAssetAmount: cv.TaprootAssetAmount,
		TaprootAssetSealedPackage: bytes.Clone(
			cv.TaprootAssetSealedPackage,
		),
		ClientKey:      cv.OwnerKey,
		OperatorKey:    cv.OperatorKey,
		TapScript:      tapscript,
		Ancestry:       ancestry,
		RoundID:        msg.RoundID,
		CommitmentTxID: msg.CommitmentTxID,
		BatchExpiry:    msg.BatchExpiry,
		RelativeExpiry: cv.Expiry,
		ChainDepth:     0,
		CreatedHeight:  msg.CreatedHeight,
		Status:         VTXOStatusLive,
	})
}

// reconcileConsumedVTXO retires an input using its durable binding to a
// confirmed local consuming round. It never infers consumption from an exit
// conflict or a remote rejection. Call before spawning recovery actors, or
// for an actor still in UnilateralExit before applying its recovery outcome.
func (m *Manager) reconcileConsumedVTXO(ctx context.Context, desc *Descriptor) (
	bool, error) {

	lookup := m.cfg.LookupForfeitSettlement
	if lookup == nil || desc.ForfeitRoundID == "" {
		return false, nil
	}
	settlement, err := lookup(ctx, desc.ForfeitRoundID)
	if err != nil {
		return false, fmt.Errorf("lookup consuming round: %w", err)
	}
	if settlement.IsNone() {
		return false, nil
	}
	proof := settlement.UnsafeFromSome()
	if proof.Height <= 0 || proof.TxID == (chainhash.Hash{}) {
		return false, nil
	}
	if ref, ok := m.actors[desc.Outpoint]; ok {
		_, err := m.askVTXOActor(ctx, ref, &ForfeitConfirmedEvent{
			CommitmentTxID: proof.TxID,
			BlockHeight:    proof.Height,
		}).Unpack()

		return err == nil, err
	}
	if err := m.cfg.Store.UpdateVTXOStatusReleasingReservation(
		ctx, desc.Outpoint, VTXOStatusForfeited,
	); err != nil {
		return false, fmt.Errorf("persist consumed vtxo: %w", err)
	}

	return true, nil
}
