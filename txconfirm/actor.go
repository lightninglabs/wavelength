package txconfirm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/chainsource"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"golang.org/x/time/rate"
)

const (
	// DefaultFeeBumpIntervalBlocks is the default number of new
	// blocks to wait before retrying a still-unconfirmed transaction
	// with a fresh CPFP child.
	DefaultFeeBumpIntervalBlocks int32 = 2

	// DefaultBroadcastFailureAlertThreshold is the default number of
	// consecutive initial-broadcast failures (a tx that reached no mempool
	// at all) after which the actor emits an operator-visible escalation.
	// The tx keeps being re-attempted regardless; this only controls when
	// the actor starts asking for operator attention.
	//
	// Note the effective time to first alert is roughly this threshold
	// times FeeBumpIntervalBlocks blocks, because re-attempts are
	// interval-paced. The default is kept small so a fund-risk tx (e.g. a
	// fraud-response checkpoint) surfaces to operators quickly rather than
	// after a long silent window.
	DefaultBroadcastFailureAlertThreshold = 3

	// broadcastEscalationReminder bounds how often the operator-facing
	// "repeatedly failing" escalation repeats once the alert threshold has
	// been crossed. The first crossing always logs; subsequent reminders
	// are emitted at most once per this interval, decoupling the reminder
	// cadence from the (block-driven) retry interval so a permanently stuck
	// tx does not flood the log.
	broadcastEscalationReminder = 10 * time.Minute

	// setupCleanupTimeout bounds cleanup after a tracker setup error.
	// Cleanup must outlive the failed Ask context because that context may
	// already be cancelled. Keep it within the actor's existing one-second
	// blocking budget so backend failures cannot stall unrelated work.
	setupCleanupTimeout = time.Second
)

var (
	// terminalNotifyTimeout bounds how long txconfirm waits for one
	// subscriber's terminal notification before returning to its actor
	// mailbox. Terminal entries stay cached and retry on later ticks, so
	// waiting longer only risks blocking unrelated confirmation work behind
	// a durable subscriber's DB writer.
	terminalNotifyTimeout = time.Second

	// reversibleNotifyTimeout bounds how long a fire-and-forget reversible
	// notification goroutine (TxConfirmed, TxReorged) is willing to wait
	// on a slow subscriber's mailbox before logging the drop and returning.
	// Reversible deliveries are best-effort: the next state transition on
	// the same tracked tx supersedes the missed event, so we trade a stale
	// notification for keeping txconfirm's actor loop unblocked.
	reversibleNotifyTimeout = time.Second
)

// ErrEnsureParamsMismatch is returned by EnsureConfirmedReq when a second
// caller asks to confirm a txid that is already being tracked, but with
// different confirmation parameters or initial-broadcast retry policy
// than the in-flight tracker. Silently reusing the existing entry would
// cause one subscriber to receive a notification that does not match the
// criteria it asked for, so the second request is rejected outright and
// the caller is responsible for reconciling.
var ErrEnsureParamsMismatch = errors.New("ensure params mismatch existing " +
	"tracker")

// Config configures the generic shared tx confirmation actor.
type Config struct {
	// FeeSplitJournal persists signed wallet splits before publication.
	FeeSplitJournal FeeSplitJournal

	// FeeInputJournal records each parent's confirmed CPFP fee inputs.
	FeeInputJournal FeeInputJournal

	// FeeSplitInputScript looks up the original wallet output, including
	// after it was spent. The chain notifier needs its script to find a
	// competing spend that confirmed while the broadcaster was offline.
	FeeSplitInputScript func(context.Context, wire.OutPoint) ([]byte, error)

	// ChainSource provides the blockchain interface for best-height
	// queries,
	// confirmation watches, block subscriptions, fee estimation, and
	// broadcast.
	ChainSource actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	]

	// Wallet provides confirmed fee inputs and PSBT finalization for anchor
	// based CPFP children.
	Wallet Wallet

	// Log is an optional logger.
	Log fn.Option[btclog.Logger]

	// FeeBumpIntervalBlocks controls how many new blocks the actor waits
	// before retrying an unconfirmed transaction. Zero falls back to
	// DefaultFeeBumpIntervalBlocks.
	FeeBumpIntervalBlocks int32

	// BroadcastFailureAlertThreshold is the number of consecutive
	// initial-broadcast failures (a tx that reached no mempool at all)
	// after which the actor escalates with an operator-visible warning.
	// The actor never gives up on the tx — escalation is informational so
	// dashboards and alerts can distinguish "cannot broadcast" from a tx
	// that is genuinely awaiting confirmation. Zero falls back to
	// DefaultBroadcastFailureAlertThreshold.
	//
	// Because re-attempts are interval-paced, the effective time to the
	// first alert is roughly BroadcastFailureAlertThreshold *
	// FeeBumpIntervalBlocks blocks. Tune both together when changing how
	// quickly a stuck fund-risk tx should surface to operators.
	BroadcastFailureAlertThreshold int

	// MaxFeeRateSatPerVByte caps fee estimates used by the internal CPFP
	// broadcaster. Zero falls back to DefaultMaxFeeRateSatPerVByte.
	MaxFeeRateSatPerVByte int64

	// IncrementalRelayFeeSatPerVByte is forwarded to the internal CPFP
	// broadcaster to enforce BIP-125 Rule 4 on fee-bump replacements.
	// Zero falls back to DefaultIncrementalRelayFeeSatPerVByte.
	IncrementalRelayFeeSatPerVByte int64

	// PreSubmitTestMempoolAccept is forwarded to the internal CPFP
	// broadcaster. When true, every broadcast attempt is preflighted
	// against ChainSource.TestMempoolAccept and rejected locally if
	// the backend reports a policy violation. Safe to leave enabled on
	// backends that do not implement testmempoolaccept — the
	// unsupported case is downgraded to a soft-miss.
	PreSubmitTestMempoolAccept bool
}

// TxBroadcasterActor is a generic shared actor that deduplicates
// confirmation requests by txid and ensures transactions confirm on-chain.
//
// The actor is intentionally not tied to unrolling. Any subsystem can
// reuse it by providing signed transactions, an optional wallet for
// anchor-backed CPFP, and a subscriber reference for terminal
// notifications.
//
// Invariants upheld by this type (cross-reference the package doc):
//
//   - Receive is single-threaded. All mutation of a.tracked,
//     a.bestHeight, etc. happens from a single goroutine.
//
//   - For every non-terminal entry in a.tracked, exactly one
//     chainsource confirmation watch is registered and exactly one
//     tracked-tx FSM goroutine is alive. Terminal entries hold neither.
//
//   - A.tracked contains terminal entries only while at least one
//     subscriber still needs terminal notification delivery. These
//     entries no longer hold a conf watch and are retried on later
//     actor ticks until every subscriber is notified.
//
//   - The shared block subscription is started lazily on the first
//     ensure request and torn down on OnStop.
type TxBroadcasterActor struct {
	cfg Config
	log btclog.Logger

	// selfRef receives mapped chainsource callbacks.
	selfRef actor.TellOnlyRef[Msg]

	// broadcaster handles direct broadcast and anchor-aware CPFP package
	// submission.
	broadcaster *CPFPBroadcaster

	// feeBumpFSM owns the fee-input fanout lifecycle: when a CPFP child
	// cannot find a confirmed wallet fee input, it broadcasts a fanout
	// transaction that mints right-sized fee inputs and promotes them once
	// it confirms. The FSM does its own wallet/broadcast IO inside
	// transitions and shares the broadcaster's per-parent reservation map;
	// the actor drives it with events and applies the conf-watch / retry
	// effects it emits as outbox events.
	feeBumpFSM *feeBumpStateMachine

	// feeBumpEnv is the fanout FSM's environment, retained so the actor can
	// read back the per-turn operational error a transition stashed (rather
	// than returned, which would tear the long-lived FSM down).
	feeBumpEnv *feeBumpEnvironment

	// fanoutWatchActive is true after chainsource acknowledged the watch.
	fanoutWatchActive bool

	// splitSpendWatches stores requested registrations for the current
	// candidate. The script is part of the key used to unsubscribe.
	splitSpendWatches map[wire.OutPoint][]byte

	// tracked maps txid to its shared confirmation state.
	tracked map[chainhash.Hash]*trackedTx

	// terminalNotifyInflight tracks terminal notifications that timed out
	// on the actor path but still have a background Tell in progress.
	terminalNotifyInflight map[string]struct{}

	// bestHeight is the last observed best block height.
	bestHeight int32

	// hasBestHeight reports whether bestHeight has been initialized.
	hasBestHeight bool

	// blockSubscriptionActive reports whether the shared block subscription
	// is active.
	blockSubscriptionActive bool
}

// trackedSubscriber is one attached subscriber to a tracked tx. Every
// subscriber receives the full reorg-aware lifecycle (TxConfirmed,
// TxReorged, re-TxConfirmed, TxFinalized, TxFailed) and remains
// attached until TxFinalized or TxFailed is acknowledged.
//
// pendingConfirmed reports whether the INITIAL TxConfirmed delivery
// is still owed to this subscriber. It is true at admission, flipped
// false the first time notifyOneConfirmed lands successfully, and
// drives retryConfirmedRedelivery's per-tick retry loop so the
// at-least-once initial-TxConfirmed contract holds even when the
// subscriber's mailbox is briefly slow. Re-confirmations after a
// reorg are delivered best-effort because the eventual TxFinalized
// reliably carries the final height/numConfs.
type trackedSubscriber struct {
	Ref              actor.TellOnlyRef[Notification]
	pendingConfirmed bool
}

// trackedTx stores the actor-owned handle for one tracked txid.
//
// The struct is the actor's single source of truth about a tracked
// transaction: callers never hold a *trackedTx directly, they interact
// only via actor messages. Mutation happens exclusively from the actor
// goroutine so the fields are not mutex-guarded.
type trackedTx struct {
	data trackedTxData
	fsm  *trackedTxStateMachine

	subscribers map[string]trackedSubscriber

	// escalateLog rate-limits the operator-facing escalation that fires
	// once a tx has failed to reach any mempool repeatedly. It
	// edge-triggers on the first crossing of the alert threshold and then
	// emits at most one reminder per broadcastEscalationReminder, so a
	// persistently stuck tx stays visible without flooding the log on every
	// retry interval.
	escalateLog rate.Sometimes

	// confWatchRegistered reports whether a chainsource confirmation
	// watch is currently active for this txid. It is flipped true by
	// registerConfWatch on success and false by unregisterConfWatch on
	// success. Terminal cleanup uses it to avoid redundant unregister
	// round trips for entries whose watch was never registered (e.g.
	// entries that failed during block-subscription setup).
	confWatchRegistered bool

	// pendingTargetFeeRate carries a one-shot operator-supplied fee rate
	// (sat/vB) for the next fee bump, set by a BumpNowReq. It overrides the
	// estimator for exactly one bump and is cleared once consumed, so
	// subsequent interval-paced bumps fall back to the estimator. Zero
	// means "no override pending".
	pendingTargetFeeRate int64

	// pendingFailureReason retains a terminal failure whose FSM transition
	// could not be applied. Background retry paths
	// attempt the transition again before any further broadcast, so a
	// transient actor context failure cannot turn a structural rejection
	// into endless relay attempts.
	pendingFailureReason string

	// sealed is set true the moment terminal delivery (TxFinalized /
	// TxFailed) begins for this entry. Reversible deliveries
	// (TxReorged / re-TxConfirmed) run on detached fire-and-forget
	// goroutines, so a reversible spawned just before finality could
	// otherwise Tell its subscriber after the terminal notification and
	// resurrect reorg-recovery bookkeeping the consumer already dropped.
	// Each reversible goroutine checks this flag immediately before its
	// Tell and skips if the entry has sealed. It is atomic because it is
	// read off the actor goroutine; only the actor goroutine writes it.
	sealed atomic.Bool
}

// confirmationObservedMsg routes a chainsource confirmation callback back into
// the actor mailbox.
type confirmationObservedMsg struct {
	actor.BaseMessage
	txid        chainhash.Hash
	blockHeight int32
	blockHash   chainhash.Hash
	numConfs    uint32
}

// MessageType returns the stable message type identifier.
func (m *confirmationObservedMsg) MessageType() string {
	return "confirmationObservedMsg"
}

// txConfirmMsgSealed seals confirmationObservedMsg into the package message
// set.
func (m *confirmationObservedMsg) txConfirmMsgSealed() {}

// confirmationReorgedMsg routes a chainsource ConfReorgedEvent back into
// the actor mailbox.
type confirmationReorgedMsg struct {
	actor.BaseMessage
	txid chainhash.Hash
}

// MessageType returns the stable message type identifier.
func (m *confirmationReorgedMsg) MessageType() string {
	return "confirmationReorgedMsg"
}

// txConfirmMsgSealed seals confirmationReorgedMsg into the package message
// set.
func (m *confirmationReorgedMsg) txConfirmMsgSealed() {}

