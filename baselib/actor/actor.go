package actor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/build"
	"github.com/lightningnetwork/lnd/fn/v2"
)

// mergeContexts creates a new context that cancels when either parent context
// cancels, enabling actors to respect both system shutdown and caller deadlines
// simultaneously. It preserves caller context values while honoring the
// shortest deadline between the two contexts.
//
// A background goroutine monitors both parent contexts and cancels the merged
// context when either parent cancels. The goroutine exits as soon as any
// cancellation is detected, preventing goroutine leaks. Callers must call the
// returned cancel function to release resources when the merged context is no
// longer needed.
//
// Performance note: This function spawns a goroutine for each call. For
// high-throughput actors processing thousands of messages per second, this
// overhead should be measured. The goroutine is short-lived and exits when
// message processing completes.
func mergeContexts(ctx1, ctx2 context.Context) (context.Context,
	context.CancelFunc) {

	// Use the caller context as the base so request-scoped values, such as
	// durable actor database transactions, are visible while processing an
	// Ask message.
	baseCtx := ctx2
	baseCancel := func() {}

	deadline1, hasDeadline1 := ctx1.Deadline()
	deadline2, hasDeadline2 := ctx2.Deadline()
	if hasDeadline1 && (!hasDeadline2 || deadline1.Before(deadline2)) {
		baseCtx, baseCancel = context.WithDeadline(ctx2, deadline1)
	}

	// Create a new context that will be cancelled explicitly.
	mergedCtx, cancel := context.WithCancel(baseCtx)

	// Watch both parent contexts and cancel the merged one when either
	// parent cancels.
	go func() {
		select {
		case <-ctx1.Done():
			cancel()

		case <-ctx2.Done():
			cancel()

		case <-mergedCtx.Done():
			// Already cancelled.
		}
	}()

	return mergedCtx, func() {
		cancel()
		baseCancel()
	}
}

// ActorConfig holds the configuration parameters for creating a new Actor.
// It is generic over M (Message type) and R (Response type) to accommodate
// the actor's specific behavior.
type ActorConfig[M Message, R any] struct {
	// ID is the unique identifier for the actor.
	ID string

	// Behavior defines how the actor responds to messages.
	Behavior ActorBehavior[M, R]

	// DLO is a reference to the dead letter office for this actor system.
	// If nil, undeliverable messages during shutdown or due to a full
	// mailbox (if such logic were added) might be dropped.
	DLO ActorRef[Message, any]

	// MailboxSize defines the buffer capacity of the actor's mailbox.
	MailboxSize int

	// MailboxOverflowLimit is the hard cap on envelopes the mailbox queues
	// beyond MailboxSize on behalf of sends made from inside a receive
	// turn, which never block. A send that would exceed it fails with
	// ErrMailboxOverflow. Zero selects DefaultMailboxOverflowLimit.
	MailboxOverflowLimit int

	// Wg is an optional WaitGroup for tracking actor lifecycle. If
	// non-nil, the actor will call Add(1) when starting and Done() when
	// its process loop exits. This enables deterministic shutdown.
	Wg *sync.WaitGroup

	// CleanupTimeout specifies the maximum duration for OnStop cleanup.
	// If None, a default of 5 seconds is used.
	CleanupTimeout fn.Option[time.Duration]

	// Log is the logger attached to the actor's lifetime context. It
	// backs the framework's own diagnostics and every Tell turn. Actors
	// created through an ActorSystem inherit SystemConfig.Log. When None,
	// those diagnostics are disabled.
	Log fn.Option[btclog.Logger]
}

