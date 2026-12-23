package channelruntime

import (
	"context"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
)

// RunResumeOwner keeps every durable channel action driven for as long as the
// endpoint lives. A row's pending action is otherwise replayed only at startup
// and from inside the call that created it, so a call that ends early (a
// deadline, a cancel, or a lost reply) leaves a row nothing observes again.
// Both endpoints run it, so a client row whose funding OOR finalizes after its
// caller gave up, and a hub row that only waits on the client, are re-armed
// without a retry or a restart.
func (e *Endpoint) RunResumeOwner(ctx context.Context,
	service *arkchannel.Service, node ForceCloseResumer) {

	for ctx.Err() == nil {
		e.rearmPendingResumes(ctx, service, node)

		select {
		case <-ctx.Done():
			return

		case <-e.cfg.Clock.TickAfter(DefaultScanInterval):
		}
	}
}

// rearmPendingResumes starts a replay worker for each non-terminal row that
// still has a pending action. StartResume coalesces with a worker that is
// already running, and each replayed action is idempotent and serialized by
// the action's own per-channel guard, the same as when a restart or a user
// retry replays it beside a live call.
func (e *Endpoint) rearmPendingResumes(ctx context.Context,
	service *arkchannel.Service, node ForceCloseResumer) {

	records, err := e.coordinator.ListNonTerminal(ctx)
	if err != nil {
		if e.cfg.Log != nil && ctx.Err() == nil {
			e.cfg.Log.DebugS(ctx, "Ark channel resume scan failed",
				btclog.Fmt("error", "%v", err),
			)
		}

		return
	}

	ids := make([]arkchannel.ID, 0, len(records))
	for _, record := range records {
		action, err := arkchannel.PendingAction(record.Snapshot)
		if err != nil || action == nil {
			continue
		}
		ids = append(ids, record.Snapshot.Terms.ID)
	}

	//nolint:contextcheck // replay workers are owned by the endpoint
	e.StartResume(service, node, ids)
}
