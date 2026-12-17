package channelruntime

import (
	"context"
	"fmt"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
)

// ResumeIDs validates the complete inventory synchronously. Replay reloads
// records in owned workers because a recovery watch can make even an initially
// active channel require future-block materialization.
func ResumeIDs(ctx context.Context,
	service *arkchannel.Service) ([]arkchannel.ID, error) {

	records, err := service.ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]arkchannel.ID, 0, len(records))
	for _, record := range records {
		_, err := arkchannel.PendingAction(record.Snapshot)
		if err != nil {
			return nil, fmt.Errorf("validate channel recovery "+
				"%x: %w", record.Snapshot.Terms.ID[:4], err)
		}
		ids = append(ids, record.Snapshot.Terms.ID)
	}

	return ids, nil
}

// StartResume isolates durable replay in the endpoint lifecycle. One channel
// waiting for blocks cannot hold up startup or another channel; Stop cancels
// and joins these workers before lnd closes.
func (e *Endpoint) StartResume(service *arkchannel.Service,
	node ForceCloseResumer, ids []arkchannel.ID) {

	for _, id := range ids {
		// Coalesce repeated blockbeats. Remember a wakeup during an
		// existing replay so a new durable action cannot be missed
		// between the worker's last read and its exit.
		e.mu.Lock()
		if e.resuming == nil {
			e.resuming = make(map[arkchannel.ID]bool)
		}
		_, running := e.resuming[id]
		e.resuming[id] = running
		e.mu.Unlock()
		if running {
			continue
		}
		started := e.StartLifecycleWorker(func(ctx context.Context) {
			for {
				e.resumeChannel(ctx, service, node, id)

				e.mu.Lock()
				if !e.resuming[id] || ctx.Err() != nil {
					delete(e.resuming, id)
					e.mu.Unlock()

					return
				}
				e.resuming[id] = false
				e.mu.Unlock()
			}
		})
		if !started {
			e.mu.Lock()
			delete(e.resuming, id)
			e.mu.Unlock()
		}
	}
}

func (e *Endpoint) resumeChannel(ctx context.Context,
	service *arkchannel.Service, node ForceCloseResumer, id arkchannel.ID) {

	for ctx.Err() == nil {
		record, err := e.resumeChannelAction(ctx, service, id)
		if err == nil &&
			record.Snapshot.Phase == arkchannel.PhaseOnChain {

			err = ResumeOnchainRecords(
				node, []arkchannel.Record{record},
			)
		}
		if err == nil || ctx.Err() != nil {
			return
		}
		if e.cfg.Log != nil {
			e.cfg.Log.DebugS(
				ctx,
				"Ark channel recovery deferred; retrying",
				btclog.Hex("channel_id", id[:]),
				btclog.Fmt("error", "%v", err),
			)
		}

		select {
		case <-ctx.Done():
			return

		case <-e.cfg.Clock.TickAfter(DefaultRetryInterval):
		}
	}
}

func (e *Endpoint) resumeChannelAction(ctx context.Context,
	service *arkchannel.Service, id arkchannel.ID) (arkchannel.Record,
	error) {

	if e.BeforeResume != nil {
		if err := e.BeforeResume(ctx, service, id); err != nil {
			return arkchannel.Record{}, err
		}
	}

	return service.ResumeChannelAction(ctx, id)
}
