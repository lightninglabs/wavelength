package lnruntime

import (
	"github.com/lightningnetwork/lnd/lnpeer"
	"github.com/lightningnetwork/lnd/lnwire"
)

// ReestablishReply is a channel_reestablish that a replacement link sent in
// answer to the peer's own channel_reestablish. It encodes on the wire exactly
// like the message it wraps; the peer transport carries the reply mark beside
// the BOLT bytes, because lnd's encoding has no room for it.
//
// The mark keeps the number of channel_reestablish messages in flight from
// growing. A runtime that receives an unexpected plain channel_reestablish
// replaces its link, and the replacement link sends a reply. A runtime that
// receives an unexpected reply drops it instead. So a reply never causes
// another message, and a reestablish left behind by a sender that restarted
// before delivery is absorbed after at most one replacement.
type ReestablishReply struct {
	*lnwire.ChannelReestablish
}

// replyPeer is the peer of a link that replaces a live one in answer to the
// remote's channel_reestablish. It marks that link's own channel_reestablish
// as a reply and passes every other message through unchanged.
type replyPeer struct {
	lnpeer.Peer
}

// SendMessage marks any channel_reestablish as a reply before sending.
func (p replyPeer) SendMessage(sync bool, messages ...lnwire.Message) error {
	return p.Peer.SendMessage(sync, markReestablishReplies(messages)...)
}

// SendMessageLazy marks any channel_reestablish as a reply before sending.
func (p replyPeer) SendMessageLazy(sync bool,
	messages ...lnwire.Message) error {

	return p.Peer.SendMessageLazy(sync, markReestablishReplies(messages)...)
}

// markReestablishReplies returns a copy of messages with each
// channel_reestablish wrapped as a reply.
func markReestablishReplies(messages []lnwire.Message) []lnwire.Message {
	marked := make([]lnwire.Message, len(messages))
	for i, message := range messages {
		reestablish, ok := message.(*lnwire.ChannelReestablish)
		if !ok {
			marked[i] = message

			continue
		}

		marked[i] = &ReestablishReply{ChannelReestablish: reestablish}
	}

	return marked
}

var _ lnwire.Message = (*ReestablishReply)(nil)

var _ lnpeer.Peer = replyPeer{}
