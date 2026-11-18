package channelruntime

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/fraud"
	"github.com/lightninglabs/wavelength/vtxo"
)

// arkChannelSourceWatcher passively watches every on-path source ancestor and
// turns the first confirmed spend into a durable channel event.
type arkChannelSourceWatcher struct {
	backend chainsource.ChainBackend
	log     btclog.Logger
	ctx     context.Context //nolint:containedctx // owned until Stop
	cancel  context.CancelFunc

	mu            sync.Mutex
	sink          arkchannel.ChannelEventSink
	registrations map[arkchannel.ID][]*chainsource.SpendRegistration
	retryDelay    time.Duration
	wg            sync.WaitGroup
}

// newArkChannelSourceWatcher constructs an endpoint-local passive watcher.
func newArkChannelSourceWatcher(backend chainsource.ChainBackend,
	log btclog.Logger,
	sink arkchannel.ChannelEventSink) *arkChannelSourceWatcher {

	ctx, cancel := context.WithCancel(context.Background())
	if log == nil {
		log = btclog.Disabled
	}

	return &arkChannelSourceWatcher{
		backend: backend, log: log, ctx: ctx, cancel: cancel,
		sink: sink,
		registrations: make(
			map[arkchannel.ID][]*chainsource.SpendRegistration,
		),
		retryDelay: time.Second,
	}
}

// Track atomically arms all watches for one channel. A duplicate install is
// idempotent and reuses the already active registrations.
func (w *arkChannelSourceWatcher) Track(ctx context.Context, id arkchannel.ID,
	desc *vtxo.Descriptor) error {

	plan, err := fraud.BuildWatchPlan(desc)
	if err != nil {
		return err
	}
	w.mu.Lock()
	if err := w.ctx.Err(); err != nil {
		w.mu.Unlock()

		return err
	}
	if w.sink == nil {
		w.mu.Unlock()

		return fmt.Errorf("channel event sink is not bound")
	}
	if _, ok := w.registrations[id]; ok {
		w.mu.Unlock()

		return nil
	}
	// Reserve the in-flight registrations too. Stop must join us even
	// when cancellation races a backend that still returns a watch.
	w.wg.Add(1)
	defer w.wg.Done()
	w.mu.Unlock()

	heightHint := sourceScanFloor(desc)
	registrations := make(
		[]*chainsource.SpendRegistration, 0, len(plan.Watches),
	)
	for i := range plan.Watches {
		if err := w.ctx.Err(); err != nil {
			cancelSpendRegistrations(registrations)

			return err
		}
		watch := plan.Watches[i]
		outpoint := watch.Outpoint
		//nolint:contextcheck // watcher root owns registration lifetime
		registration, err := w.backend.RegisterSpend(
			w.ctx, &outpoint, watch.PkScript, heightHint,
		)
		if err != nil {
			cancelSpendRegistrations(registrations)

			return fmt.Errorf("register channel source spend "+
				"%s: %w", outpoint, err)
		}
		registrations = append(registrations, registration)
	}

	w.mu.Lock()
	if err := w.ctx.Err(); err != nil {
		w.mu.Unlock()
		cancelSpendRegistrations(registrations)

		return err
	}
	if _, ok := w.registrations[id]; ok {
		w.mu.Unlock()
		cancelSpendRegistrations(registrations)

		return nil
	}
	w.registrations[id] = registrations
	w.wg.Add(len(registrations))
	w.mu.Unlock()

	for i := range registrations {
		go w.waitForSpend(id, registrations[i])
	}

	return nil
}

// waitForSpend waits for one confirmed ancestor spend or shutdown.
func (w *arkChannelSourceWatcher) waitForSpend(id arkchannel.ID,
	registration *chainsource.SpendRegistration) {

	defer w.wg.Done()
	// Done can race a buffered historical spend. A canceled sibling
	// can also signal Done without closing the Spend channel.
	var detail *chainsource.SpendDetail
	select {
	case detail = <-registration.Spend:
	case <-registration.Done:
		select {
		case detail = <-registration.Spend:
		default:
			return
		}

	case <-w.ctx.Done():
		return
	}
	if detail == nil || detail.SpentOutPoint == nil ||
		detail.SpenderTxHash == nil {
		return
	}
	w.handleSpend(id, &arkchannel.SourceSpent{
		OutPoint:     *detail.SpentOutPoint,
		SpendingTxID: *detail.SpenderTxHash,
	})
}

// handleSpend cancels sibling watches and retries the durable event until the
// FSM accepts it. The chain notifier delivers a confirmed spend once, so a
// transient database or side-effect failure must not discard that evidence.
func (w *arkChannelSourceWatcher) handleSpend(id arkchannel.ID,
	event *arkchannel.SourceSpent) {

	w.mu.Lock()
	registrations, ok := w.registrations[id]
	if ok {
		delete(w.registrations, id)
	}
	sink := w.sink
	w.mu.Unlock()
	if !ok || sink == nil {
		return
	}
	cancelSpendRegistrations(registrations)
	attempts := 0
	for {
		_, err := sink.ApplyLocalEvent(w.ctx, id, event)
		if err == nil {
			if attempts > 0 {
				w.log.InfoS(
					w.ctx,
					"Recovered Ark channel after source "+
						"spend",
					btclog.Fmt("channel_id", "%x", id[:]),
					btclog.Fmt("attempts",
						"%d", attempts+1),
				)
			}

			return
		}
		attempts++
		if attempts == 1 || attempts%30 == 0 {
			w.log.WarnS(
				w.ctx,
				"Failed to recover Ark channel after source "+
					"spend",
				err,
				btclog.Fmt("channel_id", "%x", id[:]),
				btclog.Fmt(
					"spent_outpoint", "%v", event.OutPoint,
				),
				btclog.Fmt(
					"spending_txid", "%v",
					event.SpendingTxID,
				),
				btclog.Fmt("attempts", "%d", attempts),
			)
		}

		timer := time.NewTimer(w.retryDelay)
		select {
		case <-timer.C:
		case <-w.ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}

			return
		}
	}
}

// Stop cancels all registrations and waits for their goroutines.
func (w *arkChannelSourceWatcher) Stop() {
	if w == nil {
		return
	}
	w.cancel()
	w.mu.Lock()
	active := w.registrations
	w.registrations = nil
	w.mu.Unlock()
	for _, registrations := range active {
		cancelSpendRegistrations(registrations)
	}
	w.wg.Wait()
}

// cancelSpendRegistrations releases backend resources for a watch set.
func cancelSpendRegistrations(registrations []*chainsource.SpendRegistration) {
	for _, registration := range registrations {
		if registration != nil && registration.Cancel != nil {
			registration.Cancel()
		}
	}
}
