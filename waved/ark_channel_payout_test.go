package waved

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/lnruntime"
	mailboxpb "github.com/lightninglabs/wavelength/mailbox/pb"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// payoutTestCloseTxID is the transaction that closes the scripted channel.
var payoutTestCloseTxID = chainhash.Hash{0xc1}

// scriptedChannels lets a test move a channel through its phases without the
// signatures that the store checks.
type scriptedChannels struct {
	mu      sync.Mutex
	records []arkchannel.Record
}

// list stands in for the channel store.
func (c *scriptedChannels) list(context.Context) ([]arkchannel.Record, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]arkchannel.Record(nil), c.records...), nil
}

// setPhase moves the first channel. A closed one gets a close transaction that
// pays the wallet amount.
func (c *scriptedChannels) setPhase(phase arkchannel.Phase,
	amount btcutil.Amount) {

	c.mu.Lock()
	defer c.mu.Unlock()

	snapshot := &c.records[0].Snapshot
	snapshot.Phase = phase
	if amount > 0 {
		snapshot.CooperativeClose = &arkchannel.CooperativeClose{
			TxID: payoutTestCloseTxID,
			Proposal: arkchannel.CooperativeCloseProposal{
				ClientOutput: amount,
			},
		}
	}
}

// newPayoutHarness returns a wallet that has all of its money in one channel.
func newPayoutHarness(t *testing.T) (*autoHarness, *scriptedChannels) {
	t.Helper()

	h := newAutoHarness(t)
	h.set(t, true)

	terms := testPrePONRTerms(t)
	source := h.saveCoin(
		t, wire.OutPoint{
			Hash: chainhash.Hash{0x50},
		},
		terms.Capacity+arkchannel.DefaultBackingFee,
		vtxo.VTXOStatusSpent,
	)
	h.channel.funds = map[arkchannel.ID]lnruntime.ClientFunds{
		terms.ID: {
			Total:  source.Amount,
			Linked: true,
		},
	}
	channels := &scriptedChannels{records: []arkchannel.Record{{
		Snapshot: arkchannel.Snapshot{
			Phase: arkchannel.PhaseActive, Terms: terms,
			Source: &arkchannel.VTXOBinding{
				OutPoint: source.Outpoint,
				Amount:   source.Amount,
			},
		},
	}}}
	h.manager.records = channels.list

	return h, channels
}

// saveCoin stores a VTXO with a chosen outpoint and status.
func (h *autoHarness) saveCoin(t *testing.T, outpoint wire.OutPoint,
	amount btcutil.Amount, coinStatus vtxo.VTXOStatus) *vtxo.Descriptor {

	t.Helper()
	desc, _ := newSendOORTestVTXO(t, h.operator, 0x92, amount)
	desc.Outpoint = outpoint
	desc.BatchExpiry = autoTestHeight + 2_016

	// A new VTXO is always stored as live.
	require.NoError(t, h.coins.SaveVTXO(t.Context(), desc))
	require.NoError(
		t,
		h.coins.UpdateVTXOStatus(
			t.Context(), outpoint, coinStatus,
		),
	)

	return desc
}

// TestFreeWalletFundsCloses verifies that a send that does not fit waits for a
// channel that is still opening, closes it once, and goes on only when the
// payout is there.
func TestFreeWalletFundsCloses(t *testing.T) {
	t.Parallel()

	h, channels := newPayoutHarness(t)
	const payout = 100_400
	channels.setPhase(arkchannel.PhaseActivating, 0)
	closing := make(chan struct{})
	h.channel.onClose = func() {
		channels.setPhase(arkchannel.PhaseClosed, payout)

		// The hold must count from the end of a slow close.
		h.clock.SetTime(h.clock.Now().Add(autoChannelSendHold))
		close(closing)
	}
	rpc := &RPCServer{server: h.server}
	freed := make(chan error, 1)
	go func() {
		freed <- rpc.FreeWalletFunds(t.Context(), 50_000)
	}()

	time.Sleep(2 * autoChannelFreePoll)
	require.Empty(t, freed)
	channels.setPhase(arkchannel.PhaseActive, 0)
	<-closing

	// The channel is gone, but the money is not here yet.
	time.Sleep(2 * autoChannelFreePoll)
	require.Empty(t, freed)
	h.saveCoin(
		t, wire.OutPoint{
			Hash:  payoutTestCloseTxID,
			Index: 1,
		},
		payout,
		vtxo.VTXOStatusLive,
	)
	require.NoError(t, <-freed)
	require.Len(t, h.channel.closed, 1)

	// The manager leaves the coins to the send, and later takes over again.
	require.NoError(t, h.manager.pass(t.Context()))
	require.Empty(t, h.channel.opened)
	h.clock.SetTime(h.clock.Now().Add(autoChannelSendHold))
	require.NoError(t, h.manager.pass(t.Context()))
	require.Equal(t, []btcutil.Amount{payout - 1_000}, h.channel.opened)
}