// confirmationDoneMsg routes a chainsource ConfDoneEvent back into the
// actor mailbox.
type confirmationDoneMsg struct {
	actor.BaseMessage
	txid chainhash.Hash
}

// MessageType returns the stable message type identifier.
func (m *confirmationDoneMsg) MessageType() string {
	return "confirmationDoneMsg"
}

// txConfirmMsgSealed seals confirmationDoneMsg into the package message
// set.
func (m *confirmationDoneMsg) txConfirmMsgSealed() {}

// terminalNotifyResultMsg returns the result of a terminal-shape
// notification that outlived the actor-path wait budget. kind carries the
// original delivery kind ("confirmed" / "finalized" / "failed") so
// handleTerminalNotifyResult can distinguish a mid-lifecycle
// initial-TxConfirmed redelivery (where the subscriber must stay attached
// to receive later TxReorged / TxFinalized) from a truly terminal
// notification (where the subscriber should be removed and the entry can
// evict once empty).
type terminalNotifyResultMsg struct {
	actor.BaseMessage

	txid         chainhash.Hash
	subscriberID string
	inflightKey  string
	kind         string
	err          error
}

// terminalNotifyOutcome describes the synchronous result of one terminal-shape
// notification attempt. A stopped target is distinct from a delivered message:
// both end retries, but a stopped subscriber must not remain attached for the
// reorg-aware tail of a confirmed transaction.
type terminalNotifyOutcome uint8

const (
	// terminalNotifyPending means delivery failed transiently or continues
	// on the bounded async completion path, so the subscriber must remain
	// for a later retry.
	terminalNotifyPending terminalNotifyOutcome = iota

	// terminalNotifyDelivered means the subscriber accepted the
	// notification.
	terminalNotifyDelivered

	// terminalNotifySubscriberStopped means the subscriber actor terminated
	// or closed its mailbox and can never accept another notification.
	terminalNotifySubscriberStopped
)

// MessageType returns the stable message type identifier.
func (m *terminalNotifyResultMsg) MessageType() string {
	return "terminalNotifyResultMsg"
}

// txConfirmMsgSealed seals terminalNotifyResultMsg into the package message
// set.
func (m *terminalNotifyResultMsg) txConfirmMsgSealed() {}

// blockEpochObservedMsg routes a chainsource block callback back into the
// actor mailbox.
type blockEpochObservedMsg struct {
	actor.BaseMessage
	height int32
}

// MessageType returns the stable message type identifier.
func (m *blockEpochObservedMsg) MessageType() string {
	return "blockEpochObservedMsg"
}

// txConfirmMsgSealed seals blockEpochObservedMsg into the package message set.
func (m *blockEpochObservedMsg) txConfirmMsgSealed() {}

// NewTxBroadcasterActor creates a new generic shared tx confirmation actor
// behavior.
func NewTxBroadcasterActor(cfg Config) *TxBroadcasterActor {
	if cfg.FeeBumpIntervalBlocks <= 0 {
		cfg.FeeBumpIntervalBlocks = DefaultFeeBumpIntervalBlocks
	}

	if cfg.BroadcastFailureAlertThreshold <= 0 {
		cfg.BroadcastFailureAlertThreshold =
			DefaultBroadcastFailureAlertThreshold
	}

	// The fanout FSM shares the broadcaster's per-parent reservation map,
	// so it is constructed from the broadcaster rather than alongside it.
	broadcaster := NewCPFPBroadcaster(BroadcasterConfig{
		ChainSource:           cfg.ChainSource,
		Wallet:                cfg.Wallet,
		Log:                   cfg.Log,
		MaxFeeRateSatPerVByte: cfg.MaxFeeRateSatPerVByte,
		IncrementalRelayFeeSatPerVByte: cfg.
			IncrementalRelayFeeSatPerVByte,
		PreSubmitTestMempoolAccept: cfg.PreSubmitTestMempoolAccept,
		FeeInputJournal:            cfg.FeeInputJournal,
	})

	log := cfg.Log.UnwrapOr(btclog.Disabled)
	feeBumpFSM, feeBumpEnv := newFeeBumpStateMachine(broadcaster, log, nil)
	feeBumpEnv.journal = cfg.FeeSplitJournal

	return &TxBroadcasterActor{
		cfg:                    cfg,
		log:                    log,
		broadcaster:            broadcaster,
		feeBumpFSM:             feeBumpFSM,
		feeBumpEnv:             feeBumpEnv,
		tracked:                make(map[chainhash.Hash]*trackedTx),
		terminalNotifyInflight: make(map[string]struct{}),
	}
}

// SetSelfRef sets the actor's self-reference so chainsource callbacks can be
// mapped back into the actor mailbox.
func (a *TxBroadcasterActor) SetSelfRef(ref actor.TellOnlyRef[Msg]) {
	a.selfRef = ref
}

// Receive processes one tx confirmation actor message.
func (a *TxBroadcasterActor) Receive(ctx context.Context,
	msg Msg) fn.Result[Resp] {

	switch req := msg.(type) {
	case *ResumeFeeSplit:
		if err := a.resumeFeeSplit(ctx); err != nil {
			return fn.Err[Resp](err)
		}

		return fn.Ok[Resp](&EnsureConfirmedResp{})

	case *EnsureConfirmedReq:
		resp, err := a.handleEnsure(ctx, req)
		if err != nil {
			return fn.Err[Resp](err)
		}

		return fn.Ok[Resp](resp)

	case *CancelInterestReq:
		resp, err := a.handleCancel(ctx, req)
		if err != nil {
			return fn.Err[Resp](err)
		}

		return fn.Ok[Resp](resp)

	case *BumpNowReq:
		resp, err := a.handleBumpNow(ctx, req)
		if err != nil {
			return fn.Err[Resp](err)
		}

		return fn.Ok[Resp](resp)

	case *splitWatchResult:
		pending := a.feeBumpPending()
		if req.err != nil && pending != nil &&
			req.candidate == pending.txid {

			delete(a.splitSpendWatches, req.input)
			a.log.WarnS(ctx, "Register split input spend", req.err,
				"outpoint", req.input)
		}

		return fn.Ok[Resp](&EnsureConfirmedResp{})

	case *splitSpendObserved:
		pending := a.feeBumpPending()
		if pending != nil && pending.txid == req.candidate &&
			req.height > 0 {

			if req.spender == pending.txid {
				a.handleFanoutConfirmed(
					ctx, &confirmationObservedMsg{
						txid: pending.txid,
					},
				)
			} else {
				a.driveFeeBump(ctx, &feeBumpFanoutResolved{
					txid:    pending.txid,
					spender: req.spender,
				})
			}
		}

		return fn.Ok[Resp](&EnsureConfirmedResp{})

	case *confirmationObservedMsg:
		a.handleConfirmationObserved(ctx, req)

		return fn.Ok[Resp](&EnsureConfirmedResp{
			Txid:  req.txid,
			State: TxStateConfirmed,
		})

	case *confirmationReorgedMsg:
		a.handleConfirmationReorged(ctx, req)

		return fn.Ok[Resp](&EnsureConfirmedResp{
			Txid:  req.txid,
			State: TxStateAwaitingConfirmation,
		})

	case *confirmationDoneMsg:
		a.handleConfirmationDone(ctx, req)

		return fn.Ok[Resp](&EnsureConfirmedResp{
			Txid:  req.txid,
			State: TxStateFinalized,
		})

	case *blockEpochObservedMsg:
		a.handleBlockObserved(ctx, req)

		return fn.Ok[Resp](&EnsureConfirmedResp{
			State: TxStateAwaitingConfirmation,
		})

	case *terminalNotifyResultMsg:
		a.handleTerminalNotifyResult(ctx, req)

		return fn.Ok[Resp](&EnsureConfirmedResp{
			Txid: req.txid,
		})

	default:
		return fn.Err[Resp](
			fmt.Errorf("unknown txconfirm message: %T", msg),
		)
	}
}

// OnStop cleans up block and confirmation subscriptions held by the actor.
func (a *TxBroadcasterActor) OnStop(ctx context.Context) error {
	var firstErr error

	if a.blockSubscriptionActive && a.selfRef != nil {
		_, err := a.cfg.ChainSource.Ask(
			ctx, &chainsource.UnsubscribeBlocksRequest{
				CallerID: a.blockCallerID(),
			},
		).Await(ctx).Unpack()
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("unsubscribe blocks: %w", err)
		}
	}

	for _, entry := range a.tracked {
		state, err := entry.currentTxState()
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("current tx state %s: %w",
					entry.data.Txid, err)
			}

			continue
		}

		if isTerminalTxState(state) {
			// A terminal entry can still hold a registered conf
			// watch: a Failed entry never received Done, and a
			// Finalized entry whose Done-driven release raced
			// OnStop may not have torn it down yet. Release it so
			// the chainsource sub-actor does not leak for the
			// daemon's lifetime. confWatchRegistered guards the
			// common case where Done already released the watch.
			if entry.confWatchRegistered {
				if err := a.unregisterConfWatch(
					ctx, entry,
				); err != nil && firstErr == nil {

					firstErr = err
				}
			}

			if entry.fsm != nil {
				entry.fsm.Stop()
			}

			// Still evict here: terminal entries can hold
			// parent state between notifyConfirmed and the
			// tracked-map delete if OnStop races against the
			// tail end of a confirmation, and Evict is a
			// no-op when parentStates has no entry.
			a.broadcaster.Evict(ctx, entry.data.Txid)
			a.driveFeeBump(ctx, &feeBumpParentEvicted{
				parentTxid: entry.data.Txid,
			})

			continue
		}

		if err := a.unregisterConfWatch(ctx, entry); err != nil &&
			firstErr == nil {

			firstErr = err
		}

		if entry.fsm != nil {
			entry.fsm.Stop()
		}

		// Release the broadcaster's per-parent bump state and any
		// wallet-level fee-input lease it holds. Without this, a
		// daemon restart leaves lease rows in backends that persist
		// them across restarts (btcwallet, lndclient WalletKit) until
		// their configured expiry fires, blocking unrelated wallet
		// coin selection after restart. The recorded fee inputs stay:
		// the next process needs them to replace a live child.
		a.broadcaster.Release(ctx, entry.data.Txid)
		a.driveFeeBump(ctx, &feeBumpParentEvicted{
			parentTxid: entry.data.Txid,
		})
	}

	// Tear down the fanout FSM goroutine alongside the per-tracked-tx FSMs.
	if a.feeBumpFSM != nil {
		a.feeBumpFSM.Stop()
	}

	// Evictions must not block live actor turns. Join their wallet
	// releases here, bounded by the actor system's cleanup deadline.
	done := make(chan struct{})
	go func() {
		a.broadcaster.releases.Wait()
		close(done)
	}()
	select {
	case <-done:
		return firstErr

	case <-ctx.Done():
		return errors.Join(firstErr, ctx.Err())
	}
}

// handleEnsure creates or reuses confirmation tracking for one txid.
func (a *TxBroadcasterActor) handleEnsure(ctx context.Context,
	req *EnsureConfirmedReq) (*EnsureConfirmedResp, error) {

	if req == nil {
		return nil, fmt.Errorf("ensure request required")
	}

	if req.Tx == nil {
		return nil, fmt.Errorf("ensure request tx required")
	}

	if req.Subscriber == nil {
		return nil, fmt.Errorf("ensure request subscriber required")
	}

	if a.selfRef == nil {
		return nil, fmt.Errorf("self ref must be set before use")
	}

	txid := req.Tx.TxHash()
	if existing, ok := a.tracked[txid]; ok {
		if err := validateEnsureMatch(req, existing); err != nil {
			return nil, err
		}

		return a.attachExistingSubscriber(
			ctx, existing, trackedSubscriber{
				Ref:              req.Subscriber,
				pendingConfirmed: true,
			},
		)
	}

	if err := a.ensureBestHeight(ctx); err != nil {
		return nil, fmt.Errorf("best height: %w", err)
	}

	entry, err := a.newTrackedTx(ctx, req)
	if err != nil {
		return nil, err
	}
	a.tracked[txid] = entry

	if err := a.ensureBlockSubscription(ctx); err != nil {
		setupErr := fmt.Errorf("subscribe blocks: %w", err)
		cleanupCtx, cancel := context.WithTimeout(
			actor.WithoutTx(
				context.WithoutCancel(ctx),
			),
			setupCleanupTimeout,
		)
		a.cleanupFailedBlockSubscription(cleanupCtx, entry.data.Txid)
		a.discardIncompleteTrackedTx(cleanupCtx, entry)
		cancel()

		return nil, setupErr
	}

	if err := a.prepareInitialBroadcast(ctx, entry); err != nil {
		cleanupCtx, cancel := context.WithTimeout(
			actor.WithoutTx(
				context.WithoutCancel(ctx),
			),
			setupCleanupTimeout,
		)
		if cleanupErr := a.unregisterConfWatch(
			cleanupCtx, entry,
		); cleanupErr != nil {

			a.log.DebugS(cleanupCtx,
				"Confirmation watch cleanup failed after setup "+
					"error",
				"txid", entry.data.Txid,
				"caller_id", a.confCallerID(entry.data.Txid),
				slog.Any("err", cleanupErr),
			)
		}
		a.discardIncompleteTrackedTx(cleanupCtx, entry)
		cancel()

		return nil, err
	}

	_, err = a.submitTrackedTx(ctx, entry, false)
	state, err := a.recordInitialBroadcastOutcome(ctx, entry, err)
	if err != nil {
		// An Ask error never promises future notifications. Keep the
		// tracker for reconciliation when broadcast acceptance is
		// ambiguous, but require this caller to retry before attaching.
		delete(entry.subscribers, req.Subscriber.ID())

		return nil, err
	}

	return a.ensureRespForState(entry, state, true), nil
}

