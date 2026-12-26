package waved

import (
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/channelruntime"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// quotingPaymentPeer returns a fixed fee and counts the quotes it served.
type quotingPaymentPeer struct {
	recordingProcessPaymentPeer

	fee    btcutil.Amount
	err    error
	calls  int
	offers []arkchannel.PaymentPart
}

// QuoteOutgoingPayment returns the configured fee.
func (p *quotingPaymentPeer) QuoteOutgoingPayment(_ context.Context, _ string,
	offers ...arkchannel.PaymentPart) (btcutil.Amount, error) {

	p.calls++
	p.offers = offers

	return p.fee, p.err
}

// TestQuoteChannelPayment proves that a quote is returned when the offered
// channels together cover the invoice and fee. The hub is asked only when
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
		offers := []arkchannel.PaymentPart{
			{
				Amount: amount("first") + 1,
			},
			{
				Amount: amount("second") + 1,
			},
		}
		spendable := offers[0].Amount + offers[1].Amount
		peer := &quotingPaymentPeer{fee: amount("fee")}

		quote, err := quoteChannelPayment(
			t.Context(), peer, "invoice", terms, offers,
		)
		require.Equal(
			rt, spendable >= terms.amount, peer.calls == 1,
		)
		if peer.calls > 0 {
			require.Equal(rt, offers, peer.offers)
		}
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
	offers := []arkchannel.PaymentPart{{Amount: 10}}
	_, err := quoteChannelPayment(
		t.Context(), peer, "invoice", terms, offers,
	)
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
