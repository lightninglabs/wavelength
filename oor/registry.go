package oor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/build"
	clientdb "github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/ledger"
	"github.com/lightninglabs/wavelength/rpc/oorpb"
	"github.com/lightninglabs/wavelength/serverconn"
	"github.com/lightninglabs/wavelength/timeout"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightningnetwork/lnd/clock"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
)

// errIncomingAdmissionCapped is returned when an incoming OOR admission is
// rejected because the daemon already holds the maximum number of resident
// incoming sessions. The hint is retried by transport, so the rejection is
// recoverable once an earlier session terminates and is reaped.
var errIncomingAdmissionCapped = errors.New("incoming OOR admission " +
	"rejected: concurrency cap reached")

// errSelfTransferDeferred is returned when an incoming hint names a session
// that is still active as an outgoing session on this daemon (every payment
// with a change output produces one: the operator pushes the recipient event
// for the sender's own change script under the same Ark-txid session id).
// The registry parks the hint and redrives it when the outgoing session
// reaches a terminal state; the durable delivery is also nacked on a long
// flat backoff as the crash-safety fallback, so this error must stay cheap
// and must never dead-letter while the outgoing session lives.
var errSelfTransferDeferred = errors.New("outgoing session still active for " +
	"incoming hint")

// errIncomingSessionBusy is returned when an incoming hint for a distinct
// recipient event arrives while the same session is already resolving another
// owned output (for example, an asset change output and a Bitcoin carrier-
// return output in the same OOR transfer). The registry parks the hint and
// redrives it as soon as the active receive pass completes and reaps.
var errIncomingSessionBusy = errors.New("incoming session busy resolving " +
	"another recipient event")

// ErrOutgoingAdmissionExpired is returned when a new outgoing transfer reaches
// the durable admission boundary at or after its caller-supplied deadline.
// Existing keyed winners are looked up before this check and remain readable.
var ErrOutgoingAdmissionExpired = errors.New("outgoing OOR admission " +
	"deadline reached")

// ErrIdempotencyKeyConflict is returned when a deterministic outgoing session
// id is already pending or durably bound under a different caller idempotency
// key. The new key must not receive a success response because later lookup
// cannot prove it identifies the existing dispatch.
var ErrIdempotencyKeyConflict = errors.New("outgoing OOR session is bound to " +
	"a different idempotency key")

// selfHintRedeliveryBackoff is the flat postpone backoff for a deferred
// self-transfer hint's durable delivery. The terminal-reap redrive is the
// fast path, so the durable copy only needs to cover a crash or a missed
// redrive; a long flat delay keeps the per-payment defer from amplifying
// write load when the DB writer is already saturated (the feedback loop
// behind the SQLITE_BUSY bursts observed at high payment rates).
const selfHintRedeliveryBackoff = 30 * time.Second

// incomingCapBackoff is the postpone delay applied to an over-cap incoming
// admission driven by a routed durable message. Being over the concurrency cap
// is a not-now condition that clears when an earlier session terminates and is
// reaped, so the delay only needs to be long enough that a stream of capped
// hints does not spin the single-worker registry goroutine.
//
// This is a floor on the wait, not the wait itself. A postponed row becomes
// claim-eligible after the delay, but nothing signals the mailbox wake channel
// at that moment, so it is rediscovered by the idle poll backoff, which climbs
// from PollInterval toward MaxPollInterval (1s to 30s by default). The
// effective redelivery gap for a capped hint is therefore roughly 5 to 35
// seconds. That is well inside overCapPostponeHorizon either way, so the
// horizon still admits dozens of retries before giving up.
const incomingCapBackoff = 5 * time.Second

// overCapPostponeHorizon bounds how long the registry will keep postponing one
// over-cap incoming hint before it gives up and lets the message fail for
// real.
//
// Postpone deliberately removes the attempt-based give-up mechanism, so a
// behavior that postpones has to supply its own horizon or the message waits
// forever. That obligation has teeth here because the hint stream is
// operator-controlled: every redelivery of a capped hint re-runs
// validateIncomingAdmission (a wallet-ownership DB query) and
// resolveSelfTransfer (a registry-row read) before the cap check rejects it
// again, so an operator streaming fabricated session ids could otherwise build
// a permanent churn queue against the single-worker registry that no amount of
// waiting drains.
//
// Ten minutes is long enough that an honest hint outlives any realistic
// transient burst (the cap defaults to 1024 resident sessions, and a slot
// frees on every terminal reap), and short enough that a hostile backlog
// converts into dead letters on a human timescale rather than accumulating.
// Past the horizon the plain capped error takes over, so the ordinary nack
// path applies, the message dead-letters, and it lands in the dead-letter
// table where it is visible and requeue-able rather than silently churning.
//
// The horizon is measured against the durable row's enqueue time
// (actor.DeliveryEnqueuedAt), never against behavior-side state: a map keyed
// on a session id the operator chooses would itself be the unbounded resource
// this is meant to protect.
const overCapPostponeHorizon = 10 * time.Minute

// detachedWaitTimeout bounds the registry's detached-continuation wait on a
// child's response. OnComplete spawns a goroutine that parks on
// DetachedAsk.CallerCtx. On the registry's durable (Read/Stage/Commit) path
// that context is the registry actor's own lifetime context, NOT the
// originating caller's: the durable mailbox does not persist the caller's
// context with the Ask (see DetachedAsk.CallerCtx). It therefore does not
// cancel on a CLI disconnect (the production StartTransfer call site also
// derives its own context from context.WithoutCancel, so even the caller side
// never cancels). Without an upper bound a wedged or never-resolving child turn
// would leak the continuation goroutine for the daemon's lifetime, so this wrap
// is the SOLE bound on the continuation: the registry always wraps CallerCtx in
// this timeout before handing it to OnComplete, and the continuation eventually
// fires (with a deadline error if the child never answered) so the goroutine
// exits. A real caller deadline is observed only by the caller's own
// future.Await, never by this detached continuation.
const detachedWaitTimeout = 5 * time.Minute

// OORRegistryConfig configures the OOR registry coordinator. Every field except
// the registry's own wiring is a per-session dependency forwarded verbatim into
// each child actor via childConfig.
type OORRegistryConfig struct {
	// TerminalObserver is forwarded to each session's post-commit hook.
	// It must not block or perform I/O.
	TerminalObserver func(SessionID)

	Log                  fn.Option[btclog.Logger]
	Signer               input.Signer
	IncomingHandler      OutboxHandler
	RegistryStore        SessionRegistryStore
	DeliveryStore        actor.DeliveryStore
	ServerConn           actor.TellOnlyRef[serverconn.ServerConnMsg]
	VTXOManager          actor.TellOnlyRef[vtxo.ManagerMsg]
	SpendCompleter       SpendCompleter
	SpendReleaser        SpendReleaser
	ReservationStore     ReservationStore
	PackageStore         PackagePersistence
	VTXOStore            vtxo.VTXOStore
	LedgerSink           fn.Option[ledger.Sink]
	IncomingVTXOObserver IncomingVTXONotifier
	Limits               ReceiveLimits
	TimeoutActor         actor.TellOnlyRef[timeout.Msg]
	CallbackRef          actor.TellOnlyRef[*timeout.ExpiredMsg]
	ActorSystem          actor.SystemContext

	// Clock is the deterministic time source forwarded into every session
	// FSM Environment. When nil, sessions default to a real clock.
	Clock clock.Clock

	// MaxTransientSubmitRetry bounds the cumulative retry window an
	// outgoing session keeps re-driving a transient submit rejection before
	// failing terminally. Zero disables the bound (unbounded, legacy
	// behavior).
	MaxTransientSubmitRetry time.Duration
}

// envConfig returns the FSM Environment config (clock + transient submit-reject
// retry budget) the registry forwards into every session it builds.
func (r *oorRegistryBehavior) envConfig() EnvConfig {
	return EnvConfig{
		Clock:                   r.cfg.Clock,
		MaxTransientSubmitRetry: r.cfg.MaxTransientSubmitRetry,
	}
}

// OORRegistryActor is the thin coordinator over per-session OOR actors. It
// owns admission, dedup, restore, and routing; it is registered under the OOR
// service key so every OOR message lands here and is fanned out to the right
// per-session child. The registry's inbound mailbox is durable: a server-push
// event is persisted before the ingress loop advances its ack watermark, so a
// crash between ingress and the per-session child can never lose the event --
// the registry turn (spawn + forward) is simply replayed. The hot receive path
// (DriveEventRequest) is forwarded to a child via Tell, so the registry's
// single goroutine never blocks on child processing and independent sessions
// stay parallel.
type OORRegistryActor struct {
	ref      actor.ActorRef[OORDurableMsg, ActorResp]
	registry *actor.DurableActor[OORDurableMsg, ActorResp]
	behavior *oorRegistryBehavior
}

// Ref returns the public registry actor reference.
func (a *OORRegistryActor) Ref() actor.ActorRef[OORDurableMsg, ActorResp] {
	return a.ref
}

// Stop stops the registry and all active children. The Read/Stage/Commit
// durable path has no Stoppable hook, so the children are stopped here. The
// registry goroutine is drained first via StopAndWait: a redelivered backlog
// turn can mutate the (unsynchronized) active map while it runs, so stopping
// the children before the process loop has exited would race a concurrent
// ensureChild/dropChild against stopChildren's iteration. StopAndWait blocks
// on the actor's done channel, which is closed only after process() returns,
// establishing the happens-before stopChildren relies on.
func (a *OORRegistryActor) Stop() {
	if a == nil || a.registry == nil {
		return
	}

	// Bound the drain so a wedged turn cannot hang shutdown indefinitely.
	ctx, cancel := context.WithTimeout(
		context.Background(), terminalNotifyTimeout,
	)
	defer cancel()

	a.stopWithDrain(ctx, a.registry.StopAndWait)
}

// StopAndWait joins the registry before cancelling its children, then joins
// every child and detached notification, including previously reaped children.
// The shutdown owner keeps waiting until no session can access shared stores.
func (a *OORRegistryActor) StopAndWait() {
	if a == nil || a.registry == nil {
		return
	}
	_ = a.registry.StopAndWait(context.Background())
	a.behavior.stopChildren()
	a.behavior.workers.Wait()
}