// envelope wraps a message with its associated promise and caller context. This
// allows the sender of an "ask" message to await a response. If the promise is
// nil, it signifies a "tell" operation (fire-and-forget). The callerCtx allows
// actors to respect request-scoped deadlines and cancellation.
type envelope[M Message, R any] struct {
	// probe is an internal, side-effect-free receive-loop acknowledgement.
	// It never reaches the behavior or dead-letter office.
	probe chan struct{}

	message   M
	promise   Promise[R]
	callerCtx context.Context

	// callbackActorID is set for DurableAsk to route the response.
	// The response will be delivered to this actor's mailbox via outbox.
	callbackActorID string

	// correlationID links DurableAsk requests to their responses.
	// The caller uses this to match responses to original requests.
	correlationID string

	// delivery is set by DurableMailbox to pass the Delivery object to the
	// DurableActor without using a global map. This is nil for regular
	// (non-durable) actors.
	delivery any
}

// Actor represents a concrete actor implementation. It encapsulates a behavior,
// manages its internal state implicitly through that behavior, and processes
// messages from its mailbox sequentially in its own goroutine.
type Actor[M Message, R any] struct {
	// id is the unique identifier for the actor.
	id string

	// behavior defines how the actor responds to messages.
	behavior ActorBehavior[M, R]

	// mailbox is the incoming message queue for the actor.
	mailbox Mailbox[M, R]

	// ctx is the context governing the actor's lifecycle.
	ctx context.Context

	// cancel is the function to cancel the actor's context.
	cancel context.CancelFunc

	// dlo is a reference to the dead letter office for this actor system.
	dlo ActorRef[Message, any]

	// wg is an optional WaitGroup for tracking this actor's lifecycle. If
	// non-nil, Done() is called when the process loop exits.
	wg *sync.WaitGroup

	// cleanupTimeout is the maximum duration for OnStop cleanup.
	cleanupTimeout time.Duration

	// startOnce ensures the actor's processing loop is started only once.
	startOnce sync.Once

	// stopOnce ensures the actor's processing loop is stopped only once.
	stopOnce sync.Once

	// probeMu guards the single outstanding probe, including after a caller
	// times out. It is never held while waiting for the actor.
	probeMu   sync.Mutex
	probeDone chan struct{}

	// completed counts finished turns, including internal probe replies.
	// Health checks distinguish a busy receive loop from a stuck one.
	completed atomic.Uint64

	// ref is the cached ActorRef for this actor.
	ref ActorRef[M, R]
}

// NewActor creates a new actor instance with the given ID and behavior.
// It initializes the actor's internal structures but does not start its
// message processing goroutine. The Start() method must be called to begin
// processing messages.
func NewActor[M Message, R any](cfg ActorConfig[M, R]) *Actor[M, R] {
	// The lifetime context is not derived from the system context, so
	// attach the configured logger explicitly. Without it every
	// logger(a.ctx) call would resolve to btclog.Disabled.
	baseCtx := build.ContextWithLogger(
		context.Background(), cfg.Log.UnwrapOr(btclog.Disabled),
	)
	ctx, cancel := context.WithCancel(baseCtx)

	// Ensure MailboxSize has a sane default if not specified or zero.
	mailboxCapacity := cfg.MailboxSize
	if mailboxCapacity <= 0 {
		mailboxCapacity = 1
	}

	actor := &Actor[M, R]{
		id:       cfg.ID,
		behavior: cfg.Behavior,
		mailbox: NewChannelMailbox[M, R](
			ctx, mailboxCapacity,
			WithOverflowLimit(cfg.MailboxOverflowLimit),
			WithMailboxID(cfg.ID),
		),
		ctx:            ctx,
		cancel:         cancel,
		dlo:            cfg.DLO,
		wg:             cfg.Wg,
		cleanupTimeout: cfg.CleanupTimeout.UnwrapOr(5 * time.Second),
	}

	// Create and cache the actor's own reference.
	actor.ref = &actorRefImpl[M, R]{
		actor: actor,
	}

	return actor
}

