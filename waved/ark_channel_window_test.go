package waved

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/types"
	mailboxpb "github.com/lightninglabs/wavelength/mailbox/pb"
	"github.com/lightninglabs/wavelength/serverconn"
	"github.com/lightningnetwork/lnd/clock"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
)

// TestCloseInWindow verifies that a background window closes a channel that is
// near its forced exit, and does nothing else.
func TestCloseInWindow(t *testing.T) {
	t.Parallel()

	const exit = autoTestHeight + 2_016 - 576 - 40
	tests := []struct {
		name   string
		phase  arkchannel.Phase
		height int32
		closes bool
	}{
		{
			name: "healthy", phase: arkchannel.PhaseActive,
			height: exit - autoChannelCloseLead - 1,
		},
		{
			name: "near its exit", phase: arkchannel.PhaseActive,
			height: exit - autoChannelCloseLead, closes: true,
		},
		{
			name: "closing already", height: exit,
			phase: arkchannel.PhaseCoopClosing,
		},
		{
			// The balance could fund a channel, but a new one waits
			// for the app.
			name: "no channel", phase: arkchannel.PhaseClosed,
			height: autoTestHeight,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			h, channels := newPayoutHarness(t)
			h.fund(t, 100_000)
			h.server.setServerConnected(false)
			h.backend.height = test.height
			channels.setPhase(test.phase, 0)

			require.NoError(t, h.manager.closeInWindow(t.Context()))
			require.Equal(t, test.closes, len(h.channel.closed) > 0)
			require.Empty(t, h.channel.opened)
		})
	}
}

// TestCloseInWindowFailure verifies that a close that a window could not finish
// does not make the app wait before it tries again.
func TestCloseInWindowFailure(t *testing.T) {
	t.Parallel()

	h, _ := newPayoutHarness(t)
	h.backend.height = autoTestHeight + 2_016
	h.channel.err = errors.New("no answer")
	require.Error(t, h.manager.closeInWindow(t.Context()))
	require.False(t, h.manager.backingOff())
}

// TestWindowStartsChannelsToClose verifies that a wallet that the system woke
// in the background starts its channels only if one of them has to close.
func TestWindowStartsChannelsToClose(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	srv := h.server
	srv.arkChannelAuto = nil
	srv.cfg.HostDrivenIngress = true
	srv.cfg.Swap.ArkChannelMailbox = struct {
		mailboxpb.MailboxServiceClient
	}{}
	ctx, cancel := context.WithCancel(t.Context())
	srv.runCtx = ctx
	defer srv.arkChannelStartupWg.Wait()
	defer cancel()

	// An untouched wallet, and one that has channels on but none open.
	require.NoError(t, srv.closeChannelInWindow(ctx))
	require.Nil(t, srv.getArkChannelAutoManager())
	store := srv.arkChannelStore
	require.NoError(t, store.SetMode(ctx, arkchannel.ModeAutomatic))
	require.NoError(t, srv.closeChannelInWindow(ctx))
	require.Nil(t, srv.getArkChannelAutoManager())

	// The last channel still has to end.
	h.addChannel(t)
	require.NoError(t, store.SetMode(ctx, arkchannel.ModeClosing))
	require.NoError(t, srv.closeChannelInWindow(ctx))
	require.NotNil(t, srv.getArkChannelAutoManager())
	require.NotNil(t, srv.arkChannelStart)
}

