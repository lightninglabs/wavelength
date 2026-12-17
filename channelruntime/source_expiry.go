package channelruntime

import (
	"context"
	"fmt"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightningnetwork/lnd/clock"
)

// RunSourceExpiryGuard reconciles the current tip after registration and every
// wakeup. A closed or overflowing block stream is re-registered, so missed
// heights and restarts cannot move an authenticated recovery deadline.
func (e *Endpoint) RunSourceExpiryGuard(ctx context.Context,
	service *arkchannel.Service, node ForceCloseResumer) {

	protect := func(height int32) {
		err := e.protectExpiringSources(ctx, service, node, height)
		_ = TolerateFailures(
			ctx, err, e.cfg.Log,
			"Ark channel source expiry protection failed",
		)
	}
	if tip := e.cfg.SourceExpiryTip; tip != nil {
		for ctx.Err() == nil {
			height, next := tip()
			if height >= 0 {
				protect(height)
			}
			select {
			case <-ctx.Done():
				return

			case <-next:
			}
		}

		return
	}
	watchSourceExpiryTip(
		ctx, e.cfg.ChainBackend, e.cfg.Clock, e.cfg.Log, protect,
	)
}

// watchSourceExpiryTip reads the authoritative height on registration and
// wakeup. A dropped notification is not proof that the deadline is distant.
func watchSourceExpiryTip(ctx context.Context, backend chainsource.ChainBackend,
	clk clock.Clock, log btclog.Logger, notify func(int32)) {

	refresh := func() {
		height, _, err := backend.BestBlock(ctx)
		if err == nil {
			notify(height)
		}
	}
	warned := false
	for ctx.Err() == nil {
		registration, err := backend.RegisterBlocks(ctx)
		if err != nil && !warned && log != nil {
			log.WarnS(ctx, "Ark channel expiry watch unavailable",
				err,
			)
			warned = true
		}
		if err != nil {
			// A broken notification stream need not imply a broken
			// tip query. Reconcile even while re-registering.
			refresh()
		} else {
			warned = false
			for ctx.Err() == nil {
				refresh()
				select {
				case <-ctx.Done():
					registration.Cancel()

					return

				case _, ok := <-registration.Epochs:
					if !ok {
						registration.Cancel()
						goto retry
					}

				case <-clk.TickAfter(DefaultScanInterval):
					// Retry store/backend failures even if
					// no new block follows the threshold
					// crossing.
				}
			}
			registration.Cancel()
		}

	retry:
		select {
		case <-ctx.Done():
			return

		case <-clk.TickAfter(DefaultRetryInterval):
		}
	}
}

// protectExpiringSources persists each handoff before starting its existing
// replay worker. Waiting for CSV or CPFP never blocks another channel's guard.
func (e *Endpoint) protectExpiringSources(ctx context.Context,
	service *arkchannel.Service, node ForceCloseResumer,
	height int32) error {

	records, err := service.ListChannels(ctx)
	if err != nil {
		return err
	}
	failures := make([]arkchannel.ResumeFailure, 0)
	for _, record := range records {
		snapshot := record.Snapshot
		//nolint:contextcheck // controller-owned observation
		e.watchExpiringPayout(service, snapshot)
		if !needsSourceExpiryProtection(snapshot) {
			continue
		}
		expiring, err := e.cfg.Recovery.SourceExpiring(
			ctx, snapshot.Terms, *snapshot.Source, height,
		)
		if err == nil && expiring {
			var protected arkchannel.Record
			protected, _, err = e.coordinator.Apply(
				ctx, snapshot.Terms.ID,
				&arkchannel.SourceExpiring{},
			)
			if err == nil {
				//nolint:contextcheck // owned
				e.watchExpiringPayout(
					service, protected.Snapshot,
				)
				//nolint:contextcheck // owned
				e.StartResume(
					service, node,
					[]arkchannel.ID{snapshot.Terms.ID},
				)
			}
		}
		if err != nil {
			failures = append(failures, arkchannel.ResumeFailure{
				ChannelID: snapshot.Terms.ID,
				Err: fmt.Errorf("protect source expiry: "+
					"%w", err),
			})
		}
	}
	if len(failures) != 0 {
		return &arkchannel.ResumeFailures{Failures: failures}
	}

	return nil
}