// stopWithDrain drains the registry goroutine via the supplied drain function,
// then stops the children only if the drain succeeded. It is factored out of
// Stop so the drain-timeout branch can be tested without a real durable actor.
//
// The happens-before stopChildren relies on holds ONLY when the drain returns
// nil: that is the path where process() has provably exited, so no concurrent
// ensureChild/dropChild can race stopChildren's unsynchronized iteration of
// r.active. On a drain timeout process() may still be running a wedged turn
// that mutates the map, so iterating it here would be a fatal concurrent map
// iteration and write. Skip stopChildren in that case: the children are durable
// actors registered with the actor system and are torn down by the system
// shutdown / process exit that follows.
func (a *OORRegistryActor) stopWithDrain(ctx context.Context,
	drain func(context.Context) error) {

	if err := drain(ctx); err != nil {
		a.behavior.log.WarnS(ctx, "Registry drain timed out; leaving "+
			"children to actor-system shutdown to avoid racing a "+
			"still-running turn", err)

		return
	}

	a.behavior.stopChildren()
}

// NewOORRegistryActor creates and starts the OOR registry coordinator. Call
// RestoreNonTerminal after construction to respawn in-flight sessions.
func NewOORRegistryActor(cfg OORRegistryConfig) (*OORRegistryActor, error) {
	// Validate the deps every spawned child needs up front so a
	// misconfiguration fails loudly at construction rather than
	// mid-transfer (after admission, possibly past the point of no return)
	// or, worse, silently disabling a safety net. Genuinely optional deps
	// -- SpendCompleter (nil => direct VTXO-store writes), LedgerSink,
	// TimeoutActor, CallbackRef, VTXOManager, and the observer -- are
	// intentionally not required here.
	if cfg.RegistryStore == nil {
		return nil, fmt.Errorf("registry store must be provided")
	}
	if cfg.DeliveryStore == nil {
		return nil, fmt.Errorf("delivery store must be provided")
	}
	if cfg.ServerConn == nil {
		return nil, fmt.Errorf("serverconn ref must be provided")
	}
	if cfg.Signer == nil {
		return nil, fmt.Errorf("signer must be provided")
	}
	if cfg.IncomingHandler == nil {
		return nil, fmt.Errorf("incoming handler must be provided")
	}
	if cfg.PackageStore == nil {
		return nil, fmt.Errorf("package store must be provided")
	}
	if cfg.ReservationStore == nil {
		return nil, fmt.Errorf("reservation store must be provided")
	}

	// SpendCompleter and VTXOStore are coupled: completeSpend filters
	// consumed inputs to locally-known outpoints via VTXOStore before
	// routing them to the SpendCompleter, so a SpendCompleter without a
	// VTXOStore would route unfiltered outpoints (including a
	// counterparty's) to the manager. Reject that combination here; in
	// production both are always wired.
	if cfg.SpendCompleter != nil && cfg.VTXOStore == nil {
		return nil, fmt.Errorf("vtxo store must be provided when a " +
			"spend completer is set")
	}

	// SpendReleaser is coupled to VTXOStore for the same reason as
	// SpendCompleter: releaseSpend filters to locally-known outpoints via
	// VTXOStore before routing them to the manager.
	if cfg.SpendReleaser != nil && cfg.VTXOStore == nil {
		return nil, fmt.Errorf("vtxo store must be provided when a " +
			"spend releaser is set")
	}

	// Normalize the receive limits once so the registry's own admission cap
	// (and the codec) enforce the package defaults for a partially-zeroed
	// config; otherwise a zero MaxConcurrentIncomingSessions would reject
	// every incoming admission.
	cfg.Limits = normalizeReceiveLimits(cfg.Limits)

	behavior := &oorRegistryBehavior{
		cfg:    cfg,
		log:    cfg.Log.UnwrapOr(btclog.Disabled),
		active: make(map[SessionID]*OORSessionActor),
		activeDirs: make(
			map[SessionID]clientdb.OORSessionDirection,
		),
		incoming:            make(map[SessionID]struct{}),
		activeIncomingHint:  make(map[SessionID]IncomingHintKey),
		pendingOutgoingKeys: make(map[string]SessionID),
		parkedSelfHints: make(
			map[SessionID][]*ResolveIncomingTransferRequest,
		),
	}
	behavior.spawnFunc = behavior.spawn

	// The registry reuses the legacy global actor's mailbox id, so any
	// unacked rows left by a pre-cutover deployment are drained through
	// the same routing surface after an upgrade.
	durableCfg := actor.DefaultDurableTxActorConfig[
		OORDurableMsg, ActorResp, oorTx,
	](
		OORActorServiceKeyName, behavior, behavior.bindStores,
		cfg.DeliveryStore, newOORActorCodec(cfg.Limits),
	)
	durableCfg.Log = cfg.Log

	registry, err := actor.NewDurableActor(durableCfg).Unpack()
	if err != nil {
		return nil, fmt.Errorf("create oor registry actor: %w", err)
	}
	behavior.selfRef = registry.TellRef()
	registry.Start()

	a := &OORRegistryActor{
		ref:      registry.Ref(),
		registry: registry,
		behavior: behavior,
	}

	if cfg.ActorSystem != nil {
		key := NewServiceKey()
		err := actor.RegisterWithReceptionist(
			cfg.ActorSystem.Receptionist(), key, registry.Ref(),
		)
		if err != nil {
			registry.Stop()

			return nil, fmt.Errorf("register oor registry: %w", err)
		}
	}

	return a, nil
}

// RestoreNonTerminal respawns and resumes a per-session actor for every
// non-terminal registry row so in-flight sessions make progress after a
// restart. The restore runs as a registry message so the active set is only
// ever touched on the registry goroutine, serialized with any backlog the
// durable inbox redelivers at boot.
func (a *OORRegistryActor) RestoreNonTerminal(ctx context.Context) error {
	if a == nil {
		return fmt.Errorf("registry actor not initialized")
	}

	res := a.ref.Ask(ctx, &RestoreNonTerminalRequest{}).Await(ctx)
	if res.IsErr() {
		return res.Err()
	}

	return nil
}

// oorRegistryBehavior is the control-plane behavior around per-session actors.
type oorRegistryBehavior struct {
	// workers retains every native child and notification, including reaped
	// children no longer present in active. Only a joined registry may
	// wait.
	workers sync.WaitGroup

	cfg    OORRegistryConfig
	log    btclog.Logger
	active map[SessionID]*OORSessionActor

	// activeDirs tracks the direction of each resident child in active. A
	// terminal notification carries only the session id, so the registry
	// uses this map to distinguish a stale outgoing-child notification from
	// a replacement incoming child admitted under the same self-transfer
	// session id.
	activeDirs map[SessionID]clientdb.OORSessionDirection

	// incoming tracks the session ids of resident incoming receive children
	// so admission can bound their count. It is a subset of active,
	// maintained alongside it on the registry goroutine: ensureChild adds
	// an incoming session, dropChild removes any session unconditionally (a
	// non-incoming delete is a no-op). The cap defends against an operator
	// pinning unbounded children by streaming unanswered incoming hints.
	incoming map[SessionID]struct{}

	// pendingOutgoingKeys tracks keyed admissions that the registry
	// accepted and forwarded to a child but whose durable session row may
	// not have committed yet. A read-only lookup arriving behind that
	// registry turn must report Pending rather than a false authoritative
	// miss. This map is intentionally a same-boot witness: restart restores
	// children exclusively from non-terminal registry rows, never from a
	// row-less child mailbox. A crash before the child's first commit
	// therefore leaves no resumable transfer, while that first commit makes
	// the registry row the durable witness before any funding can progress.
	pendingOutgoingKeys map[string]SessionID

	// selfRef is the registry's own tell-only reference, handed to each
	// child so it can report a terminal commit for reaping.
	selfRef actor.TellOnlyRef[OORDurableMsg]

	// spawnFunc creates one per-session child actor. Overridable in tests.
	spawnFunc func(SessionID, clientdb.OORSessionDirection) (
		*OORSessionActor, error)

	// activeIncomingHint tracks the (pkScript, RecipientEventID) hint
	// currently being driven by each resident incoming session child, so a
	// distinct hint for the same session can be parked and immediately
	// redriven when the active pass completes and reaps.
	activeIncomingHint map[SessionID]IncomingHintKey

	// parkedSelfHints holds incoming hints deferred because their session
	// is still active as outgoing or currently resolving another owned
	// output of the same session. Entries are deduped by RecipientEventID,
	// capped per session, and popped in order when the active child reaps.
	parkedSelfHints map[SessionID][]*ResolveIncomingTransferRequest

	// pendingHandoff carries an outgoing admission's child future from
	// dispatch to Receive, so the caller's promise is detached and the
	// continuation wired only AFTER the consuming Commit succeeds. Wiring
	// it during dispatch (before the empty Commit) would leave an orphaned
	// continuation racing the framework's own promise completion when that
	// Commit fails (e.g. lease lost). It is set on the registry goroutine
	// in handleStartTransfer and consumed in Receive in the same turn.
	pendingHandoff *admissionHandoff

	// detachedWaitTimeout bounds the detached-continuation wait on a
	// child's response. Zero means detachedWaitTimeout (the package
	// default); tests shrink it to assert the goroutine exits without
	// leaking when a child future never resolves under an uncancellable
	// caller context.
	detachedWaitTimeout time.Duration

	// capBackoff is how long an over-cap incoming admission postpones its
	// routed durable message. Zero means incomingCapBackoff (the package
	// default); tests shrink it so a capped redelivery lands inside the
	// test's own deadline.
	capBackoff time.Duration

	// capHorizon bounds how long one over-cap hint may keep postponing
	// before it is failed to the dead-letter path. Zero means
	// overCapPostponeHorizon (the package default); tests shrink it to
	// assert the give-up boundary without waiting out ten minutes.
	capHorizon time.Duration
}

