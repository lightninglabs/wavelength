package waved

import (
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

const (
	autoTestHeight = 10_000
	autoTestExit   = autoTestHeight + 1_000
	autoTestDelay  = 576
)

// freshCoin is a VTXO that was refreshed just now.
func freshCoin(amount btcutil.Amount) autoCoin {
	return autoCoin{amount: amount, expiry: autoTestHeight + 2_016}
}

// autoView is a wallet in automatic mode at the test height.
func autoView(coins ...autoCoin) autoChannelView {
	return autoChannelView{
		mode: arkchannel.ModeAutomatic, height: autoTestHeight,
		coins: coins, minVTXO: 1_000, exitDelay: autoTestDelay,
	}
}

// withChannel adds a full 40,000 sat channel in the given phase.
func (v autoChannelView) withChannel(phase arkchannel.Phase) autoChannelView {
	spendable := btcutil.Amount(39_000)
	v.channels = append(v.channels, autoChannel{
		id: arkchannel.ID{byte(len(v.channels) + 1)}, phase: phase,
		capacity: 40_000, spendable: &spendable,
		exitHeight: autoTestExit,
	})

	return v
}

// TestPlanNewAutoChannel covers when a channel opens, how large it is, and what
// the wallet is told while it cannot open.
func TestPlanNewAutoChannel(t *testing.T) {
	t.Parallel()

	oldCoin := autoCoin{amount: 100_000, expiry: autoTestHeight + 800}

	// The two transfers of a channel funded by one coin are 520 vbytes.
	longHistory := freshCoin(100_000)
	longHistory.history = coinHistory{{1}: 300, {2}: 200}
	otherKey := freshCoin(30_000)
	otherKey.operator = operatorID{1}
	refreshed := freshCoin(50_000)
	refreshed.history = coinHistory{}
	tests := []struct {
		name  string
		view  autoChannelView
		state autoChannelState
		open  btcutil.Amount
	}{
		{
			name: "empty wallet", view: autoView(),
			state: autoNeedsBalance,
		},
		{
			name:  "one sat short",
			view:  autoView(freshCoin(autoChannelMinBalance - 1)),
			state: autoNeedsBalance,
		},
		{
			name:  "smallest balance",
			view:  autoView(freshCoin(autoChannelMinBalance)),
			state: autoSettingUp, open: autoChannelMinCapacity,
		},
		{
			name: "all of several coins",
			view: autoView(
				freshCoin(30_000), freshCoin(50_000),
			),
			state: autoSettingUp, open: 79_000,
		},
		{
			name: "operator maximum",
			view: func() autoChannelView {
				v := autoView(freshCoin(1_000_000))
				v.maxVTXO = 50_000

				return v
			}(),
			state: autoSettingUp, open: 49_000,
		},
		{
			// 500 sat next to the channel would be too little for a
			// VTXO, so the channel is that much smaller.
			name: "just above the operator maximum",
			view: func() autoChannelView {
				v := autoView(freshCoin(50_500))
				v.maxVTXO = 50_000

				return v
			}(),
			state: autoSettingUp, open: 48_500,
		},
		{
			name: "operator maximum too small",
			view: func() autoChannelView {
				v := autoView(freshCoin(1_000_000))
				v.maxVTXO = autoChannelMinCapacity

				return v
			}(),
			state: autoNeedsBalance,
		},
		{
			name: "funds on their way",
			view: func() autoChannelView {
				v := autoView(freshCoin(2_000))
				v.incoming = autoChannelMinBalance

				return v
			}(),
			state: autoWaitingFunds,
		},
		{
			name:  "one coin under an old operator key",
			view:  autoView(otherKey, freshCoin(70_000)),
			state: autoSettingUp, open: 69_000,
		},
		{
			name: "only an old operator key",
			view: autoView(otherKey), state: autoWaitingRefresh,
		},
		{
			name: "old coin", view: autoView(oldCoin),
			state: autoWaitingRefresh,
		},
		{
			name: "operator with a longer exit delay",
			view: func() autoChannelView {
				v := autoView(freshCoin(100_000))
				v.exitDelay = 2_000

				return v
			}(),
			state: autoWaitingRefresh,
		},
		{
			name:  "old coin stays out",
			view:  autoView(oldCoin, freshCoin(50_000)),
			state: autoSettingUp, open: 49_000,
		},
		{
			name:  "history without a limit",
			view:  autoView(longHistory),
			state: autoSettingUp, open: 99_000,
		},
		{
			name: "history leaves room to close",
			view: func() autoChannelView {
				v := autoView(longHistory)
				v.maxHistory = 1_020

				return v
			}(),
			state: autoSettingUp, open: 99_000,
		},
		{
			name: "history unknown",
			view: func() autoChannelView {
				v := autoView(freshCoin(100_000))
				v.maxHistory = 1_020

				return v
			}(),
			state: autoWaitingRefresh,
		},
		{
			name: "history leaves no room to close",
			view: func() autoChannelView {
				v := autoView(longHistory)
				v.maxHistory = 1_019

				return v
			}(),
			state: autoWaitingRefresh,
		},
		{
			name: "long and unknown histories stay out",
			view: func() autoChannelView {
				v := autoView(
					longHistory, freshCoin(100_000),
					refreshed,
				)
				v.maxHistory = 1_019

				return v
			}(),
			state: autoSettingUp, open: 49_000,
		},
		{
			// Each coin alone would do. The two together add 670
			// vbytes for the transfers.
			name: "histories add up",
			view: func() autoChannelView {
				v := autoView(longHistory, refreshed)
				v.maxHistory = 1_169

				return v
			}(),
			state: autoWaitingRefresh,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			plan := planAutoChannel(test.view)
			require.Equal(t, test.state, plan.state)
			require.Equal(t, test.open, plan.open)
			require.Nil(t, plan.close)
		})
	}
}