// needsSourceExpiryProtection excludes completed, already-published, and
// already-handed-off channels. Their existing recovery worker owns retries.
func needsSourceExpiryProtection(snapshot arkchannel.Snapshot) bool {
	if snapshot.Source == nil || !snapshot.OORFinalized ||
		(!snapshot.ClientRecoveryReady && !snapshot.HubRecoveryReady) {
		return false
	}
	switch snapshot.Phase {
	case arkchannel.PhaseBackingReady, arkchannel.PhaseActivating,
		arkchannel.PhaseActive, arkchannel.PhaseCoopClosing,
		arkchannel.PhaseCoopCloseSigned:
		return true

	default:
		return false
	}
}

// watchExpiringPayout retains both resolution candidates after expiry wins
// the phase race. Its in-memory deduplication is rebuilt from durable state on
// restart; it never authorizes a payout or consumes a pending control request.
func (e *Endpoint) watchExpiringPayout(service *arkchannel.Service,
	snapshot arkchannel.Snapshot) {

	if snapshot.CooperativeClose == nil ||
		(snapshot.Phase != arkchannel.PhaseMaterializing &&
			snapshot.Phase != arkchannel.PhaseOnChain) {
		return
	}
	if _, exists := e.expiryPayoutWatches.LoadOrStore(
		snapshot.Terms.ID, struct{}{},
	); exists {
		return
	}
	e.StartLifecycleWorker(func(ctx context.Context) {
		defer e.expiryPayoutWatches.Delete(snapshot.Terms.ID)
		e.observeExpiringPayout(ctx, service, snapshot)
	})
}

// observeExpiringPayout accepts only local confirmation of the exact agreed
// transaction. A peer's OOR-finalized receipt cannot prove a competing backing
// lost and therefore cannot retire native watchers after expiry protection.
func (e *Endpoint) observeExpiringPayout(ctx context.Context,
	service *arkchannel.Service, snapshot arkchannel.Snapshot) {

	settlement := snapshot.CooperativeClose
	template, err := arkchannel.NewCooperativeCloseTemplate(
		snapshot.Terms, *snapshot.Source,
		*snapshot.CooperativeCloseRequest,
		settlement.Proposal.ClientBalance,
		settlement.Proposal.HubBalance,
		settlement.Proposal.CommitmentHeight,
	)
	if err != nil {
		return
	}
	script := template.ArkTransaction().TxOut[0].PkScript
	// A custom recovery controller may not expose the archive. Keep
	// the watch complete (and valid for lnd) when no floor is known.
	hint := uint32(1)
	if archive, ok := e.cfg.Recovery.(*RecoveryArchive); ok {
		hint, err = archive.sourceHeightHint(
			ctx, snapshot.Source.OutPoint,
		)
		if err != nil {

			// The guard retries this watch on its next scan.
			return
		}
	}
	for ctx.Err() == nil {
		registration, err := e.cfg.ChainBackend.RegisterConf(
			ctx, &settlement.TxID, script, 1, hint, false,
		)
		if err == nil {
			select {
			case confirmation, ok := <-registration.Confirmed:
				event := &arkchannel.CooperativeCloseObserved{
					TxID: settlement.TxID,
				}
				valid := ok && confirmation != nil &&
					confirmation.Tx != nil &&
					confirmation.BlockHeight > 0
				if valid {
					valid = confirmation.Tx.TxHash() ==
						settlement.TxID
				}
				if valid {
					_, err = service.ApplyLocalEvent(
						ctx, snapshot.Terms.ID, event,
					)
					registration.Cancel()
					if err == nil {
						return
					}
				} else {
					registration.Cancel()
				}

			case <-ctx.Done():
				registration.Cancel()

				return

			case <-e.cfg.Clock.TickAfter(DefaultScanInterval):
				registration.Cancel()
				record, err := service.GetChannel(
					ctx, snapshot.Terms.ID,
				)
				phase := record.Snapshot.Phase
				settled := record.Snapshot.CooperativeClose ==
					nil
				resolved := settled ||
					phase == arkchannel.PhaseClosed
				if err == nil && resolved {
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			return

		case <-e.cfg.Clock.TickAfter(DefaultRetryInterval):
		}
	}
}
