package waved

import (
	"context"
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/channelruntime"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightningnetwork/lnd/lntypes"
)

// LightningPaymentQuote is the price of paying one invoice over a channel.
type LightningPaymentQuote struct {
	// PaymentHash identifies the invoice.
	PaymentHash lntypes.Hash

	// Amount is the invoice amount in whole satoshis, rounded up.
	Amount btcutil.Amount

	// Fee is what the hub would add to Amount now.
	Fee btcutil.Amount
}

// QuoteLightningInvoice prices an invoice without reserving anything. It fails
// if no channel can carry the payment now, so that a caller can fall back to a
// swap before the user confirms.
func (c *ClientArkChannelController) QuoteLightningInvoice(ctx context.Context,
	paymentRequest string) (LightningPaymentQuote, error) {

	terms, err := newChannelPaymentTerms(
		paymentRequest, 0, c.cfg.Endpoint.NetParams,
	)
	if err != nil {
		return LightningPaymentQuote{}, err
	}
	spendable, err := c.largestSpendable(ctx)
	if err != nil {
		return LightningPaymentQuote{}, err
	}

	return quoteChannelPayment(
		ctx, c.paymentPeer, paymentRequest, terms, spendable,
	)
}

// largestSpendable returns the most that any one channel can send now. Channel
// payments have a single part, so balances do not add up. Like ClientFunds, it
// does not start the endpoint.
func (c *ClientArkChannelController) largestSpendable(ctx context.Context) (
	btcutil.Amount, error) {

	if c.Node() == nil {
		return 0, nil
	}
	records, err := c.ListChannels(ctx)
	if err != nil {
		return 0, err
	}
	var largest btcutil.Amount
	for _, record := range records {
		funds, err := c.ClientFunds(record)
		if err != nil {
			// A channel without a backing yet cannot send.
			continue
		}
		largest = max(largest, funds.Spendable)
	}

	return largest, nil
}

// quoteChannelPayment asks the hub for its fee once the local balance covers
// the invoice, and then checks that the balance covers the fee as well.
func quoteChannelPayment(ctx context.Context, peer lnruntime.ProcessPaymentPeer,
	paymentRequest string, terms channelPaymentTerms,
	spendable btcutil.Amount) (LightningPaymentQuote, error) {

	if spendable < terms.amount {
		return LightningPaymentQuote{}, fmt.Errorf("%w: can send %d "+
			"sat, invoice is %d sat",
			channelruntime.ErrInsufficientLiquidity, spendable,
			terms.amount)
	}
	fee, err := peer.QuoteOutgoingPayment(ctx, paymentRequest)
	if err != nil {
		return LightningPaymentQuote{}, fmt.Errorf("quote channel "+
			"payment: %w", err)
	}
	if fee > spendable-terms.amount {
		return LightningPaymentQuote{}, fmt.Errorf("%w: can send %d "+
			"sat, invoice is %d sat plus fee of %d sat",
			channelruntime.ErrInsufficientLiquidity, spendable,
			terms.amount, fee)
	}

	return LightningPaymentQuote{
		PaymentHash: terms.hash,
		Amount:      terms.amount,
		Fee:         fee,
	}, nil
}