// TestPlanActiveAutoChannel covers when an open channel is closed.
func TestPlanActiveAutoChannel(t *testing.T) {
	t.Parallel()

	const active = arkchannel.PhaseActive
	low := btcutil.Amount(3_999)
	closeHeight := int32(autoTestExit - autoChannelCloseLead)
	tests := []struct {
		name   string
		view   autoChannelView
		change func(*autoChannelView)
		state  autoChannelState
		closes bool
	}{
		{
			name: "healthy", state: autoReady,
			change: func(*autoChannelView) {},
		},
		{
			name: "one block early", state: autoReady,
			change: func(v *autoChannelView) {
				v.height = closeHeight - 1
			},
		},
		{
			name: "near its exit", state: autoRefreshing,
			closes: true,
			change: func(v *autoChannelView) {
				v.height = closeHeight
			},
		},
		{
			name: "used up", state: autoRefreshing, closes: true,
			change: func(v *autoChannelView) {
				v.channels[0].spendable = &low
				v.coins = []autoCoin{
					freshCoin(100_000),
				}
			},
		},
		{
			name:  "used up without a replacement",
			state: autoReady,
			change: func(v *autoChannelView) {
				v.channels[0].spendable = &low
			},
		},
		{
			name: "balance unknown", state: autoReady,
			change: func(v *autoChannelView) {
				v.channels[0].spendable = nil
				v.coins = []autoCoin{
					freshCoin(100_000),
				}
			},
		},
		{
			name: "turned off", state: autoTurningOff, closes: true,
			change: func(v *autoChannelView) {
				v.mode = arkchannel.ModeClosing
			},
		},
		{
			name: "opened by hand", state: autoOff,
			change: func(v *autoChannelView) {
				v.mode = arkchannel.ModeManual
				v.height = closeHeight
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			view := autoView().withChannel(active)
			test.change(&view)
			plan := planAutoChannel(view)
			require.Equal(t, test.state, plan.state)
			require.Equal(t, test.closes, plan.close != nil)
			require.Zero(t, plan.open)
		})
	}
}

// TestPlanAutoChannelEarliestExit verifies that a second channel does not hide
// the one that is about to be forced on chain.
func TestPlanAutoChannelEarliestExit(t *testing.T) {
	t.Parallel()

	for _, first := range []int{0, 1} {
		view := autoView().withChannel(arkchannel.PhaseActive).
			withChannel(arkchannel.PhaseActive)
		view.channels[first].exitHeight = autoTestHeight + 10
		plan := planAutoChannel(view)
		require.NotNil(t, plan.close)
		require.Equal(t, view.channels[first].id, *plan.close)
		require.Equal(t, int32(autoTestHeight+10), plan.exitHeight)
	}
}

