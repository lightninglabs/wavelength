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

// privatePayment binds a stored attempt to a single authenticated endpoint.
// The shared control tower itself indexes payments only by hash.
type privatePayment struct {
	local, peer route.Vertex
	scid        uint64
	amount      lnwire.MilliSatoshi
	hash        lntypes.Hash

	// Multipart payments bind each channel to one exact amount. The
	// payment address and aggregate amount are common to every shard.
	parts map[uint64]lnwire.MilliSatoshi
	addr  [32]byte
}

// privatePayment checks the endpoint before either dispatch or recovery.
func (n *NativeNode) privatePayment(record arkchannel.Record, hash lntypes.Hash,
	amount btcutil.Amount) (privatePayment, error) {

	terms := record.Snapshot.Terms
	if record.Snapshot.Backing == nil || terms.ReservedSCID == 0 ||
		amount <= 0 || amount > btcutil.MaxSatoshi {
		return privatePayment{}, fmt.Errorf("invalid private channel " +
			"payment lookup")
	}
	local, peer := terms.ClientNodeKey, terms.HubNodeKey
	switch n.cfg.Party {
	case arkchannel.PartyHub:
		local, peer = peer, local

	case arkchannel.PartyClient:
	default:
		return privatePayment{}, fmt.Errorf("unknown channel party")
	}
	if n.cfg.IdentityKey.PubKey == nil || n.cfg.RemoteNodeKey == nil ||
		route.NewVertex(n.cfg.IdentityKey.PubKey) != local ||
		route.NewVertex(n.cfg.RemoteNodeKey) != peer {
		return privatePayment{}, fmt.Errorf("channel payment " +
			"endpoint does not match channel terms")
	}

	return privatePayment{
		local: local, peer: peer, scid: terms.ReservedSCID,
		amount: lnwire.NewMSatFromSatoshis(amount), hash: hash,
	}, nil
}

// LookupChannelPayment reads one control-tower snapshot. A hash is shared
// across peers, so neither its preimage nor a terminal failure is attributable
// to this channel until its stored attempts identify the private leg.
func (n *NativeNode) LookupChannelPayment(ctx context.Context,
	record arkchannel.Record, hash lntypes.Hash, amount btcutil.Amount) (
	lntypes.Preimage, bool, error) {

	if err := ctx.Err(); err != nil {
		return lntypes.Preimage{}, false, err
	}
	key, err := n.privatePayment(record, hash, amount)
	if err != nil {
		return lntypes.Preimage{}, false, err
	}
	payment, err := n.runtime.Payments().ControlTower().FetchPayment(
		ctx, hash,
	)
	if errors.Is(err, paymentsdb.ErrPaymentNotInitiated) {
		return lntypes.Preimage{}, false, nil
	}
	if err != nil {
		return lntypes.Preimage{}, false, err
	}

	return key.result(payment)
}

// result checks even failed and in-flight attempts. A foreign attempt
// cannot establish whether this channel paid or may safely retry.
func (p privatePayment) result(payment paymentsdb.DBMPPayment) (
	lntypes.Preimage, bool, error) {

	attempts := payment.GetHTLCs()
	if len(attempts) == 0 && payment.Terminated() {
		return lntypes.Preimage{}, false, fmt.Errorf("terminal " +
			"payment has no channel attempt")
	}
	var seen map[uint64]bool
	expected := 1
	if p.parts != nil {
		expected = len(p.parts)
		seen = make(map[uint64]bool, expected)
	}
	settled, failed := 0, false
	for i := range attempts {
		a := &attempts[i]
		if (a.Hash != nil && *a.Hash != p.hash) ||
			!p.matchesRoute(&a.Route) {
			return lntypes.Preimage{}, false, fmt.Errorf(
				"payment attempt does not match private " +
					"channel")
		}
		if seen != nil {
			scid := a.Route.Hops[0].ChannelID
			if seen[scid] {
				return lntypes.Preimage{}, false, fmt.Errorf(
					"duplicate private payment " +
						"shard")
			}
			seen[scid] = true
			failed = failed || a.Failure != nil
		}
		if !payment.Terminated() {
			continue
		}
		if (a.Settle == nil) == (a.Failure == nil) {
			return lntypes.Preimage{}, false, fmt.Errorf(
				"private attempt has no unambiguous outcome")
		}
		if a.Settle != nil {
			if a.Settle.Preimage.Hash() != p.hash {
				return lntypes.Preimage{}, false, fmt.Errorf(
					"private payment preimage does not " +
						"match hash")
			}
			settled++
		}
	}
	if !payment.Terminated() {
		// If a fixed shard failed there is no replacement. Let the
		// caller cancel an incomplete hold while lnd continues
		// collecting outstanding results.
		if p.parts != nil {
			_, reason := payment.TerminalInfo()
			// A canceled caller may have stopped new attempts
			// after all shards were sent. They can still settle.
			if failed || (reason != nil && len(seen) < expected) {
				return lntypes.Preimage{}, false, fmt.Errorf(
					"incomplete private " +
						"payment")
			}
		}

		return lntypes.Preimage{}, false, nil
	}
	if !(settled == expected &&
		payment.GetStatus() == paymentsdb.StatusSucceeded ||
		settled == 0 &&
			payment.GetStatus() == paymentsdb.StatusFailed) {
		return lntypes.Preimage{}, false, fmt.Errorf("inconsistent " +
			"private payment outcome")
	}

	return terminalPaymentPreimage(payment)
}

// matchesRoute checks the persisted route without consulting a live
// link: recovery can run after the original link or channel has closed.
func (p privatePayment) matchesRoute(r *route.Route) bool {
	if r.SourcePubKey != p.local ||
		len(r.Hops) != 1 || r.Hops[0] == nil {
		return false
	}
	first := r.FirstHopAmount.Val.Int()
	hop := r.Hops[0]
	if hop.PubKeyBytes != p.peer || hop.AMP != nil ||
		r.TotalAmount != hop.AmtToForward ||
		(first != 0 && first != r.TotalAmount) {
		return false
	}
	if p.parts == nil {
		return hop.ChannelID == p.scid && hop.MPP == nil &&
			r.TotalAmount == p.amount
	}

	amount, ok := p.parts[hop.ChannelID]

	return ok && amount == r.TotalAmount && !hop.LegacyPayload &&
		hop.MPP != nil && hop.MPP.TotalMsat() == p.amount &&
		hop.MPP.PaymentAddr() == p.addr
}