// Start initiates the actor's message processing loop in a new goroutine.
// This method should be called exactly once after actor creation; repeated
// calls are safe but have no effect (enforced via startOnce). When a WaitGroup
// is configured, we increment it here to enable deterministic shutdown—the
// system can block on wg.Wait() to ensure all actor goroutines have fully
// exited before proceeding with resource cleanup.
func (a *Actor[M, R]) Start() {
	a.startOnce.Do(func() {
		logger(a.ctx).DebugS(a.ctx, "Starting actor", "actor_id", a.id)

		if a.wg != nil {
			a.wg.Add(1)
		}
		go a.process()
	})
}

// process is the main event loop that drives actor message handling. We iterate
// over the mailbox using the receive iterator pattern, which automatically
// stops when the actor's context is cancelled during shutdown. The deferred
// Done() call (when wg is non-nil) ensures the WaitGroup counter is decremented
// even if the behavior panics, enabling the system to detect when all actors
// have terminated.
func (a *Actor[M, R]) process() {
	// Decrement the WaitGroup counter when this goroutine exits. Using
	// defer ensures this runs even if the behavior panics.
	if a.wg != nil {
		defer a.wg.Done()
	}

	// Process messages from the mailbox using the iterator pattern. The
	// iterator will stop when the actor's context is cancelled.
	for env := range a.mailbox.Receive(a.ctx) {
		if env.probe != nil {
			a.completed.Add(1)
			close(env.probe)
			continue
		}

		// For Ask messages, merge the actor's context with the
		// caller's context so the behavior can detect both actor
		// shutdown and caller deadline expiration. For Tell messages,
		// use only the actor's context to preserve fire-and-forget
		// semantics. Once a Tell message is enqueued, it should not be
		// cancelled by the caller's context.
		var processCtx context.Context
		var cancel context.CancelFunc
		if env.promise != nil {
			processCtx, cancel = mergeContexts(a.ctx, env.callerCtx)
		} else {
			processCtx = a.ctx
			cancel = func() {}
		}

		// Mark the context as this actor's turn so sends and awaits
		// made with it know they run on the actor's only goroutine.
		processCtx, endTurn := beginTurn(processCtx, a.id, true)

		logger(processCtx).TraceS(processCtx, "Actor processing message",
			"actor_id", a.id,
			"msg_type", env.message.MessageType(),
			"is_ask", env.promise != nil)

		result := a.behavior.Receive(processCtx, env.message)

		endTurn()
		cancel()
		a.completed.Add(1)

		// If a promise was provided (i.e., it was an "ask" operation),
		// complete the promise with the result from the behavior.
		if env.promise != nil {
			env.promise.Complete(result)
		}
	}

	// The actor's context has been cancelled. Close the mailbox to prevent
	// new messages from being enqueued, then drain any remaining messages
	// to the DLO.
	a.mailbox.Close()

	// Drain any remaining messages that were enqueued before the mailbox
	// was closed.
	drainedCount := 0
	for env := range a.mailbox.Drain() {
		// Shutdown wakes probe callers through a.ctx, never as success.
		if env.probe != nil {
			continue
		}

		drainedCount++

		logger(a.ctx).TraceS(a.ctx, "Draining message from terminated "+
			"actor",
			"actor_id", a.id,
			"msg_type", env.message.MessageType(),
			"has_dlo", a.dlo != nil)

		// If a DLO is configured, send the original message there for
		// auditing or potential manual reprocessing.
		if a.dlo != nil {
			a.dlo.Tell(context.Background(), env.message)
		}

		// If it was an Ask, complete the promise with an error
		// indicating the actor terminated.
		if env.promise != nil {
			env.promise.Complete(fn.Err[R](ErrActorTerminated))
		}
	}

	// If the behavior implements the Stoppable interface, call its OnStop
	// hook to allow cleanup of external resources. Use a timeout to ensure
	// cleanup doesn't hang indefinitely.
	if stoppable, ok := a.behavior.(Stoppable); ok {
		cleanupCtx, cancel := context.WithTimeout(
			context.Background(), a.cleanupTimeout,
		)
		defer cancel()

		if err := stoppable.OnStop(cleanupCtx); err != nil {
			logger(a.ctx).WarnS(a.ctx, "Actor cleanup error "+
				"during shutdown",
				err, "actor_id", a.id)
		}
	}

	logger(a.ctx).DebugS(a.ctx, "Actor terminated",
		"actor_id", a.id,
		"drained_messages", drainedCount,
	)
}

