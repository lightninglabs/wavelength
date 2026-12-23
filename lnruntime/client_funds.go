package lnruntime

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/lnwire"
)

// ClientFunds is the client's own money in one Ark channel.
type ClientFunds struct {
	// Total is what an in-Ark close would return to the client. It
	// includes the backing reserve, the commitment fee, and lnd's channel
	// reserve. Payments in flight belong to neither side yet, so they are
	// left out.
	Total btcutil.Amount

	// Spendable is the part of Total that the client can send in one
	// Lightning payment now. It is zero without a link.
	Spendable btcutil.Amount

	// Linked reports whether lnd has a usable link. Without one, Spendable
	// says nothing about how full the channel is.
	Linked bool
}

// ClientFunds reads the client's money from lnd's latest commitment. It works
// without a link or a connected hub, so the total stays correct while the
// channel reconnects or closes.
func (n *NativeNode) ClientFunds(record arkchannel.Record) (ClientFunds,
	error) {

	s := record.Snapshot
	if s.Source == nil || s.Backing == nil {
		return ClientFunds{}, fmt.Errorf("Ark channel has no backing")
	}
	channel, err := n.db.ChannelStateDB().FetchChannel(
		s.Backing.ChannelPoint,
	)
	if errors.Is(err, channeldb.ErrChannelNotFound) {
		return n.closedClientFunds(s.Backing.ChannelPoint)
	}
	if err != nil {
		return ClientFunds{}, err
	}
	if err := channel.Refresh(); err != nil {
		return ClientFunds{}, err
	}
	commitment, _, err := channel.LatestCommitments()
	if err != nil {
		return ClientFunds{}, err
	}

	// The hub's balance and unresolved HTLCs are everything in the source
	// VTXO that is not the client's.
	others := commitment.RemoteBalance
	for _, htlc := range commitment.Htlcs {
		others += htlc.Amt
	}
	funds := ClientFunds{
		Total: s.Source.Amount - ceilSatoshis(others),
	}
	if s.Phase != arkchannel.PhaseActive {
		return funds, nil
	}

	// The link's own bandwidth already deducts the channel reserve and the
	// fee for one more HTLC.
	link, err := n.runtime.GetLink(
		lnwire.NewShortChanIDFromInt(s.Terms.ReservedSCID),
	)
	if err == nil && link.EligibleToForward() {
		funds.Linked = true
		funds.Spendable = link.Bandwidth().ToSatoshis()
	}

	return funds, nil
}

// closedClientFunds reads the client's money in a channel that lnd archived. A
// force close stays pending until its outputs are swept, and until then no
// other balance holds the money. Afterwards it is an ordinary VTXO or an
// on-chain output.
func (n *NativeNode) closedClientFunds(channelPoint wire.OutPoint) (ClientFunds,
	error) {

	summary, err := n.db.ChannelStateDB().FetchClosedChannel(&channelPoint)
	if err != nil {
		return ClientFunds{}, err
	}
	if !summary.IsPending {
		return ClientFunds{}, nil
	}

	return ClientFunds{Total: summary.SettledBalance}, nil
}

// ceilSatoshis rounds a fractional satoshi up.
func ceilSatoshis(amount lnwire.MilliSatoshi) btcutil.Amount {
	return (amount + 999).ToSatoshis()
}
