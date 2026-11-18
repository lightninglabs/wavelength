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
	settled := 0
	for i := range attempts {
		a := &attempts[i]
		if (a.Hash != nil && *a.Hash != p.hash) || !matchesPrivateRoute(
			&a.Route, p.local, p.peer, p.scid, p.amount,
		) {
			return lntypes.Preimage{}, false, fmt.Errorf(
				"payment attempt does not match private " +
					"channel")
		}
		if !payment.Terminated() {
			continue
		}
		if (a.Settle == nil) == (a.Failure == nil) {
			return lntypes.Preimage{}, false, fmt.Errorf(
				"private attempt has no unambiguous outcome")
		}
		if a.Settle != nil {
			settled++
		}
	}
	if !payment.Terminated() {
		return lntypes.Preimage{}, false, nil
	}
	if !(settled == 1 &&
		payment.GetStatus() == paymentsdb.StatusSucceeded ||
		settled == 0 &&
			payment.GetStatus() == paymentsdb.StatusFailed) {
		return lntypes.Preimage{}, false, fmt.Errorf("inconsistent " +
			"private payment outcome")
	}
	preimage, found, err := terminalPaymentPreimage(payment)
	if found && preimage.Hash() != p.hash {
		return lntypes.Preimage{}, false, fmt.Errorf("private " +
			"payment preimage does not match hash")
	}

	return preimage, found, err
}

// matchesPrivateRoute checks the persisted route without consulting a live
// link: recovery can run after the original link or channel has closed.
func matchesPrivateRoute(r *route.Route, local, peer route.Vertex, scid uint64,
	amount lnwire.MilliSatoshi) bool {

	if r.SourcePubKey != local || r.TotalAmount != amount ||
		len(r.Hops) != 1 || r.Hops[0] == nil {
		return false
	}
	first := r.FirstHopAmount.Val.Int()
	hop := r.Hops[0]

	return (first == 0 || first == amount) && hop.ChannelID == scid &&
		hop.PubKeyBytes == peer && hop.AmtToForward == amount &&
		hop.AMP == nil && hop.MPP == nil
}
