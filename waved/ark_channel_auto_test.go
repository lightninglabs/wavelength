package waved

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/lnruntime"
	mailboxpb "github.com/lightninglabs/wavelength/mailbox/pb"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	"github.com/lightninglabs/wavelength/serverconn"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// autoHarness runs the manager over the production stores and a scripted
// controller. Passes are made by hand, so no test waits on a timer.
type autoHarness struct {
	server  *Server
	manager *arkChannelAutoManager
	channel *arkChannelControllerStub
	backend *sourceLifetimeBackend
	clock   *clock.TestClock
	rpc     *arkChannelRPCServer
	coins   *db.VTXOPersistenceStore

	// operator is the key of the current operator terms.
	operator *btcec.PublicKey

	// refused is what the swap server says about new channels.
	refused error

	// registerErr is what the operator says to a payout registration.
	registerErr error
}

func newAutoHarness(t *testing.T) *autoHarness {
	t.Helper()

	coins, _, _, _, _ := newSendOORTestStores(t)
	channels := db.NewTestDB(t)
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	h := &autoHarness{
		operator: operator.PubKey(),
		channel:  &arkChannelControllerStub{},
		backend: &sourceLifetimeBackend{
			height: autoTestHeight,
		},
		clock: clock.NewTestClock(time.Unix(1_800_000_000, 0)),
		coins: coins,
	}
	h.server = &Server{
		cfg: &Config{Swap: &SwapConfig{
			ArkChannelsEnabled: true,
			CheckArkChannels: func(context.Context) error {
				return h.refused
			},
		}},
		log:       btclog.Disabled,
		clk:       h.clock,
		vtxoStore: coins,
		arkChannelStore: db.NewArkChannelStore(
			db.NewStore(
				channels.DB, channels.Queries,
				channels.Backend(), btclog.Disabled,
			),
			h.clock,
		),
		chainBackend:             h.backend,
		arkChannelController:     h.channel,
		arkChannelMailboxRuntime: &serverconn.Runtime{},
	}
	h.server.setServerConnected(true)
	h.server.storeOperatorTerms(&types.OperatorTerms{
		PubKey: h.operator, MinVTXOAmount: 1_000, VTXOExitDelay: 144,
		MaxOORLineageVBytes: 25_000,
	})
	h.restart()
	h.rpc = &arkChannelRPCServer{server: h.server}

	return h
}

// restart replaces the manager, which forgets everything it did not store.
func (h *autoHarness) restart() {
	h.manager = newArkChannelAutoManager(h.server)
	h.manager.incoming = func(context.Context) (btcutil.Amount, error) {
		return 0, nil
	}
	h.manager.registerPayout = func(context.Context) error {
		return h.registerErr
	}
	h.server.arkChannelAuto = h.manager
}

// fund stores one freshly refreshed VTXO.
func (h *autoHarness) fund(t *testing.T, amount btcutil.Amount) {
	t.Helper()

	desc, _ := newSendOORTestVTXO(t, h.operator, 0x91, amount)
	desc.BatchExpiry = autoTestHeight + 2_016
	require.NoError(t, h.coins.SaveVTXO(t.Context(), desc))
}

// set changes the setting through the RPC.
func (h *autoHarness) set(t *testing.T,
	enabled bool) *arkchannelrpc.AutomaticChannelStatus {

	t.Helper()
	resp, err := h.rpc.SetAutomaticChannel(
		t.Context(), &arkchannelrpc.SetAutomaticChannelRequest{
			Enabled: enabled,
		},
	)
	require.NoError(t, err)

	return resp.GetStatus()
}

// status reads the setting through the RPC.
func (h *autoHarness) status(
	t *testing.T) *arkchannelrpc.AutomaticChannelStatus {

	t.Helper()
	resp, err := h.rpc.GetAutomaticChannel(
		t.Context(), &arkchannelrpc.GetAutomaticChannelRequest{},
	)
	require.NoError(t, err)

	return resp.GetStatus()
}

// addChannel stores a channel that is reserving its coins.
func (h *autoHarness) addChannel(t *testing.T) arkchannel.ID {
	t.Helper()

	id := h.requestChannel(t)
	coordinator, err := arkchannel.NewCoordinator(h.server.arkChannelStore)
	require.NoError(t, err)
	_, _, err = coordinator.Apply(
		t.Context(), id, &arkchannel.OORPreparationStarted{},
	)
	require.NoError(t, err)

	return id
}