// prepareInitialBroadcast keeps the first transition inside setup. Registration
// can queue a historical confirmation just as the caller times out. If the FSM
// cannot leave New, unwind the watch before the next actor turn. No submission
// has been attempted yet, so there is no ambiguous outcome to reconcile.
func (a *TxBroadcasterActor) prepareInitialBroadcast(ctx context.Context,
	entry *trackedTx) error {

	if err := a.registerConfWatch(ctx, entry); err != nil {
		return fmt.Errorf("register conf: %w", err)
	}

	err := a.advanceTrackedTxFSM(ctx, entry, &trackedTxBroadcastStarted{})
	if err != nil {
		return fmt.Errorf("start broadcast: %w", err)
	}

	return nil
}

// cleanupFailedBlockSubscription removes a block subscription actor whose
// setup did not return success. Chainsource creates the actor before asking its
// backend to subscribe, so an error can leave that actor registered even though
// txconfirm never marked the shared subscription active.
func (a *TxBroadcasterActor) cleanupFailedBlockSubscription(ctx context.Context,
	txid chainhash.Hash) {

	_, err := a.cfg.ChainSource.Ask(
		ctx, &chainsource.UnsubscribeBlocksRequest{
			CallerID: a.blockCallerID(),
		},
	).Await(ctx).Unpack()
	if err != nil {
		a.log.DebugS(
			ctx, "Block subscription cleanup failed after setup "+
				"error",
			"txid", txid,
			"caller_id", a.blockCallerID(),
			slog.Any("err", err),
		)
	}
}

// discardIncompleteTrackedTx releases an entry that never finished setup
// before submission. The caller must separately remove any deterministic
// chainsource subscription actor that the failed setup call may have created.
func (a *TxBroadcasterActor) discardIncompleteTrackedTx(ctx context.Context,
	entry *trackedTx) {

	if entry.fsm != nil {
		entry.fsm.Stop()
	}

	// The caller retries, and the parent can still have a live child
	// from an earlier process, so keep its recorded fee inputs.
	a.broadcaster.Release(ctx, entry.data.Txid)
	a.driveFeeBump(ctx, &feeBumpParentEvicted{
		parentTxid: entry.data.Txid,
	})
	delete(a.tracked, entry.data.Txid)
}

// recordInitialBroadcastOutcome advances the FSM based on the result of an
// initial (or retried) broadcast whose acceptance is not yet proven. It is
// shared by the initial submit in handleEnsure and the
// interval-driven re-attempt in handleBlockObserved so both apply identical
// state semantics.
//
// The outcome is routed by error class:
//
//   - nil: submitTrackedTx already advanced the FSM to
//     AwaitingConfirmation, so there is nothing left to do.
//
//   - ErrParentAlreadyBroadcast: a live parent genuinely exists on another
//     path (typically the operator's redundant CPFP racing the client's own
//     broadcast). The conf watch is already registered, so advance to
//     AwaitingConfirmation and let it ride.
//
//   - a permanent/structural error (see isPermanentBroadcastError): the tx can
//     never be accepted as submitted, so retrying is pointless. Fail it
//     terminally and notify subscribers.
//
//   - explicit fee or structural rejection on an anchorless candidate: fail
//     this candidate with its class so the signing owner can act. A fee change
//     requires a new transaction, even when RetryUntilAccepted was requested.
//
//   - ambiguous missing/spent inputs: the submitted tx may already be mined.
//     Keep its watch and retry the same signed candidate at the block interval,
//     even without RetryUntilAccepted. A queued confirmation must not lose to
//     a terminal failure, and a conflicting spend must not imply acceptance.
//
//   - any other error on an opted-in tx or anchor (CPFP) parent: acceptance
//     is unproven and retrying the same transaction is safe. For example,
//     a transient backend failure, a missing confirmed fee input
//     (ErrCPFPFeeInputUnavailable), a min-relay-fee rejection of the zero-fee
//     anchor parent, a mempool-full condition, or a fee input spent out from
//     under us. These are exactly the conditions CPFP retry exists to overcome,
//     so the tx stays in Broadcasting (it must NOT report
//     AwaitingConfirmation), is re-attempted on the next interval, and
//     escalates to the operator past the configured threshold. The actor never
//     gives up on such a tx: a fraud-response checkpoint must land before the
//     counterparty's CSV-timeout path can win.
//
//   - any other error on a non-opted-in anchorless tx: direct broadcast with no
//     CPFP retry machinery. There is nothing to fee-bump and no fund-risk
//     retry contract, so fail it terminally as before.
//
// The returned state is the outcome proven by a successful FSM transition.
// This lets callers report the outcome without a second query, even if
// terminal notification delivery already evicted the entry.
func (a *TxBroadcasterActor) recordInitialBroadcastOutcome(ctx context.Context,
	entry *trackedTx, err error) (TxState, error) {

	a.maybeEnsureFeeInputSupply(ctx, err)
	directRejection := findAnchorOutput(entry.data.Tx) < 0 &&
		ClassifyBroadcastFailure(err) != BroadcastFailureUnknown

	switch {
	case err == nil:
		return TxStateAwaitingConfirmation, nil

	case errors.Is(err, ErrParentAlreadyBroadcast):
		// A live parent exists on another path, so the conf watch can
		// ride to confirmation. Advance to AwaitingConfirmation.
		a.log.DebugS(ctx,
			"Initial anchor broadcast deferring to existing path",
			"txid", entry.data.Txid, slog.Any("err", err),
		)

		err := a.advanceTrackedTxFSM(
			ctx, entry, &trackedTxBroadcastAccepted{
				Progress: trackedTxProgress{
					LastBroadcastHeight: fn.Some(
						a.bestHeight,
					),
				},
			},
		)

		return TxStateAwaitingConfirmation, err

	case isPermanentBroadcastError(err) || directRejection:
		// Structural errors cannot succeed unchanged. An explicit
		// direct fee rejection also needs the signing owner to change
		// the candidate, before any opt-in retry contract can resubmit
		// the same bytes. Anchor packages keep their existing CPFP
		// recovery path.
		err := a.failTrackedTx(
			ctx, entry, fmt.Sprintf("broadcast: %v", err),
		)

		return TxStateFailed, err

	case isAmbiguousSpendError(err) || entry.data.RetryUntilAccepted ||
		findAnchorOutput(entry.data.Tx) >= 0:

		// A spent input may belong to this already-confirmed tx; keep
		// the watch even without an opt-in retry contract. Otherwise
		// the queued confirmation can lose to a terminal failure. The
		// caller or anchor contract can also require retries.
		// Acceptance is unproven, so keep the same signed transaction
		// in Broadcasting, re-attempt next interval, and escalate
		// rather than give up.
		err := a.recordBroadcastFailure(ctx, entry, err)

		return TxStateBroadcasting, err

	default:
		// A non-anchor direct broadcast failed and has no CPFP retry
		// contract; fail terminally.
		err := a.failTrackedTx(
			ctx, entry, fmt.Sprintf("broadcast: %v", err),
		)

		return TxStateFailed, err
	}
}

// isPermanentBroadcastError reports whether a broadcast error is structural and
// can never succeed on retry, so even a retry-enabled tracked tx must fail
// terminally rather than spin in the Broadcasting retry loop. Transient
// conditions on an anchor parent are kept retryable, because on a fund-risk
// path (e.g. a fraud-response checkpoint) it is safer to keep trying and alert
// an operator than to silently abort a tx that must confirm.
func isPermanentBroadcastError(err error) bool {

	// A non-TRUC (non-v3) parent is a caller/programming error: the version
	// gate rejects it identically on every attempt, so retrying only spams.
	return errors.Is(err, ErrNonTRUCParent)
}

// recordBroadcastFailure keeps a never-broadcast tx in the Broadcasting state,
// increments its consecutive-failure counter, and escalates to the operator
// once the counter crosses the configured threshold. It never transitions the
// tx to a terminal state: a fraud-response checkpoint (and similar fund-risk
// txs) must keep retrying until it lands, so the escalation is informational
// rather than a give-up.
func (a *TxBroadcasterActor) recordBroadcastFailure(ctx context.Context,
	entry *trackedTx, cause error) error {

	currentState, stateErr := entry.currentFSMState()
	if stateErr != nil {
		return fmt.Errorf("read tracked tx state: %w", stateErr)
	}

	failures := trackedTxBroadcastFailures(currentState) + 1

	// The per-attempt record is routine (one line per retry interval), so
	// it logs at debug; the operator-facing signal is the throttled
	// escalation below.
	a.log.DebugS(ctx,
		"Initial broadcast reached no mempool; will retry",
		"txid", entry.data.Txid,
		slog.String("label", entry.data.Label),
		slog.Int("consecutive_failures", failures),
		slog.Any("cause", cause),
	)

	err := a.advanceTrackedTxFSM(
		ctx, entry, &trackedTxBroadcastFailed{
			Progress: trackedTxProgress{
				LastBroadcastHeight: fn.Some(a.bestHeight),
				BroadcastFailures:   failures,
			},
		},
	)
	if err != nil {
		return err
	}

	// Escalate once the failure count reaches the threshold. escalateLog
	// edge-triggers on the first crossing and then emits at most one
	// reminder per broadcastEscalationReminder, so a persistently stuck tx
	// stays visible without a warning on every retry interval. The message
	// is intentionally static so alerting can key on it.
	if failures >= a.cfg.BroadcastFailureAlertThreshold {
		entry.escalateLog.Do(func() {
			a.log.WarnS(ctx,
				"Tx broadcast repeatedly failing; operator "+
					"intervention may be required",
				cause,
				"txid", entry.data.Txid,
				slog.String("label", entry.data.Label),
				slog.Int("consecutive_failures", failures),
			)
		})
	}

	return nil
}

// handleCancel removes one subscriber from one tracked txid.
func (a *TxBroadcasterActor) handleCancel(ctx context.Context,
	req *CancelInterestReq) (*CancelInterestResp, error) {

	if req == nil {
		return nil, fmt.Errorf("cancel request required")
	}

	entry, ok := a.tracked[req.Txid]
	if !ok {
		return &CancelInterestResp{
			Txid: req.Txid,
		}, nil
	}

	_, removed := entry.subscribers[req.SubscriberID]
	delete(entry.subscribers, req.SubscriberID)

	resp := &CancelInterestResp{
		Txid:                 req.Txid,
		Removed:              removed,
		RemainingSubscribers: len(entry.subscribers),
	}

	if len(entry.subscribers) != 0 {
		return resp, nil
	}

	state, err := entry.currentTxState()
	if err != nil {
		return nil, err
	}

	if isTerminalTxState(state) {
		a.evictTerminal(ctx, entry)

		return resp, nil
	}

	if err := a.unregisterConfWatch(ctx, entry); err != nil {
		a.log.WarnS(ctx, "Failed to unregister confirmation watch",
			err, "txid", entry.data.Txid)
	}

	if entry.fsm != nil {
		entry.fsm.Stop()
	}

	// Release the broadcaster's per-parent state so any wallet-level
	// fee-input lease we took during broadcastWithCPFP is released
	// immediately, rather than lingering until the wallet's auto-expiry.
	// Without this, a caller who cancels before confirmation can starve
	// subsequent broadcasts of the same UTXO for up to an hour.
	a.broadcaster.Evict(ctx, entry.data.Txid)
	a.driveFeeBump(ctx, &feeBumpParentEvicted{
		parentTxid: entry.data.Txid,
	})

	delete(a.tracked, entry.data.Txid)
	resp.StoppedTracking = true

	return resp, nil
}