// detachWaitTimeout returns the configured detached-continuation wait bound,
// falling back to the package default when unset.
func (r *oorRegistryBehavior) detachWaitTimeout() time.Duration {
	if r.detachedWaitTimeout > 0 {
		return r.detachedWaitTimeout
	}

	return detachedWaitTimeout
}

// capPostponeBackoff returns the configured over-cap redelivery backoff,
// falling back to the package default when unset.
func (r *oorRegistryBehavior) capPostponeBackoff() time.Duration {
	if r.capBackoff > 0 {
		return r.capBackoff
	}

	return incomingCapBackoff
}

// capPostponeHorizon returns the configured over-cap postpone horizon, falling
// back to the package default when unset.
func (r *oorRegistryBehavior) capPostponeHorizon() time.Duration {
	if r.capHorizon > 0 {
		return r.capHorizon
	}

	return overCapPostponeHorizon
}

// postponeOverCap converts an over-cap admission rejection into a postpone
// request, leaving every other error untouched. Being over the concurrency cap
// is a transient not-now condition that clears when a resident session
// terminates and frees a slot, so nacking the routed message that triggered it
// would walk an innocent hint toward the dead-letter table one redelivery at a
// time. A postpone releases the delivery on a backoff with its attempt budget
// fully intact instead.
//
// The postpone is bounded. Because a postponed message never climbs toward
// max_attempts, the framework has no give-up mechanism left, so this is the
// behavior discharging its own obligation to bound the wait: past
// capPostponeHorizon, measured from the durable row's own enqueue time, the
// plain capped error is returned instead and the ordinary nack path
// dead-letters the message. Without that bound an operator streaming
// fabricated session ids would build a churn queue on the single-worker
// registry that never drains, since every redelivery re-runs the ownership
// query and the self-transfer lookup before the cap rejects it again.
//
// The age reference is the delivery's enqueue timestamp, not behavior-side
// state, precisely because the session ids in that stream are operator-chosen:
// any map keyed on them would be the unbounded resource this is defending. A
// delivery with no timestamp (a directly-invoked behavior in a test, or a
// store that does not report one) postpones as before, since absence means "no
// horizon information", not "infinitely old".
//
// Callers must restrict this to the Tell-driven routed-message path. An
// Ask-driven admission has a caller parked on the promise, and the framework
// gives a postponed Ask ordinary error treatment, so the caller is better
// served by the bare sentinel. The double %w keeps errIncomingAdmissionCapped
// matchable (boot restore's skip check and the RPC surface both rely on it)
// while adding the postpone to the same wrap chain.
func (r *oorRegistryBehavior) postponeOverCap(ctx context.Context,
	err error) error {

	if !errors.Is(err, errIncomingAdmissionCapped) {
		return err
	}

	horizon := r.capPostponeHorizon()
	enqueuedAt, ok := actor.DeliveryEnqueuedAt(ctx)
	if ok && r.registryNow().Sub(enqueuedAt) >= horizon {
		r.logger(ctx).WarnS(ctx, "Over-cap incoming OOR hint exceeded "+
			"its postpone horizon; failing it to the dead-letter "+
			"path", err,
			btclog.Fmt("enqueued_at", "%s", enqueuedAt),
			btclog.Fmt("horizon", "%s", horizon),
		)

		return err
	}

	return fmt.Errorf("%w: %w", err, actor.Postpone(r.capPostponeBackoff()))
}

// admissionHandoff records an outgoing admission whose caller promise must be
// detached onto the child's future after the registry's consuming Commit
// succeeds.
type admissionHandoff struct {
	sessionID SessionID
	child     *OORSessionActor
	future    actor.Future[ActorResp]
}

// logger returns the behavior logger bound to ctx.
func (r *oorRegistryBehavior) logger(ctx context.Context) btclog.Logger {
	if r.log != btclog.Disabled {
		return r.log
	}

	return build.LoggerFromContext(ctx)
}

// bindStores is the StoreFactory for the registry's Read/Stage/Commit path.
func (r *oorRegistryBehavior) bindStores(_ context.Context,
	ds actor.DeliveryStore) oorTx {

	return oorTx{
		store:   ds,
		actorID: OORActorServiceKeyName,
	}
}

// stopChildren stops every active child actor. Called by the registry wrapper
// after the registry goroutine has exited.
func (r *oorRegistryBehavior) stopChildren() {
	for _, child := range r.active {
		child.Stop()
	}
}

// Compile-time check that the registry runs on the Read/Stage/Commit path.
var _ actor.TxBehavior[
	OORDurableMsg, ActorResp, oorTx,
] = (*oorRegistryBehavior)(nil)

// Receive fans one OOR message out to the right per-session child. Read-only
// probes return directly and are consumed via the framework's
// non-transactional ack; routing and admission turns are consumed by one
// lease-fenced empty Commit after the forward has been durably enqueued in
// the target child's mailbox, so a crash mid-turn replays the spawn+forward
// rather than losing the message.
func (r *oorRegistryBehavior) Receive(ctx context.Context, msg OORDurableMsg,
	ax actor.Exec[oorTx]) fn.Result[ActorResp] {

	// Trace every message landing at the registry so a routing decision can
	// be reconstructed from the log on the hot path.
	r.logger(ctx).TraceS(ctx, "Registry received message",
		btclog.Fmt("msg_type", "%T", msg),
		slog.Int("active_children", len(r.active)),
	)

	switch m := msg.(type) {
	case *actor.RestartMessage:
		// The active set is rebuilt by RestoreNonTerminal; the restart
		// message carries no state to persist.
		return fn.Ok[ActorResp](&DriveEventResponse{})

	case *GetStateRequest:
		return r.routeAsk(ctx, m.SessionID, m)

	case *ListSessionsRequest:
		return r.handleListSessions(ctx, m)

	case *LookupTransferRequest:
		return r.handleLookupTransfer(ctx, m)
	}

	// Clear any handoff staged by a prior turn so a dispatch that stages a
	// new one is the only source consumed below.
	r.pendingHandoff = nil

	res := r.dispatch(ctx, msg)
	if res.IsErr() {
		return res
	}

	// Consume the routing turn: the forward (if any) is already persisted
	// in the child's durable mailbox, so the empty Commit folds this
	// message's lease-fenced ack and dedup mark into one short
	// transaction. A crash before this point redelivers the message and
	// replays the idempotent spawn+forward.
	err := ax.Commit(ctx, func(context.Context, oorTx) error {
		return nil
	})
	if err != nil {
		// The consuming Commit failed (e.g. lease lost), so the routing
		// message redelivers. Do NOT wire the caller-promise handoff:
		// the framework completes the caller with this error, and a
		// continuation wired here would race that completion and
		// outlive a turn whose forward will be replayed. The
		// redelivered turn (or boot resume) re-runs admission cleanly.
		r.pendingHandoff = nil

		return fn.Err[ActorResp](err)
	}

	// The routing turn committed: only now is it safe to detach the
	// caller's promise onto the child's admission future. Detaching before
	// this point would orphan the continuation if the Commit above failed.
	// With a detachable caller the child's result settles the promise
	// asynchronously and the routing turn returns its OK; without one (a
	// redelivered turn or a test) the admission is awaited inline and that
	// result becomes the turn's result.
	if r.pendingHandoff != nil {
		handoff := r.pendingHandoff
		r.pendingHandoff = nil

		inlineRes := r.completeAdmissionHandoff(ctx, handoff)
		if inlineRes.IsSome() {
			return inlineRes.UnwrapOr(res)
		}
	}

	return res
}

// dispatch routes one state-bearing registry message to its handler.
func (r *oorRegistryBehavior) dispatch(ctx context.Context,
	msg OORDurableMsg) fn.Result[ActorResp] {

	switch m := msg.(type) {
	case *StartTransferRequest:
		return r.handleStartTransfer(ctx, m)

	case *DriveEventRequest:
		return r.handleDriveEvent(ctx, m)

	case *ResolveIncomingTransferRequest:
		return r.handleResolveIncoming(ctx, m)

	case *ResumeSessionRequest:
		return r.handleResumeSession(ctx, m)

	case *SessionTerminalNotification:
		return r.handleSessionTerminal(ctx, m)

	case *RestoreNonTerminalRequest:
		return r.handleRestoreNonTerminal(ctx, m)

	default:
		return fn.Err[ActorResp](
			fmt.Errorf("unknown oor registry message: %T", msg),
		)
	}
}

// handleRestoreNonTerminal runs the boot-time restore on the registry
// goroutine.
func (r *oorRegistryBehavior) handleRestoreNonTerminal(ctx context.Context,
	_ *RestoreNonTerminalRequest) fn.Result[ActorResp] {

	if err := r.restoreNonTerminal(ctx); err != nil {
		return fn.Err[ActorResp](err)
	}

	return fn.Ok[ActorResp](&DriveEventResponse{})
}