// requestChannel stores a channel request that reserved nothing yet.
func (h *autoHarness) requestChannel(t *testing.T) arkchannel.ID {
	t.Helper()

	coordinator, err := arkchannel.NewCoordinator(h.server.arkChannelStore)
	require.NoError(t, err)
	terms := testPrePONRTerms(t)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)

	return terms.ID
}

// failChannel ends the channel before any money moved and releases its coins.
func (h *autoHarness) failChannel(t *testing.T, id arkchannel.ID) {
	t.Helper()

	coordinator, err := arkchannel.NewCoordinator(h.server.arkChannelStore)
	require.NoError(t, err)
	record, err := h.server.arkChannelStore.Get(t.Context(), id)
	require.NoError(t, err)
	binding := testPrePONRBinding(t, record.Snapshot.Terms)
	for _, event := range []arkchannel.Event{
		&arkchannel.BindVTXO{
			Binding: binding,
		},
		&arkchannel.OORAborted{
			SessionID: binding.OORSessionID,
			Reason:    "expired",
		},
		&arkchannel.FundingCanceled{},
	} {
		_, _, err = coordinator.Apply(t.Context(), id, event)
		require.NoError(t, err)
	}
}

// TestAutoChannelIsOptIn verifies that a wallet that never chose keeps its
// money where it is, and that turning the setting off again closes nothing the
// user opened by hand.
func TestAutoChannelIsOptIn(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.fund(t, 100_000)
	require.NoError(t, h.manager.pass(t.Context()))
	require.Empty(t, h.channel.opened)

	got := h.status(t)
	require.True(t, got.GetAvailable())
	require.False(t, got.GetEnabled())
	require.Equal(t, autoOff, got.GetState())
	require.Equal(t, int64(21_000), got.GetRequiredBalanceSat())

	h.addChannel(t)
	require.Equal(t, autoOff, h.set(t, false).GetState())
	mode, err := h.server.arkChannelStore.Mode(t.Context())
	require.NoError(t, err)
	require.Equal(t, arkchannel.ModeManual, mode)
}

// TestAutoChannelOpensOnce verifies that turning the setting on opens a channel
// from the whole balance and that a stored attempt blocks a second one, also
// across a restart.
func TestAutoChannelOpensOnce(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.fund(t, 100_000)
	got := h.set(t, true)
	require.True(t, got.GetEnabled())
	require.Equal(t, autoSettingUp, got.GetState())
	require.Len(t, h.manager.wake, 1)

	require.NoError(t, h.manager.pass(t.Context()))
	require.Equal(t, []btcutil.Amount{99_000}, h.channel.opened)

	h.addChannel(t)
	h.restart()
	require.NoError(t, h.manager.pass(t.Context()))
	require.Len(t, h.channel.opened, 1)
	require.True(t, h.status(t).GetEnabled())
}

// TestAutoChannelChecksAgainBeforeOpen verifies that an open stops before it
// stores anything if things changed while it registered the payout.
func TestAutoChannelChecksAgainBeforeOpen(t *testing.T) {
	t.Parallel()

	rotated, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	change := func(h *autoHarness, edit func(*types.OperatorTerms)) {
		terms := *h.server.loadOperatorTerms()
		edit(&terms)
		h.server.storeOperatorTerms(&terms)
	}
	for name, test := range map[string]struct {
		during  func(*autoHarness)
		refused bool
	}{
		"no coin is under the new operator key": {
			during: func(h *autoHarness) {
				change(h, func(terms *types.OperatorTerms) {
					terms.PubKey = rotated.PubKey()
				})
			},
		},
		"the new minimum is too high to close": {
			during: func(h *autoHarness) {
				change(h, func(terms *types.OperatorTerms) {
					terms.MinVTXOAmount = 3_000
				})
			},
			refused: true,
		},
		"a send is about to take the coins": {
			during: func(h *autoHarness) {
				h.manager.hold(autoChannelSendHold)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newAutoHarness(t)
			h.fund(t, 100_000)
			h.set(t, true)
			h.manager.registerPayout = func(context.Context) error {
				test.during(h)

				return nil
			}
			err := h.manager.pass(t.Context())
			require.Equal(t, test.refused, err != nil)
			require.Empty(t, h.channel.opened)
		})
	}
}

// TestAutoChannelIgnoresDeadRequest verifies that a request without coins, left
// by a crash, neither blocks a new attempt nor keeps the setting on.
func TestAutoChannelIgnoresDeadRequest(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.fund(t, 100_000)
	h.requestChannel(t)
	h.set(t, true)
	require.NoError(t, h.manager.pass(t.Context()))
	require.Len(t, h.channel.opened, 1)

	h.set(t, false)
	require.NoError(t, h.manager.pass(t.Context()))
	mode, err := h.server.arkChannelStore.Mode(t.Context())
	require.NoError(t, err)
	require.Equal(t, arkchannel.ModeManual, mode)
}