// TestMaintenanceWindowClosesChannel verifies that the close runs next to the
// window's pump, which brings in the operator's answers, and that the window
// waits for it to stop before it returns.
func TestMaintenanceWindowClosesChannel(t *testing.T) {
	t.Parallel()

	answered := make(chan struct{})
	closing := make(chan struct{})
	pumps := 0
	ingress := &windowTestIngress{}
	ingress.pump = func(context.Context) (serverconn.IngressPumpResult,
		error) {

		pumps++
		if pumps == 2 {
			<-closing
			close(answered)
		}
		if pumps == 3 {
			return serverconn.IngressPumpResult{},
				serverconn.ErrIngressNeedsForeground
		}

		return serverconn.IngressPumpResult{}, nil
	}
	controller := newWindowTestController(t, ingress)
	controller.maintain = func(context.Context) (uint32, bool, bool) {
		return 0, false, false
	}
	ended := false
	controller.closeChannel = func(ctx context.Context) {
		close(closing)
		<-answered
		<-ctx.Done()
		ended = true
	}

	result, err := controller.runWindow(t.Context(), ReceiptWindowRequest{
		WindowID: "work",
	}, false)
	require.NoError(t, err)
	require.True(t, result.NeedsForeground)
	require.True(t, ended)
}

// TestAutoChannelRegistersPayout verifies that no channel opens before the
// operator knows where its payout goes.
func TestAutoChannelRegistersPayout(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.fund(t, 100_000)
	h.set(t, true)
	h.registerErr = errors.New("no answer")
	require.ErrorIs(t, h.manager.pass(t.Context()), h.registerErr)
	require.Empty(t, h.channel.opened)

	h.registerErr = nil
	h.clock.SetTime(h.clock.Now().Add(time.Hour))
	require.NoError(t, h.manager.pass(t.Context()))
	require.Equal(t, []btcutil.Amount{99_000}, h.channel.opened)
}

// scriptLookup is a store that knows at most one receive script.
type scriptLookup struct {
	record *db.OwnedReceiveScriptRecord
}

// LookupOwnedReceiveScript returns the configured script.
func (s scriptLookup) LookupOwnedReceiveScript(context.Context, []byte) (
	*db.OwnedReceiveScriptRecord, error) {

	if s.record == nil {
		return nil, sql.ErrNoRows
	}

	return s.record, nil
}

// TestRefreshDeliveryRegistered verifies which registrations a close and an
// open can use again.
func TestRefreshDeliveryRegistered(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	server := &Server{clk: clock.NewTestClock(now)}
	terms := &types.OperatorTerms{PubKey: key.PubKey(), VTXOExitDelay: 144}
	done := fn.Some(now.Add(-time.Hour))
	soon := now.Add(arkChannelRefreshMinLife)
	later := soon.Add(time.Second)
	for name, test := range map[string]struct {
		record *db.OwnedReceiveScriptRecord
		opens  bool
		want   bool
	}{
		"unknown": {},
		"too short for a new channel": {
			opens: true,
			record: &db.OwnedReceiveScriptRecord{
				RegistrationCompletedAt: done,
				RegistrationExpiresAt: now.Add(
					arkChannelOpenMinLife,
				),
			},
		},
		"registered today": {
			opens: true, want: true,
			record: &db.OwnedReceiveScriptRecord{
				RegistrationCompletedAt: done,
				RegistrationExpiresAt: now.Add(
					defaultOORRegistrationTTL - time.Hour,
				),
			},
		},
		"valid": {
			want: true,
			record: &db.OwnedReceiveScriptRecord{
				RegistrationCompletedAt: done,
				RegistrationExpiresAt:   later,
			},
		},
		"ends soon": {
			record: &db.OwnedReceiveScriptRecord{
				RegistrationCompletedAt: done,
				RegistrationExpiresAt:   soon,
			},
		},
		"never confirmed": {
			record: &db.OwnedReceiveScriptRecord{
				RegistrationExpiresAt: later,
			},
		},
		"removed": {
			record: &db.OwnedReceiveScriptRecord{
				RegistrationCompletedAt: done,
				RegistrationExpiresAt:   later,
				UnregisteredAt:          done,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			minLife := arkChannelRefreshMinLife
			if test.opens {
				minLife = arkChannelOpenMinLife
			}
			registered, err := server.refreshDeliveryRegistered(
				t.Context(), scriptLookup{
					record: test.record,
				},
				key.PubKey(),
				terms,
				minLife,
			)
			require.NoError(t, err)
			require.Equal(t, test.want, registered)
		})
	}
}