// handleBumpNow forces an immediate CPFP fee bump of an already-tracked
// transaction at an operator-supplied target rate, rather than waiting for the
// next interval-paced bump. It is a no-op (reported via Bumped=false) when the
// txid is not tracked, has already reached a terminal state, has not yet
// reached a mempool (still broadcasting, so there is nothing to bump), or
// carries no anchor to attach a child to. Otherwise it stamps the one-shot
// target rate onto the entry and runs one fee-bump pass, returning the
// submitted child's txid.
func (a *TxBroadcasterActor) handleBumpNow(ctx context.Context,
	req *BumpNowReq) (*BumpNowResp, error) {

	if req == nil {
		return nil, fmt.Errorf("bump request required")
	}

	entry, ok := a.tracked[req.Txid]
	if !ok {
		return &BumpNowResp{
			Txid:   req.Txid,
			Bumped: false,
			Reason: "transaction not tracked",
		}, nil
	}

	if entry.pendingFailureReason != "" {
		state, err := entry.currentTxState()
		if err != nil {
			return nil, err
		}

		return &BumpNowResp{
			Txid:   req.Txid,
			State:  state,
			Bumped: false,
			Reason: "transaction has a pending terminal transition",
		}, nil
	}

	state, err := entry.currentTxState()
	if err != nil {
		return nil, err
	}

	// Locate the anchor up front: it decides both whether a bump is
	// possible at all and whether a never-broadcast parent can be carried
	// into the mempool by a package submit.
	anchorIdx := findAnchorOutput(entry.data.Tx)
	funded := anchorIdx >= 0 && anchorIsFunded(entry.data.Tx, anchorIdx)

	switch {
	case state == TxStateConfirmed:
		return &BumpNowResp{
			Txid:   req.Txid,
			State:  state,
			Reason: "transaction already confirmed",
		}, nil

	case state == TxStateFailed:
		return &BumpNowResp{
			Txid:   req.Txid,
			State:  state,
			Reason: "transaction in terminal failure",
		}, nil

	// An entry still in New never accepted its initial submission event;
	// there is nothing coherent to bump yet.
	case state == TxStateNew:
		return &BumpNowResp{
			Txid:   req.Txid,
			State:  state,
			Reason: "transaction not yet submitted",
		}, nil

	// A concurrent bump pass is already in flight (or the FSM was left
	// mid-transition); stacking a second one would race the replacement
	// accounting.
	case state == TxStateFeeBumping:
		return &BumpNowResp{
			Txid:   req.Txid,
			State:  state,
			Reason: "fee bump already in progress",
		}, nil

	// An ephemeral (zero-fee) parent that has not reached any mempool is
	// already being re-submitted as a full CPFP package by the retry loop
	// on every interval; a forced pass adds nothing. A FUNDED parent in
	// Broadcasting is different — its retries are plain direct broadcasts
	// at its fixed fee, so it falls through to the forced package submit
	// below, which is exactly what carries a never-in-mempool parent in.
	case state == TxStateBroadcasting && !funded:
		return &BumpNowResp{
			Txid:   req.Txid,
			State:  state,
			Reason: "transaction not yet in mempool",
		}, nil
	}

	// Only an anchor-bearing parent can be CPFP-bumped; a plain parent has
	// no child handle, so report the no-op rather than spinning up a doomed
	// fee-bump pass.
	if anchorIdx < 0 {
		return &BumpNowResp{
			Txid:   req.Txid,
			State:  state,
			Reason: "transaction has no anchor to bump",
		}, nil
	}

	// Stamp the one-shot operator target rate; broadcastTrackedTxOpts
	// consumes and clears the override on every outcome.
	entry.pendingTargetFeeRate = req.TargetFeeRateSatPerVByte

	// A funded parent still in Broadcasting never reached a mempool on its
	// own fee, so its bump stays on the Broadcasting state track (the
	// success condition is "parent finally landed") while still submitting
	// as a parent+child package.
	nextState := TxStateFeeBumping
	if state == TxStateBroadcasting {
		nextState = TxStateBroadcasting
	}

	result, bumpErr := a.broadcastTrackedTxOpts(ctx, entry, nextState, true)
	if bumpErr != nil {
		// A never-broadcast parent routes its failure through the
		// shared initial-outcome handler: it stays in Broadcasting
		// (with the escalation counter ticking) or fails terminally on
		// structural errors, identical to an interval retry.
		if nextState == TxStateBroadcasting {
			bumpedState, err := a.recordInitialBroadcastOutcome(
				ctx, entry, bumpErr,
			)
			if err != nil {
				return nil, err
			}

			return &BumpNowResp{
				Txid:   req.Txid,
				State:  bumpedState,
				Bumped: false,
				Reason: fmt.Sprintf("fee bump failed: %v",
					bumpErr),
			}, nil
		}

		a.maybeEnsureFeeInputSupply(ctx, bumpErr)

		// A failed forced bump is non-terminal, exactly like an
		// interval-paced bump failure: the original broadcast is still
		// live and the confirmation watch remains active. Recover the
		// FSM back to AwaitingConfirmation with an updated broadcast
		// height so the next interval bump waits the full interval.
		a.log.WarnS(ctx, "Forced fee bump failed", bumpErr,
			"txid", entry.data.Txid)

		if err := a.advanceTrackedTxFSM(
			ctx, entry, &trackedTxBroadcastAccepted{
				Progress: trackedTxProgress{
					LastBroadcastHeight: fn.Some(
						a.bestHeight,
					),
				},
			},
		); err != nil {
			return nil, err
		}

		return &BumpNowResp{
			Txid:   req.Txid,
			State:  TxStateAwaitingConfirmation,
			Bumped: false,
			Reason: fmt.Sprintf("fee bump failed: %v", bumpErr),
		}, nil
	}

	// A submission that produced no CPFP child did not actually bump
	// anything: the ephemeral path's hail-mary fallback re-broadcasts the
	// parent directly when child setup fails, and reporting that as a
	// successful bump would hide the failure from the operator. Report the
	// honest no-op instead; the tracked tx remains live either way.
	if result.ChildTxid == nil {
		return &BumpNowResp{
			Txid:   req.Txid,
			State:  TxStateAwaitingConfirmation,
			Bumped: false,
			Reason: "cpfp child unavailable; parent re-broadcast " +
				"directly without a fee bump",
		}, nil
	}

	// Surface the rate the package actually targets so a silently clamped
	// operator request is visible: Clamped is true when the supplied target
	// exceeded the broadcaster's ceiling and was reduced.
	return &BumpNowResp{
		Txid:      req.Txid,
		State:     TxStateAwaitingConfirmation,
		Bumped:    true,
		ChildTxid: copyHash(result.ChildTxid),

		EffectiveFeeRateSatPerVByte: result.FeeRate,
		Clamped: req.TargetFeeRateSatPerVByte > 0 &&
			result.FeeRate < req.TargetFeeRateSatPerVByte,
	}, nil
}

// handleConfirmationObserved advances a tracked txid into the reversible
// Confirmed state and fans TxConfirmed out to all subscribers. The
// confirmation watch is intentionally kept alive: a subsequent reorg
// would arrive on the same registration, and the entry must stay
// observable so the chainsource sub-actor's reorg/done channels reach
// this layer. The terminal Finalized state is reached separately when
// the backend emits a Done signal.
func (a *TxBroadcasterActor) handleConfirmationObserved(ctx context.Context,
	msg *confirmationObservedMsg) {

	if a.handleFanoutConfirmed(ctx, msg) {
		return
	}

	entry, ok := a.tracked[msg.txid]
	if !ok {
		return
	}

	state, err := entry.currentTxState()
	if err != nil {
		a.log.WarnS(ctx, "Failed to read tracked tx state",
			err, "txid", entry.data.Txid)

		return
	}

	// Terminal entries (Failed / Finalized) are sticky; if delivery to
	// any subscriber was deferred, retry it and evict on success.
	if isTerminalTxState(state) {
		if a.retryLifecycleNotifications(ctx, entry) {
			a.evictTerminal(ctx, entry)
		}

		return
	}

	// An already-Confirmed entry receiving another Confirmed event
	// without an intervening Reorged is unexpected on a well-behaved
	// backend (the chainsource sub-actor only re-fires Confirmed after
	// a reorg), but we tolerate it by re-delivering TxConfirmed rather
	// than failing the FSM.
	if state == TxStateConfirmed {
		entry.pendingFailureReason = ""

		a.notifyConfirmed(
			ctx, entry, msg.blockHeight, msg.blockHash,
			msg.numConfs,
		)

		return
	}

	// Chain confirmation supersedes an earlier ambiguous broadcast
	// failure even if persisting the confirmation transition fails. Leaving
	// the reason latched would let the next block move a mined transaction
	// into Failed while its FSM still reports Broadcasting.
	entry.pendingFailureReason = ""

	if err := a.advanceTrackedTxFSM(ctx, entry, &trackedTxConfirmed{
		BlockHeight: msg.blockHeight,
		BlockHash:   msg.blockHash,
	}); err != nil {

		a.log.WarnS(ctx, "Failed to confirm tracked tx FSM",
			err, "txid", entry.data.Txid)

		return
	}
	a.notifyConfirmed(
		ctx, entry, msg.blockHeight, msg.blockHash, msg.numConfs,
	)
}

// handleConfirmationReorged moves a Confirmed tracked txid back into
// AwaitingConfirmation and fans TxReorged out to all subscribers. The
// confirmation watch stays alive on the chainsource side, so a
// subsequent re-confirmation arrives on the same registration and drives
// another handleConfirmationObserved.
func (a *TxBroadcasterActor) handleConfirmationReorged(ctx context.Context,
	msg *confirmationReorgedMsg) {

	entry, ok := a.tracked[msg.txid]
	if !ok {
		return
	}

	state, err := entry.currentTxState()
	if err != nil {
		a.log.WarnS(ctx, "Failed to read tracked tx state",
			err, "txid", entry.data.Txid)

		return
	}

	// Only Confirmed entries can be reorged. A reorg ping in any other
	// state is benign and dropped: it may be a late notification for an
	// entry the actor has already evicted or terminally failed.
	if state != TxStateConfirmed {
		return
	}

	if err := a.advanceTrackedTxFSM(
		ctx, entry, &trackedTxReorged{},
	); err != nil {

		a.log.WarnS(ctx, "Failed to apply reorg to tracked tx",
			err, "txid", entry.data.Txid)

		return
	}

	a.notifyReorged(ctx, entry)
}

// handleConfirmationDone moves a Confirmed tracked txid into the terminal
// Finalized state, fans TxFinalized out to all subscribers, releases the
// confirmation watch, and evicts the entry.
func (a *TxBroadcasterActor) handleConfirmationDone(ctx context.Context,
	msg *confirmationDoneMsg) {

	entry, ok := a.tracked[msg.txid]
	if !ok {
		return
	}

	state, err := entry.currentTxState()
	if err != nil {
		a.log.WarnS(ctx, "Failed to read tracked tx state",
			err, "txid", entry.data.Txid)

		return
	}

	// Only Confirmed entries can be finalized. A Done ping for an entry
	// that is not Confirmed has three possible origins:
	//
	//  - Idempotent re-delivery for a tx that is already Finalized: a
	//    benign no-op.
	//
	//  - Late arrival while the entry is in AwaitingConfirmation
	//    after a reorg: structurally anomalous for the current
	//    backends — chainntnfs (in-process lnd) only writes Done
	//    after the tx has matured past the safety depth, and the
	//    lndclient adapter never writes the channel at all and
	//    relies on height-based synthesis (which is gated on
	//    confirmHeight, reset to 0 on reorg). A future backend that
	//    DID fire Done during the reorg gap would land here, the
	//    chainsource sub-actor would already have exited (Done is
	//    one-shot), and this txid would stop receiving new events.
	//    The watch is unrecoverable without a fresh RegisterConf
	//    from this layer.
	//
	// We log + drop rather than failing the entry: the realistic
	// backends do not produce this state, and failing on a hypothetical
	// edge case would break callers that rely on the FSM staying live
	// for re-confirmation after a reorg. If the log starts firing in
	// the wild, the right follow-up is to re-register the conf watch
	// from here (see registerConfWatch) rather than relax the guard.
	if state != TxStateConfirmed {
		a.log.WarnS(ctx, "Dropping confirmation Done for non-Confirmed "+
			"entry; chainsource watch is gone, entry will not "+
			"receive further reorg/finality events",
			fmt.Errorf("state %s", state),
			"txid", entry.data.Txid)

		return
	}

	// Snapshot the confirmation height BEFORE advancing the FSM so we
	// can attach it to the outgoing TxFinalized event; the new state
	// preserves it but reading from the FSM state directly avoids a
	// second state-lookup roundtrip.
	fsmState, err := entry.currentFSMState()
	if err != nil {
		a.log.WarnS(ctx, "Failed to read tracked tx FSM state",
			err, "txid", entry.data.Txid)

		return
	}
	confirmHeight, _ := trackedTxConfirmHeight(fsmState)
	confirmBlockHash, _ := trackedTxConfirmBlockHash(fsmState)

	if err := a.advanceTrackedTxFSM(
		ctx, entry, &trackedTxFinalized{},
	); err != nil {

		a.log.WarnS(ctx, "Failed to finalize tracked tx",
			err, "txid", entry.data.Txid)

		return
	}

	// Only release the conf watch and evict once every subscriber has
	// acknowledged the terminal TxFinalized notification. Failed
	// deliveries leave the entry in place so retryLifecycleNotifications
	// can resend on a later actor tick.
	if !a.notifyFinalized(ctx, entry, confirmHeight, confirmBlockHash) {
		return
	}

	if err := a.unregisterConfWatch(ctx, entry); err != nil {
		a.log.WarnS(ctx, "Failed to unregister confirmation watch",
			err, "txid", entry.data.Txid)
	}

	a.evictTerminal(ctx, entry)
}

