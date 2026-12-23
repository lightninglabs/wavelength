package lnruntime

import (
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightningnetwork/lnd/lntypes"
	paymentsdb "github.com/lightningnetwork/lnd/payments/db"
)

// WaitPayment waits until lnd records the outcome of a payment that this node
// started earlier, possibly before a restart. It never starts one. It returns
// the preimage and the amount that left the channel.
//
// The caller must not be dispatching the same hash at the same time. Under that
// rule a payment without an HTLC can no longer get one, and is reported as
// PaymentNotStartedError. A payment whose HTLCs all failed is a
// TerminalPaymentError. After either error no money is in flight.
//
// The control tower indexes by hash alone, so this is for a client node, whose
// only peer is its hub.
func (n *NativeNode) WaitPayment(ctx context.Context, hash lntypes.Hash) (
	lntypes.Preimage, btcutil.Amount, error) {

	subscriber, err := n.runtime.Payments().ControlTower().SubscribePayment(
		hash,
	)
	if errors.Is(err, paymentsdb.ErrPaymentNotInitiated) {
		return lntypes.Preimage{}, 0, &PaymentNotStartedError{Err: err}
	}
	if err != nil {
		return lntypes.Preimage{}, 0, err
	}
	defer subscriber.Close()

	for {
		select {
		case <-ctx.Done():
			return lntypes.Preimage{}, 0, ctx.Err()

		case update, ok := <-subscriber.Updates():
			if !ok {
				return lntypes.Preimage{}, 0, fmt.Errorf(
					"payment subscription closed")
			}
			payment, ok := update.(paymentsdb.DBMPPayment)
			if !ok {
				continue
			}
			if len(payment.GetHTLCs()) == 0 {
				return lntypes.Preimage{}, 0,
					&PaymentNotStartedError{}
			}
			if !payment.Terminated() {
				continue
			}
			preimage, _, err := terminalPaymentPreimage(payment)
			if err != nil {
				return lntypes.Preimage{}, 0, err
			}
			attempt, _ := payment.TerminalInfo()

			return preimage, attempt.Route.TotalAmount.ToSatoshis(),
				nil
		}
	}
}