// handleStartTransfer admits a new outgoing session. The session id is the Ark
// txid, known only after the deterministic package is built, so the registry
// builds the session to learn its id, dedups, spawns the child keyed by that
// id, and forwards the request to it (the child rebuilds the identical session
// deterministically).
func (r *oorRegistryBehavior) handleStartTransfer(ctx context.Context,
	req *StartTransferRequest) fn.Result[ActorResp] {

	// Idempotency dedup reads the immutable dispatch-attempt record, not
	// the mutable session row. Once the first transport enqueue commits,
	// later outgoing failure or incoming self-transfer progress cannot
	// release the caller key.
	if req.IdempotencyKey != "" {
		store := r.cfg.RegistryStore
		existing, err := store.GetDispatchAttemptByIdempotencyKey(
			ctx, req.IdempotencyKey,
		)
		switch {
		case err == nil:
			delete(r.pendingOutgoingKeys, req.IdempotencyKey)
			r.logger(ctx).InfoS(ctx, "Idempotency-key dedup hit; "+
				"returning existing OOR session",
				slog.String(
					"idempotency_key", req.IdempotencyKey,
				),
				slog.String(
					"session_id",
					SessionID(existing.SessionID).String(),
				),
			)

			return fn.Ok[ActorResp](&StartTransferResponse{
				SessionID: SessionID(existing.SessionID),
				Existing:  true,
			})

		case !errors.Is(err, clientdb.ErrOORDispatchAttemptNotFound):
			return fn.Err[ActorResp](err)
		}

		prepared, err := store.GetUnfailedSessionByIdempotencyKey(
			ctx, req.IdempotencyKey,
		)
		switch {
		case err == nil:
			if prepared.Direction !=
				clientdb.OORSessionDirectionOutgoing {
				return fn.Err[ActorResp](
					fmt.Errorf("%w: key %q belongs to a "+
						"non-outgoing session",
						ErrIdempotencyKeyConflict,
						req.IdempotencyKey),
				)
			}

			delete(r.pendingOutgoingKeys, req.IdempotencyKey)

			return fn.Ok[ActorResp](&StartTransferResponse{
				SessionID: SessionID(prepared.SessionID),
				Existing:  true,
			})

		case !errors.Is(err, clientdb.ErrOORSessionNotFound):
			return fn.Err[ActorResp](err)
		}

		pendingID, pending := r.pendingOutgoingKeys[req.IdempotencyKey]
		if pending {
			if _, active := r.active[pendingID]; active {
				return fn.Ok[ActorResp](&StartTransferResponse{
					SessionID: pendingID,
					Existing:  true,
				})
			}

			delete(r.pendingOutgoingKeys, req.IdempotencyKey)
		}

		r.logger(ctx).DebugS(ctx, "Idempotency-key dedup miss; "+
			"admitting fresh OOR session",
			slog.String("idempotency_key", req.IdempotencyKey),
		)
	}

	if admissionDeadlineReached(
		r.registryNow(), req.AdmissionDeadlineUnixNanos,
	) {
		return fn.Err[ActorResp](ErrOutgoingAdmissionExpired)
	}

	// Build the deterministic session to learn its id. This FSM is
	// discarded; the spawned child rebuilds the identical one. Stop it
	// immediately so its driveMachine goroutine does not linger for the
	// daemon's lifetime (one leak per outgoing admission otherwise).
	session, _, err := newSessionWithDispatchRequest(
		ctx, req.Policy, req.Inputs, req.Recipients, req.PreparedSubmit,
		req.IdempotencyKey, req.DispatchRequestData, req.PrepareOnly,
		r.envConfig(),
	)
	if err != nil {
		return fn.Err[ActorResp](err)
	}
	sessionID := session.ID
	session.FSM.Stop()

	replaceFailed, err := r.validateOutgoingDispatchIdentity(
		ctx, sessionID, req.IdempotencyKey,
	)
	if err != nil {
		return fn.Err[ActorResp](err)
	}

	// A resident child only answers Existing when a durable row backs it. A
	// failed admission on the production (detachable) path is reaped
	// asynchronously via a SessionTerminalNotification, so during the
	// window before that notification is processed the freshly spawned
	// child is still in r.active even though its admission committed no
	// row. Returning Existing for that phantom would wedge the transfer: a
	// follow-up DriveEvent restores nothing (GetSession is not-found) and
	// errors as an unknown session. Confirm the durable row before
	// deduping; on a missing row drop the phantom synchronously here on the
	// registry goroutine and fall through to a fresh admission.
	if child, ok := r.active[sessionID]; ok {
		if replaceFailed {
			// A terminal child can remain resident briefly while
			// its advisory reap is queued. Stop it before spawning
			// the fresh exact-operation admission below.
			r.dropChild(sessionID, child)
		} else {
			_, err := r.cfg.RegistryStore.GetSession(
				ctx, chainHashOf(sessionID),
			)
			switch {
			case err == nil:
				log := r.logger(ctx)
				log.DebugS(ctx, "Outgoing OOR session already "+
					"resident; returning existing",
					slog.String(
						"session_id",
						sessionID.String(),
					),
				)

				return fn.Ok[ActorResp](&StartTransferResponse{
					SessionID: sessionID,
					Existing:  true,
				})

			case errors.Is(err, clientdb.ErrOORSessionNotFound):
				log := r.logger(ctx)
				log.DebugS(ctx, "Dropping row-less phantom "+
					"outgoing child before re-admitting",
					slog.String(
						"session_id",
						sessionID.String(),
					),
				)

				r.dropChild(sessionID, child)

			case err != nil:
				return fn.Err[ActorResp](err)
			}
		}
	}

	child, err := r.ensureChild(
		sessionID, clientdb.OORSessionDirectionOutgoing,
	)
	if err != nil {
		return fn.Err[ActorResp](err)
	}
	r.logger(ctx).InfoS(ctx, "Admitting outgoing OOR session",
		slog.String("session_id", sessionID.String()),
		slog.Int("num_inputs", len(req.Inputs)),
		slog.Int("num_recipients", len(req.Recipients)),
	)

	if req.IdempotencyKey != "" {
		if r.pendingOutgoingKeys == nil {
			r.pendingOutgoingKeys = make(map[string]SessionID)
		}

		r.pendingOutgoingKeys[req.IdempotencyKey] = sessionID
	}

	// Forward the admission to the child: the Ask persists the request in
	// the child's durable mailbox so the forward survives a crash. The
	// caller-promise handoff (detach + continuation wiring, or the inline
	// await) is deferred to Receive AFTER the registry's consuming Commit
	// succeeds -- wiring it here, before that Commit, would orphan a
	// continuation racing the framework's own promise completion if the
	// Commit fails (e.g. lease lost) and the routing message redelivers.
	future := child.Ref().Ask(ctx, req)
	r.pendingHandoff = &admissionHandoff{
		sessionID: sessionID,
		child:     child,
		future:    future,
	}

	return fn.Ok[ActorResp](&StartTransferResponse{SessionID: sessionID})
}

// validateOutgoingDispatchIdentity prevents one deterministic OOR operation
// from being admitted under two caller keys. It checks the immutable durable
// binding and the same-boot child-commit window before a request can reach the
// session actor.
func (r *oorRegistryBehavior) validateOutgoingDispatchIdentity(
	ctx context.Context, sessionID SessionID, key string) (bool, error) {

	if key == "" {
		return false, nil
	}

	attempt, err := r.cfg.RegistryStore.GetDispatchAttemptBySessionID(
		ctx, chainHashOf(sessionID),
	)
	switch {
	case err == nil && attempt.IdempotencyKey != key:
		return false, fmt.Errorf("%w: session %s",
			ErrIdempotencyKeyConflict, sessionID)

	case err == nil:
		return false, nil

	case !errors.Is(err, clientdb.ErrOORDispatchAttemptNotFound):
		return false, err
	}

	// A live durable session without an attempt was admitted keylessly. It
	// cannot acquire a key later because every checkpoint carries the
	// original empty identity. A terminal failed outgoing row is different:
	// no immutable attempt exists, and rebuilding the same deterministic
	// session replays the exact operation. Its first fresh submit
	// checkpoint binds the new key before transport enqueue.
	replaceFailed := false
	record, err := r.cfg.RegistryStore.GetSession(
		ctx, chainHashOf(sessionID),
	)
	switch {
	case err == nil && record.Direction ==
		clientdb.OORSessionDirectionOutgoing &&
		record.Status == clientdb.OORSessionStatusFailed &&
		(record.IdempotencyKey == "" || record.IdempotencyKey == key):

		replaceFailed = true

	case err == nil && record.Direction ==
		clientdb.OORSessionDirectionOutgoing &&
		record.IdempotencyKey == key:
		return false, nil

	case err == nil:
		return false, fmt.Errorf("%w: session %s",
			ErrIdempotencyKeyConflict, sessionID)

	case !errors.Is(err, clientdb.ErrOORSessionNotFound):
		return false, err
	}

	for pendingKey, pendingID := range r.pendingOutgoingKeys {
		if pendingID != sessionID || pendingKey == key {
			continue
		}

		if _, active := r.active[pendingID]; !active {
			delete(r.pendingOutgoingKeys, pendingKey)
			continue
		}

		return false, fmt.Errorf("%w: session %s",
			ErrIdempotencyKeyConflict, sessionID)
	}

	return replaceFailed, nil
}

// handleLookupTransfer reconciles one key without building a transfer or
// selecting inputs. The registry mailbox orders this read behind admissions it
// has already accepted; pendingOutgoingKeys covers the child-commit handoff
// where the durable row is not visible yet.
func (r *oorRegistryBehavior) handleLookupTransfer(ctx context.Context,
	req *LookupTransferRequest) fn.Result[ActorResp] {

	if req == nil || req.IdempotencyKey == "" {
		return fn.Err[ActorResp](
			fmt.Errorf("idempotency key must be provided"),
		)
	}

	record, err := r.cfg.RegistryStore.GetDispatchAttemptByIdempotencyKey(
		ctx, req.IdempotencyKey,
	)
	switch {
	case err == nil:
		delete(r.pendingOutgoingKeys, req.IdempotencyKey)

		return fn.Ok[ActorResp](&LookupTransferResponse{
			SessionID: SessionID(record.SessionID),
			Found:     true,
		})

	case !errors.Is(err, clientdb.ErrOORDispatchAttemptNotFound):
		return fn.Err[ActorResp](err)
	}

	prepared, err := r.cfg.RegistryStore.
		GetUnfailedSessionByIdempotencyKey(
			ctx, req.IdempotencyKey,
		)
	switch {
	case err == nil:
		if prepared.Direction != clientdb.OORSessionDirectionOutgoing {
			return fn.Err[ActorResp](
				fmt.Errorf("%w: key %q belongs to a "+
					"non-outgoing session",
					ErrIdempotencyKeyConflict,
					req.IdempotencyKey),
			)
		}

		delete(r.pendingOutgoingKeys, req.IdempotencyKey)

		return fn.Ok[ActorResp](&LookupTransferResponse{
			SessionID: SessionID(prepared.SessionID),
			Found:     true,
		})

	case !errors.Is(err, clientdb.ErrOORSessionNotFound):
		return fn.Err[ActorResp](err)
	}

	sessionID, pending := r.pendingOutgoingKeys[req.IdempotencyKey]
	if !pending {
		return fn.Ok[ActorResp](&LookupTransferResponse{})
	}
	if _, active := r.active[sessionID]; !active {
		delete(r.pendingOutgoingKeys, req.IdempotencyKey)

		return fn.Ok[ActorResp](&LookupTransferResponse{})
	}

	return fn.Ok[ActorResp](&LookupTransferResponse{
		SessionID: sessionID,
		Pending:   true,
	})
}

