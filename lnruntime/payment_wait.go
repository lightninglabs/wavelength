package lnruntime

import (
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	paymentsdb "github.com/lightningnetwork/lnd/payments/db"
	"github.com/lightningnetwork/lnd/routing/route"
)

// WaitPayment waits until lnd records the outcome of a payment that this node
// started earlier, possibly before a restart. It never starts one. It returns
// the preimage and the total amount that left the client's channels.
//
// The caller must not start another payment for this hash concurrently.
// A missing payment or a terminal payment without an HTLC is reported as
// PaymentNotStartedError. A payment whose HTLCs all failed is reported as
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

			// Even after the caller returned, an async router
			// may still be registering the first shard.
			if !payment.Terminated() {
				continue
			}
			if len(payment.GetHTLCs()) == 0 {
				return lntypes.Preimage{}, 0,
					&PaymentNotStartedError{}
			}
			preimage, _, err := terminalPaymentPreimage(payment)
			if err != nil {
				return lntypes.Preimage{}, 0, err
			}
			amount, err := n.settledPaymentAmount(hash, payment)
			if err != nil {
				return lntypes.Preimage{}, 0, err
			}

			return preimage, amount, nil
		}
	}
}

// settledPaymentAmount recovers the fee-inclusive private debit from the
// stored attempts. LND returns a single successful shard from TerminalInfo,
// even for a payment split across several channels.
func (n *NativeNode) settledPaymentAmount(hash lntypes.Hash,
	payment paymentsdb.DBMPPayment) (btcutil.Amount, error) {

	attempt, _ := payment.TerminalInfo()
	if attempt == nil || len(attempt.Route.Hops) != 1 ||
		attempt.Route.Hops[0] == nil {
		return 0, fmt.Errorf("missing private settlement route")
	}
	mpp := attempt.Route.Hops[0].MPP
	attempts := payment.GetHTLCs()
	if mpp == nil && len(attempts) == 1 {
		return attempt.Route.TotalAmount.ToSatoshis(), nil
	}

	// Recover the expected total from the common MPP record. Reuse
	// the fixed-route checks to reject duplicate channels, conflicting
	// payment addresses, and partial or foreign settlements.
	maxAmount := lnwire.NewMSatFromSatoshis(btcutil.MaxSatoshi)
	if len(attempts) < 2 || len(attempts) > arkchannel.MaxPaymentParts ||
		mpp == nil || mpp.PaymentAddr() == ([32]byte{}) ||
		mpp.TotalMsat() > maxAmount ||
		n.cfg.IdentityKey.PubKey == nil || n.cfg.RemoteNodeKey == nil {
		return 0, fmt.Errorf("invalid multipart settlement")
	}
	key := privatePayment{
		local:  route.NewVertex(n.cfg.IdentityKey.PubKey),
		peer:   route.NewVertex(n.cfg.RemoteNodeKey),
		hash:   hash,
		amount: mpp.TotalMsat(),
		addr:   mpp.PaymentAddr(),
		parts:  make(map[uint64]lnwire.MilliSatoshi, len(attempts)),
	}
	remaining := key.amount
	for i := range attempts {
		r := &attempts[i].Route
		if len(r.Hops) != 1 || r.Hops[0] == nil ||
			r.Hops[0].ChannelID == 0 || r.TotalAmount == 0 ||
			r.TotalAmount%1000 != 0 || r.TotalAmount > remaining {
			return 0, fmt.Errorf("invalid multipart settlement " +
				"route")
		}
		key.parts[r.Hops[0].ChannelID] = r.TotalAmount
		remaining -= r.TotalAmount
	}
	if remaining != 0 {
		return 0, fmt.Errorf("incomplete multipart settlement")
	}
	if _, _, err := key.result(payment); err != nil {
		return 0, err
	}

	return key.amount.ToSatoshis(), nil
}