// TestFreeWalletFundsStuckStep verifies that a send that the wallet's VTXOs can
// pay does not depend on a hub that leaves an open or close unanswered, and
// that the end of that step does not cut the send's hold short.
func TestFreeWalletFundsStuckStep(t *testing.T) {
	t.Parallel()

	h, channels := newPayoutHarness(t)
	h.fund(t, 51_000)
	h.backend.height = autoTestHeight + 2_016
	closing := make(chan struct{})
	answer := make(chan struct{})
	h.channel.onClose = func() {
		close(closing)
		<-answer
		channels.setPhase(arkchannel.PhaseClosed, 0)
	}
	passed := make(chan error, 1)
	go func() {
		passed <- h.manager.pass(t.Context())
	}()
	<-closing

	// free starts a send and lets it wait for as long as it wants to.
	free := func(amount btcutil.Amount) chan error {
		freed := make(chan error, 1)
		go func() {
			rpc := &RPCServer{server: h.server}
			freed <- rpc.FreeWalletFunds(t.Context(), amount)
		}()
		time.Sleep(2 * autoChannelFreePoll)
		require.Empty(t, freed)
		h.clock.SetTime(h.clock.Now().Add(autoChannelSendWait))

		return freed
	}
	require.NoError(t, <-free(50_000))

	// A send that needs the money of the channel still waits.
	tooLarge := free(60_000)
	time.Sleep(2 * autoChannelFreePoll)
	require.Empty(t, tooLarge)
	close(answer)
	require.NoError(t, <-passed)
	require.True(t, h.manager.backingOff())
	require.NoError(t, <-tooLarge)
}

// TestUsedUpChannelReadsHistories verifies that a used-up channel is replaced,
// which depends on the histories of the wallet's coins, also next to a healthy
// one. A healthy one alone keeps the wallet from reading them at every pass.
func TestUsedUpChannelReadsHistories(t *testing.T) {
	t.Parallel()

	h, channels := newPayoutHarness(t)
	h.fund(t, 100_000)
	id := channels.records[0].Snapshot.Terms.ID
	view, err := h.manager.view(t.Context(), arkchannel.ModeAutomatic)
	require.NoError(t, err)
	require.NotNil(t, view.coins[0].history)
	require.Equal(t, &id, planAutoChannel(view).close)

	healthy := channels.records[0]
	healthy.Snapshot.Terms.ID = arkchannel.ID{0x51}
	channels.records = append(channels.records, healthy)
	h.channel.funds[healthy.Snapshot.Terms.ID] = lnruntime.ClientFunds{
		Total: 50_000, Spendable: 50_000, Linked: true,
	}
	view, err = h.manager.view(t.Context(), arkchannel.ModeAutomatic)
	require.NoError(t, err)
	require.Equal(t, &id, planAutoChannel(view).close)

	funds := h.channel.funds[id]
	funds.Spendable = funds.Total
	h.channel.funds[id] = funds
	view, err = h.manager.view(t.Context(), arkchannel.ModeAutomatic)
	require.NoError(t, err)
	require.Nil(t, view.coins[0].history)
	require.Equal(t, autoReady, planAutoChannel(view).state)
}

