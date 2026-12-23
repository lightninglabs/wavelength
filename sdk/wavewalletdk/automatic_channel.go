package wavewalletdk

import (
	"context"
	"errors"
	"fmt"

	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
)

// AutomaticChannelState says what the wallet is doing about its automatic
// channel. Treat an unknown value like AutomaticChannelSettingUp, since a newer
// daemon may report more steps.
type AutomaticChannelState string

const (
	// AutomaticChannelOff means the setting is off.
	AutomaticChannelOff AutomaticChannelState = "off"

	// AutomaticChannelNeedsBalance means the wallet holds less than
	// RequiredBalanceSat.
	AutomaticChannelNeedsBalance AutomaticChannelState = "needs_balance"

	// AutomaticChannelWaitingForFunds means incoming funds will be enough
	// once they confirm.
	AutomaticChannelWaitingForFunds AutomaticChannelState = "" +
		"waiting_for_funds"

	// AutomaticChannelWaitingForRefresh means the balance has to be
	// refreshed before a channel can open.
	AutomaticChannelWaitingForRefresh AutomaticChannelState = "" +
		"waiting_for_refresh"

	// AutomaticChannelSettingUp means a channel is opening.
	AutomaticChannelSettingUp AutomaticChannelState = "setting_up"

	// AutomaticChannelReady means the channel can send.
	AutomaticChannelReady AutomaticChannelState = "ready"

	// AutomaticChannelRefreshing means the channel is closing inside Ark so
	// that its money can be refreshed.
	AutomaticChannelRefreshing AutomaticChannelState = "refreshing"

	// AutomaticChannelMovingOnChain means the channel's money is on its way
	// to the chain and returns after the exit delays.
	AutomaticChannelMovingOnChain AutomaticChannelState = "moving_on_chain"

	// AutomaticChannelTurningOff means the setting is off and the last
	// channel is still closing.
	AutomaticChannelTurningOff AutomaticChannelState = "turning_off"

	// AutomaticChannelRetrying means the last step failed and the wallet
	// will try again on its own.
	AutomaticChannelRetrying AutomaticChannelState = "retrying"
)

// automaticChannelStates maps the wire states to their stable names.
var automaticChannelStates = map[arkchannelrpc.AutomaticChannelState]AutomaticChannelState{ //nolint:ll
	arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_OFF:                 AutomaticChannelOff,               //nolint:ll
	arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_NEEDS_BALANCE:       AutomaticChannelNeedsBalance,      //nolint:ll
	arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_WAITING_FOR_FUNDS:   AutomaticChannelWaitingForFunds,   //nolint:ll
	arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_WAITING_FOR_REFRESH: AutomaticChannelWaitingForRefresh, //nolint:ll
	arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_SETTING_UP:          AutomaticChannelSettingUp,         //nolint:ll
	arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_READY:               AutomaticChannelReady,             //nolint:ll
	arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_REFRESHING:          AutomaticChannelRefreshing,        //nolint:ll
	arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_MOVING_ON_CHAIN:     AutomaticChannelMovingOnChain,     //nolint:ll
	arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_TURNING_OFF:         AutomaticChannelTurningOff,        //nolint:ll
	arkchannelrpc.AutomaticChannelState_AUTOMATIC_CHANNEL_STATE_RETRYING:            AutomaticChannelRetrying,          //nolint:ll
}

// SetAutomaticChannelRequest turns the automatic channel on or off.
type SetAutomaticChannelRequest struct {
	Enabled bool
}

// AutomaticChannelStatus describes the automatic channel setting.
type AutomaticChannelStatus struct {
	// Available reports whether the wallet and its swap server support
	// channels. Offer the setting only when it is true.
	Available bool

	Enabled bool
	State   AutomaticChannelState

	// RequiredBalanceSat is the smallest balance that opens a channel.
	RequiredBalanceSat int64

	// BlocksUntilOnChain counts down to the height at which an open channel
	// is published on chain. It is zero when no channel is open.
	BlocksUntilOnChain uint32

	// LastError explains AutomaticChannelRetrying. It is for logs and
	// support, not for display.
	LastError string
}

// SetAutomaticChannel turns the automatic channel on or off. The wallet stores
// the choice and works in the background, so the result shows only the start.
func (c *Client) SetAutomaticChannel(ctx context.Context,
	req SetAutomaticChannelRequest) (*AutomaticChannelStatus, error) {

	rpc, err := c.channelRPC()
	if err != nil {
		return nil, err
	}
	resp, err := rpc.SetAutomaticChannel(
		ctx, &arkchannelrpc.SetAutomaticChannelRequest{
			Enabled: req.Enabled,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("set automatic channel: %w", err)
	}

	return automaticChannelStatus(resp.GetStatus())
}

// AutomaticChannel reports the setting and what the wallet is doing about it.
func (c *Client) AutomaticChannel(ctx context.Context) (*AutomaticChannelStatus,
	error) {

	rpc, err := c.channelRPC()
	if err != nil {
		return nil, err
	}
	resp, err := rpc.GetAutomaticChannel(
		ctx, &arkchannelrpc.GetAutomaticChannelRequest{},
	)
	if err != nil {
		return nil, fmt.Errorf("get automatic channel: %w", err)
	}

	return automaticChannelStatus(resp.GetStatus())
}

// automaticChannelStatus converts the wire status. A missing status is an error
// rather than "off", which would make an app offer the setting again.
func automaticChannelStatus(status *arkchannelrpc.AutomaticChannelStatus) (
	*AutomaticChannelStatus, error) {

	if status == nil {
		return nil, errors.New("daemon returned no automatic channel " +
			"status")
	}
	state, ok := automaticChannelStates[status.GetState()]
	if !ok {
		state = AutomaticChannelState(status.GetState().String())
	}

	return &AutomaticChannelStatus{
		Available:          status.GetAvailable(),
		Enabled:            status.GetEnabled(),
		State:              state,
		RequiredBalanceSat: status.GetRequiredBalanceSat(),
		BlocksUntilOnChain: status.GetBlocksUntilOnChain(),
		LastError:          status.GetLastError(),
	}, nil
}
