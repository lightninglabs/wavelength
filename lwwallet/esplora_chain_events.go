package lwwallet

import (
	"context"
	"fmt"
	"maps"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/wtxmgr"
)

// esploraWatches belongs to a single reader. Retain spent outpoints until
// retirement so a replacement block can spend the same coin again.
type esploraWatches struct {
	scripts          map[string]struct{}
	watchedOutpoints map[wire.OutPoint]struct{}
}

// newEsploraWatches creates an isolated live or historical filter.
func newEsploraWatches() esploraWatches {
	return esploraWatches{
		scripts:          make(map[string]struct{}),
		watchedOutpoints: make(map[wire.OutPoint]struct{}),
	}
}

// watchScripts validates the entire request before installing any watches.
func watchScripts(addrs []btcaddr.Address) (map[string]struct{}, error) {
	scripts := make(map[string]struct{}, len(addrs))
	for i, addr := range addrs {
		if addr == nil {
			return nil, fmt.Errorf("%w: nil address %d",
				chain.ErrInvalidParam, i)
		}

		script, err := txscript.PayToAddrScript(addr)
		if err != nil {
			return nil, fmt.Errorf("address %d script: %w", i, err)
		}

		scripts[string(script)] = struct{}{}
	}

	return scripts, nil
}

// esploraSubscription has a bounded block stream like btcwallet's native
// backends. Esplora's tip poller observes only confirmed transactions, so
// the mempool channel stays idle until retirement, as on Neutrino.
type esploraSubscription struct {
	service *EsploraChainService
	watches esploraWatches
	blocks  chan chain.Event
	mempool chan *wtxmgr.TxRecord
	done    chan struct{}

	canceled <-chan struct{}
	stop     func() bool
	err      error
}

// SubscribeChainEvents enrolls an independent reader at the same publication
// boundary as watch registration and block delivery.
func (s *EsploraChainService) SubscribeChainEvents(
	ctx context.Context) chain.EventSubscription {

	sub := &esploraSubscription{
		service:  s,
		watches:  newEsploraWatches(),
		blocks:   make(chan chain.Event, 100),
		mempool:  make(chan *wtxmgr.TxRecord),
		done:     make(chan struct{}),
		canceled: ctx.Done(),
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if ctx.Err() != nil || s.subs == nil || s.runCtx.Err() != nil {
		sub.closeLocked(ctx.Err())

		return sub
	}

	s.subs[sub] = struct{}{}
	sub.stop = context.AfterFunc(ctx, func() {
		s.mu.Lock()
		defer s.mu.Unlock()

		sub.closeLocked(ctx.Err())
	})

	return sub
}

// BlockEvents returns the ordered, confirmed block stream.
func (sub *esploraSubscription) BlockEvents() <-chan chain.Event {
	return sub.blocks
}

// MempoolTxns returns the lifecycle channel for unconfirmed notifications.
func (sub *esploraSubscription) MempoolTxns() <-chan *wtxmgr.TxRecord {
	return sub.mempool
}

// Done closes after both delivery channels have closed.
func (sub *esploraSubscription) Done() <-chan struct{} {
	return sub.done
}

// Err reads the terminal result published by closing done.
func (sub *esploraSubscription) Err() error {
	select {
	case <-sub.done:
		return sub.err

	default:
		return nil
	}
}

// Cancel removes the subscription synchronously and is idempotent.
func (sub *esploraSubscription) Cancel() {
	sub.service.mu.Lock()
	defer sub.service.mu.Unlock()

	sub.closeLocked(context.Canceled)
}

// closeLocked retires a reader without discarding buffered blocks.
func (sub *esploraSubscription) closeLocked(err error) {
	select {
	case <-sub.done:
		return

	default:
	}

	delete(sub.service.subs, sub)
	if sub.stop != nil {
		sub.stop()
		sub.stop = nil
	}

	sub.watches = esploraWatches{}
	sub.err = err
	close(sub.blocks)
	close(sub.mempool)
	close(sub.done)
}

// sendLocked retires only the overflowing reader at the first missed block.
func (sub *esploraSubscription) sendLocked(event chain.Event) {
	select {
	case sub.blocks <- event:
	default:
		sub.closeLocked(chain.ErrEventSubscriptionBufferFull)
	}
}

// watchErrLocked also observes cancellation before AfterFunc acquires mu.
func (sub *esploraSubscription) watchErrLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sub.err != nil {
		return sub.err
	}

	select {
	case <-sub.canceled:
		return context.Canceled

	case <-sub.done:
		return context.Canceled

	default:
		return nil
	}
}

// WatchAddrs installs scripts locally. The poller already supplies every
// block, so registering them on the shared legacy filter is unnecessary.
func (sub *esploraSubscription) WatchAddrs(ctx context.Context,
	addrs []btcaddr.Address) error {

	if err := ctx.Err(); err != nil {
		return err
	}

	scripts, err := watchScripts(addrs)
	if err != nil {
		return err
	}

	sub.service.mu.Lock()
	defer sub.service.mu.Unlock()

	if err := sub.watchErrLocked(ctx); err != nil {
		return err
	}

	maps.Copy(sub.watches.scripts, scripts)

	return nil
}

// WatchOutputs includes scriptless inputs of unconfirmed wallet branches.
func (sub *esploraSubscription) WatchOutputs(ctx context.Context,
	outputs []chain.WatchedOutput) error {

	sub.service.mu.Lock()
	defer sub.service.mu.Unlock()

	if err := sub.watchErrLocked(ctx); err != nil {
		return err
	}

	for _, output := range outputs {
		sub.watches.watchedOutpoints[output.OutPoint] = struct{}{}
	}

	return nil
}

// queueLegacy enqueues under mu. Before activation retain only the startup
// buffer, including ClientConnected. After activation a single overflow
// worker preserves FIFO order without blocking managed wallets on a reader.
func (s *EsploraChainService) queueLegacy(items ...any) {
	if len(s.legacyPending) != 0 {
		s.legacyPending = append(s.legacyPending, items...)

		return
	}

	for i, item := range items {
		select {
		case s.notifications <- item:
			continue

		default:
		}

		if s.legacyActive {
			s.legacyPending = append(s.legacyPending, items[i:]...)
			s.wg.Add(1)
			go s.flushLegacy()
		}

		return
	}
}

// flushLegacy leaves the head queued until delivered so producers cannot
// overtake a blocked send.
func (s *EsploraChainService) flushLegacy() {
	defer s.wg.Done()

	s.mu.Lock()
	var done <-chan struct{}
	if s.runCtx != nil {
		done = s.runCtx.Done()
	}

	for len(s.legacyPending) > 0 {
		item := s.legacyPending[0]
		s.mu.Unlock()

		select {
		case s.notifications <- item:
		case <-done:
			return

		case <-s.quit:
			return
		}

		s.mu.Lock()
		s.legacyPending[0] = nil
		s.legacyPending = s.legacyPending[1:]
	}
	s.legacyPending = nil
	s.mu.Unlock()
}
