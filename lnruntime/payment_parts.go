package lnruntime

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	"github.com/lightningnetwork/lnd/lnwire"
)

// PaymentOffers advertises whole satoshis available for one additional
// HTLC per live link. Commitment balances alone include unspendable funds.
func (n *NativeNode) PaymentOffers(
	records []arkchannel.Record) []arkchannel.PaymentPart {

	var offers []arkchannel.PaymentPart
	for i := range records {
		s := &records[i].Snapshot
		if s.Phase != arkchannel.PhaseActive || s.Backing == nil {
			continue
		}
		link, err := n.runtime.GetLink(
			lnwire.NewShortChanIDFromInt(s.Terms.ReservedSCID),
		)
		if err != nil || !link.EligibleToForward() ||
			link.ChanID() != lnwire.NewChanIDFromOutPoint(
				s.Backing.ChannelPoint,
			) {

			continue
		}

		amount := link.Bandwidth().ToSatoshis()
		if amount <= 0 || link.MayAddOutgoingHtlc(
			lnwire.NewMSatFromSatoshis(amount),
		) != nil {

			continue
		}
		offers = append(offers, arkchannel.PaymentPart{
			ChannelID:    s.Terms.ID,
			ReservedSCID: s.Terms.ReservedSCID,
			Amount:       amount,
		})
	}

	// Bound the mailbox request without losing the largest usable links.
	slices.SortFunc(offers, func(a, b arkchannel.PaymentPart) int {
		if a.Amount != b.Amount {
			return cmp.Compare(b.Amount, a.Amount)
		}

		return bytes.Compare(a.ChannelID[:], b.ChannelID[:])
	})

	return offers[:min(len(offers), arkchannel.MaxPaymentParts)]
}

// PaymentPartsToRPC keeps the private payment address out of local receipts.
func PaymentPartsToRPC(
	parts []arkchannel.PaymentPart) []*arkchannelrpc.PaymentPart {

	var result []*arkchannelrpc.PaymentPart
	for _, p := range parts {
		result = append(result, &arkchannelrpc.PaymentPart{
			ChannelId:    p.ChannelID[:],
			ReservedScid: p.ReservedSCID,
			AmountSat:    int64(p.Amount),
		})
	}

	return result
}

// paymentOffersFromRPC preserves the distinction between an older sender
// and a wallet that explicitly reports no usable channels.
func paymentOffersFromRPC(liquidity *arkchannelrpc.PaymentLiquidity) (
	[]arkchannel.PaymentPart, error) {

	if liquidity == nil {
		return nil, nil
	}

	return PaymentPartsFromRPC(liquidity.GetAvailable())
}

// PaymentPartsFromRPC bounds allocation before decoding peer-supplied IDs.
func PaymentPartsFromRPC(raw []*arkchannelrpc.PaymentPart) (
	[]arkchannel.PaymentPart, error) {

	if len(raw) > arkchannel.MaxPaymentParts {
		return nil, fmt.Errorf("too many payment channels")
	}
	parts := make([]arkchannel.PaymentPart, 0, len(raw))
	for _, p := range raw {
		id, err := rpcChannelID(p.GetChannelId())
		if err != nil {
			return nil, err
		}
		parts = append(parts, arkchannel.PaymentPart{
			ChannelID:    id,
			ReservedSCID: p.GetReservedScid(),
			Amount:       btcutil.Amount(p.GetAmountSat()),
		})
	}

	return parts, arkchannel.ValidatePaymentOffers(parts)
}

// decodePaymentSplit keeps legacy and multipart instructions disjoint.
func (p *OutgoingPaymentPreparation) decodePaymentSplit(
	resp *arkchannelrpc.PreparePaymentResponse) error {

	if len(resp.GetParts()) == 0 && len(resp.GetPaymentAddr()) == 0 {
		return nil
	}
	parts, err := PaymentPartsFromRPC(resp.GetParts())
	if err != nil {
		return err
	}
	if err := arkchannel.ValidatePaymentParts(
		parts, p.PrivateAmount,
	); err != nil {
		return err
	}
	if err := copyFixed(
		"payment address", p.PaymentAddr[:], resp.GetPaymentAddr(),
	); err != nil {
		return err
	}
	if p.PaymentAddr == ([32]byte{}) || p.ChannelID != parts[0].ChannelID ||
		p.ReservedSCID != parts[0].ReservedSCID {
		return fmt.Errorf("invalid multipart payment preparation")
	}
	p.Parts = parts

	return nil
}
