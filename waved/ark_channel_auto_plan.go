package waved

import (
	"cmp"
	"fmt"
	"maps"
	"slices"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
)

const (
	// autoChannelMinCapacity is the smallest channel worth opening. The
	// commitment fee and channel reserve take a fixed share, so a smaller
	// channel would leave little to send.
	autoChannelMinCapacity = btcutil.Amount(20_000)

	// autoChannelMinBalance is the smallest balance that opens a channel.
	autoChannelMinBalance = autoChannelMinCapacity +
		arkchannel.DefaultBackingFee

	// autoChannelCloseLead is how many blocks before the forced exit the
	// channel closes inside Ark. A phone runs in the background only now
	// and then, so a day leaves it several chances.
	autoChannelCloseLead = 144

	// autoChannelMinUse is how many blocks a new channel must be usable for
	// before it has to close again.
	autoChannelMinUse = 144

	// autoChannelLowFraction refreshes a channel whose spendable balance is
	// below one part in this many of its capacity.
	autoChannelLowFraction = 10

	// autoTransferInputVBytes and autoTransferVBytes are what one more
	// off-chain transfer adds to a coin's history: a checkpoint and an
	// input for each coin it spends, and two outputs with an anchor. The
	// operator sizes these transactions without their witnesses.
	autoTransferInputVBytes = 150
	autoTransferVBytes      = 110
)

type autoChannelState = arkchannelrpc.AutomaticChannelState

//nolint:ll
const (
	autoOff            = arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_OFF
	autoNeedsBalance   = arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_NEEDS_BALANCE
	autoWaitingFunds   = arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_WAITING_FOR_FUNDS
	autoWaitingRefresh = arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_WAITING_FOR_REFRESH
	autoSettingUp      = arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_SETTING_UP
	autoReady          = arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_READY
	autoRefreshing     = arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_REFRESHING
	autoMovingOnChain  = arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_MOVING_ON_CHAIN
	autoTurningOff     = arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_TURNING_OFF
	autoRetrying       = arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_RETRYING
)

// operatorID is an operator key without its parity. A VTXO from a round and one
// from a transfer store the same key with different parity.
type operatorID [schnorr.PubKeyBytesLen]byte

// newOperatorID returns the identity of an operator key. A VTXO with a custom
// policy may have no such key, and its zero identity never equals a real key.
func newOperatorID(key *btcec.PublicKey) operatorID {
	if key == nil {
		return operatorID{}
	}

	return operatorID(schnorr.SerializePubKey(key))
}

// autoCoin is a wallet VTXO that could fund a channel.
type autoCoin struct {
	outpoint wire.OutPoint
	amount   btcutil.Amount
	expiry   int32
	operator operatorID

	// history is nil if it could not be read.
	history coinHistory
}

// autoChannel is one of the wallet's channels.
type autoChannel struct {
	id       arkchannel.ID
	phase    arkchannel.Phase
	capacity btcutil.Amount

	// spendable is what the client can send, or nil if lnd cannot say yet.
	spendable *btcutil.Amount

	// exitHeight is the height at which the channel is forced on chain.
	exitHeight int32
}

// autoChannelView is everything the plan depends on.
type autoChannelView struct {
	mode     arkchannel.Mode
	height   int32
	channels []autoChannel
	coins    []autoCoin

	// operator is the key that a new channel would be under.
	operator operatorID

	// incoming is money that will become a coin without the user's help.
	incoming btcutil.Amount

	// minVTXO and maxVTXO are the operator's limits. A zero maximum means
	// there is none.
	minVTXO btcutil.Amount
	maxVTXO btcutil.Amount

	// exitDelay is how many blocks before its batch expires a new channel
	// is forced on chain. The hub derives it from the same operator terms.
	exitDelay uint32

	// maxHistory is the longest history, in virtual bytes, that the
	// operator accepts for a coin. Zero means that there is no limit.
	maxHistory int64
}

