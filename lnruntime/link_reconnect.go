package lnruntime

import (
	"errors"
	"fmt"

	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/htlcswitch"
)

// ReconnectLink replaces a failed link using the same persisted state and
// admission checks as startup. Call outside the link failure callback:
// removing the link waits for that callback to return.
func (n *NativeNode) ReconnectLink(failed htlcswitch.ChannelLink) error {
	return n.reconnectLink(failed, n.restoredLinkConfig)
}

// reconnectLink fences retries against a concurrent remote reestablishment.
func (n *NativeNode) reconnectLink(failed htlcswitch.ChannelLink,
	configSource LinkConfigSource) error {

	if failed == nil || failed.PeerPubKey() != n.peer.PubKey() {
		return fmt.Errorf("failed link does not belong to native peer")
	}

	r := n.runtime
	id := failed.ChanID()
	r.linkMu.Lock()
	select {
	case <-n.peer.QuitSignal():
		r.linkMu.Unlock()

		return htlcswitch.ErrLinkShuttingDown

	default:
	}
	current, err := r.switcher.GetLink(id)
	switch {
	case err == nil && current != failed:
		r.linkMu.Unlock()

		return nil

	case err == nil:
		r.removeLinkLocked(id)

	case !errors.Is(err, htlcswitch.ErrChannelLinkNotFound):
		r.linkMu.Unlock()

		return err
	}
	r.linkMu.Unlock()

	// Read after joining the failed link so its last commitment update
	// is durable. A retry may find the channel already closed.
	state, err := r.openChannelByID(n.peer, id)
	if errors.Is(err, htlcswitch.ErrChannelLinkNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if state.IsPending ||
		state.ChanStatus() != chanstate.ChanStatusDefault {
		return nil
	}
	cfg, err := configSource(state)
	if err != nil {
		return err
	}
	cfg.Peer = n.peer
	cfg.SyncStates = true
	_, err = r.AddLink(state, cfg)

	return err
}