// Stop signals the actor to terminate its processing loop and shut down.
// This is achieved by cancelling the actor's internal context. The actor's
// goroutine will exit once it detects the context cancellation, then close
// the mailbox and drain remaining messages to the DLO.
//
// Note: Messages cannot be lost between Receive() exiting and Close() being
// called because Send() checks actorCtx.Err() first, failing fast after
// context cancellation. Any message that passes the actorCtx check before
// cancellation will either complete its send or see actorCtx.Done() in the
// select and return false.
func (a *Actor[M, R]) Stop() {
	a.stopOnce.Do(func() {
		a.cancel()
	})
}

// actorRefImpl provides a concrete implementation of the ActorRef interface. It
// holds a reference to the target Actor instance, enabling message sending.
type actorRefImpl[M Message, R any] struct {
	actor *Actor[M, R]
}

// Tell sends a message without waiting for a response. Returns an error if
// the message could not be enqueued.
//
//nolint:lll
func (ref *actorRefImpl[M, R]) Tell(ctx context.Context, msg M) error {
	logger(ctx).TraceS(ctx, "Sending Tell message",
		"actor_id", ref.actor.id,
		"msg_type", msg.MessageType())

	// Tell is fire-and-forget. If the caller is a durable actor currently
	// processing inside a database transaction, do not retain that
	// transaction in the queued envelope. The receiving actor cannot make
	// async Tell processing atomic with the caller's transaction, and the
	// transaction may already be committed or rolled back by the time the
	// message is handled.
	sendCtx := WithoutTx(ctx)

	// Attempt to send the message to the mailbox. The mailbox's Send
	// method handles context cancellation and actor termination internally.
	env := envelope[M, R]{
		message:   msg,
		promise:   nil,
		callerCtx: sendCtx,
	}
	if err := ref.actor.mailbox.Send(sendCtx, env); err != nil {
		if errors.Is(err, ErrActorTerminated) {
			logger(ctx).DebugS(ctx, "Tell failed, routing to DLO",
				"actor_id", ref.actor.id,
				"msg_type", msg.MessageType(),
			)

			ref.trySendToDLO(msg)
		}

		// Log caller cancellation for diagnostics; return the original
		// mailbox error below so callers receive the exact failure.
		if errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {

			logger(ctx).TraceS(ctx, "Tell failed, caller cancelled",
				"actor_id", ref.actor.id,
				"msg_type", msg.MessageType())
		}

		return err
	}

	return nil
}

// TryTell enqueues a message only if the mailbox can take it immediately,
// returning ErrMailboxFull rather than waiting for room. Inside a receive
// turn a plain Tell no longer parks, so there TryTell is only for callers that
// want the ErrMailboxFull signal so they can drop the message instead of
// queueing it behind the target's backlog. From outside a turn it remains the
// way to send without waiting.
func (ref *actorRefImpl[M, R]) TryTell(ctx context.Context, msg M) error {
	logger(ctx).TraceS(ctx, "Sending TryTell message",
		"actor_id", ref.actor.id,
		"msg_type", msg.MessageType())

	// A caller that has already given up should not have its message
	// enqueued. This is the only way the context participates: TrySend
	// itself never waits, so there is nothing for a deadline to interrupt.
	if err := ctx.Err(); err != nil {
		return err
	}

	// As with Tell, this is fire-and-forget delivery, so the caller's
	// database transaction must not ride along into the receiving actor's
	// turn.
	sendCtx := WithoutTx(ctx)

	env := envelope[M, R]{
		message:   msg,
		promise:   nil,
		callerCtx: sendCtx,
	}
	if err := ref.actor.mailbox.TrySend(env); err != nil {
		// A terminated actor will never drain its mailbox, so the
		// message is dead and belongs in the DLO. A full mailbox is
		// transient by comparison and stays the caller's problem.
		if errors.Is(err, ErrActorTerminated) {
			logger(ctx).DebugS(
				ctx,
				"TryTell failed, routing to DLO",
				"actor_id", ref.actor.id,
				"msg_type", msg.MessageType(),
			)

			ref.trySendToDLO(msg)
		}

		return err
	}

	return nil
}