// autoChannelPlan is what to show the user and the one thing to do next. At
// most one of open, close and finish is set.
type autoChannelPlan struct {
	state autoChannelState

	// open is the capacity of the channel to open.
	open btcutil.Amount

	// close is the channel to close inside Ark.
	close *arkchannel.ID

	// finish is set once the last channel of a wallet that turned channels
	// off is gone.
	finish bool

	// exitHeight is the forced exit of the open channel, or zero.
	exitHeight int32
}

// acts reports whether the plan asks for a channel to open or close.
func (p autoChannelPlan) acts() bool {
	return p.open > 0 || p.close != nil
}

// closes reports whether a channel has to close or is closing already.
func (p autoChannelPlan) closes() bool {
	return p.close != nil || p.state == autoRefreshing ||
		p.state == autoTurningOff
}

// planAutoChannel decides the next step from the current state alone. Nothing
// about earlier steps is stored, so a restart at any point continues with the
// same decision.
func planAutoChannel(v autoChannelView) autoChannelPlan {
	if v.mode == arkchannel.ModeManual {
		return autoChannelPlan{state: autoOff}
	}

	// A channel in between two states has its own durable driver. Wait for
	// it, so that the wallet never runs two steps at once.
	var active *autoChannel
	for i := range v.channels {
		state, busy := busyChannelState(v.channels[i].phase)
		if busy {
			if v.mode == arkchannel.ModeClosing &&
				state != autoMovingOnChain {

				state = autoTurningOff
			}

			return autoChannelPlan{state: state}
		}
		if v.channels[i].phase == arkchannel.PhaseActive {
			// Channels opened by hand can add up to several. The
			// one closest to its forced exit comes first.
			if active == nil ||
				v.channels[i].exitHeight < active.exitHeight {

				active = &v.channels[i]
			}
		}
	}

	switch {
	case active != nil && v.mode == arkchannel.ModeClosing:
		return autoChannelPlan{
			state: autoTurningOff, close: &active.id,
			exitHeight: active.exitHeight,
		}

	case active != nil:
		return planActiveChannel(v, *active)

	case v.mode == arkchannel.ModeClosing:
		return autoChannelPlan{state: autoOff, finish: true}

	default:
		return planNewChannel(v)
	}
}

// busyChannelState maps a phase that ends without the plan's help to what the
// user should see.
func busyChannelState(phase arkchannel.Phase) (autoChannelState, bool) {
	switch phase {
	case arkchannel.PhaseRequested, arkchannel.PhaseNegotiating,
		arkchannel.PhaseBackingReady, arkchannel.PhaseActivating,
		arkchannel.PhaseCancelling:
		return autoSettingUp, true

	case arkchannel.PhaseCoopClosing, arkchannel.PhaseCoopCloseSigned,
		arkchannel.PhaseCoopClosePublished:
		return autoRefreshing, true

	case arkchannel.PhaseMaterializing, arkchannel.PhaseOnChain:
		return autoMovingOnChain, true

	default:
		return 0, false
	}
}

// planActiveChannel keeps an open channel until it nears its forced exit or
// runs low.
func planActiveChannel(v autoChannelView, active autoChannel) autoChannelPlan {
	plan := autoChannelPlan{
		state: autoReady, exitHeight: active.exitHeight,
	}
	due := v.height >= active.exitHeight-autoChannelCloseLead

	// Replacing a used-up channel helps only if the wallet can fund another
	// one now. Otherwise the last sats in it stay useful.
	if due || active.usedUp() && planNewChannel(v).open > 0 {
		plan.state = autoRefreshing
		plan.close = &active.id
	}

	return plan
}

// usedUp reports whether little is left to send. It is false while lnd cannot
// say.
func (c autoChannel) usedUp() bool {
	return c.spendable != nil &&
		*c.spendable < c.capacity/autoChannelLowFraction
}