func (r *oorRegistryBehavior) registryNow() time.Time {
	if r.cfg.Clock != nil {
		return r.cfg.Clock.Now()
	}

	return time.Now()
}

func admissionDeadlineReached(now time.Time, deadlineUnixNanos int64) bool {
	if deadlineUnixNanos <= 0 {
		return false
	}

	return !now.Before(time.Unix(0, deadlineUnixNanos))
}

// completeAdmissionHandoff settles the caller's promise for an outgoing
// admission after the registry's consuming Commit has succeeded. With a
// detachable caller it detaches the promise and wires the child's admission
// future so the registry goroutine never parks on the child's signing turn,
// returning fn.None (the routing turn keeps its own OK result); without one (a
// redelivered turn or a test driving the behavior directly) it awaits inline,
// dropping a phantom child on failure, and returns fn.Some(result) so the
// caller observes the admission outcome. It must run on the registry goroutine
// while the turn context is still live.
//
// wait and cleanup contexts are intentionally rooted in CallerCtx /
// context.Background, not the turn ctx, which is cancelled when the turn
// returns.
//
//nolint:contextcheck // the detached continuation outlives the turn ctx; its
func (r *oorRegistryBehavior) completeAdmissionHandoff(ctx context.Context,
	handoff *admissionHandoff) fn.Option[fn.Result[ActorResp]] {

	sessionID := handoff.sessionID
	child := handoff.child
	future := handoff.future

	detachedAsk, ok := actor.DetachAskPromise[ActorResp](ctx)
	if !ok {
		// No detachable caller (a redelivered turn, or a test driving
		// the behavior directly): preserve the synchronous semantics.
		r.logger(ctx).DebugS(ctx, "Awaiting outgoing admission inline "+
			"(no detachable caller)",
			slog.String("session_id", sessionID.String()),
		)

		res := future.Await(ctx)
		if res.IsErr() {
			// A failed admission turn commits no durable row, so
			// keeping the child registered would turn the in-memory
			// dedup into a phantom: a retry of the same transfer
			// would be told Existing for a session with no durable
			// backing. Drop the freshly spawned child so the retry
			// admits cleanly.
			r.dropChild(sessionID, child)
		}

		return fn.Some(res)
	}

	selfRef := r.selfRef

	r.logger(ctx).DebugS(ctx, "Detached admission promise to child; "+
		"registry turn complete",
		slog.String("session_id", sessionID.String()),
	)

	// Bound the continuation wait. On this durable path CallerCtx is the
	// registry actor's lifetime context, not the originating caller's (the
	// durable mailbox does not persist the caller's context with the Ask),
	// so it does not cancel on a caller hang-up; a wedged child turn would
	// otherwise leak this goroutine until the actor stops. This timeout is
	// therefore the only non-child unblock that always fires, so the
	// goroutine eventually exits even if the child never answers. The wait
	// is intentionally rooted in CallerCtx, not the turn ctx, which is
	// cancelled the instant this turn returns. The caller's own deadline is
	// observed only by its future.Await, never by this continuation.
	waitCtx, waitCancel := context.WithTimeout(
		detachedAsk.CallerCtx, r.detachWaitTimeout(),
	)

	future.OnComplete(
		waitCtx, func(res fn.Result[ActorResp]) {
			defer waitCancel()

			// OnComplete resolves the instant waitCtx is done, even
			// while the child is still signing its admission turn:
			// either the caller hung up or the detachedWaitTimeout
			// fired. Neither is a genuine admission failure -- the
			// child's turn keeps running under its own receive-loop
			// context, and reaping it here would stop a
			// legitimately admitting session out from under its
			// in-flight signing turn. Only reap when the error is a
			// real admission failure, i.e. the wait context is
			// still live.
			waitDone := waitCtx.Err() != nil

			// A failed admission leaves a fresh child with no
			// durable row. The continuation runs off the registry
			// goroutine, so route the cleanup through the
			// registry's own mailbox: the reaper treats a missing
			// row as reap-eligible and drops the phantom there. The
			// reaper re-checks the durable row, so a child that has
			// since committed a non-terminal row is left alone.
			if res.IsErr() && !waitDone && selfRef != nil {
				r.logger(detachedAsk.CallerCtx).WarnS(
					detachedAsk.CallerCtx,
					"Outgoing admission failed; reaping "+
						"phantom child",
					res.Err(),
					slog.String(
						"session_id",
						sessionID.String(),
					),
				)

				nctx, cancel := context.WithTimeout(
					context.Background(),
					terminalNotifyTimeout,
				)
				defer cancel()

				// The cleanup Tell is best effort: a missed
				// reap only leaves the phantom resident until
				// shutdown. It is enqueued before the caller's
				// promise completes (below), so a retry the
				// caller issues on the failure can only land
				// after this reap in the registry's ordered
				// mailbox: handleSessionTerminal drops this
				// phantom before any re-admission under the
				// deterministic session id exists.
				_ = selfRef.Tell(
					nctx, &SessionTerminalNotification{
						SessionID: sessionID,
					},
				)
			}

			detachedAsk.Promise.Complete(res)
		},
	)

	return fn.None[fn.Result[ActorResp]]()
}

// handleDriveEvent routes a follow-up event to its session's child. This is the
// hot receive path, so the child is addressed via Tell (a non-blocking durable
// enqueue) and the registry returns immediately.
func (r *oorRegistryBehavior) handleDriveEvent(ctx context.Context,
	req *DriveEventRequest) fn.Result[ActorResp] {

	child, err := r.lookupOrRestore(ctx, req.SessionID)
	if err != nil {

		// A routed event for an already-admitted incoming session that
		// cannot be made resident right now is over cap, not broken:
		// postpone it so the event waits for a slot with its attempt
		// budget intact rather than dead-lettering an event whose
		// session row is still very much alive.
		return fn.Err[ActorResp](r.postponeOverCap(ctx, err))
	}
	if child == nil {
		// lookupOrRestore returns a nil child for both a truly-unknown
		// session and a present-but-terminal one. A redelivered
		// duplicate server push (the operator mailbox is at-least-once)
		// for a session that has since reached a terminal snapshot and
		// been reaped is normal traffic: absorb it as an idempotent
		// no-op so it acks cleanly, rather than erroring into a
		// Nack/retry/dead-letter loop. Only a genuinely-unknown session
		// is an error.
		terminal, terr := r.sessionIsTerminal(ctx, req.SessionID)
		if terr != nil {
			return fn.Err[ActorResp](terr)
		}
		if terminal {
			r.logger(ctx).DebugS(ctx, "Dropping duplicate "+
				"drive-event for terminal session",
				slog.String(
					"session_id", req.SessionID.String(),
				),
				btclog.Fmt("event_type", "%T", req.Event),
			)

			return fn.Ok[ActorResp](&DriveEventResponse{})
		}

		return fn.Err[ActorResp](
			fmt.Errorf("unknown session: %s", req.SessionID),
		)
	}

	r.logger(ctx).TraceS(ctx, "Routing drive-event to session child",
		slog.String("session_id", req.SessionID.String()),
		btclog.Fmt("event_type", "%T", req.Event),
	)

	if err := child.TellRef().Tell(ctx, req); err != nil {
		return fn.Err[ActorResp](err)
	}

	return fn.Ok[ActorResp](&DriveEventResponse{})
}

// handleResolveIncoming admits or continues an incoming receive session. The
// session id and pk script arrive from the operator-controlled event stream,
// so admission validates the recipient is wallet-owned before allocating a
// durable per-session actor for it.
func (r *oorRegistryBehavior) handleResolveIncoming(ctx context.Context,
	req *ResolveIncomingTransferRequest) fn.Result[ActorResp] {

	if err := r.validateIncomingAdmission(ctx, req); err != nil {
		return fn.Err[ActorResp](err)
	}

	if err := r.resolveSelfTransfer(ctx, req.SessionID); err != nil {
		// Park a deferred self-transfer hint so the outgoing
		// session's terminal reap can redrive it immediately; the
		// erroring delivery stays in the durable mailbox on a long
		// backoff as the crash-safety fallback.
		if errors.Is(err, errSelfTransferDeferred) {
			r.parkSelfHint(req)

			// A deferred hint is waiting on the outgoing session,
			// not failing, so postpone rather than nack: the
			// durable copy keeps its attempt budget and stays
			// claim-eligible for as long as the wait lasts.
			return fn.Err[ActorResp](
				fmt.Errorf(
					"%w: %w", err, actor.Postpone(
						selfHintRedeliveryBackoff,
					),
				),
			)
		}

		return fn.Err[ActorResp](err)
	}

	hintKey := NewIncomingHintKey(
		req.RecipientPkScript, req.RecipientEventID,
	)

	_, existed := r.active[req.SessionID]
	if existed &&
		r.activeDirs[req.SessionID] ==
			clientdb.OORSessionDirectionIncoming &&
		!hintKey.IsZero() {

		activeHint := r.activeIncomingHint[req.SessionID]
		if !activeHint.IsZero() && activeHint != hintKey {
			r.parkSelfHint(req)

			return fn.Err[ActorResp](
				fmt.Errorf(
					"%w: %w", errIncomingSessionBusy,
					actor.Postpone(
						selfHintRedeliveryBackoff,
					),
				),
			)
		}
	}

	// Remove any parked copy of this specific hint now that it is being
	// admitted, while preserving any other distinct parked hints for the
	// same session.
	r.unparkSelfHint(req.SessionID, hintKey)

	// Bound the number of resident incoming children one daemon admits at
	// once. A new admission past the cap is rejected before any child is
	// spawned or any control-plane row is written, so an operator streaming
	// unanswered hints (each a distinct fabricated session id over an owned
	// receive script) cannot pin unbounded goroutines, mailboxes, and rows.
	// A resident session forwarding a follow-up hint is exempt: it already
	// counts against the cap. The rejection is a postpone rather than a
	// plain error, so the routed hint redelivers on a backoff with its
	// attempt budget intact and admits as soon as an earlier session
	// terminates and is reaped, instead of dead-lettering for a condition
	// it did nothing to cause.
	if !existed {
		maxIncoming := r.cfg.Limits.MaxConcurrentIncomingSessions
		if _, counted := r.incoming[req.SessionID]; !counted &&
			uint32(len(r.incoming)) >= maxIncoming {

			r.logger(ctx).WarnS(ctx, "Rejecting incoming OOR "+
				"admission at concurrency cap",
				errIncomingAdmissionCapped,
				slog.String(
					"session_id", req.SessionID.String(),
				),
				slog.Uint64(
					"active_incoming",
					uint64(
						len(r.incoming),
					),
				),
				slog.Uint64("cap", uint64(maxIncoming)),
			)

			return fn.Err[ActorResp](
				r.postponeOverCap(
					ctx, errIncomingAdmissionCapped,
				),
			)
		}
	}

	child, err := r.ensureChild(
		req.SessionID, clientdb.OORSessionDirectionIncoming,
	)
	if err != nil {

		// ensureChild is the choke point behind the pre-check above, so
		// it can still reject at the cap on a path the pre-check
		// exempted; give that rejection the same postpone treatment.
		return fn.Err[ActorResp](r.postponeOverCap(ctx, err))
	}

	if !existed {
		if !hintKey.IsZero() {
			if r.activeIncomingHint == nil {
				r.activeIncomingHint = make(
					map[SessionID]IncomingHintKey,
				)
			}
			r.activeIncomingHint[req.SessionID] = hintKey
		}
		r.logger(ctx).InfoS(ctx, "Admitting incoming OOR session",
			slog.String("session_id", req.SessionID.String()),
			slog.Uint64(
				"recipient_event_id", req.RecipientEventID,
			),
		)
	} else {
		r.logger(ctx).DebugS(ctx, "Forwarding incoming hint to "+
			"resident session",
			slog.String("session_id", req.SessionID.String()),
		)
	}

	if err := child.TellRef().Tell(ctx, req); err != nil {
		// A failed forward leaves a freshly spawned child with no
		// durable hint to drive it; drop it so the redelivered
		// admission spawns cleanly. A pre-existing child keeps its
		// state.
		if !existed {
			r.dropChild(req.SessionID, child)
		}

		return fn.Err[ActorResp](err)
	}

	return fn.Ok[ActorResp](&DriveEventResponse{})
}

