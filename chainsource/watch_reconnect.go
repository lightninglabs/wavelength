package chainsource

import (
	"context"
	"log/slog"
	"time"

	"github.com/btcsuite/btclog/v2"
)

const (
	// defaultWatchReconnectBackoff is the first delay before an actor-mode
	// conf or spend watch re-registers a backend stream that closed. lnd
	// closes every chain notifier stream on a restart or a gRPC reset.
	defaultWatchReconnectBackoff = time.Second

	// defaultWatchMaxReconnectBackoff caps the delay so an outage does not
	// spin, while recovery still follows promptly once the backend heals.
	defaultWatchMaxReconnectBackoff = 30 * time.Second

	// watchRegisterTimeout bounds one re-registration attempt, matching the
	// bound on the initial registration.
	watchRegisterTimeout = 10 * time.Second
)

// watchReconnect holds the re-registration backoff of one conf or spend watch.
// The delay doubles after every attempt and resets only after the watch
// delivers an event, so a stream that opens and then closes at once still
// backs off.
type watchReconnect struct {
	initial    time.Duration
	maxBackoff time.Duration
	backoff    time.Duration
}

// newWatchReconnect normalizes the configured backoff bounds.
func newWatchReconnect(initial, maxBackoff time.Duration) *watchReconnect {
	if initial <= 0 {
		initial = defaultWatchReconnectBackoff
	}
	if maxBackoff <= 0 {
		maxBackoff = defaultWatchMaxReconnectBackoff
	}
	if maxBackoff < initial {
		maxBackoff = initial
	}

	return &watchReconnect{
		initial:    initial,
		maxBackoff: maxBackoff,
		backoff:    initial,
	}
}

// reset restores the initial delay after the watch delivered an event.
func (r *watchReconnect) reset() {
	r.backoff = r.initial
}

// reregisterWatch calls register after each backoff delay until it succeeds
// or ctx ends. It returns false once ctx ends, which is how both shutdown and
// an unregistration by the subscriber stop the retries. A registration that
// succeeds as ctx ends is returned, and the caller must cancel it.
func reregisterWatch[R any](ctx context.Context, log btclog.Logger,
	r *watchReconnect, kind string,
	register func(context.Context) (R, error)) (R, bool) {

	log.InfoS(ctx, "Watch stream closed, re-registering",
		slog.String("watch", kind),
		slog.Duration("backoff", r.backoff),
	)

	var zero R
	for attempt := 1; ; attempt++ {
		timer := time.NewTimer(r.backoff)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()

			return zero, false
		}
		r.backoff = nextReconnectBackoff(r.backoff, r.maxBackoff)

		regCtx, cancel := context.WithTimeout(ctx, watchRegisterTimeout)
		reg, err := register(regCtx)
		cancel()
		if err == nil {
			log.InfoS(ctx, "Watch re-registered",
				slog.String("watch", kind),
				slog.Int("attempts", attempt),
			)

			return reg, true
		}
		if ctx.Err() != nil {
			return zero, false
		}

		log.InfoS(ctx, "Watch re-registration failed",
			slog.String("watch", kind),
			slog.Int("attempt", attempt),
			slog.Duration("retry_in", r.backoff),
			slog.Any("err", err),
		)
	}
}

// hasBufferedSignals reports whether a closed registration still holds reorg
// or finality signals that the backend queued before closing the stream.
func hasBufferedSignals(reorged <-chan uint64, done <-chan struct{}) bool {
	return len(reorged) > 0 || len(done) > 0
}