// TestAutoChannelTurnedOffWhileOpening verifies that nothing opens if the user
// turns the setting off while the manager waits for the swap server.
func TestAutoChannelTurnedOffWhileOpening(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.fund(t, 100_000)
	h.set(t, true)
	h.server.cfg.Swap.CheckArkChannels = func(ctx context.Context) error {
		return h.manager.setEnabled(ctx, false)
	}
	require.NoError(t, h.manager.pass(t.Context()))
	require.Empty(t, h.channel.opened)
}

// TestAutoChannelRetries verifies that a refusal is reported and retried after
// a delay, and that the user can retry sooner by choosing again.
func TestAutoChannelRetries(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.fund(t, 100_000)
	h.set(t, true)
	h.channel.err = errors.New("hub is busy")
	require.ErrorContains(t, h.manager.pass(t.Context()), "hub is busy")

	got := h.status(t)
	require.Equal(t, autoRetrying, got.GetState())
	require.Contains(t, got.GetLastError(), "hub is busy")

	h.clock.SetTime(h.clock.Now().Add(autoChannelRetryDelay - 1))
	require.NoError(t, h.manager.pass(t.Context()))
	require.Len(t, h.channel.opened, 1)

	h.clock.SetTime(h.clock.Now().Add(1))
	require.Error(t, h.manager.pass(t.Context()))
	require.Len(t, h.channel.opened, 2)

	h.channel.err = nil
	require.Equal(t, autoSettingUp, h.set(t, true).GetState())
	require.NoError(t, h.manager.pass(t.Context()))
	require.Len(t, h.channel.opened, 3)
	require.Empty(t, h.status(t).GetLastError())
}

// TestAutoChannelWaitsForIntake verifies that nothing opens while a host has
// paused mailbox intake, and that the pause does not count as a failure.
func TestAutoChannelWaitsForIntake(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.fund(t, 100_000)
	h.set(t, true)
	h.server.setServerConnected(false)
	require.NoError(t, h.manager.pass(t.Context()))
	require.Empty(t, h.channel.opened)
	require.Equal(t, autoSettingUp, h.status(t).GetState())

	// A pause in the middle of a step makes that step fail.
	h.server.setServerConnected(true)
	h.server.cfg.Swap.CheckArkChannels = func(context.Context) error {
		h.server.setServerConnected(false)

		return errors.New("no answer")
	}
	require.NoError(t, h.manager.pass(t.Context()))
	require.Empty(t, h.channel.opened)
	require.Equal(t, autoSettingUp, h.status(t).GetState())

	h.server.setServerConnected(true)
	h.server.cfg.Swap.CheckArkChannels = func(context.Context) error {
		return nil
	}
	require.NoError(t, h.manager.pass(t.Context()))
	require.Len(t, h.channel.opened, 1)
}

