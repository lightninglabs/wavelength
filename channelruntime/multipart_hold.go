package channelruntime

import (
	"context"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightningnetwork/lnd/lntypes"
)

// AddMultipartHoldInvoice installs a single address-bound hold for the
// combined value of this peer's private payment parts.
func (c *HubController) AddMultipartHoldInvoice(ctx context.Context,
	hash lntypes.Hash, amount btcutil.Amount, addr [32]byte) error {

	_, node, err := c.ready()
	if err != nil {
		return err
	}

	return node.AddMultipartHoldInvoice(ctx, hash, amount, addr)
}

// WaitMultipartInvoiceAccepted verifies the entire agreed set before the
// bridge records a locked source.
func (c *HubController) WaitMultipartInvoiceAccepted(ctx context.Context,
	hash lntypes.Hash, amount btcutil.Amount, addr [32]byte,
	parts []arkchannel.PaymentPart) error {

	node, records, err := c.multipartChannels(ctx, parts, amount)
	if err != nil {
		return err
	}

	return node.WaitMultipartInvoiceAccepted(
		ctx, records, hash, amount, addr, parts,
	)
}

// AcceptedMultipartInvoiceDeadline reloads the peer's channels and the held
// HTLCs so a new public attempt uses the current collateral lifetime.
func (c *HubController) AcceptedMultipartInvoiceDeadline(ctx context.Context,
	hash lntypes.Hash, amount btcutil.Amount, addr [32]byte,
	parts []arkchannel.PaymentPart) (uint32, error) {

	node, records, err := c.multipartChannels(ctx, parts, amount)
	if err != nil {
		return 0, err
	}

	return node.AcceptedMultipartInvoiceDeadline(
		ctx, records, hash, amount, addr, parts,
	)
}

// multipartChannels resolves the immutable plan through this peer's service.
// Failures reading durable channel state remain retryable.
func (c *HubController) multipartChannels(ctx context.Context,
	parts []arkchannel.PaymentPart, amount btcutil.Amount) (
	*lnruntime.NativeNode, []arkchannel.Record, error) {

	service, node, err := c.ready()
	if err != nil {
		return nil, nil, err
	}
	if err := arkchannel.ValidatePaymentParts(parts, amount); err != nil {
		return nil, nil, &lnruntime.PaymentNotStartedError{Err: err}
	}
	records := make([]arkchannel.Record, len(parts))
	for i, part := range parts {
		records[i], err = service.GetChannel(ctx, part.ChannelID)
		if err != nil {
			return nil, nil, err
		}
	}

	return node, records, nil
}
