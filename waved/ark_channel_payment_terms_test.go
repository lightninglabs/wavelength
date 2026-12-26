package waved

import (
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/channelruntime"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/zpay32"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// channelTestInvoice signs a regtest invoice. A zero amount leaves the invoice
// amountless.
func channelTestInvoice(t testing.TB, hash lntypes.Hash,
	amount lnwire.MilliSatoshi) string {

	t.Helper()

	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	opts := []func(*zpay32.Invoice){zpay32.Description("channel payment")}
	if amount != 0 {
		opts = append(opts, zpay32.Amount(amount))
	}
	invoice, err := zpay32.NewInvoice(
		&chaincfg.RegressionNetParams, hash, time.Now(), opts...,
	)
	require.NoError(t, err)

	encoded, err := invoice.Encode(zpay32.MessageSigner{
		SignCompact: func(msg []byte) ([]byte, error) {
			return ecdsa.SignCompact(key, msg, true), nil
		},
	})
	require.NoError(t, err)

	return encoded
}

// TestNewChannelPaymentTerms covers which invoices a channel can pay and how
// their amounts map onto whole-satoshi private HTLCs.
func TestNewChannelPaymentTerms(t *testing.T) {
	t.Parallel()

	hash := lntypes.Hash{1, 2, 3}
	tests := []struct {
		name    string
		invoice string
		maxFee  btcutil.Amount
		params  *chaincfg.Params
		amount  btcutil.Amount
		err     string
	}{
		{
			name:    "whole satoshi",
			invoice: channelTestInvoice(t, hash, 21_000),
			maxFee:  5,
			params:  &chaincfg.RegressionNetParams,
			amount:  21,
		},
		{
			name:    "sub-satoshi amount rounds up",
			invoice: channelTestInvoice(t, hash, 21_001),
			params:  &chaincfg.RegressionNetParams,
			amount:  22,
		},
		{
			name:    "amountless",
			invoice: channelTestInvoice(t, hash, 0),
			params:  &chaincfg.RegressionNetParams,
			err:     "invoice amount is required",
		},
		{
			name:    "other network",
			invoice: channelTestInvoice(t, hash, 21_000),
			params:  &chaincfg.MainNetParams,
			err:     "decode invoice",
		},
		{
			name:   "empty",
			params: &chaincfg.RegressionNetParams,
			err:    "decode invoice",
		},
		{
			name:    "negative fee cap",
			invoice: channelTestInvoice(t, hash, 21_000),
			maxFee:  -1,
			params:  &chaincfg.RegressionNetParams,
			err:     "maximum fee cannot be negative",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			terms, err := newChannelPaymentTerms(
				test.invoice, test.maxFee, test.params,
			)
			if test.err != "" {
				require.ErrorContains(t, err, test.err)

				return
			}
			require.NoError(t, err)
			require.Equal(t, hash, terms.hash)
			require.Equal(t, test.amount, terms.amount)
			require.Equal(t, test.maxFee, terms.maxFee)
		})
	}
}

// TestChannelPaymentTermsValidate proves that a preparation is accepted exactly
// when it pays the invoice hash and amount for a fee within the cap.
func TestChannelPaymentTermsValidate(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		amount := func(label string) btcutil.Amount {
			return btcutil.Amount(
				rapid.Int64Range(0, 50).Draw(rt, label),
			)
		}
		terms := channelPaymentTerms{
			hash: lntypes.Hash{
				1,
			},
			amount: amount("invoice amount") + 1,
			maxFee: amount("max fee"),
		}
		prep := lnruntime.OutgoingPaymentPreparation{
			PaymentHash: lntypes.Hash{
				rapid.ByteRange(1, 2).Draw(rt, "hash"),
			},
			Fee: btcutil.Amount(
				rapid.Int64Range(-2, 50).Draw(rt, "fee"),
			),
		}
		prep.PrivateAmount = terms.amount + prep.Fee +
			btcutil.Amount(
				rapid.Int64Range(-1, 1).Draw(rt, "skew"),
			)

		valid := prep.PaymentHash == terms.hash &&
			prep.Fee >= 0 && prep.Fee <= terms.maxFee &&
			prep.PrivateAmount-prep.Fee == terms.amount
		require.Equal(rt, valid, terms.validate(prep) == nil)
	})
}