// isTerminalTxState reports whether a public TxState value represents a
// terminal lifecycle stage that the actor will not advance further on
// its own.
func isTerminalTxState(state TxState) bool {
	switch state {
	case TxStateFinalized, TxStateFailed:
		return true

	default:
		return false
	}
}

// handleBlockObserved records a new best height and drives interval-paced
// retries for eligible pending transactions. Two distinct retry paths exist:
//
//   - A tx still in Broadcasting reached no mempool on its initial attempt.
//     It is re-broadcast from scratch and the result routed through
//     recordInitialBroadcastOutcome, so a continued failure stays in
//     Broadcasting (and escalates) while a success advances to
//     AwaitingConfirmation.
//
//   - A tx in AwaitingConfirmation already reached a mempool and is
//     fee-bumped. Fee-bump failures are intentionally non-terminal: the
//     original broadcast is still live and the confirmation watch remains
//     active, so the tx may still confirm on its own. We recover the FSM back
//     to AwaitingConfirmation with the new height so the next block
//     observation evaluates eligibility freshly — an attempt that failed at
//     height H is not retried until at least FeeBumpIntervalBlocks have
//     elapsed since H.
func (a *TxBroadcasterActor) handleBlockObserved(ctx context.Context,
	msg *blockEpochObservedMsg) {

	if !a.hasBestHeight || msg.height > a.bestHeight {
		a.bestHeight = msg.height
		a.hasBestHeight = true
	}

	// A recorded split remains wallet work even if every original
	// subscriber stopped or the daemon restarted before any job resumed.
	if pending := a.feeBumpPending(); pending != nil &&
		a.cfg.FeeSplitJournal != nil {

		if err := a.watchFeeSplit(ctx, pending); err != nil {
			a.log.WarnS(ctx, "Unable to restore fee split watch",
				err,
			)
		}
		a.driveFeeBump(ctx, &feeBumpDemandsObserved{
			height: msg.height, retryInterval: a.
				cfg.
				FeeBumpIntervalBlocks,
		})
	}

	for _, entry := range a.tracked {
		if a.retryPendingFailure(ctx, entry) {
			continue
		}

		state, err := entry.currentTxState()
		if err != nil {
			a.log.WarnS(ctx, "Failed to read tracked tx state",
				err, "txid", entry.data.Txid)
			continue
		}

		if isTerminalTxState(state) {
			if a.retryLifecycleNotifications(ctx, entry) {
				a.evictTerminal(ctx, entry)
			}

			continue
		}
		if state == TxStateConfirmed {
			a.retryLifecycleNotifications(ctx, entry)

			continue
		}

		switch {
		// A tx that never reached any mempool is re-attempted from
		// scratch and routed through the shared outcome handler.
		case a.shouldRetryBroadcast(entry):
			_, err := a.broadcastTrackedTx(
				ctx, entry, TxStateBroadcasting,
			)
			_, outcomeErr := a.recordInitialBroadcastOutcome(
				ctx, entry, err,
			)
			if outcomeErr != nil {
				a.log.WarnS(ctx, "Failed to record broadcast "+
					"outcome",
					outcomeErr, "txid", entry.data.Txid)
			}

		// A tx already in a mempool is fee-bumped.
		case a.shouldFeeBump(entry):
			if _, err := a.broadcastTrackedTx(
				ctx, entry, TxStateFeeBumping,
			); err != nil {

				a.maybeEnsureFeeInputSupply(ctx, err)

				// Fee-bump failures are non-terminal. The
				// original broadcast is still live and the
				// confirmation watch remains active, so the tx
				// may still confirm without the bump. Recover
				// the FSM back to AwaitingConfirmation with an
				// updated broadcast height so the next bump
				// waits the full interval.
				//
				// A cap-reached refusal is an expected
				// steady-state condition -- the tx is
				// intentionally parked at the configured max
				// fee rate -- rather than a transient failure,
				// so it is logged at debug to avoid emitting a
				// warning every interval for the tx's whole
				// lifetime (wavelength#403).
				switch {
				case errors.Is(err, ErrFeeRateCapReached):
					a.log.DebugS(ctx, "Fee bump held at the "+
						"max fee rate cap; leaving tx at "+
						"its last in-cap fee",
						"txid", entry.data.Txid)

				case errors.Is(err, ErrParentAlreadyBroadcast):
					a.log.DebugS(ctx, "Fee bump child rejected "+
						"after parent reached the network; "+
						"will retry",
						"txid", entry.data.Txid,
						slog.Any("err", err))

				case errors.Is(
					err, ErrConflictingChildRejected,
				):

					// The parent remains live and the
					// learned floor guides the next bounded
					// retry.
					a.log.DebugS(ctx, "Fee bump child conflicts "+
						"with an existing child; retaining "+
						"fee floor for retry",
						"txid", entry.data.Txid,
						slog.Any("err", err))

				default:
					a.log.WarnS(ctx, "Fee bump failed, "+
						"will retry", err,
						"txid", entry.data.Txid)
				}

				progress := trackedTxProgress{
					LastBroadcastHeight: fn.Some(
						a.bestHeight,
					),
				}
				_ = a.advanceTrackedTxFSM(
					ctx, entry, &trackedTxBroadcastAccepted{
						Progress: progress,
					},
				)
			}
		}
	}
}

// attachExistingSubscriber attaches a new subscriber to an already-tracked
// txid or immediately replays a terminal result.
func (a *TxBroadcasterActor) attachExistingSubscriber(ctx context.Context,
	entry *trackedTx, subscriber trackedSubscriber) (*EnsureConfirmedResp,
	error) {

	state, err := entry.currentFSMState()
	if err != nil {
		return nil, fmt.Errorf("read tracked tx state: %w", err)
	}

	// A previous Ask can leave a terminal transition queued when its
	// context expires after an ambiguous broadcast result. Do not attach a
	// new subscriber that would receive that stale request's TxFailed on
	// the next actor tick. The caller can retry after the actor reconciles
	// or a confirmation supersedes the pending transition.
	if entry.pendingFailureReason != "" {
		return nil, fmt.Errorf("transaction %v has a pending terminal "+
			"transition", entry.data.Txid)
	}

	subID := subscriber.Ref.ID()
	switch state := state.(type) {
	case *trackedTxStateConfirmed:
		confirmHeight, _ := trackedTxConfirmHeight(state)
		txConfirmed := &TxConfirmed{
			Txid:        entry.data.Txid,
			BlockHeight: confirmHeight,
			BlockHash:   state.ConfirmBlockHash,
			NumConfs:    entry.data.TargetConfs,
		}

		// Reliable replay of the at-least-once TxConfirmed contract.
		// A live subscriber is retained so it receives any later
		// TxReorged or TxFinalized, and on timeout the per-tick
		// retryLifecycleNotifications re-attempts delivery via the
		// still-true pendingConfirmed flag until it lands. A stopped
		// subscriber is not attached because it cannot recover.
		outcome := a.notifyOneConfirmed(
			ctx, subscriber.Ref, entry.data.Txid, txConfirmed,
		)
		switch outcome {
		case terminalNotifyDelivered:
			subscriber.pendingConfirmed = false
			entry.subscribers[subID] = subscriber

		case terminalNotifyPending:
			entry.subscribers[subID] = subscriber

		case terminalNotifySubscriberStopped:
			// The new subscriber was never inserted, so there is no
			// tracked interest to remove.
		}

	case *trackedTxStateFinalized:
		// Finalized is terminal. Deliver TxFinalized reliably and
		// retain on timeout so the per-tick retry path can finish
		// the handoff. Note that a late-attaching subscriber has
		// not yet received TxConfirmed; TxFinalized carries the
		// authoritative confirmation height so consumers that need
		// it (sweep-finality gates etc.) can recover without an
		// out-of-band lookup.
		subscriber.pendingConfirmed = false
		if a.notifyOneFinalized(
			ctx, subscriber.Ref, entry.data.Txid,
			state.ConfirmHeight, entry.data.TargetConfs,
		) == terminalNotifyPending {

			entry.subscribers[subID] = subscriber
		}

	case *trackedTxStateFailed:
		reason, _ := trackedTxFailureReason(state)
		if a.notifyOneFailed(
			ctx, subscriber.Ref, entry.data.Txid, reason,
		) == terminalNotifyPending {

			entry.subscribers[subID] = subscriber
		}

	default:
		entry.subscribers[subID] = subscriber
	}

	return a.ensureRespForState(
		entry, txStateFromTrackedState(state), false,
	), nil
}

// ensureRespForState constructs an EnsureConfirmedResp when the actor has
// already proven the state through a successful transition.
func (a *TxBroadcasterActor) ensureRespForState(entry *trackedTx, state TxState,
	created bool) *EnsureConfirmedResp {

	return &EnsureConfirmedResp{
		Txid:    entry.data.Txid,
		State:   state,
		Created: created,
	}
}

// newTrackedTx constructs the initial state for a newly-tracked txid.
func (a *TxBroadcasterActor) newTrackedTx(ctx context.Context,
	req *EnsureConfirmedReq) (*trackedTx, error) {

	targetConfs := normalizeTargetConfs(req)

	txCopy := req.Tx.Copy()
	txid := txCopy.TxHash()
	confirmationPkScript, err := confirmationPkScriptForRequest(req, txCopy)
	if err != nil {
		return nil, err
	}
	heightHint := req.HeightHint
	if heightHint == 0 {
		heightHint = defaultHeightHint(a.bestHeight)
	}

	fsmLog := a.log.WithPrefix("trackedtx(" + txid.String() + ")")
	data := trackedTxData{
		Tx:   txCopy,
		Txid: txid,
		ConfirmationPkScript: append(
			[]byte(nil), confirmationPkScript...,
		),
		Label:                     req.Label,
		HeightHint:                heightHint,
		TargetConfs:               targetConfs,
		ParentFee:                 req.ParentFee,
		RetryUntilAccepted:        req.RetryUntilAccepted,
		InitialFeeRateSatPerVByte: req.InitialFeeRateSatPerVByte,
	}
	fsm := newTrackedTxStateMachine(fsmLog, data)

	// The per-transaction FSM is actor-owned. Cancellation, terminal
	// eviction, and actor shutdown stop it explicitly. It must not inherit
	// the Ask caller's deadline or database transaction after admission.
	fsmCtx := actor.WithoutTx(context.WithoutCancel(ctx))
	fsm.Start(fsmCtx)

	return &trackedTx{
		data: data,
		fsm:  fsm,
		subscribers: map[string]trackedSubscriber{
			req.Subscriber.ID(): {
				Ref:              req.Subscriber,
				pendingConfirmed: true,
			},
		},
		escalateLog: rate.Sometimes{
			First:    1,
			Interval: broadcastEscalationReminder,
		},
	}, nil
}

// defaultHeightHint derives a nonzero confirmation height hint from the
// actor's latest observed best height.
func defaultHeightHint(bestHeight int32) uint32 {
	if bestHeight <= 0 {
		return 1
	}

	return uint32(bestHeight)
}

// normalizeTargetConfs returns the effective TargetConfs the actor will
// track for a request, applying the zero-value default (1) consistently
// with newTrackedTx.
func normalizeTargetConfs(req *EnsureConfirmedReq) uint32 {
	if req.TargetConfs == 0 {
		return 1
	}

	return req.TargetConfs
}

// validateEnsureMatch checks that an incoming EnsureConfirmedReq is
// compatible with the already-tracked entry for the same txid. Two
// callers that share a txid must also agree on TargetConfs and
// ConfirmationPkScript and RetryUntilAccepted, otherwise the lifecycle one of
// them receives would not match the criteria it asked for.
func validateEnsureMatch(req *EnsureConfirmedReq, existing *trackedTx) error {
	if req.RetryUntilAccepted != existing.data.RetryUntilAccepted {
		return fmt.Errorf("%w: txid=%s retry policy mismatch",
			ErrEnsureParamsMismatch, existing.data.Txid)
	}

	reqConfs := normalizeTargetConfs(req)
	if reqConfs != existing.data.TargetConfs {
		return fmt.Errorf("%w: txid=%s existing=%d incoming=%d",
			ErrEnsureParamsMismatch, existing.data.Txid,
			existing.data.TargetConfs, reqConfs)
	}

	reqScript, err := confirmationPkScriptForRequest(req, req.Tx)
	if err != nil {
		return err
	}

	if !bytes.Equal(reqScript, existing.data.ConfirmationPkScript) {
		return fmt.Errorf("%w: txid=%s pkscript mismatch",
			ErrEnsureParamsMismatch, existing.data.Txid)
	}

	return nil
}

