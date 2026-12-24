package waved

import (
	"context"
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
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
// if the available links cannot cover the debit, so the wallet can preview
// a swap before the user confirms.
func (c *ClientArkChannelController) QuoteLightningInvoice(ctx context.Context,
	paymentRequest string) (LightningPaymentQuote, error) {

	terms, err := newChannelPaymentTerms(
		paymentRequest, 0, c.cfg.Endpoint.NetParams,
	)
	if err != nil {
		return LightningPaymentQuote{}, err
	}
	offers, err := c.paymentOffers(ctx, c.Node())
	if err != nil {
		return LightningPaymentQuote{}, err
	}

	return quoteChannelPayment(
		ctx, c.paymentPeer, paymentRequest, terms, offers,
	)
}

// quoteChannelPayment asks the hub for its fee once the local balance covers
// the invoice, and then checks that the balance covers the fee as well.
func quoteChannelPayment(ctx context.Context, peer lnruntime.ProcessPaymentPeer,
	paymentRequest string, terms channelPaymentTerms,
	offers []arkchannel.PaymentPart) (LightningPaymentQuote, error) {

	var spendable btcutil.Amount
	for _, offer := range offers {
		spendable += offer.Amount
	}

	if spendable < terms.amount {
		return LightningPaymentQuote{}, fmt.Errorf("%w: can send %d "+
			"sat, invoice is %d sat",
			channelruntime.ErrInsufficientLiquidity, spendable,
			terms.amount)
	}
	fee, err := peer.QuoteOutgoingPayment(ctx, paymentRequest, offers...)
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