// TestHostStartsChannelsInForeground verifies that a host-driven wallet leaves
// channels alone until the app is first shown, starts them once, and then looks
// at the automatic channel each time the app returns.
func TestHostStartsChannelsInForeground(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	srv := h.server
	srv.arkChannelAuto = nil
	srv.cfg.HostDrivenIngress = true
	srv.cfg.DurableRoundRuntime = true
	srv.cfg.Swap.ArkChannelMailbox = struct {
		mailboxpb.MailboxServiceClient
	}{}
	srv.walletServicesReady = make(chan struct{})
	close(srv.walletServicesReady)
	srv.daemonReady = make(chan struct{})
	srv.hostController = newWindowTestController(t, &windowTestIngress{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv.runCtx = ctx

	require.NoError(t, srv.finishWalletStartup(ctx))
	require.NoError(t, srv.SetHostForeground(ctx, false))
	require.Nil(t, srv.getArkChannelAutoManager())
	require.Nil(t, srv.arkChannelStart)

	require.NoError(t, srv.SetHostForeground(ctx, true))
	manager := srv.getArkChannelAutoManager()
	require.NotNil(t, manager)
	require.NotNil(t, srv.arkChannelStart)

	// Stop the manager, so that the next request stays visible.
	cancel()
	srv.arkChannelStartupWg.Wait()
	require.NoError(t, srv.SetHostForeground(t.Context(), true))
	require.Same(t, manager, srv.getArkChannelAutoManager())
	require.Len(t, manager.wake, 1)
}

// TestAutoChannelTurnsOff verifies that turning the setting off waits for the
// current channel and only then hands control back, and that turning it on in
// between wins.
func TestAutoChannelTurnsOff(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.fund(t, 100_000)
	h.set(t, true)
	id := h.addChannel(t)
	got := h.set(t, false)
	require.False(t, got.GetEnabled())
	require.Equal(t, autoTurningOff, got.GetState())

	h.restart()
	require.NoError(t, h.manager.pass(t.Context()))
	require.Equal(t, autoTurningOff, h.status(t).GetState())

	h.failChannel(t, id)
	require.NoError(t, h.manager.pass(t.Context()))
	mode, err := h.server.arkChannelStore.Mode(t.Context())
	require.NoError(t, err)
	require.Equal(t, arkchannel.ModeManual, mode)
	require.Empty(t, h.channel.opened)
}

// TestAutoChannelReadsActiveChannel verifies the forced exit height, which
// comes from the stored source VTXO, and that a channel close goes to the
// controller.
func TestAutoChannelReadsActiveChannel(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.fund(t, 100_000)
	coins, err := h.coins.ListLiveVTXOs(t.Context())
	require.NoError(t, err)
	terms := testPrePONRTerms(t)
	record := arkchannel.Record{Snapshot: arkchannel.Snapshot{
		Phase: arkchannel.PhaseActive, Terms: terms,
		Source: &arkchannel.VTXOBinding{
			OutPoint: coins[0].Outpoint,
		},
	}}

	channel, err := h.manager.channel(t.Context(), record)
	require.NoError(t, err)
	require.Equal(
		t, int32(autoTestHeight+2_016-576-40), channel.exitHeight,
	)
	require.Nil(t, channel.spendable)

	// A channel that is still reconnecting must not look used up.
	h.channel.funds = map[arkchannel.ID]lnruntime.ClientFunds{
		terms.ID: {
			Total: 9_000,
		},
	}
	channel, err = h.manager.channel(t.Context(), record)
	require.NoError(t, err)
	require.Nil(t, channel.spendable)

	h.channel.funds[terms.ID] = lnruntime.ClientFunds{
		Total: 9_000, Spendable: 8_000, Linked: true,
	}
	channel, err = h.manager.channel(t.Context(), record)
	require.NoError(t, err)
	require.Equal(t, btcutil.Amount(8_000), *channel.spendable)

	require.NoError(
		t,
		h.manager.act(
			t.Context(), autoChannelPlan{
				close: &terms.ID,
			},
		),
	)
	require.Equal(t, []arkchannel.ID{terms.ID}, h.channel.closed)
}

// TestAutoChannelKnowsNextCoins verifies that a wallet with a channel still
// reads what the next one could be funded with. Replacing a used-up channel
// depends on it.
func TestAutoChannelKnowsNextCoins(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.fund(t, 100_000)
	h.addChannel(t)
	view, err := h.manager.view(t.Context(), arkchannel.ModeAutomatic)
	require.NoError(t, err)
	require.Len(t, view.channels, 1)
	require.Len(t, view.coins, 1)
	require.Equal(
		t, btcutil.Amount(99_000), planNewChannel(view).open,
	)
}

// TestAutoChannelUnavailable verifies what an app sees when channels cannot
// work, so that it can hide the setting.
func TestAutoChannelUnavailable(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.refused = status.Error(codes.FailedPrecondition, "no channels")
	require.False(t, h.status(t).GetAvailable())
	_, err := h.rpc.SetAutomaticChannel(
		t.Context(), &arkchannelrpc.SetAutomaticChannelRequest{
			Enabled: true,
		},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// The backing fee could not lift a small hub payout to this minimum.
	h.refused = nil
	require.True(t, h.status(t).GetAvailable())
	h.server.storeOperatorTerms(&types.OperatorTerms{
		MinVTXOAmount: arkchannel.DefaultBackingFee + 1,
	})
	require.False(t, h.status(t).GetAvailable())

	// This daemon does not admit channels, so it needs no manager to say
	// so.
	h.server.cfg.Swap.ArkChannelsEnabled = false
	h.server.arkChannelAuto = nil
	got := h.status(t)
	require.False(t, got.GetAvailable())
	require.Equal(t, autoOff, got.GetState())

	// Channels are allowed, but the wallet has not started yet.
	h.server.cfg.Swap.ArkChannelsEnabled = true
	_, err = h.rpc.GetAutomaticChannel(
		t.Context(), &arkchannelrpc.GetAutomaticChannelRequest{},
	)
	require.Equal(t, codes.Unavailable, status.Code(err))
}