// resolveSelfTransfer applies the self-transfer invariant before an incoming
// admission: a hint whose session id already exists as an outgoing session
// (recipient == sender, so both sides share the Ark txid) errors until the
// outgoing session reaches a terminal state; then the outgoing entry is
// replaced by a fresh incoming session whose first commit overwrites the
// terminal outgoing row.
func (r *oorRegistryBehavior) resolveSelfTransfer(ctx context.Context,
	sessionID SessionID) error {

	record, err := r.cfg.RegistryStore.GetSession(
		ctx, chainHashOf(sessionID),
	)
	switch {
	case errors.Is(err, clientdb.ErrOORSessionNotFound):
		return nil

	case err != nil:
		return err
	}

	if record.Direction != clientdb.OORSessionDirectionOutgoing {
		return nil
	}
	// Deferring is an error so the durable delivery is retained; the caller
	// turns it into a postpone on the long self-transfer backoff and parks
	// the hint for the event-driven redrive at the outgoing session's
	// terminal reap.
	if !record.Status.IsTerminal() {
		r.logger(ctx).DebugS(ctx,
			"Deferring incoming self-transfer hint until "+
				"outgoing session reaches terminal state",
			slog.String("session_id", sessionID.String()),
			slog.String("phase", record.Phase),
		)

		return fmt.Errorf("%w: session %s", errSelfTransferDeferred,
			sessionID)
	}

	// Replace: drop any resident outgoing child so the spawn below
	// installs a fresh incoming session in its place. Terminal children
	// are normally reaped already, so this is a belt-and-braces stop.
	if child, ok := r.active[sessionID]; ok {
		r.dropChild(sessionID, child)
	}

	r.logger(ctx).InfoS(ctx, "Replacing terminal outgoing session with "+
		"incoming self-transfer session",
		slog.String("session_id", sessionID.String()),
	)

	return nil
}

// parkSelfHint records a deferred incoming hint for event-driven redrive at
// the active child's terminal reap. Distinct recipient events for the same
// session are preserved in FIFO order up to maxCompletedIncomingEventIDs so
// multi-output self-transfers (such as asset change plus Bitcoin carrier
// return) do not clobber one another.
func (r *oorRegistryBehavior) parkSelfHint(
	req *ResolveIncomingTransferRequest) {

	if r.parkedSelfHints == nil {
		r.parkedSelfHints = make(
			map[SessionID][]*ResolveIncomingTransferRequest,
		)
	}

	queued := r.parkedSelfHints[req.SessionID]
	reqKey := NewIncomingHintKey(
		req.RecipientPkScript, req.RecipientEventID,
	)
	for i := range queued {
		curKey := NewIncomingHintKey(
			queued[i].RecipientPkScript, queued[i].RecipientEventID,
		)
		if curKey == reqKey {
			queued[i] = req

			return
		}
	}
	if len(queued) >= maxCompletedIncomingEventIDs {
		return
	}

	r.parkedSelfHints[req.SessionID] = append(queued, req)
}

// unparkSelfHint removes one parked hint matching hintKey from sessionID's
// queue, leaving any other distinct parked hints intact.
func (r *oorRegistryBehavior) unparkSelfHint(sessionID SessionID,
	hintKey IncomingHintKey) {

	queued := r.parkedSelfHints[sessionID]
	if len(queued) == 0 {
		return
	}

	kept := queued[:0]
	for _, h := range queued {
		curKey := NewIncomingHintKey(
			h.RecipientPkScript, h.RecipientEventID,
		)
		if curKey == hintKey {
			continue
		}
		kept = append(kept, h)
	}
	if len(kept) == 0 {
		delete(r.parkedSelfHints, sessionID)

		return
	}

	r.parkedSelfHints[sessionID] = kept
}

// redriveParkedSelfHint re-tells the next parked hint for sessionID into the
// registry's own mailbox once the active child has gone terminal. Any
// remaining distinct parked hints stay queued for subsequent terminal reaps.
func (r *oorRegistryBehavior) redriveParkedSelfHint(ctx context.Context,
	sessionID SessionID) {

	queued := r.parkedSelfHints[sessionID]
	if len(queued) == 0 {
		return
	}
	req := queued[0]
	if len(queued) == 1 {
		delete(r.parkedSelfHints, sessionID)
	} else {
		r.parkedSelfHints[sessionID] = queued[1:]
	}

	if r.selfRef == nil {
		return
	}

	if err := r.selfRef.Tell(ctx, req); err != nil {
		r.logger(ctx).WarnS(ctx, "Failed to redrive parked "+
			"self-transfer hint; durable redelivery will retry",
			err,
			slog.String("session_id", sessionID.String()),
		)

		return
	}

	r.logger(ctx).DebugS(ctx, "Redrove parked self-transfer hint",
		slog.String("session_id", sessionID.String()),
		slog.Uint64("recipient_event_id", req.RecipientEventID),
	)
}

// validateIncomingAdmission rejects incoming hints whose recipient pk script
// the wallet does not own. Without this gate, a misbehaving operator could
// spawn one durable child per fabricated session id; the recipient filter is
// the same ownership check the metadata query applies later, hoisted to the
// admission boundary. A nil or non-filtering IncomingHandler skips the check.
func (r *oorRegistryBehavior) validateIncomingAdmission(ctx context.Context,
	req *ResolveIncomingTransferRequest) error {

	filter, ok := r.cfg.IncomingHandler.(incomingMetadataFilter)
	if !ok {
		return nil
	}

	owned, err := filter.FilterIncomingMetadataRecipients(
		ctx, []ArkRecipientOutput{{
			PkScript: req.RecipientPkScript,
		}},
	)
	if err != nil {
		return fmt.Errorf("validate incoming admission for session "+
			"%s: %w", req.SessionID, err)
	}
	if len(owned) == 0 {
		return fmt.Errorf("incoming recipient pk script not owned by "+
			"wallet: session %s", req.SessionID)
	}

	return nil
}

// handleSessionTerminal reaps a child whose session committed a terminal
// snapshot: the durable row is re-checked as the authority, then the child is
// stopped and dropped from the active set. A stale or duplicate notification
// is harmless: an unknown child or a non-terminal row is a no-op.
func (r *oorRegistryBehavior) handleSessionTerminal(ctx context.Context,
	msg *SessionTerminalNotification) fn.Result[ActorResp] {

	child, ok := r.active[msg.SessionID]
	if !ok {
		// The child may already be gone (duplicate notification or a
		// reap that raced the hint), but a parked self-transfer hint
		// still wants its event-driven wakeup. A premature redrive is
		// harmless: admission re-checks the durable row and re-parks
		// if the session is somehow still active.
		r.redriveParkedSelfHint(ctx, msg.SessionID)

		return fn.Ok[ActorResp](&DriveEventResponse{})
	}

	record, err := r.cfg.RegistryStore.GetSession(
		ctx, chainHashOf(msg.SessionID),
	)
	switch {
	// No durable row means there is nothing left to drive; fall through
	// and reap.
	case errors.Is(err, clientdb.ErrOORSessionNotFound):
	case err != nil:
		return fn.Err[ActorResp](err)

	case r.activeDirectionKnown(msg.SessionID) &&
		record.Direction != r.activeDirs[msg.SessionID]:

		r.logger(ctx).DebugS(ctx, "Ignoring stale terminal OOR "+
			"session notification for replaced child",
			slog.String("session_id", msg.SessionID.String()),
			slog.Int("record_direction", int(record.Direction)),
			slog.Int(
				"active_direction",
				int(r.activeDirs[msg.SessionID]),
			),
		)

		return fn.Ok[ActorResp](&DriveEventResponse{})

	// The row is authoritative: a notification that races a later
	// non-terminal write (or a replaced session) must not reap a live
	// child.
	case !record.Status.IsTerminal():
		return fn.Ok[ActorResp](&DriveEventResponse{})
	}

	r.dropChild(msg.SessionID, child)

	r.logger(ctx).DebugS(ctx, "Reaped terminal OOR session",
		slog.String("session_id", msg.SessionID.String()),
	)

	// The reap is the event-driven wakeup for a change-output hint that
	// arrived while this session was still active as outgoing.
	r.redriveParkedSelfHint(ctx, msg.SessionID)

	// Terminal rows are retained on disk (all directions, completed and
	// failed alike) so failed sessions stay visible to status RPCs and for
	// diagnostics; only the in-memory child is reaped here. A bounded
	// retention sweep, if ever needed, should age out all terminal rows
	// uniformly rather than deleting one class at reap time.
	return fn.Ok[ActorResp](&DriveEventResponse{})
}

