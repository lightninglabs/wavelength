package waved

import (
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/channelruntime"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// quotingPaymentPeer returns a fixed fee and counts the quotes it served.
type quotingPaymentPeer struct {
	recordingProcessPaymentPeer

	fee   btcutil.Amount
	err   error
	calls int
}

// QuoteOutgoingPayment returns the configured fee.
func (p *quotingPaymentPeer) QuoteOutgoingPayment(context.Context, string) (
	btcutil.Amount, error) {

	p.calls++

	return p.fee, p.err
}

// TestQuoteChannelPayment proves that a quote is returned exactly when one
// channel covers the invoice and its fee, and that the hub is asked only when
// the invoice alone fits.
func TestQuoteChannelPayment(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		amount := func(label string) btcutil.Amount {
			return btcutil.Amount(
				rapid.Int64Range(0, 40).Draw(rt, label),
			)
		}
		terms := channelPaymentTerms{
			hash: lntypes.Hash{
				1,
			},
			amount: amount("invoice") + 1,
		}
		spendable := amount("spendable") * 2
		peer := &quotingPaymentPeer{fee: amount("fee")}

		quote, err := quoteChannelPayment(
			t.Context(), peer, "invoice", terms, spendable,
		)
		require.Equal(
			rt, spendable >= terms.amount, peer.calls == 1,
		)
		if spendable < terms.amount+peer.fee {
			require.ErrorIs(
				rt, err,
				channelruntime.ErrInsufficientLiquidity,
			)

			return
		}
		require.NoError(rt, err)
		require.Equal(rt, LightningPaymentQuote{
			PaymentHash: terms.hash,
			Amount:      terms.amount,
			Fee:         peer.fee,
		}, quote)
	})
}

// TestQuoteLightningInvoiceFailures covers the cases in which a wallet must
// fall back to a swap.
func TestQuoteLightningInvoiceFailures(t *testing.T) {
	t.Parallel()

	peer := &quotingPaymentPeer{err: errors.New("route not exposed")}
	terms := channelPaymentTerms{amount: 1}
	_, err := quoteChannelPayment(t.Context(), peer, "invoice", terms, 10)
	require.ErrorContains(t, err, "route not exposed")

	// An endpoint that has not started is not started for a quote.
	controller := newPaymentTestController(t, peer)
	require.NoError(t, controller.SetNode(nil))
	_, err = controller.QuoteLightningInvoice(
		t.Context(),
		channelTestInvoice(
			t, lntypes.Hash{1}, 1_000,
		),
	)
	require.ErrorIs(t, err, channelruntime.ErrInsufficientLiquidity)

	_, err = controller.QuoteLightningInvoice(t.Context(), "lnbcrt1bad")
	require.ErrorContains(t, err, "decode invoice")
	require.Equal(t, 1, peer.calls)
}
