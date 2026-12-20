package waved

import (
	"context"
	"fmt"
	"time"

	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/arkchannel/oorbridge"
	"github.com/lightninglabs/wavelength/channelruntime"
)

const (
	defaultArkChannelPrePONRTimeout = 10 * time.Minute
	//nolint:ll
	defaultArkChannelPrePONRScanInterval = channelruntime.DefaultScanInterval
	defaultArkChannelClientStartTimeout  = 30 * time.Second
	//nolint:ll
	defaultArkChannelClientRetryInterval = channelruntime.DefaultRetryInterval
	arkChannelPrePONRExpiryReason        = "channel preparation expired " +
		"before OOR commit"
)

// prePONRResultController exposes the result-bearing abort used to distinguish
// a released reservation from an OOR whose commit already won the durable gate.
type prePONRResultController interface {
	ValidatePreparedOOR(context.Context, arkchannel.Terms,
		arkchannel.VTXOBinding) error

	AbortPreparedOORResult(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.VTXOBinding,
		string) (oorbridge.TerminalResult, error)
}

// Start launches process-owned maintenance after the controller and mailbox
// ingress have both been published.
func (c *ClientArkChannelController) Start() {
	c.workersOnce.Do(func() {
		c.StartLifecycleWorker(c.runPrePONRReaper)
		c.StartLifecycleWorker(c.resumeExistingClientEndpoint)
	})
}

// runPrePONRReaper expires abandoned local preparations throughout the
// controller lifecycle.
func (c *ClientArkChannelController) runPrePONRReaper(ctx context.Context) {
	clk := c.Config().Clock
	for {
		err := c.maintainPrePONRChannels(
			ctx, c.Service(), clk.Now(),
		)
		_ = channelruntime.TolerateFailures(
			ctx, err, c.Config().Log,
			"Ark channel pre-PONR maintenance failed",
		)

		select {
		case <-ctx.Done():
			return

		case <-clk.TickAfter(defaultArkChannelPrePONRScanInterval):
		}
	}
}

// resumeExistingClientEndpoint starts and retries native recovery when durable
// channel state already exists before the first new RPC or peer message.
func (c *ClientArkChannelController) resumeExistingClientEndpoint(
	ctx context.Context) {

	for {
		records, err := c.Coordinator().ListNonTerminal(ctx)
		if err == nil && len(records) == 0 {
			return
		}
		if err == nil {
			err = c.ensureClientStarted(ctx)
			if err == nil {
				return
			}
		}
		if c.Config().Log != nil {
			c.Config().Log.WarnS(
				ctx,
				"Ark channel client recovery failed",
				err,
			)
		}

		timer := time.NewTimer(defaultArkChannelClientRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()

			return

		case <-timer.C:
		}
	}
}

// maintainPrePONRChannels reconciles only deterministic OOR keys, then expires
// local-funder work whose commit action has not become durable. It never calls
// the wallet input-selection path.
func (c *ClientArkChannelController) maintainPrePONRChannels(
	ctx context.Context, service *arkchannel.Service, now time.Time) error {

	records, err := c.Coordinator().ListNonTerminal(ctx)
	if err != nil {
		return err
	}
	failures := make([]arkchannel.ResumeFailure, 0)
	for _, record := range records {
		if err := c.maintainPrePONRChannel(
			ctx, service, record, now,
		); err != nil {

			failures = append(failures, arkchannel.ResumeFailure{
				ChannelID: record.Snapshot.Terms.ID,
				Err:       err,
			})
		}
	}
	if len(failures) != 0 {
		return &arkchannel.ResumeFailures{Failures: failures}
	}

	return nil
}