// activeDirectionKnown reports whether the registry knows the direction of the
// resident child. Production children are installed through ensureChild, which
// records the direction; tests and hand-constructed behaviors may still install
// active entries directly, and those should keep the historical reap behavior.
func (r *oorRegistryBehavior) activeDirectionKnown(sessionID SessionID) bool {
	_, ok := r.activeDirs[sessionID]

	return ok
}

// handleResumeSession routes a retry-timer expiry to its session's child so
// the child re-drives the outbox implied by its current state. A resume for an
// unknown or terminal session is a benign no-op: the timer may fire after the
// session completed or failed, and there is nothing left to re-drive.
func (r *oorRegistryBehavior) handleResumeSession(ctx context.Context,
	req *ResumeSessionRequest) fn.Result[ActorResp] {

	child, err := r.lookupOrRestore(ctx, req.SessionID)
	if err != nil {

		// A resume arrives as a Tell from the retry callback, so it
		// gets the same over-cap treatment as a routed drive-event: a
		// session that cannot be made resident right now is over cap,
		// not broken, and nacking its resume would dead-letter a real
		// delivery for a condition that clears on its own.
		return fn.Err[ActorResp](r.postponeOverCap(ctx, err))
	}
	if child == nil {
		r.logger(ctx).DebugS(
			ctx,
			"Dropping resume for unknown or terminal session",
			slog.String("session_id", req.SessionID.String()),
		)

		return fn.Ok[ActorResp](&DriveEventResponse{})
	}

	r.logger(ctx).DebugS(ctx, "Routing retry resume to session child",
		slog.String("session_id", req.SessionID.String()),
	)

	if err := child.TellRef().Tell(ctx, req); err != nil {
		return fn.Err[ActorResp](err)
	}

	return fn.Ok[ActorResp](&DriveEventResponse{})
}

// handleListSessions serves a coarse session list from the control-plane
// store. Terminal rows are included so failed sessions stay visible to status
// RPCs, with the failure reason and the consumed-input projection decoded
// from the persisted snapshot.
func (r *oorRegistryBehavior) handleListSessions(ctx context.Context,
	req *ListSessionsRequest) fn.Result[ActorResp] {

	rows, err := r.cfg.RegistryStore.ListSessions(ctx)
	if err != nil {
		return fn.Err[ActorResp](err)
	}

	summaries := make([]SessionSummary, 0, len(rows))
	for i := range rows {
		dir := SessionDirectionOutgoing
		if rows[i].Direction == clientdb.OORSessionDirectionIncoming {
			dir = SessionDirectionIncoming
		}

		if req.Direction != SessionDirectionAll &&
			req.Direction != dir {

			continue
		}

		pending := !rows[i].Status.IsTerminal()
		if req.PendingOnly && !pending {
			continue
		}

		summary := SessionSummary{
			SessionID:   SessionID(rows[i].SessionID),
			Direction:   dir,
			Phase:       rows[i].Phase,
			Pending:     pending,
			RetryReason: rows[i].LastError,
		}
		r.fillOutgoingSummary(ctx, &summary, &rows[i])

		summaries = append(summaries, summary)
	}

	// The list response is sorted deterministically by session id.
	sort.Slice(summaries, func(i, j int) bool {
		return summaries[i].SessionID.String() <
			summaries[j].SessionID.String()
	})

	return fn.Ok[ActorResp](&ListSessionsResponse{Sessions: summaries})
}

// fillOutgoingSummary projects the consumed-input diagnostics for an outgoing
// session from its persisted snapshot. Decode failures degrade to the coarse
// row fields rather than failing the whole list.
func (r *oorRegistryBehavior) fillOutgoingSummary(ctx context.Context,
	summary *SessionSummary, record *clientdb.OORSessionRegistryRecord) {

	if err := FillOutgoingSummary(summary, record); err != nil {
		r.logger(ctx).WarnS(
			ctx,
			"Failed to decode outgoing snapshot for listing",
			err,
			slog.String("session_id", summary.SessionID.String()),
		)
	}
}

// OutgoingFailedBeforePONR reports whether a persisted outgoing session
// record is a terminal failure that provably happened before the point of no
// return, so the operator never co-signed a spend and no output was created.
// It is false for any other record, for a failure from a post-PONR state, and
// for a failed record written before the origin was recorded, so only a
// positively recorded pre-PONR failure reads as safe.
func OutgoingFailedBeforePONR(record *clientdb.OORSessionRegistryRecord) (bool,
	error) {

	if record.Direction != clientdb.OORSessionDirectionOutgoing ||
		record.Status != clientdb.OORSessionStatusFailed ||
		len(record.SnapshotData) == 0 {
		return false, nil
	}

	snapshot, err := decodeOutgoingSnapshot(record.SnapshotData)
	if err != nil {
		return false, err
	}

	return snapshot.Phase == OutgoingPhaseFailed &&
		snapshot.FailedPrePONR, nil
}

// FillOutgoingSummary fills consumed inputs and retry diagnostics from one
// outgoing snapshot. On decode failure the caller can retain coarse metadata.
// Status RPCs use this only after selecting a bounded page from the database.
func FillOutgoingSummary(summary *SessionSummary,
	record *clientdb.OORSessionRegistryRecord) error {

	if record.Direction != clientdb.OORSessionDirectionOutgoing ||
		len(record.SnapshotData) == 0 {
		return nil
	}
	snapshot, err := decodeOutgoingSnapshot(record.SnapshotData)
	if err != nil {
		return err
	}

	for i := range snapshot.TransferInputSnapshots {
		input := snapshot.TransferInputSnapshots[i]
		if input == nil || input.OperatorFunded {
			continue
		}

		summary.InputOutpoints = append(
			summary.InputOutpoints, input.Outpoint,
		)
		summary.InputAmountSat += input.AmountSat
	}

	if summary.RetryReason == "" {
		summary.RetryReason = snapshot.FailReason
	}

	return nil
}

// routeAsk forwards a request to a session's child. With a detachable caller
// the child's result settles the promise directly so the registry goroutine
// never parks on the child's turn; otherwise the response is awaited inline.
//
// wait context is intentionally rooted in CallerCtx, not the turn ctx, which is
// cancelled when the turn returns.
//
//nolint:contextcheck // the detached continuation outlives the turn ctx; its
func (r *oorRegistryBehavior) routeAsk(ctx context.Context, sessionID SessionID,
	msg OORDurableMsg) fn.Result[ActorResp] {

	child, err := r.lookupOrRestore(ctx, sessionID)
	if err != nil {
		return fn.Err[ActorResp](err)
	}
	if child == nil {
		if _, ok := msg.(*GetStateRequest); ok {
			state, found, err := r.persistedState(ctx, sessionID)
			if err != nil {
				return fn.Err[ActorResp](err)
			}
			if found {
				return fn.Ok[ActorResp](&GetStateResponse{
					State: state,
				})
			}
		}

		return fn.Err[ActorResp](
			fmt.Errorf("unknown session: %s", sessionID),
		)
	}

	future := child.Ref().Ask(ctx, msg)

	detachedAsk, ok := actor.DetachAskPromise[ActorResp](ctx)
	if !ok {
		return future.Await(ctx)
	}

	// Bound the continuation wait so a wedged child turn cannot leak this
	// goroutine: the caller may pass an uncancellable context (the read
	// probe shares the StartTransfer call site's context.WithoutCancel
	// derivation), so the detachedWaitTimeout cancellation is the only
	// non-child unblock that always fires. The wait is intentionally rooted
	// in CallerCtx, not the turn ctx, which is cancelled the instant this
	// turn returns.
	waitCtx, waitCancel := context.WithTimeout(
		detachedAsk.CallerCtx, r.detachWaitTimeout(),
	)

	future.OnComplete(
		waitCtx, func(res fn.Result[ActorResp]) {
			defer waitCancel()

			detachedAsk.Promise.Complete(res)
		},
	)

	return fn.Ok[ActorResp](&DriveEventResponse{})
}

// persistedState reconstructs a reaped session's state from its durable
// snapshot. Terminal actors are deliberately short-lived, but status readers
// must remain race-free after the child exits.
func (r *oorRegistryBehavior) persistedState(ctx context.Context,
	sessionID SessionID) (SessionState, bool, error) {

	record, err := r.cfg.RegistryStore.GetSession(
		ctx, chainHashOf(sessionID),
	)
	switch {
	case errors.Is(err, clientdb.ErrOORSessionNotFound):
		return nil, false, nil

	case err != nil:
		return nil, false, err
	}

	if err := oorpb.ValidateFlowVersion(record.FlowVersion); err != nil {
		return nil, false, err
	}
	if len(record.SnapshotData) == 0 {
		return nil, false, fmt.Errorf("session %s has no snapshot",
			sessionID)
	}

	switch record.Direction {
	case clientdb.OORSessionDirectionOutgoing:
		snapshot, err := decodeOutgoingSnapshot(record.SnapshotData)
		if err != nil {
			return nil, false, err
		}

		state, err := OutgoingStateFromSnapshot(snapshot)

		return state, true, err

	case clientdb.OORSessionDirectionIncoming:
		snapshot, err := decodeIncomingSnapshotWithLimits(
			record.SnapshotData, r.cfg.Limits,
		)
		if err != nil {
			return nil, false, err
		}

		state, err := IncomingStateFromSnapshot(snapshot)

		return state, true, err

	default:
		return nil, false, fmt.Errorf("unknown session direction: %d",
			record.Direction)
	}
}