// TestFreeWalletFundsKeepsChannel verifies when a send leaves the channel
// alone.
func TestFreeWalletFundsKeepsChannel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setup func(*testing.T, *autoHarness, *scriptedChannels)
		want  codes.Code
	}{
		{
			name: "other coins cover it",
			setup: func(t *testing.T, h *autoHarness,
				_ *scriptedChannels) {

				h.fund(t, 51_000)
			},
		},
		{
			// Waiting would take days, and the send can tell what
			// is missing.
			name: "money is going on chain",
			setup: func(_ *testing.T, _ *autoHarness,
				c *scriptedChannels) {

				c.setPhase(arkchannel.PhaseOnChain, 0)
			},
		},
		{
			name: "opened by hand",
			setup: func(t *testing.T, h *autoHarness,
				_ *scriptedChannels) {

				store := h.server.arkChannelStore
				require.NoError(
					t,
					store.SetMode(
						t.Context(),
						arkchannel.ModeManual,
					),
				)
			},
		},
		{
			name: "stuck while opening",
			setup: func(_ *testing.T, _ *autoHarness,
				c *scriptedChannels) {

				c.setPhase(arkchannel.PhaseNegotiating, 0)
			},
			want: codes.DeadlineExceeded,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			h, channels := newPayoutHarness(t)
			test.setup(t, h, channels)
			ctx, cancel := context.WithTimeout(
				t.Context(), 5*autoChannelFreePoll,
			)
			defer cancel()
			rpc := &RPCServer{server: h.server}
			err := rpc.FreeWalletFunds(ctx, 50_000)
			require.Equal(t, test.want, status.Code(err))
			require.Empty(t, h.channel.closed)
		})
	}
}

// TestFreeWalletFundsBeforeManager verifies that a send waits while the daemon
// has no manager yet and the automatic channel may hold the money. Every other
// wallet spends its VTXOs right away.
func TestFreeWalletFundsBeforeManager(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.server.arkChannelAuto = nil
	h.server.cfg.Swap.ArkChannelMailbox = struct {
		mailboxpb.MailboxServiceClient
	}{}
	rpc := &RPCServer{server: h.server}
	free := func(mode arkchannel.Mode) codes.Code {
		require.NoError(
			t,
			h.server.arkChannelStore.SetMode(
				t.Context(), mode,
			),
		)

		return status.Code(rpc.FreeWalletFunds(t.Context(), 50_000))
	}
	require.Equal(t, codes.OK, free(arkchannel.ModeManual))
	require.Equal(t, codes.Unavailable, free(arkchannel.ModeAutomatic))
	require.Equal(t, codes.Unavailable, free(arkchannel.ModeClosing))

	// This daemon never gets a manager, so there is nothing to wait for.
	h.server.cfg.Swap.ArkChannelMailbox = nil
	require.Equal(t, codes.OK, free(arkchannel.ModeAutomatic))
}