// TestPlanAutoChannelTurnsOff verifies that the setting returns to manual only
// after the last channel is gone.
func TestPlanAutoChannelTurnsOff(t *testing.T) {
	t.Parallel()

	view := autoView(freshCoin(1_000_000))
	view.mode = arkchannel.ModeClosing
	require.False(
		t, planAutoChannel(
			view.withChannel(arkchannel.PhaseActivating),
		).finish,
	)
	closed := view.withChannel(arkchannel.PhaseClosed)
	require.Equal(
		t, autoChannelPlan{
			state:  autoOff,
			finish: true,
		},
		planAutoChannel(closed),
	)
}

// TestPlanAutoChannelInvariants checks the rules that protect the user's money
// for any wallet: one step at a time, never a channel that would have to close
// right away, and never money left out without a reason.
func TestPlanAutoChannelInvariants(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		view := autoChannelView{
			mode: arkchannel.Mode(
				rapid.IntRange(0, 2).Draw(rt, "mode"),
			),
			height:  autoTestHeight,
			minVTXO: 1_000,
			exitDelay: uint32(
				rapid.IntRange(433, 1_500).Draw(rt, "delay"),
			),
			maxVTXO: btcutil.Amount(
				rapid.SampledFrom([]int64{0, 50_000, 500_000}).
					Draw(rt, "max"),
			),
		}
		var balance btcutil.Amount
		for i := range rapid.IntRange(0, 6).Draw(rt, "coins") {
			coin := autoCoin{
				outpoint: wire.OutPoint{
					Index: uint32(i),
				},
				amount: btcutil.Amount(
					rapid.Int64Range(1_000, 300_000).
						Draw(rt, "amount"),
				),
				expiry: autoTestHeight + rapid.Int32Range(
					0, 2_016,
				).Draw(rt, "life"),
				operator: operatorID{
					rapid.ByteRange(0, 1).Draw(rt, "key"),
				},
			}
			balance += coin.amount
			view.coins = append(view.coins, coin)
		}
		busy := false
		for range rapid.IntRange(0, 2).Draw(rt, "channels") {
			phase := arkchannel.Phase(
				rapid.IntRange(
					int(arkchannel.PhaseRequested),
					int(arkchannel.PhaseCoopClosePublished),
				).Draw(rt, "phase"),
			)
			view = view.withChannel(phase)
			if phase != arkchannel.PhaseClosed &&
				phase != arkchannel.PhaseFailed {

				busy = true
			}
		}

		plan := planAutoChannel(view)
		require.NotZero(rt, plan.state)
		if view.mode == arkchannel.ModeManual {
			require.False(rt, plan.acts() || plan.finish)
		}
		if plan.open == 0 {
			return
		}
		require.Equal(rt, arkchannel.ModeAutomatic, view.mode)
		require.False(rt, busy)
		require.Nil(rt, plan.close)
		funding := plan.open + arkchannel.DefaultBackingFee
		require.LessOrEqual(rt, funding, balance)
		require.GreaterOrEqual(rt, plan.open, autoChannelMinCapacity)
		if view.maxVTXO > 0 {
			require.LessOrEqual(rt, funding, view.maxVTXO)
		}

		// The opening transfer picks again among all coins under the
		// operator's key. It must end up with ones that let the channel
		// live, and its change must be large enough for a VTXO.
		current := slices.DeleteFunc(
			slices.Clone(view.coins), func(c autoCoin) bool {
				return c.operator != view.operator
			},
		)
		selected, err := selectChannelCoins(
			current, funding, view.minVTXO,
		)
		require.NoError(rt, err)
		change := -funding
		view = view.withChannel(arkchannel.PhaseActive)
		opened := &view.channels[len(view.channels)-1]
		for _, coin := range selected {
			change += coin.amount
			opened.exitHeight = coin.expiry -
				int32(view.exitDelay) -
				arkchannel.SourceExpirySafetyMargin
			require.Nil(rt, planAutoChannel(view).close)
		}
		if change != 0 {
			require.GreaterOrEqual(rt, change, view.minVTXO)
		}

		// A coin stays out only if it is old, under an old key, or the
		// channel is full.
		if view.maxVTXO == 0 {
			require.Zero(rt, change)
			for _, coin := range view.coins {
				same := func(c autoCoin) bool {
					return c.outpoint == coin.outpoint
				}
				require.Equal(
					rt, coin.fundsChannel(view),
					slices.ContainsFunc(selected, same),
				)
			}
		}
	})
}