// sessionIsTerminal reports whether the durable row for a session exists and
// has reached a terminal status. A missing row reports (false, nil): it is
// genuinely unknown, not terminal. Used by handleDriveEvent to distinguish a
// benign duplicate for a reaped terminal session from a truly-unknown one.
func (r *oorRegistryBehavior) sessionIsTerminal(ctx context.Context,
	sessionID SessionID) (bool, error) {

	record, err := r.cfg.RegistryStore.GetSession(
		ctx, chainHashOf(sessionID),
	)
	switch {
	case errors.Is(err, clientdb.ErrOORSessionNotFound):
		return false, nil

	case err != nil:
		return false, err
	}

	return record.Status.IsTerminal(), nil
}

// lookupOrRestore returns the active child for a session, restoring it from the
// control-plane store when it is non-terminal but not yet in memory. Returns a
// nil child (no error) when the session is unknown.
func (r *oorRegistryBehavior) lookupOrRestore(ctx context.Context,
	sessionID SessionID) (*OORSessionActor, error) {

	if child, ok := r.active[sessionID]; ok {
		return child, nil
	}

	record, err := r.cfg.RegistryStore.GetSession(
		ctx, chainHashOf(sessionID),
	)
	switch {
	case errors.Is(err, clientdb.ErrOORSessionNotFound):
		return nil, nil

	case err != nil:
		return nil, err
	}

	if record.Status.IsTerminal() {
		return nil, nil
	}

	r.logger(ctx).DebugS(ctx, "Lazily respawning non-resident OOR "+
		"session child for routed message",
		slog.String("session_id", sessionID.String()),
		slog.String("phase", record.Phase),
	)

	return r.ensureChild(sessionID, record.Direction)
}

// ensureChild returns the active child for a session, spawning and registering
// it when absent. For an incoming session it enforces the concurrency cap as a
// last line of defense: every resident-making path (admission, lazy restore on
// a routed message, boot restore) funnels through here, so the bound holds even
// if a caller forgets the pre-spawn check in handleResolveIncoming.
func (r *oorRegistryBehavior) ensureChild(sessionID SessionID,
	direction clientdb.OORSessionDirection) (*OORSessionActor, error) {

	if child, ok := r.active[sessionID]; ok {
		return child, nil
	}

	if direction == clientdb.OORSessionDirectionIncoming {
		maxIncoming := r.cfg.Limits.MaxConcurrentIncomingSessions
		if _, counted := r.incoming[sessionID]; !counted &&
			uint32(len(r.incoming)) >= maxIncoming {
			return nil, errIncomingAdmissionCapped
		}
	}

	child, err := r.spawnFunc(sessionID, direction)
	if err != nil {
		return nil, err
	}

	// Register the child under its deterministic per-session key so the
	// ingress fast path can tell session-addressed server pushes straight
	// into the child's durable mailbox, skipping the registry hop.
	if r.cfg.ActorSystem != nil {
		err := actor.RegisterWithReceptionist(
			r.cfg.ActorSystem.Receptionist(),
			SessionServiceKey(sessionID), child.Ref(),
		)
		if err != nil {
			child.Stop()

			return nil, fmt.Errorf("register session %s child: %w",
				sessionID, err)
		}
	}

	r.active[sessionID] = child
	r.activeDirs[sessionID] = direction
	if direction == clientdb.OORSessionDirectionIncoming {
		r.incoming[sessionID] = struct{}{}
	}

	return child, nil
}

// dropChild deregisters a child's per-session service key, stops it, and
// removes it from the active set. The deregistration runs first so the ingress
// fast path falls back to the registry while the child winds down.
func (r *oorRegistryBehavior) dropChild(sessionID SessionID,
	child *OORSessionActor) {

	if r.cfg.ActorSystem != nil {
		SessionServiceKey(sessionID).Unregister(
			r.cfg.ActorSystem, child.Ref(),
		)
	}

	child.Stop()
	delete(r.active, sessionID)
	delete(r.activeDirs, sessionID)
	delete(r.incoming, sessionID)
	delete(r.activeIncomingHint, sessionID)
	for key, pendingID := range r.pendingOutgoingKeys {
		if pendingID == sessionID {
			delete(r.pendingOutgoingKeys, key)
		}
	}
}

// spawn creates one durable per-session actor from the shared child config.
func (r *oorRegistryBehavior) spawn(sessionID SessionID,
	direction clientdb.OORSessionDirection) (*OORSessionActor, error) {

	return NewOORSessionActor(r.childConfig(sessionID, direction))
}

// childConfig builds the per-session actor config for one session by forwarding
// the shared dependencies and stamping the session identity.
func (r *oorRegistryBehavior) childConfig(sessionID SessionID,
	direction clientdb.OORSessionDirection) SessionActorConfig {

	return SessionActorConfig{
		workers:                 &r.workers,
		TerminalObserver:        r.cfg.TerminalObserver,
		SessionID:               sessionID,
		Direction:               direction,
		Log:                     r.cfg.Log,
		Signer:                  r.cfg.Signer,
		IncomingHandler:         r.cfg.IncomingHandler,
		RegistryStore:           r.cfg.RegistryStore,
		DeliveryStore:           r.cfg.DeliveryStore,
		ServerConn:              r.cfg.ServerConn,
		VTXOManager:             r.cfg.VTXOManager,
		SpendCompleter:          r.cfg.SpendCompleter,
		SpendReleaser:           r.cfg.SpendReleaser,
		ReservationStore:        r.cfg.ReservationStore,
		PackageStore:            r.cfg.PackageStore,
		VTXOStore:               r.cfg.VTXOStore,
		LedgerSink:              r.cfg.LedgerSink,
		IncomingVTXOObserver:    r.cfg.IncomingVTXOObserver,
		Limits:                  normalizeReceiveLimits(r.cfg.Limits),
		TimeoutActor:            r.cfg.TimeoutActor,
		CallbackRef:             r.cfg.CallbackRef,
		Registry:                r.selfRef,
		Clock:                   r.cfg.Clock,
		MaxTransientSubmitRetry: r.cfg.MaxTransientSubmitRetry,
	}
}

// restoreNonTerminal spawns a child for every non-terminal control-plane row
// and re-drives each restored session so it makes forward progress instead of
// waiting for an operator response that may never arrive (retry timers are
// in-memory and do not survive a restart). Incoming restores are bounded by the
// concurrency cap so a corrupted backlog of more than the cap of non-terminal
// incoming rows cannot wedge the subsystem on every boot: rows are restored
// oldest-first (the oldest sessions are the closest to their resolve give-up),
// and over-cap incoming rows are skipped rather than aborting the whole
// restore. Outgoing sessions carry no concurrency cap and are always restored.
func (r *oorRegistryBehavior) restoreNonTerminal(ctx context.Context) error {
	rows, err := r.cfg.RegistryStore.ListNonTerminal(ctx)
	if err != nil {
		return err
	}

	// Restore oldest-first so a backlog larger than the cap admits the
	// oldest incoming sessions (nearest their give-up) and skips the
	// newest, which transport will redeliver once slots free up.
	sort.SliceStable(rows, func(i, j int) bool {
		return rows[i].CreatedAt.Before(rows[j].CreatedAt)
	})

	r.logger(ctx).InfoS(ctx, "Restoring non-terminal OOR sessions on boot",
		slog.Int("num_sessions", len(rows)),
	)

	var skippedIncoming int
	for i := range rows {
		sessionID := SessionID(rows[i].SessionID)
		if _, ok := r.active[sessionID]; ok {
			continue
		}

		child, err := r.ensureChild(sessionID, rows[i].Direction)

		// An incoming row over the concurrency cap is skipped, not
		// fatal: the durable row survives, and a slot freed by an
		// earlier session terminating lets a redelivered hint restore
		// it later. This keeps a corrupted over-cap backlog from
		// aborting every boot.
		if errors.Is(err, errIncomingAdmissionCapped) {
			skippedIncoming++

			continue
		}
		if err != nil {
			return fmt.Errorf("restore session %s: %w", sessionID,
				err)
		}

		if rows[i].Direction == clientdb.OORSessionDirectionIncoming &&
			len(rows[i].SnapshotData) > 0 {

			r.restoreActiveIncomingHint(
				sessionID, rows[i].SnapshotData,
			)
		}

		// Re-emit the outbox implied by the restored state. The Tell
		// lands in the child's durable mailbox, so the resume itself
		// survives a crash between this loop and the child's turn.
		err = child.TellRef().Tell(ctx, &ResumeSessionRequest{
			SessionID: sessionID,
		})
		if err != nil {
			return fmt.Errorf("resume session %s: %w", sessionID,
				err)
		}

		r.logger(ctx).DebugS(ctx, "Restored OOR session",
			slog.String("session_id", sessionID.String()),
			slog.Int("direction", int(rows[i].Direction)),
		)
	}

	if skippedIncoming > 0 {
		r.logger(ctx).WarnS(ctx, "Skipped over-cap incoming OOR "+
			"sessions during boot restore",
			errIncomingAdmissionCapped,
			slog.Int("skipped_incoming", skippedIncoming),
			slog.Uint64(
				"cap", uint64(
					r.cfg.Limits.MaxConcurrentIncomingSessions,
				),
			),
		)
	}

	return nil
}

// restoreActiveIncomingHint reconstructs the registry's in-flight hint entry
// from a restored incoming session snapshot so concurrent hints for a busy
// session are parked instead of racing after restart.
func (r *oorRegistryBehavior) restoreActiveIncomingHint(sessionID SessionID,
	snapshotData []byte) {

	snap, err := decodeIncomingSnapshotWithLimits(
		snapshotData, r.cfg.Limits,
	)
	if err != nil {
		return
	}

	activeHint := snap.ActiveHintKey()
	if activeHint.IsZero() {
		return
	}

	if r.activeIncomingHint == nil {
		r.activeIncomingHint = make(map[SessionID]IncomingHintKey)
	}
	r.activeIncomingHint[sessionID] = activeHint
}
