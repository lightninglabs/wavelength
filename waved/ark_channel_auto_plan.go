package waved

import (
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/coinselect"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
)

const (
	// autoChannelMinCapacity is the smallest channel worth opening. The
	// commitment fee and channel reserve take a fixed share, so a smaller
	// channel would leave little to send.
	autoChannelMinCapacity = btcutil.Amount(20_000)

	// autoChannelMinBalance is the smallest balance that opens a channel.
	// At most half of it moves, so swaps still work while the channel is
	// refreshed.
	autoChannelMinBalance = 2 * (autoChannelMinCapacity +
		arkchannel.DefaultBackingFee)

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

// autoCoin is a wallet VTXO that could fund a channel.
type autoCoin struct {
	amount btcutil.Amount
	expiry int32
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

	// incoming is money that will become a coin without the user's help.
	incoming btcutil.Amount

	// minVTXO and maxVTXO are the operator's limits. A zero maximum means
	// there is none.
	minVTXO btcutil.Amount
	maxVTXO btcutil.Amount

	// exitDelay is how many blocks before its batch expires a new channel
	// is forced on chain. The hub derives it from the same operator terms.
	exitDelay uint32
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
	low := active.spendable != nil &&
		*active.spendable < active.capacity/autoChannelLowFraction &&
		planNewChannel(v).open > 0
	if due || low {
		plan.state = autoRefreshing
		plan.close = &active.id
	}

	return plan
}

// planNewChannel sizes a channel from the wallet's VTXOs, or says what the
// wallet is waiting for.
func planNewChannel(v autoChannelView) autoChannelPlan {
	var balance btcutil.Amount
	for _, coin := range v.coins {
		balance += coin.amount
	}
	if balance < autoChannelMinBalance {
		if balance+v.incoming >= autoChannelMinBalance {
			return autoChannelPlan{state: autoWaitingFunds}
		}

		return autoChannelPlan{state: autoNeedsBalance}
	}

	// The channel's VTXO also holds the backing fee, so both the operator's
	// limit and the half share apply to the two together.
	funding := balance / 2
	if v.maxVTXO > 0 {
		funding = min(funding, v.maxVTXO)
	}
	capacity := funding - arkchannel.DefaultBackingFee
	if capacity < autoChannelMinCapacity {
		return autoChannelPlan{state: autoNeedsBalance}
	}

	// Run the wallet's own selection first. A channel lives only as long as
	// its oldest input, so starting with one that is about to expire would
	// reserve coins just to be refused.
	selected, err := coinselect.LargestFirst(
		v.coins, func(c autoCoin) btcutil.Amount {
			return c.amount
		}, coinselect.Request{
			Target: funding, MinChange: v.minVTXO,
		},
	)
	if err != nil {
		return autoChannelPlan{state: autoNeedsBalance}
	}
	for _, coin := range selected.Selected {
		if !coin.fundsChannel(v.height, v.exitDelay) {
			return autoChannelPlan{state: autoWaitingRefresh}
		}
	}

	return autoChannelPlan{state: autoSettingUp, open: capacity}
}

// fundsChannel reports whether a channel funded by the coin would be usable for
// a while before it has to close again.
func (c autoCoin) fundsChannel(height int32, exitDelay uint32) bool {
	exit, err := arkchannel.SourceMaterializationHeight(
		c.expiry, exitDelay,
	)

	return err == nil &&
		height+autoChannelMinUse <= exit-autoChannelCloseLead
}