// preparingPaymentPeer returns one fixed preparation and records its cleanup.
type preparingPaymentPeer struct {
	recordingProcessPaymentPeer

	prep  lnruntime.OutgoingPaymentPreparation
	calls int
}

// PrepareOutgoingPayment returns the configured hub reply.
func (p *preparingPaymentPeer) PrepareOutgoingPayment(context.Context, string,
	btcutil.Amount, ...arkchannel.PaymentPart) (
	lnruntime.OutgoingPaymentPreparation, error) {

	p.calls++

	return p.prep, nil
}

// TestPayLightningInvoiceRejectsOtherPayment proves that a preparation for
// another hash, amount, or fee is canceled before a channel is even loaded.
func TestPayLightningInvoiceRejectsOtherPayment(t *testing.T) {
	t.Parallel()

	const amount, fee, maxFee = 1_000, 3, 5
	hash := lntypes.Hash{7}
	tests := []struct {
		name   string
		mutate func(*lnruntime.OutgoingPaymentPreparation)
		err    string
	}{
		{
			name: "hash",
			mutate: func(p *lnruntime.OutgoingPaymentPreparation) {
				p.PaymentHash = lntypes.Hash{
					8,
				}
			},
			err: "does not match invoice hash",
		},
		{
			name: "amount",
			mutate: func(p *lnruntime.OutgoingPaymentPreparation) {
				p.PrivateAmount++
			},
			err: "does not match invoice amount",
		},
		{
			name: "fee",
			mutate: func(p *lnruntime.OutgoingPaymentPreparation) {
				p.Fee = maxFee + 1
				p.PrivateAmount = amount + p.Fee
			},
			err: "exceeds max fee",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			peer := &preparingPaymentPeer{
				prep: lnruntime.OutgoingPaymentPreparation{
					PaymentHash:   hash,
					PrivateAmount: amount + fee,
					Fee:           fee,
				},
			}
			test.mutate(&peer.prep)
			controller := newPaymentTestController(t, peer)

			_, err := controller.PayLightningInvoice(
				t.Context(), channelTestInvoice(
					t, hash, amount*1_000,
				),
				maxFee,
			)
			require.ErrorContains(t, err, test.err)
			require.Equal(t, 1, peer.calls)
			require.Equal(t, peer.prep.PaymentHash, peer.cancelHash)
			require.Contains(t, peer.cancelReason, test.err)
		})
	}
}

// TestPayLightningInvoiceDecodesBeforeHub proves that an invoice the client
// cannot read is refused without contacting the hub.
func TestPayLightningInvoiceDecodesBeforeHub(t *testing.T) {
	t.Parallel()

	peer := &preparingPaymentPeer{}
	controller := newPaymentTestController(t, peer)

	_, err := controller.PayLightningInvoice(t.Context(), "lnbcrt1bad", 5)
	require.ErrorContains(t, err, "decode invoice")
	require.Zero(t, peer.calls)
}

// newPaymentTestController provides an empty inventory for the liquidity
// offer. A lookup of a specific channel after a mismatched reply would panic.
func newPaymentTestController(t *testing.T,
	peer lnruntime.ProcessPaymentPeer) *ClientArkChannelController {

	t.Helper()

	coord, err := arkchannel.NewCoordinator(arkChannelResumeInventory{})
	require.NoError(t, err)
	endpoint := channelruntime.NewStubEndpoint(
		arkchannel.PartyClient, channelruntime.EndpointConfig{},
		channelruntime.Keys{}, coord, nil, &lnruntime.NativeNode{},
	)

	return &ClientArkChannelController{
		Endpoint:    endpoint,
		paymentPeer: peer,
		cfg: ClientArkChannelControllerConfig{
			Endpoint: channelruntime.EndpointConfig{
				NetParams: &chaincfg.RegressionNetParams,
			},
		},
	}
}