// TestListArkChannelPayouts verifies what a send may count on in each phase.
func TestListArkChannelPayouts(t *testing.T) {
	t.Parallel()

	const (
		funding = btcutil.Amount(101_000)
		expiry  = int32(autoTestHeight + 2_016)
	)
	tests := []struct {
		name  string
		phase arkchannel.Phase

		// hub is the hub's share, and payout the wallet's once the
		// close is signed.
		hub, payout btcutil.Amount
		arrived     bool

		// change adjusts the stored channel.
		change func(*arkchannel.Snapshot)
		want   []ArkChannelPayout
		code   codes.Code
	}{
		{
			name: "opening", phase: arkchannel.PhaseNegotiating,
			want: []ArkChannelPayout{
				{
					Amount: funding,
				},
			},
		},
		{
			// The wallet still has the coins.
			name:  "nothing reserved",
			phase: arkchannel.PhaseRequested,
			change: func(s *arkchannel.Snapshot) {
				s.Source = nil
			},
		},
		{
			// The coins may be reserved, or still in the wallet if
			// the attempt died right after it began.
			name:  "reserving",
			phase: arkchannel.PhaseRequested,
			change: func(s *arkchannel.Snapshot) {
				s.Source = nil
				s.OORPreparationStarted = true
			},
			code: codes.Unavailable,
		},
		{
			name:  "coins given back",
			phase: arkchannel.PhaseCancelling,
			change: func(s *arkchannel.Snapshot) {
				s.OORAborted = true
			},
		},
		{
			name: "never used", phase: arkchannel.PhaseActive,
			want: []ArkChannelPayout{{
				Amount: funding, BatchExpiry: expiry,
			}},
		},
		{
			name: "small hub share", phase: arkchannel.PhaseActive,
			hub: 400,
			want: []ArkChannelPayout{{
				Amount:      funding - 1_000,
				BatchExpiry: expiry,
			}},
		},
		{
			name: "large hub share", hub: 30_000,
			phase: arkchannel.PhaseCoopClosing,
			want: []ArkChannelPayout{{
				Amount: funding - 30_000, BatchExpiry: expiry,
			}},
		},
		{
			name: "payout signed", payout: 100_000,
			phase: arkchannel.PhaseCoopCloseSigned,
			want: []ArkChannelPayout{
				{
					Amount: 100_000,
				},
			},
		},
		{
			name: "payout on its way", payout: 100_000,
			phase: arkchannel.PhaseClosed,
			want: []ArkChannelPayout{
				{
					Amount: 100_000,
				},
			},
		},
		{
			name: "payout arrived", payout: 100_000, arrived: true,
			phase: arkchannel.PhaseClosed,
		},
		{
			name:  "going on chain",
			phase: arkchannel.PhaseMaterializing,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			h, channels := newPayoutHarness(t)
			channels.setPhase(test.phase, test.payout)
			if test.change != nil {
				test.change(&channels.records[0].Snapshot)
			}
			id := channels.records[0].Snapshot.Terms.ID
			h.channel.funds[id] = lnruntime.ClientFunds{
				Total: funding - test.hub,
			}
			if test.arrived {
				h.saveCoin(
					t, wire.OutPoint{
						Hash: payoutTestCloseTxID,
					}, test.payout, vtxo.VTXOStatusSpent,
				)
			}
			rpc := &RPCServer{server: h.server}
			got, err := rpc.ListArkChannelPayouts(t.Context())
			require.Equal(t, test.code, status.Code(err))
			require.Equal(t, test.want, got)

			// Channels opened by hand never close for a send.
			require.NoError(
				t,
				h.server.arkChannelStore.SetMode(
					t.Context(), arkchannel.ModeManual,
				),
			)
			got, err = rpc.ListArkChannelPayouts(t.Context())
			require.NoError(t, err)
			require.Empty(t, got)
		})
	}
}

// TestBalanceReadsAgain verifies that money which moves while the balance is
// being read does not go missing.
func TestBalanceReadsAgain(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	const payout = 100_400
	txid := chainhash.Hash{0x51}
	record := channelRecord(1, arkchannel.PhaseCoopClosing)
	list := func(context.Context) ([]arkchannel.Record, error) {
		return []arkchannel.Record{record}, nil
	}

	rpc := &RPCServer{server: h.server}
	resp := &waverpc.GetBalanceResponse{}
	reads := 0
	read := func() error {
		reads++
		err := rpc.fillVTXOBalances(t.Context(), resp)
		switch reads {
		case 1:
			settlement := &arkchannel.CooperativeClose{TxID: txid}
			record.Snapshot.Phase = arkchannel.PhaseClosed
			record.Snapshot.CooperativeClose = settlement
			record.Revision++

		case 2:
			h.saveCoin(
				t, wire.OutPoint{
					Hash: txid,
				},
				payout,
				vtxo.VTXOStatusLive,
			)
		}

		return err
	}
	require.NoError(t, h.server.readBetweenMoves(t.Context(), list, read))
	require.Equal(t, 3, reads)
	require.EqualValues(t, payout, resp.GetVtxoBalanceSat())
}

// TestAwaitedPayoutsStopsAtArrival verifies that the search does not walk
// through every channel the wallet ever closed.
func TestAwaitedPayoutsStopsAtArrival(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	closed := func(id byte) arkchannel.Record {
		record := channelRecord(id, arkchannel.PhaseClosed)
		record.Snapshot.CooperativeClose = &arkchannel.CooperativeClose{
			TxID: chainhash.Hash{
				id,
			},
		}

		return record
	}
	h.saveCoin(
		t, wire.OutPoint{
			Hash: chainhash.Hash{2},
		},
		5_000,
		vtxo.VTXOStatusForfeited,
	)

	// A channel that ended on chain has no payout to wait for.
	records := []arkchannel.Record{
		closed(1), closed(2), closed(3),
		channelRecord(4, arkchannel.PhaseClosed),
	}
	awaited, err := h.server.awaitedPayouts(t.Context(), records)
	require.NoError(t, err)
	require.Len(t, awaited, 1)
	require.Equal(
		t, arkchannel.ID{3}, awaited[0].Snapshot.Terms.ID,
	)
}
