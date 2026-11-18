package lnruntime

import (
	"sync"

	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/lightningnetwork/lnd/invoices"
)

// finalInvoiceEvents forwards only irrevocable outcomes, as in lnd's
// server. The registry pairs this live feed with the channel DB lookup to
// reconcile outcomes missed while the wallet was suspended.
func finalInvoiceEvents(
	notifier *htlcswitch.HtlcNotifier,
) func() (<-chan invoices.FinalHtlcOutcome, func(), error) {

	return func() (<-chan invoices.FinalHtlcOutcome, func(), error) {
		client, err := notifier.SubscribeHtlcEvents()
		if err != nil {
			return nil, nil, err
		}

		out := make(chan invoices.FinalHtlcOutcome)
		var wg sync.WaitGroup
		wg.Go(func() {
			defer close(out)

			for {
				var update any
				select {
				case <-client.Quit():
					return

				case u, ok := <-client.Updates():
					if !ok {
						return
					}
					update = u
				}

				event, ok := update.(*htlcswitch.FinalHtlcEvent)
				if !ok {
					continue
				}

				select {
				case out <- invoices.FinalHtlcOutcome{
					Key:      event.CircuitKey,
					Settled:  event.Settled,
					Offchain: event.Offchain,
				}:
				case <-client.Quit():
					return
				}
			}
		})

		return out, sync.OnceFunc(func() {
			client.Cancel()
			wg.Wait()
		}), nil
	}
}