// confirmationPkScriptForRequest returns the script txconfirm should watch for
// confirmations of the tracked transaction.
func confirmationPkScriptForRequest(req *EnsureConfirmedReq,
	tx *wire.MsgTx) ([]byte, error) {

	if len(req.ConfirmationPkScript) != 0 {
		return append([]byte(nil), req.ConfirmationPkScript...), nil
	}

	if tx == nil {
		return nil, fmt.Errorf("ensure request tx required")
	}

	if len(tx.TxOut) == 0 {
		return nil, fmt.Errorf("confirmation pkscript required")
	}

	if len(tx.TxOut[0].PkScript) == 0 {
		return nil, fmt.Errorf("confirmation pkscript required")
	}

	return append([]byte(nil), tx.TxOut[0].PkScript...), nil
}

// ensureBestHeight loads the current best block height on first use.
func (a *TxBroadcasterActor) ensureBestHeight(ctx context.Context) error {
	if a.hasBestHeight {
		return nil
	}

	resp, err := a.cfg.ChainSource.Ask(
		ctx, &chainsource.BestHeightRequest{},
	).Await(ctx).Unpack()
	if err != nil {
		return err
	}

	bestResp, ok := resp.(*chainsource.BestHeightResponse)
	if !ok {
		return fmt.Errorf("unexpected best height response %T", resp)
	}

	a.bestHeight = bestResp.Height
	a.hasBestHeight = true

	return nil
}

// ensureBlockSubscription starts the shared block epoch subscription on first
// use.
func (a *TxBroadcasterActor) ensureBlockSubscription(
	ctx context.Context) error {

	if a.blockSubscriptionActive {
		return nil
	}

	notifyRef := chainsource.MapBlockEpoch(
		a.selfRef,
		func(epoch chainsource.BlockEpoch) Msg {
			return &blockEpochObservedMsg{
				height: epoch.Height,
			}
		},
	)

	_, err := a.cfg.ChainSource.Ask(
		ctx, &chainsource.SubscribeBlocksRequest{
			CallerID:    a.blockCallerID(),
			NotifyActor: fn.Some(notifyRef),
		},
	).Await(ctx).Unpack()
	if err != nil {
		return err
	}

	a.blockSubscriptionActive = true

	return nil
}

// registerConfWatch registers a confirmation watch for one tracked txid.
// The watch is registered in reorg-aware mode so the tracked entry can
// observe a confirmation being reorged out and a confirmation maturing
// past the backend's reorg-safety depth.
func (a *TxBroadcasterActor) registerConfWatch(ctx context.Context,
	entry *trackedTx) error {

	txid := entry.data.Txid
	notifyRef := chainsource.MapConfirmationEvent(
		a.selfRef,
		func(event chainsource.ConfirmationEvent) Msg {
			return &confirmationObservedMsg{
				txid:        event.Txid,
				blockHeight: event.BlockHeight,
				blockHash:   event.BlockHash,
				numConfs:    event.NumConfs,
			}
		},
	)
	reorgRef := chainsource.MapConfReorgedEvent(
		a.selfRef,
		func(event chainsource.ConfReorgedEvent) Msg {
			return &confirmationReorgedMsg{txid: event.Txid}
		},
	)
	doneRef := chainsource.MapConfDoneEvent(
		a.selfRef,
		func(event chainsource.ConfDoneEvent) Msg {
			return &confirmationDoneMsg{txid: event.Txid}
		},
	)

	_, err := a.cfg.ChainSource.Ask(
		ctx, &chainsource.RegisterConfRequest{
			CallerID: a.confCallerID(entry.data.Txid),
			Txid:     &txid,
			PkScript: append(
				[]byte(nil), entry.data.ConfirmationPkScript...,
			),
			TargetConfs:   entry.data.TargetConfs,
			HeightHint:    entry.data.HeightHint,
			NotifyActor:   fn.Some(notifyRef),
			NotifyReorged: fn.Some(reorgRef),
			NotifyDone:    fn.Some(doneRef),
		},
	).Await(ctx).Unpack()
	if err != nil {
		return err
	}

	entry.confWatchRegistered = true

	return nil
}

// unregisterConfWatch unregisters the confirmation watch for one tracked
// txid.
//
// The unregister request must supply the same fields that were used at
// registration time — CallerID, Txid, PkScript, and TargetConfs — because
// chainsource derives the sub-actor's service key by hashing all four
// together. Omitting PkScript here (as an earlier revision of this file
// did) produces a different service key and silently leaks the conf
// sub-actor for every tracked txid.
func (a *TxBroadcasterActor) unregisterConfWatch(ctx context.Context,
	entry *trackedTx) error {

	txid := entry.data.Txid
	_, err := a.cfg.ChainSource.Ask(
		ctx, &chainsource.UnregisterConfRequest{
			CallerID: a.confCallerID(entry.data.Txid),
			Txid:     &txid,
			PkScript: append(
				[]byte(nil), entry.data.ConfirmationPkScript...,
			),
			TargetConfs: entry.data.TargetConfs,
		},
	).Await(ctx).Unpack()
	if err != nil {
		return fmt.Errorf("unregister conf %s: %w", entry.data.Txid,
			err)
	}

	entry.confWatchRegistered = false

	return nil
}

// broadcastTrackedTx submits one tracked transaction and records the latest
// broadcast metadata. The fee-bump intent is derived from the FSM state being
// entered: a FeeBumping pass builds a CPFP child, a Broadcasting pass is an
// initial (or retried) submission.
func (a *TxBroadcasterActor) broadcastTrackedTx(ctx context.Context,
	entry *trackedTx, nextState TxState) (*BroadcastResult, error) {

	return a.broadcastTrackedTxOpts(
		ctx, entry, nextState, nextState == TxStateFeeBumping,
	)
}

// broadcastTrackedTxOpts is broadcastTrackedTx with an explicit fee-bump
// intent, decoupled from the FSM state. A forced bump of a funded-anchor
// parent that never reached a mempool stays on the Broadcasting state track
// (its success path is "parent finally landed", not "replacement landed") but
// must still submit as a CPFP package, which is what isFeeBump controls.
func (a *TxBroadcasterActor) broadcastTrackedTxOpts(ctx context.Context,
	entry *trackedTx, nextState TxState, isFeeBump bool) (*BroadcastResult,
	error) {

	var startEvent trackedTxEvent
	switch nextState {
	case TxStateBroadcasting:
		startEvent = &trackedTxBroadcastStarted{}

	case TxStateFeeBumping:
		startEvent = &trackedTxFeeBumpStarted{}

	default:
		return nil, fmt.Errorf("unexpected broadcast state %v",
			nextState)
	}

	// The one-shot target rate applies to exactly one bump attempt
	// regardless of its outcome (including an early FSM-advance failure
	// below), so clear it on every exit path: a failed forced bump must not
	// silently pin the operator's rate onto later interval-paced bumps.
	if isFeeBump {
		defer func() {
			entry.pendingTargetFeeRate = 0
		}()
	}

	if err := a.advanceTrackedTxFSM(ctx, entry, startEvent); err != nil {
		return nil, err
	}

	return a.submitTrackedTx(ctx, entry, isFeeBump)
}

// submitTrackedTx submits an attempt that has already entered Broadcasting
// or FeeBumping and records acceptance in the FSM.
func (a *TxBroadcasterActor) submitTrackedTx(ctx context.Context,
	entry *trackedTx, isFeeBump bool) (*BroadcastResult, error) {

	targetFeeRate := entry.data.InitialFeeRateSatPerVByte
	if isFeeBump {
		targetFeeRate = entry.pendingTargetFeeRate
	}

	// A fee-bump pass is what builds a CPFP child for a funded-anchor
	// parent (the initial pass broadcasts the parent directly). Carry the
	// parent's own fee so the child only pays the package shortfall.
	result, err := a.broadcaster.Submit(
		ctx, a.bestHeight, &BroadcastRequest{
			Tx:                       entry.data.Tx,
			Label:                    entry.data.Label,
			IsFeeBump:                isFeeBump,
			ParentFee:                entry.data.ParentFee,
			TargetFeeRateSatPerVByte: targetFeeRate,
		},
	)
	if err != nil {
		return nil, err
	}

	if err := a.advanceTrackedTxFSM(
		ctx, entry, &trackedTxBroadcastAccepted{
			Progress: trackedTxProgress{
				LastBroadcastHeight: fn.Some(a.bestHeight),
				CurrentFeeRate:      result.FeeRate,
				ChildTxid:           copyHash(result.ChildTxid),
			},
		},
	); err != nil {
		return nil, err
	}

	return result, nil
}

// shouldFeeBump reports whether a tracked transaction that already reached a
// mempool is eligible for another fee-bump attempt at the current height.
func (a *TxBroadcasterActor) shouldFeeBump(entry *trackedTx) bool {
	return a.broadcastIntervalElapsed(entry, TxStateAwaitingConfirmation)
}

// shouldRetryBroadcast reports whether a tracked transaction that has not yet
// reached any mempool (still in Broadcasting after a total broadcast failure)
// is due for another initial-broadcast attempt at the current height.
func (a *TxBroadcasterActor) shouldRetryBroadcast(entry *trackedTx) bool {
	return a.broadcastIntervalElapsed(entry, TxStateBroadcasting)
}

// broadcastIntervalElapsed reports whether the tracked tx is in wantState and
// at least FeeBumpIntervalBlocks have elapsed since its last broadcast attempt.
func (a *TxBroadcasterActor) broadcastIntervalElapsed(entry *trackedTx,
	wantState TxState) bool {

	state, err := entry.currentTxState()
	if err != nil {
		return false
	}

	if state != wantState {
		return false
	}

	currentState, err := entry.currentFSMState()
	if err != nil {
		return false
	}

	// A tx with no recorded broadcast height has not been submitted yet, so
	// it is not due for a re-attempt. MapOptionZ yields the bool zero value
	// (false) for the None case, which is exactly that. Keying on the
	// Option presence rather than a zero height means a genuine attempt at
	// height zero (fresh chain / early sync) is still paced correctly
	// instead of being wedged forever.
	return fn.MapOptionZ(
		trackedTxLastBroadcastHeight(currentState),
		func(lastBroadcastHeight int32) bool {
			return a.bestHeight-lastBroadcastHeight >=
				a.cfg.FeeBumpIntervalBlocks
		},
	)
}

// failTrackedTx moves one tracked txid into terminal failure and notifies all
// current subscribers. The entry is retained if any terminal notification
// cannot be delivered, so a later actor tick can retry the failed delivery.
// It returns only after the FSM proves the terminal transition.
func (a *TxBroadcasterActor) failTrackedTx(ctx context.Context,
	entry *trackedTx, reason string) error {

	entry.pendingFailureReason = reason

	if err := a.advanceTrackedTxFSM(ctx, entry, &trackedTxFailed{
		Reason: reason,
	}); err != nil {

		a.log.WarnS(ctx, "Failed to move tracked tx into terminal state",
			err, "txid", entry.data.Txid)

		return fmt.Errorf("move tracked tx into terminal state: %w",
			err)
	}
	entry.pendingFailureReason = ""

	if a.notifyFailed(ctx, entry, reason) {
		a.evictTerminal(ctx, entry)
	}

	return nil
}

// retryPendingFailure re-attempts a terminal transition that a background
// path could not apply. It returns true whenever a failure is pending so the
// caller never broadcasts the structurally invalid transaction again first.
func (a *TxBroadcasterActor) retryPendingFailure(ctx context.Context,
	entry *trackedTx) bool {

	reason := entry.pendingFailureReason
	if reason == "" {
		return false
	}

	state, err := entry.currentTxState()
	if err != nil {
		a.log.WarnS(ctx, "Failed to read pending-failure tx state",
			err, "txid", entry.data.Txid)

		return true
	}

	// Confirmation or any other forward progress supersedes an earlier
	// ambiguous broadcast failure. Only a still-Broadcasting entry may be
	// moved into Failed by this deferred transition.
	if state != TxStateBroadcasting {
		entry.pendingFailureReason = ""

		return false
	}

	if err := a.failTrackedTx(ctx, entry, reason); err != nil {
		a.log.WarnS(ctx, "Failed to retry tracked tx terminal state",
			err, "txid", entry.data.Txid)
	}

	return true
}