// planNewChannel puts the whole balance into a channel, up to the operator's
// limit, or says what the wallet is waiting for. Coins that would end the
// channel early, or keep it from closing in Ark, stay out until they are
// refreshed.
func planNewChannel(v autoChannelView) autoChannelPlan {
	var (
		balance, usable btcutil.Amount
		coins           []autoCoin
	)
	for _, coin := range v.coins {
		balance += coin.amount
		if coin.fundsChannel(v) &&
			leavesRoomToClose([]autoCoin{coin}, v.maxHistory) {

			usable += coin.amount
			coins = append(coins, coin)
		}
	}
	switch {
	case balance+v.incoming < autoChannelMinBalance:
		return autoChannelPlan{state: autoNeedsBalance}

	case balance < autoChannelMinBalance:
		return autoChannelPlan{state: autoWaitingFunds}

	case usable < autoChannelMinBalance:
		return autoChannelPlan{state: autoWaitingRefresh}
	}

	// The channel's VTXO also holds the backing fee, so the operator's
	// limit applies to the two together. What does not fit has to be large
	// enough for a VTXO of its own.
	funding := usable
	if v.maxVTXO > 0 && funding > v.maxVTXO {
		funding = min(v.maxVTXO, usable-v.minVTXO)
	}
	capacity := funding - arkchannel.DefaultBackingFee
	if capacity < autoChannelMinCapacity {
		return autoChannelPlan{state: autoNeedsBalance}
	}
	selected, err := selectChannelCoins(coins, funding, v.minVTXO)
	if err != nil {
		return autoChannelPlan{state: autoNeedsBalance}
	}

	// If the operator refuses to close a channel in Ark, the whole balance
	// goes on chain. Do not open one that it could not close.
	if !leavesRoomToClose(selected, v.maxHistory) {
		return autoChannelPlan{state: autoWaitingRefresh}
	}

	return autoChannelPlan{state: autoSettingUp, open: capacity}
}

// fundsChannel reports whether a channel funded by the coin could be recovered
// on chain, and would be usable for a while before it has to close again.
// Recovery needs every coin to be under the channel's operator key, and a coin
// keeps its old key until a refresh.
func (c autoCoin) fundsChannel(v autoChannelView) bool {
	exit, err := arkchannel.SourceMaterializationHeight(
		c.expiry, v.exitDelay,
	)

	return err == nil && c.operator == v.operator &&
		v.height+autoChannelMinUse <= exit-autoChannelCloseLead
}

// selectChannelCoins picks the coins that fund a channel. A channel lives only
// as long as its oldest coin, so the ones with the most time left come first.
// Any change is at least minChange.
func selectChannelCoins(coins []autoCoin, funding, minChange btcutil.Amount) (
	[]autoCoin, error) {

	sorted := slices.Clone(coins)
	slices.SortStableFunc(sorted, func(a, b autoCoin) int {
		return cmp.Or(
			cmp.Compare(b.expiry, a.expiry),
			cmp.Compare(b.amount, a.amount),
		)
	})
	var total btcutil.Amount
	for i, coin := range sorted {
		total += coin.amount
		if total == funding || total >= funding+minChange {
			return sorted[:i+1], nil
		}
	}

	return nil, fmt.Errorf("VTXOs of %v cannot fund %v", total, funding)
}

// leavesRoomToClose reports whether the operator would still accept the close
// of a channel funded by the coins. Its history is theirs, the transfer that
// opens it, and the one that closes it. A zero maxHistory means that there is
// no limit.
func leavesRoomToClose(coins []autoCoin, maxHistory int64) bool {
	if maxHistory == 0 {
		return true
	}
	merged := make(coinHistory)
	for _, coin := range coins {
		if coin.history == nil {
			return false
		}
		maps.Copy(merged, coin.history)
	}
	inputs := int64(len(coins)) + 1
	size := inputs*autoTransferInputVBytes + 2*autoTransferVBytes
	for _, vbytes := range merged {
		size += vbytes
	}

	return size <= maxHistory
}