// maintainPrePONRChannel repairs the crash windows around one local OOR
// preparation and records a definitive abort before lnd cleanup is resumed.
func (c *ClientArkChannelController) maintainPrePONRChannel(ctx context.Context,
	service *arkchannel.Service, record arkchannel.Record,
	now time.Time) error {

	if !c.prePONRMaintained(record.Snapshot) {
		return nil
	}

	// Until the source is bound, a started preparation may still belong
	// to a running PromoteVTXO call. Skip the row while that call holds
	// the window, and re-read it once the window is free.
	if record.Snapshot.Source == nil {
		id := record.Snapshot.Terms.ID
		if _, busy := c.preparing.LoadOrStore(id, struct{}{}); busy {
			return nil
		}
		defer c.preparing.Delete(id)

		var err error
		record, err = c.Coordinator().Get(
			ctx, record.Snapshot.Terms.ID,
		)
		if err != nil {
			return err
		}
		if !c.prePONRMaintained(record.Snapshot) {
			return nil
		}
	}
	snapshot := record.Snapshot

	controller := c.prePONROOR
	if controller == nil {
		return fmt.Errorf("local funding OOR controller is required")
	}
	if snapshot.Source == nil {
		if c.cfg.LookupOOR == nil {
			return fmt.Errorf("Ark channel OOR lookup is " +
				"unavailable")
		}
		lookup, err := c.cfg.LookupOOR(
			ctx, snapshot.Terms, arkchannel.DefaultBackingFee,
		)
		if err != nil {
			return err
		}
		switch lookup.Status {
		case oorbridge.PreparationAbsent:
			if !prePONRExpired(record, now) {
				return nil
			}
			expiry := &arkchannel.ExpirePrePONR{
				PreparationAbsent: true,
			}
			expiry.Reason = arkChannelPrePONRExpiryReason
			_, _, err := c.Coordinator().Apply(
				ctx, snapshot.Terms.ID, expiry,
			)

			return err

		case oorbridge.PreparationPending:
			return nil

		case oorbridge.PreparationAccepted:
			return fmt.Errorf("channel OOR advanced without a " +
				"durable source binding")

		case oorbridge.PreparationPrepared:
			if err := controller.ValidatePreparedOOR(
				ctx, snapshot.Terms, lookup.Binding,
			); err != nil {
				return err
			}
			record, _, err = c.Coordinator().Apply(
				ctx, snapshot.Terms.ID, &arkchannel.BindVTXO{
					Binding: lookup.Binding,
				},
			)
			if err != nil {
				return err
			}
			snapshot = record.Snapshot

		default:
			return fmt.Errorf("unknown channel OOR preparation "+
				"status %d", lookup.Status)
		}
	}

	// A client-funded promotion records the recovered source locally before
	// replaying the idempotent peer binding. This prevents a second local
	// OOR selection if the peer is temporarily unavailable.
	if c.remote != nil && snapshot.Phase == arkchannel.PhaseNegotiating {
		if _, err := c.remote.BindPreparedOOR(
			ctx, snapshot.Terms.ID, *snapshot.Source,
		); err != nil {
			return err
		}
	}

	if snapshot.Phase != arkchannel.PhaseCancelling {
		if !prePONRExpired(record, now) {
			return nil
		}
		record, _, err := c.Coordinator().Apply(
			ctx, snapshot.Terms.ID, &arkchannel.ExpirePrePONR{
				Reason: arkChannelPrePONRExpiryReason,
			},
		)
		if err != nil {
			return err
		}
		snapshot = record.Snapshot
		if snapshot.Phase != arkchannel.PhaseCancelling {
			return nil
		}
	}

	result, err := controller.AbortPreparedOORResult(
		ctx, snapshot.Terms.ID, snapshot.Terms, *snapshot.Source,
		snapshot.Failure,
	)
	if err != nil {
		return err
	}
	if result.Finalized {
		return fmt.Errorf("channel OOR commit won while pre-PONR " +
			"cancellation was pending")
	}
	if err := result.Validate(); err != nil {
		return err
	}
	_, _, err = c.Coordinator().Apply(
		ctx, snapshot.Terms.ID, &arkchannel.OORAborted{
			SessionID: snapshot.Source.OORSessionID,
			Reason:    result.Reason,
		},
	)
	if err != nil {
		return err
	}
	if service == nil {
		return nil
	}
	_, err = service.ResumeChannelAction(ctx, snapshot.Terms.ID)

	return err
}

// prePONRMaintained reports whether the reaper owns a row: a local-funder
// preparation that has started but not reached the OOR commit gate.
func (c *ClientArkChannelController) prePONRMaintained(
	snapshot arkchannel.Snapshot) bool {

	if snapshot.Terms.Funder != c.Party() ||
		(!snapshot.OORPreparationStarted && snapshot.Source == nil) {
		return false
	}

	switch snapshot.Phase {
	case arkchannel.PhaseRequested, arkchannel.PhaseNegotiating,
		arkchannel.PhaseCancelling:
		return true

	default:
		return false
	}
}

// prePONRExpired reports whether the durable preparation lease elapsed.
func prePONRExpired(record arkchannel.Record, now time.Time) bool {
	if record.PrePONRStartedAt.IsZero() ||
		now.Before(record.PrePONRStartedAt) {
		return false
	}

	return now.Sub(record.PrePONRStartedAt) >=
		defaultArkChannelPrePONRTimeout
}
