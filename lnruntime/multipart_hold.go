package lnruntime

import (
	"context"
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
)

// AddMultipartHoldInvoice registers one private source for all parts. A
// required payment address prevents a legacy HTLC with just the public hash
// from taking the place of the negotiated set.
func (n *NativeNode) AddMultipartHoldInvoice(ctx context.Context,
	hash lntypes.Hash, amount btcutil.Amount, addr [32]byte) error {

	if addr == invoices.BlankPayAddr {
		return &PaymentNotStartedError{
			Err: fmt.Errorf("missing multipart payment address"),
		}
	}

	return n.addHoldInvoice(ctx, hash, amount, addr)
}

// validateHoldTerms prevents replay from switching between single-channel
// and multipart holds or accepting another payment's address.
func validateHoldTerms(invoice *invoices.Invoice, amount btcutil.Amount,
	addr [32]byte) error {

	if err := validateNativeInvoice(*invoice, amount, true); err != nil {
		return err
	}
	if invoice.Terms.PaymentAddr != addr {
		return fmt.Errorf("private invoice payment address changed")
	}
	if addr != invoices.BlankPayAddr {
		features := invoice.Terms.Features
		if features == nil ||
			!features.RequiresFeature(lnwire.PaymentAddrRequired) ||
			!features.RequiresFeature(lnwire.MPPRequired) {
			return fmt.Errorf("private invoice does not require " +
				"multipart payment")
		}
	}

	return nil
}

// WaitMultipartInvoiceAccepted waits for LND to accept the entire hold. An
// open invoice can contain accepted HTLCs while the rest are still in flight.
func (n *NativeNode) WaitMultipartInvoiceAccepted(ctx context.Context,
	records []arkchannel.Record, hash lntypes.Hash, amount btcutil.Amount,
	addr [32]byte, parts []arkchannel.PaymentPart) error {

	return n.waitInvoiceState(ctx, hash, func(invoice *invoices.Invoice) (
		bool, error) {

		if invoice.State == invoices.ContractOpen {
			return false, nil
		}
		_, err := n.multipartInvoiceDeadline(
			invoice, records, hash, amount, addr, parts,
		)

		return err == nil, err
	})
}

// AcceptedMultipartInvoiceDeadline rechecks the native invoice immediately
// before a new public dispatch. A previously observed hold may have expired
// while the bridge was offline.
func (n *NativeNode) AcceptedMultipartInvoiceDeadline(ctx context.Context,
	records []arkchannel.Record, hash lntypes.Hash, amount btcutil.Amount,
	addr [32]byte, parts []arkchannel.PaymentPart) (uint32, error) {

	invoice, err := n.lookupInvoice(ctx, hash)
	if err != nil {
		return 0, err
	}

	return n.multipartInvoiceDeadline(
		&invoice, records, hash, amount, addr, parts,
	)
}

// multipartInvoiceDeadline binds every accepted HTLC to one peer-owned
// channel. LND cancels the whole hold based on the earliest expiry, so leave
// enough time even for the channel with the longest recovery window.
func (n *NativeNode) multipartInvoiceDeadline(invoice *invoices.Invoice,
	records []arkchannel.Record, hash lntypes.Hash, amount btcutil.Amount,
	addr [32]byte, parts []arkchannel.PaymentPart) (uint32, error) {

	if n.cfg.Party != arkchannel.PartyHub ||
		invoice.State != invoices.ContractAccepted {
		return 0, &PaymentNotStartedError{
			Err: fmt.Errorf("multipart hold is not accepted"),
		}
	}
	key, err := n.multipartPayment(records, hash, amount, addr, parts)
	if err != nil {
		return 0, &PaymentNotStartedError{Err: err}
	}
	if err := validateHoldTerms(invoice, amount, addr); err != nil {
		return 0, &PaymentNotStartedError{Err: err}
	}

	var delay uint32
	for i := range records {
		s := &records[i].Snapshot
		if s.Phase != arkchannel.PhaseActive {
			return 0, &PaymentNotStartedError{
				Err: fmt.Errorf("multipart source channel " +
					"inactive"),
			}
		}
		delay = max(delay, s.Terms.VTXO.FunderDelay)
	}

	// LND preserves canceled HTLCs for replay and allows overpayment.
	// Consume each expected channel exactly once, for its quoted amount.
	expiry := maximumBlockHeight
	for circuit, htlc := range invoice.Htlcs {
		if htlc != nil && htlc.State == invoices.HtlcStateCanceled {
			continue
		}
		scid := circuit.ChanID.ToUint64()
		want, ok := key.parts[scid]
		if !ok || htlc == nil ||
			htlc.State != invoices.HtlcStateAccepted ||
			htlc.Amt != want ||
			htlc.MppTotalAmt != invoice.Terms.Value ||
			htlc.Expiry == 0 || htlc.AMP != nil {
			return 0, &PaymentNotStartedError{
				Err: fmt.Errorf("unexpected multipart HTLC"),
			}
		}
		delete(key.parts, scid)
		expiry = min(expiry, htlc.Expiry)
	}
	if len(key.parts) != 0 {
		return 0, &PaymentNotStartedError{
			Err: fmt.Errorf("multipart hold is incomplete"),
		}
	}

	return privateInvoiceDeadline(expiry, delay)
}