// Ask sends a message and returns a Future for the response. The Future will be
// completed with the actor's reply or an error if the operation fails (e.g.,
// context cancellation before send).
//
//nolint:lll
func (ref *actorRefImpl[M, R]) Ask(ctx context.Context, msg M) Future[R] {
	logger(ctx).TraceS(ctx, "Sending Ask message",
		"actor_id", ref.actor.id,
		"msg_type", msg.MessageType())

	// Create a new promise that will be fulfilled with the actor's
	// response.
	promise := newTargetedPromise[R](ref.actor.id)

	// If the actor's own context is already done, complete the promise with
	// ErrActorTerminated and return immediately. This is the primary guard
	// against trying to send to a stopped actor.
	if ref.actor.ctx.Err() != nil {
		logger(ctx).DebugS(ctx, "Ask failed, actor already terminated",
			"actor_id", ref.actor.id,
			"msg_type", msg.MessageType(),
		)

		promise.Complete(fn.Err[R](ErrActorTerminated))

		return promise.Future()
	}

	// Attempt to send the message with the promise to the mailbox. The
	// mailbox's Send method handles context cancellation and actor
	// termination internally.
	//
	// The envelope's callerCtx becomes the base of the turn context the
	// callee builds, so whatever transaction it carries is visible to the
	// callee's behavior. An AskThen caller's turn has already ended by the
	// time the callee runs, so its transaction is committed or rolled back
	// and a callee that joined it would fail. The synchronous Send below
	// may still use the full ctx, since it runs before the caller's turn
	// returns.
	//
	// The marker is cleared as well: callerCtx is the base of the callee's
	// turn context, and a marker left there would strip the transaction
	// from the callee's own later Asks, which do wait for their replies.
	callerCtx := ctx
	if isDetachedAsk(ctx) {
		callerCtx = context.WithValue(
			WithoutTx(ctx), detachedAskKey{}, false,
		)
	}

	env := envelope[M, R]{
		message:   msg,
		promise:   promise,
		callerCtx: callerCtx,
	}
	if err := ref.actor.mailbox.Send(ctx, env); err != nil {
		promise.Complete(fn.Err[R](err))
	}

	// Return the future associated with the promise, allowing the caller to
	// await the response.
	return promise.Future()
}

// trySendToDLO attempts to send the message to the actor's DLO if configured.
func (ref *actorRefImpl[M, R]) trySendToDLO(msg M) {
	if ref.actor.dlo != nil {
		// Use context.Background() for sending to DLO as the
		// original context might be done or the operation
		// should not be bound by it.
		// This Tell to DLO is fire-and-forget.
		ref.actor.dlo.Tell(context.Background(), msg)
	}
}

// ID returns the unique identifier for this actor.
func (ref *actorRefImpl[M, R]) ID() string {
	return ref.actor.id
}

// Ref returns an ActorRef for this actor. This allows clients to interact with
// the actor (send messages) without having direct access to the Actor struct
// itself, promoting encapsulation and location transparency.
func (a *Actor[M, R]) Ref() ActorRef[M, R] {
	return a.ref
}

// TellRef returns a TellOnlyRef for this actor. This allows clients to send
// messages to the actor using only the "tell" pattern (fire-and-forget),
// without having access to "ask" capabilities.
func (a *Actor[M, R]) TellRef() TellOnlyRef[M] {
	return a.ref
}