// evictTerminal releases all resources held for one tracked tx that has
// reached a terminal state.
//
// Callers must have already moved the FSM into Confirmed/Failed and either
// delivered all terminal notifications or removed the remaining subscribers
// before calling evictTerminal.
//
// We unregister any still-held confirmation watch (the confirmation
// path already unregisters eagerly, but failure paths do not and the
// watch may still be outstanding), stop the per-tx FSM goroutine, and
// drop the entry from the tracking map. Without this step, a
// long-lived daemon accumulates one live FSM goroutine and one cached
// *wire.MsgTx per terminal txid — an O(total_txs_ever) leak even when
// the actor is otherwise idle.
//
// Once all terminal notifications have been delivered, a late
// EnsureConfirmedReq for the same txid will start fresh tracking rather than
// replaying a cached result. That fresh tracking re-registers a conf watch
// with chainsource; if the tx is already confirmed on-chain chainsource fires
// the confirmation notification immediately, so the late subscriber still
// receives TxConfirmed at the cost of one extra chainsource round trip per
// late ensure.
func (a *TxBroadcasterActor) evictTerminal(ctx context.Context,
	entry *trackedTx) {

	if entry.confWatchRegistered {
		if err := a.unregisterConfWatch(ctx, entry); err != nil {
			a.log.WarnS(ctx, "Failed to unregister confirmation "+
				"watch during terminal eviction",
				err, "txid", entry.data.Txid)
		}
	}

	if entry.fsm != nil {
		entry.fsm.Stop()
	}

	// Release the broadcaster's per-parent bump state (fee-bump history
	// used for BIP-125 Rule 3/4 enforcement) so it doesn't accumulate
	// alongside the actor's own leak fix. The broadcaster also drops
	// any wallet-level leases held on the parent's fee UTXOs so they
	// become immediately available to other subsystems.
	a.broadcaster.Evict(ctx, entry.data.Txid)
	a.driveFeeBump(ctx, &feeBumpParentEvicted{
		parentTxid: entry.data.Txid,
	})

	delete(a.tracked, entry.data.Txid)
}

// retryLifecycleNotifications retries pending reliable lifecycle
// notifications for a tracked transaction. Confirmed remains live after a
// retry; Finalized and Failed are evicted once every delivery succeeds.
func (a *TxBroadcasterActor) retryLifecycleNotifications(ctx context.Context,
	entry *trackedTx) bool {

	state, err := entry.currentFSMState()
	if err != nil {
		a.log.WarnS(ctx, "Failed to read terminal tracked tx state",
			err, "txid", entry.data.Txid)

		return false
	}

	switch state := state.(type) {
	case *trackedTxStateConfirmed:
		// Retry deferred TxConfirmed deliveries to legacy
		// subscribers whose first attempt timed out. Reorg-aware
		// subscribers receive TxConfirmed fire-and-forget and have
		// no retry tracking; they are skipped here. Returning false
		// keeps the entry alive — the caller never evicts on
		// Confirmed, only on terminal states.
		a.retryConfirmedRedelivery(
			ctx, entry, state.ConfirmHeight, state.ConfirmBlockHash,
		)

		return false

	case *trackedTxStateFinalized:
		return a.notifyFinalized(
			ctx, entry, state.ConfirmHeight, state.ConfirmBlockHash,
		)

	case *trackedTxStateFailed:
		reason, _ := trackedTxFailureReason(state)

		return a.notifyFailed(ctx, entry, reason)

	default:
		return false
	}
}

// retryConfirmedRedelivery retries TxConfirmed delivery to every
// subscriber whose initial delivery timed out. The at-least-once
// initial-TxConfirmed contract means a missed delivery must be
// landed before the lifecycle moves on, so this helper runs every
// actor tick from retryLifecycleNotifications until every
// pendingConfirmed subscriber has been notified. On successful
// delivery the subscriber's pendingConfirmed flag is cleared and
// the subscriber stays in the map so it continues to receive any
// later TxReorged / TxFinalized on this entry — eviction is
// reserved for the truly terminal Finalized / Failed states.
func (a *TxBroadcasterActor) retryConfirmedRedelivery(ctx context.Context,
	entry *trackedTx, confirmHeight int32,
	confirmBlockHash chainhash.Hash) {

	for id, subscriber := range entry.subscribers {
		if !subscriber.pendingConfirmed {
			continue
		}

		txConfirmed := &TxConfirmed{
			Txid:        entry.data.Txid,
			BlockHeight: confirmHeight,
			BlockHash:   confirmBlockHash,
			NumConfs:    entry.data.TargetConfs,
		}
		outcome := a.notifyOneConfirmed(
			ctx, subscriber.Ref, entry.data.Txid, txConfirmed,
		)
		switch outcome {
		case terminalNotifyDelivered:
			subscriber.pendingConfirmed = false
			entry.subscribers[id] = subscriber

		case terminalNotifySubscriberStopped:
			a.removeStoppedConfirmedSubscriber(ctx, entry, id)

		case terminalNotifyPending:
			// Keep pendingConfirmed set for the next actor tick.
		}
	}
}

// removeStoppedConfirmedSubscriber removes a dead subscriber from a confirmed
// entry. handleCancel also releases confirmation and fee-bump resources when
// this was the final subscriber.
func (a *TxBroadcasterActor) removeStoppedConfirmedSubscriber(
	ctx context.Context, entry *trackedTx, subscriberID string) {

	_, err := a.handleCancel(ctx, &CancelInterestReq{
		Txid:         entry.data.Txid,
		SubscriberID: subscriberID,
	})
	if err != nil {
		a.log.WarnS(ctx, "Failed to remove stopped confirmed tx "+
			"subscriber",
			err, "txid", entry.data.Txid,
			"subscriber_id", subscriberID)
	}
}

// handleTerminalNotifyResult applies the result of a terminal-shape
// subscriber notification that continued after txconfirm returned to its
// actor mailbox.
//
// The kind field distinguishes mid-lifecycle from truly terminal
// deliveries:
//
//   - kind == "confirmed": the late-landing delivery is the INITIAL
//     TxConfirmed for this subscriber. Clear pendingConfirmed and KEEP
//     the subscriber attached to the entry so later TxReorged /
//     TxFinalized still reach it. Removing the subscriber here would
//     silently drop the entire reorg-aware tail of its lifecycle —
//     exactly the kind of failure the unified reliable-delivery path is
//     supposed to prevent.
//
//   - kind == "finalized" or "failed": the lifecycle is genuinely over
//     for this subscriber. Remove it, and evict the entry once every
//     subscriber has been notified.
func (a *TxBroadcasterActor) handleTerminalNotifyResult(ctx context.Context,
	msg *terminalNotifyResultMsg) {

	delete(a.terminalNotifyInflight, msg.inflightKey)

	if msg.err != nil {
		if errors.Is(msg.err, actor.ErrActorTerminated) ||
			errors.Is(msg.err, actor.ErrMailboxClosed) {

			a.log.DebugS(ctx, "Terminal tx subscriber stopped "+
				"after deferred delivery; dropping subscription",
				"txid", msg.txid,
				"subscriber_id", msg.subscriberID,
				"notification_kind", msg.kind,
				slog.Any("err", msg.err))

			_, err := a.handleCancel(ctx, &CancelInterestReq{
				Txid:         msg.txid,
				SubscriberID: msg.subscriberID,
			})
			if err != nil {
				a.log.WarnS(ctx, "Failed to remove stopped terminal "+
					"tx subscriber", err, "txid", msg.txid,
					"subscriber_id", msg.subscriberID)
			}

			return
		}

		a.log.WarnS(ctx, "Terminal notification failed after "+
			"actor-path timeout", msg.err, "txid", msg.txid,
			"subscriber_id", msg.subscriberID,
			"notification_kind", msg.kind)

		return
	}

	entry, ok := a.tracked[msg.txid]
	if !ok {
		return
	}

	if msg.kind == "confirmed" {
		subscriber, ok := entry.subscribers[msg.subscriberID]
		if !ok {
			return
		}
		subscriber.pendingConfirmed = false
		entry.subscribers[msg.subscriberID] = subscriber

		// If the tx reorged out of its confirmation while this
		// subscriber's initial TxConfirmed was still parked on the
		// async notify path, notifyReorged skipped it: a TxReorged must
		// never precede the TxConfirmed it reverses. Now that the
		// initial delivery has completed and pendingConfirmed is
		// cleared, deliver the catch-up TxReorged so the subscriber is
		// not left believing a reorged-out tx is confirmed. A tx that
		// reorged and then re-confirmed during the window is back in
		// Confirmed, so the delivered TxConfirmed is already accurate
		// and no catch-up is owed; terminal states own their own
		// notifications.
		state, err := entry.currentTxState()
		if err == nil && state != TxStateConfirmed &&
			!isTerminalTxState(state) {

			a.notifyReversibleAsync(
				ctx, &entry.sealed, subscriber.Ref,
				entry.data.Txid, "TxReorged", &TxReorged{
					Txid: entry.data.Txid,
				},
			)
		}

		return
	}

	delete(entry.subscribers, msg.subscriberID)
	if len(entry.subscribers) != 0 {
		return
	}

	state, err := entry.currentTxState()
	if err != nil {
		a.log.WarnS(ctx, "Failed to read terminal tracked tx state",
			err, "txid", entry.data.Txid)

		return
	}

	if isTerminalTxState(state) {
		a.evictTerminal(ctx, entry)
	}
}

// notifyConfirmed fans a TxConfirmed notification out to every current
// subscriber. The initial TxConfirmed (subscriber.pendingConfirmed ==
// true) goes through the reliable terminal-delivery path: on success
// pendingConfirmed flips false and the subscriber is retained so it
// keeps receiving the reorg-aware lifecycle (TxReorged / TxFinalized);
// on timeout pendingConfirmed stays true and retryConfirmedRedelivery
// re-attempts on the next actor tick, so the at-least-once initial-
// TxConfirmed guarantee holds even for slow durable subscribers.
//
// Re-confirmations (pendingConfirmed == false, i.e. this subscriber
// has already received the initial TxConfirmed and the chain reorged
// then re-confirmed) are best-effort. The subscriber already knows
// the tx confirmed at least once; the eventual TxFinalized carries
// the authoritative height / numConfs so a missed re-confirmation is
// not load-bearing.
//
// Live subscribers are deleted only on TxFinalized / TxFailed acknowledgment.
// A stopped subscriber is removed immediately because it cannot receive the
// rest of the reorg-aware lifecycle.
func (a *TxBroadcasterActor) notifyConfirmed(ctx context.Context,
	entry *trackedTx, blockHeight int32, blockHash chainhash.Hash,
	numConfs uint32) {

	for id, subscriber := range entry.subscribers {
		txConfirmed := &TxConfirmed{
			Txid:        entry.data.Txid,
			BlockHeight: blockHeight,
			BlockHash:   blockHash,
			NumConfs:    numConfs,
		}

		if !subscriber.pendingConfirmed {
			a.notifyReversibleAsync(
				ctx, &entry.sealed, subscriber.Ref,
				entry.data.Txid, "TxConfirmed", txConfirmed,
			)

			continue
		}

		outcome := a.notifyOneConfirmed(
			ctx, subscriber.Ref, entry.data.Txid, txConfirmed,
		)
		switch outcome {
		case terminalNotifyDelivered:
			subscriber.pendingConfirmed = false
			entry.subscribers[id] = subscriber

		case terminalNotifySubscriberStopped:
			a.removeStoppedConfirmedSubscriber(ctx, entry, id)

		case terminalNotifyPending:
			// Keep pendingConfirmed set for the next actor tick.
		}
	}
}

// notifyOneConfirmed delivers one TxConfirmed notification to a legacy
// (non-opt-in) subscriber via the reliable terminal-delivery path so a
// slow durable subscriber cannot block the actor while still
// preserving the pre-reorg-aware contract of guaranteed-at-least-once
// TxConfirmed delivery.
func (a *TxBroadcasterActor) notifyOneConfirmed(ctx context.Context,
	subscriber actor.TellOnlyRef[Notification], txid chainhash.Hash,
	notification *TxConfirmed) terminalNotifyOutcome {

	return a.notifyOneTerminal(
		ctx, subscriber, txid, "confirmed",
		func(notifyCtx context.Context) error {
			return subscriber.Tell(notifyCtx, notification)
		},
	)
}

// notifyReorged fans a TxReorged notification out to every retained
// subscriber whose initial TxConfirmed has already landed. Delivery is
// fire-and-forget: a slow subscriber that misses the reorg is recovered
// by the next lifecycle event (re-TxConfirmed, TxFinalized, or TxFailed)
// since the actor stays attached until one of those terminal events lands.
//
// Subscribers still owed their initial TxConfirmed (pendingConfirmed) are
// skipped: that delivery is deferred to the reliable retry path while a
// reorg's TxReorged goes out fire-and-forget, so notifying them here would
// race the two and could surface TxReorged before — or without — the
// initial TxConfirmed, violating the at-least-once contract and leaving a
// consumer believing a reorged-out tx is confirmed. They observe the live
// state on their eventual initial delivery instead.
func (a *TxBroadcasterActor) notifyReorged(ctx context.Context,
	entry *trackedTx) {

	for _, subscriber := range entry.subscribers {
		if subscriber.pendingConfirmed {
			continue
		}

		a.notifyReversibleAsync(
			ctx, &entry.sealed, subscriber.Ref, entry.data.Txid,
			"TxReorged",
			&TxReorged{
				Txid: entry.data.Txid,
			},
		)
	}
}

