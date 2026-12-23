package waved

import (
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightninglabs/wavelength/sdk/bolt11"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/zpay32"
)

// channelPaymentTerms are the facts of an outgoing channel payment that the
// payer reads from the signed invoice. The hub chooses the channel and quotes
// a fee, but it cannot change what is being paid.
type channelPaymentTerms struct {
	// hash is the invoice payment hash. Settling the private HTLC under
	// any other hash would not prove that the invoice was paid.
	hash lntypes.Hash

	// amount is the invoice amount, rounded up to the whole satoshi that
	// private channel HTLCs carry.
	amount btcutil.Amount

	// maxFee is the most the payer adds on top of amount.
	maxFee btcutil.Amount
}

// newChannelPaymentTerms decodes the invoice before the hub sees it. An
// amountless invoice is rejected because the hub protocol cannot carry an
// amount chosen by the payer.
func newChannelPaymentTerms(paymentRequest string, maxFee btcutil.Amount,
	params *chaincfg.Params) (channelPaymentTerms, error) {

	if maxFee < 0 {
		return channelPaymentTerms{}, fmt.Errorf("maximum fee cannot " +
			"be negative")
	}
	invoice, err := zpay32.Decode(paymentRequest, params)
	if err != nil {
		return channelPaymentTerms{}, fmt.Errorf("decode invoice: %w",
			err)
	}
	if invoice.PaymentHash == nil {
		return channelPaymentTerms{}, fmt.Errorf("invoice has no " +
			"payment hash")
	}
	amountMSat, err := bolt11.AmountMSat(invoice, 0)
	if err != nil {
		return channelPaymentTerms{}, err
	}

	amount := lnwire.MilliSatoshi(amountMSat).ToSatoshis()
	if amountMSat%1000 != 0 {
		amount++
	}

	return channelPaymentTerms{
		hash:   *invoice.PaymentHash,
		amount: amount,
		maxFee: maxFee,
	}, nil
}

// validate checks that the hub prepared this payment and not another one. It
// runs before the private HTLC is offered, so a mismatch moves no money.
func (t channelPaymentTerms) validate(
	prep lnruntime.OutgoingPaymentPreparation) error {

	if prep.PaymentHash != t.hash {
		return fmt.Errorf("prepared payment hash %v does not match "+
			"invoice hash %v", prep.PaymentHash, t.hash)
	}
	if prep.Fee < 0 {
		return fmt.Errorf("channel payment fee of %d sat is negative",
			prep.Fee)
	}
	if prep.Fee > t.maxFee {
		return fmt.Errorf("channel payment fee of %d sat exceeds max "+
			"fee of %d sat", prep.Fee, t.maxFee)
	}
	if prep.PrivateAmount != t.amount+prep.Fee {
		return fmt.Errorf("prepared amount of %d sat does not match "+
			"invoice amount of %d sat plus fee of %d sat",
			prep.PrivateAmount, t.amount, prep.Fee)
	}

	return nil
}