// notifyReversibleAsync delivers one reversible (non-terminal)
// Notification to a subscriber on a fresh goroutine so txconfirm's
// actor loop does not block on a slow durable subscriber's mailbox.
// Failures are logged but not retried: the next event in the tracked
// tx's lifecycle (re-TxConfirmed after a TxReorged, TxFinalized, or
// eventual TxFailed) carries the live state and supersedes any
// dropped reversible delivery.
//
// The delivery context is detached from the actor transaction (so the
// txconfirm goroutine's DB tx is not held open behind a subscriber
// roundtrip) and from ctx cancellation (so a per-message context
// expiring mid-flight does not race the actor releasing its mailbox).
// Each goroutine is bounded by reversibleNotifyTimeout so a stuck
// subscriber does not leak unbounded goroutines on every block.
func (a *TxBroadcasterActor) notifyReversibleAsync(ctx context.Context,
	sealed *atomic.Bool, subscriber actor.TellOnlyRef[Notification],
	txid chainhash.Hash, kind string, notification Notification) {

	notifyCtx := actor.WithoutTx(context.WithoutCancel(ctx))
	notifyCtx, cancel := context.WithTimeout(
		notifyCtx, reversibleNotifyTimeout,
	)

	subscriberID := subscriber.ID()
	go func() {
		defer cancel()

		// Drop the reversible delivery if the entry has sealed (a
		// terminal TxFinalized/TxFailed has begun). Checked here, just
		// before the Tell, so a reversible spawned before finality
		// cannot trail the terminal notification into the subscriber's
		// mailbox and resurrect bookkeeping it already released.
		if sealed != nil && sealed.Load() {
			return
		}

		if err := subscriber.Tell(notifyCtx, notification); err != nil {
			a.log.WarnS(notifyCtx,
				"Failed to deliver reversible notification",
				err, "txid", txid,
				"subscriber_id", subscriberID,
				"notification_kind", kind)
		}
	}()
}

// notifyFinalized fans a TxFinalized notification out to every
// retained subscriber. The map may still contain subscribers whose
// initial reliable TxConfirmed delivery timed out
// (pendingConfirmed=true) — those still need TxConfirmed before they
// see TxFinalized, otherwise the at-least-once TxConfirmed contract
// is violated. For each pending subscriber we make one TxConfirmed
// attempt, flip pendingConfirmed on success, and either way leave
// them attached for the next finalize retry (the per-tick retry path
// will keep cycling through this function until both deliveries
// land).
//
// On successful TxFinalized delivery the subscriber is removed and
// the caller may evict the tracked entry once every subscriber has
// acknowledged. Failed deliveries are left in the subscriber map for
// retry from the next actor tick.
//
// confirmHeight is the height observed at finalization time, replayed
// onto TxFinalized so consumers that dropped the fire-and-forget
// re-TxConfirmed can recover the authoritative confirmation height
// without an out-of-band lookup.
func (a *TxBroadcasterActor) notifyFinalized(ctx context.Context,
	entry *trackedTx, confirmHeight int32,
	confirmBlockHash chainhash.Hash) bool {

	// Seal the entry so any in-flight reversible delivery skips its Tell
	// rather than trailing this terminal notification into a subscriber's
	// mailbox. Idempotent across the per-tick finalize retries.
	entry.sealed.Store(true)

	for id, subscriber := range entry.subscribers {
		if subscriber.pendingConfirmed {
			outcome := a.notifyOneConfirmed(
				ctx, subscriber.Ref, entry.data.Txid,
				&TxConfirmed{
					Txid:        entry.data.Txid,
					BlockHeight: confirmHeight,
					BlockHash:   confirmBlockHash,
					NumConfs:    entry.data.TargetConfs,
				},
			)
			switch outcome {
			case terminalNotifyDelivered:
				subscriber.pendingConfirmed = false
				entry.subscribers[id] = subscriber

			case terminalNotifySubscriberStopped:
				delete(entry.subscribers, id)
				continue

			case terminalNotifyPending:
				// Hold until the next tick — we must not
				// deliver TxFinalized before the documented
				// initial TxConfirmed has landed.
				continue
			}
		}

		outcome := a.notifyOneFinalized(
			ctx, subscriber.Ref, entry.data.Txid, confirmHeight,
			entry.data.TargetConfs,
		)
		if outcome == terminalNotifyPending {
			continue
		}

		delete(entry.subscribers, id)
	}

	return len(entry.subscribers) == 0
}

// notifyFailed fans a terminal failure result out to all current subscribers.
// It returns true only after every subscriber accepted the terminal
// notification. Failed deliveries are left in the subscriber map so a later
// actor tick can retry instead of permanently losing the failure.
func (a *TxBroadcasterActor) notifyFailed(ctx context.Context, entry *trackedTx,
	reason string) bool {

	// Seal the entry so any in-flight reversible delivery skips its Tell
	// rather than trailing this terminal failure into a subscriber's
	// mailbox. Idempotent across the per-tick retries.
	entry.sealed.Store(true)

	for id, subscriber := range entry.subscribers {
		outcome := a.notifyOneFailed(
			ctx, subscriber.Ref, entry.data.Txid, reason,
		)
		if outcome == terminalNotifyPending {
			continue
		}

		delete(entry.subscribers, id)
	}

	return len(entry.subscribers) == 0
}

// notifyOneFinalized delivers one TxFinalized notification through the
// terminal-delivery path so a slow subscriber cannot block the actor
// loop. blockHeight and numConfs are replayed onto the notification
// from the last observed confirmation so opt-in subscribers that
// dropped the (fire-and-forget) TxConfirmed event can still recover
// the authoritative confirmation height.
func (a *TxBroadcasterActor) notifyOneFinalized(ctx context.Context,
	subscriber actor.TellOnlyRef[Notification], txid chainhash.Hash,
	blockHeight int32, numConfs uint32) terminalNotifyOutcome {

	return a.notifyOneTerminal(
		ctx, subscriber, txid, "finalized",
		func(notifyCtx context.Context) error {
			return subscriber.Tell(notifyCtx, &TxFinalized{
				Txid:        txid,
				BlockHeight: blockHeight,
				NumConfs:    numConfs,
			})
		},
	)
}

// notifyOneFailed delivers one terminal failure notification.
func (a *TxBroadcasterActor) notifyOneFailed(ctx context.Context,
	subscriber actor.TellOnlyRef[Notification], txid chainhash.Hash,
	reason string) terminalNotifyOutcome {

	return a.notifyOneTerminal(
		ctx, subscriber, txid, "failed",
		func(notifyCtx context.Context) error {
			return subscriber.Tell(notifyCtx, &TxFailed{
				Txid:   txid,
				Reason: reason,
				Class: ClassifyBroadcastFailure(
					errors.New(reason),
				),
			})
		},
	)
}

// notifyOneTerminal delivers one terminal notification without letting a slow
// durable subscriber block txconfirm's actor loop indefinitely.
func (a *TxBroadcasterActor) notifyOneTerminal(ctx context.Context,
	subscriber actor.TellOnlyRef[Notification], txid chainhash.Hash,
	kind string,
	deliver func(context.Context) error) terminalNotifyOutcome {

	subscriberID := subscriber.ID()
	inflightKey := terminalNotifyKey(txid, subscriberID, kind)
	if _, ok := a.terminalNotifyInflight[inflightKey]; ok {
		return terminalNotifyPending
	}

	notifyCtx, cancel := terminalNotifyContext(ctx, inflightKey)
	errChan := make(chan error, 1)
	go func() {
		errChan <- deliver(notifyCtx)
	}()

	select {
	case err := <-errChan:
		cancel()
		if err != nil {
			// A stopped subscriber can never accept the terminal
			// notification. Report it separately from successful
			// delivery so confirmed entries do not retain it for
			// the reorg-aware tail.
			if errors.Is(err, actor.ErrActorTerminated) ||
				errors.Is(err, actor.ErrMailboxClosed) {

				a.log.DebugS(ctx, "Terminal tx subscriber stopped; "+
					"dropping subscription", "txid", txid,
					"subscriber_id", subscriberID,
					"notification_kind", kind,
					slog.Any("err", err))

				return terminalNotifySubscriberStopped
			}

			a.log.WarnS(ctx, "Failed to deliver terminal tx "+
				"notification", err, "txid", txid,
				"subscriber_id", subscriberID,
				"notification_kind", kind)

			return terminalNotifyPending
		}

		return terminalNotifyDelivered

	case <-notifyCtx.Done():
		a.terminalNotifyInflight[inflightKey] = struct{}{}
		//nolint:contextcheck // async result outlives ctx
		a.completeTerminalNotifyAsync(
			inflightKey, txid, subscriberID, kind, errChan, cancel,
		)

		a.log.DebugS(ctx, "Terminal tx notification deferred",
			"txid", txid,
			"subscriber_id", subscriberID,
			"notification_kind", kind,
		)

		return terminalNotifyPending
	}
}

// completeTerminalNotifyAsync reports a timed-out terminal-shape delivery
// back to the txconfirm actor once the underlying Tell returns. kind
// records the notification variant ("confirmed" / "finalized" / "failed")
// so the actor-side handler can apply the correct post-delivery state
// transition.
func (a *TxBroadcasterActor) completeTerminalNotifyAsync(inflightKey string,
	txid chainhash.Hash, subscriberID, kind string, errChan <-chan error,
	cancel context.CancelFunc) {

	if a.selfRef == nil {
		cancel()

		return
	}

	go func() {
		err := <-errChan
		cancel()

		msg := &terminalNotifyResultMsg{
			txid:         txid,
			subscriberID: subscriberID,
			inflightKey:  inflightKey,
			kind:         kind,
			err:          err,
		}
		bgCtx := context.Background()
		if sendErr := a.selfRef.Tell(bgCtx, msg); sendErr != nil {
			a.log.WarnS(bgCtx, "Failed to enqueue "+
				"terminal notification result", sendErr,
				"txid", txid, "subscriber_id", subscriberID)
		}
	}()
}

// terminalNotifyKey returns the stable idempotency key for one terminal
// subscriber notification.
func terminalNotifyKey(txid chainhash.Hash, subscriberID string,
	kind string) string {

	return fmt.Sprintf("txconfirm-terminal-%s-%s-%s", kind, txid,
		subscriberID)
}

// terminalNotifyContext isolates subscriber notification from txconfirm's actor
// transaction.
func terminalNotifyContext(ctx context.Context,
	dedupKey string) (context.Context, context.CancelFunc) {

	// Terminal delivery crosses from txconfirm into an arbitrary
	// subscriber actor. The tracked-tx FSM has already committed its
	// terminal state, and failed delivery is retried from a later actor
	// tick, so borrowing txconfirm's actor transaction cannot make the two
	// actors atomic. It can only hand the subscriber a tx handle that is
	// invalid outside this handler, or force two actor mailboxes through
	// the same SQLite writer and deadlock under block-heavy itests.
	notifyCtx := actor.WithoutTx(context.WithoutCancel(ctx))

	// A timed-out delivery may still complete after txconfirm retries the
	// same subscriber. Durable mailboxes consume OutboxID as their inbox
	// message id, so a stable key keeps those late/duplicate deliveries
	// idempotent.
	notifyCtx = actor.WithoutOutboxID(notifyCtx)
	notifyCtx = actor.WithOutboxID(notifyCtx, dedupKey)

	return context.WithTimeout(notifyCtx, terminalNotifyTimeout)
}

// advanceTrackedTxFSM applies one event to the tracked-tx protofsm.
func (a *TxBroadcasterActor) advanceTrackedTxFSM(ctx context.Context,
	entry *trackedTx, event trackedTxEvent) error {

	if entry.fsm == nil {
		return fmt.Errorf("tracked tx fsm not initialized")
	}

	_, err := entry.fsm.AskEvent(ctx, event).Await(ctx).Unpack()

	return err
}

// confCallerID returns the deterministic chainsource caller ID for one txid
// confirmation watch.
func (a *TxBroadcasterActor) confCallerID(txid chainhash.Hash) string {
	return a.selfRef.ID() + "-conf-" + txid.String()
}

// blockCallerID returns the deterministic chainsource caller ID for the shared
// block subscription.
func (a *TxBroadcasterActor) blockCallerID() string {
	return a.selfRef.ID() + "-blocks"
}

// copyHash returns a heap-independent copy of an optional hash.
func copyHash(hash *chainhash.Hash) *chainhash.Hash {
	if hash == nil {
		return nil
	}

	hashCopy := *hash

	return &hashCopy
}
