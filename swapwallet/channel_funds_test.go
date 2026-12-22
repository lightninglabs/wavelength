//go:build wavewalletrpc && swapruntime

package swapwallet

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/rpc/swapclientrpc"
	"github.com/lightninglabs/wavelength/rpc/wavewalletrpc"
	"github.com/lightninglabs/wavelength/waved"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestSendUsesChannelFunds verifies that a preview counts the money a close
// would give back, and that Send frees it before anything spends it.
func TestSendUsesChannelFunds(t *testing.T) {
	t.Parallel()

	const (
		payout = 100_400
		coin   = 5_000
		fee    = 210
	)
	onchain := func(amount uint64,
		sweep bool) *wavewalletrpc.PrepareSendRequest {

		return &wavewalletrpc.PrepareSendRequest{
			Destination: &wavewalletrpc.
				PrepareSendRequest_OnchainAddress{
				OnchainAddress: "bcrt1qaddr",
			},
			AmtSat: amount, SweepAll: sweep,
		}
	}
	invoice, hash := testPreparedInvoice(t, 12_345, "coffee")

	tests := []struct {
		name    string
		request *wavewalletrpc.PrepareSendRequest

		// noPayout empties the channel, so only the coin is left.
		noPayout  bool
		wantError error
		outflow   int64
		freed     btcutil.Amount
		outpoints []string
	}{
		{
			name: "swap",
			request: &wavewalletrpc.PrepareSendRequest{
				Destination: &wavewalletrpc.
					PrepareSendRequest_Invoice{
					Invoice: invoice,
				},
			},
			outflow: 12_345 + fee, freed: 12_345 + fee,
		},
		{
			name: "swap without a channel",
			request: &wavewalletrpc.PrepareSendRequest{
				Destination: &wavewalletrpc.
					PrepareSendRequest_Invoice{
					Invoice: invoice,
				},
			},
			noPayout: true, wantError: ErrInsufficientFunds,
		},
		{
			// The payout is the largest coin, and has no outpoint.
			name: "on chain", request: onchain(50_000, false),
			outflow: 50_000 + fee, freed: 50_000 + 354,
		},
		{
			name:    "on chain without a channel",
			request: onchain(50_000, false), noPayout: true,
			wantError: ErrAmountRequired,
		},
		{
			// The channel can stay open. Send still asks, because
			// the coin may be gone by then.
			name: "on chain from a coin", request: onchain(
				3_000, false,
			),
			outflow: 3_000 + fee, freed: 3_000 + 354,
			outpoints: []string{
				"funding:0",
			},
		},
		{
			name: "sweep", request: onchain(0, true),
			outflow: payout + coin, freed: btcutil.MaxSatoshi,
			outpoints: []string{
				"funding:0",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			r, swap, rpc := newRouterFixture(t)
			fundInvoiceWallet(rpc, coin)
			rpc.getInfoResp.BlockHeight = 1_000
			rpc.listVTXOsResp.Vtxos[0].BatchExpiry = 1_200
			rpc.estimateFeeResp = &waverpc.EstimateFeeResponse{
				TotalFeeSat: fee,
			}
			if test.request.GetSweepAll() {
				rpc.estimateFeeResp.TotalFeeSat = fee / 2
			}
			rpc.sendOnChainResp = &waverpc.SendOnChainResponse{}
			swap.quotePayResp = &swapclientrpc.QuotePayResponse{
				PaymentHash:      hash,
				InvoiceAmountSat: 12_345,
				AmountSat:        12_345 + fee,
				FeeSat:           fee,
			}
			swap.startPayResp = &swapclientrpc.StartPayResponse{
				Swap: &swapclientrpc.SwapSummary{
					PaymentHash: hash,
				},
			}
			channel := &fakeChannelPayments{
				payouts: []waved.ArkChannelPayout{{
					Amount: payout, BatchExpiry: 1_200,
				}},
			}
			if test.noPayout {
				channel.payouts = nil
			}
			channel.onFree = func() error {
				require.Zero(t, swap.startPayCalls)
				require.Zero(t, rpc.sendOnChainCalls)

				return nil
			}
			r.deps.ChannelPayments = channel

			resp, err := r.PrepareSend(t.Context(), test.request)
			require.ErrorIs(t, err, test.wantError)
			require.Empty(t, channel.freed)
			if test.wantError != nil {
				return
			}
			require.Equal(
				t, test.outflow,
				resp.GetExpectedTotalOutflowSat(),
			)
			require.Equal(
				t, int64(fee), resp.GetExpectedFeeSat(),
			)
			require.True(t, resp.GetFeeKnown())
			require.Equal(
				t, test.outpoints, resp.GetSelectedOutpoints(),
			)

			_, err = sendPrepared(t, r, resp)
			require.NoError(t, err)
			require.Equal(
				t, []btcutil.Amount{test.freed}, channel.freed,
			)
			require.Equal(
				t, 1, swap.startPayCalls+rpc.sendOnChainCalls,
			)
		})
	}
}

// TestSendStopsWithoutChannelFunds verifies that a send neither reports a
// smaller balance nor spends anything while the channel cannot be read or
// closed.
func TestSendStopsWithoutChannelFunds(t *testing.T) {
	t.Parallel()

	r, _, rpc := newRouterFixture(t)
	fundInvoiceWallet(rpc, 5_000)
	unavailable := status.Error(codes.Unavailable, "channel is starting")
	channel := &fakeChannelPayments{payoutsErr: unavailable}
	r.deps.ChannelPayments = channel
	request := &wavewalletrpc.PrepareSendRequest{
		Destination: &wavewalletrpc.PrepareSendRequest_OnchainAddress{
			OnchainAddress: "bcrt1qaddr",
		},
		SweepAll: true,
	}
	_, err := r.PrepareSend(t.Context(), request)
	require.Equal(t, codes.Unavailable, status.Code(err))

	channel.payoutsErr = nil
	resp, err := r.PrepareSend(t.Context(), request)
	require.NoError(t, err)
	channel.onFree = func() error { return unavailable }
	_, err = sendPrepared(t, r, resp)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Zero(t, rpc.sendOnChainCalls)
}

// TestBalanceListsChannelPayouts verifies that a caller can size a full send
// from the balance, and learns when a channel cannot say yet.
func TestBalanceListsChannelPayouts(t *testing.T) {
	t.Parallel()

	svc, _, rpc := newServiceFixture(t)
	rpc.getBalanceResp = &waverpc.GetBalanceResponse{ArkChannelSat: 99_600}
	channel := &fakeChannelPayments{
		payouts: []waved.ArkChannelPayout{
			{
				Amount: 99_000,
			},
		},
	}
	svc.deps.ChannelPayments = channel
	resp, err := svc.Balance(t.Context(), &wavewalletrpc.BalanceRequest{})
	require.NoError(t, err)
	require.Equal(t, []int64{99_000}, resp.GetChannelPayoutsSat())
	require.False(t, resp.GetChannelIncomplete())

	channel.payouts = nil
	channel.payoutsErr = status.Error(codes.Unavailable, "starting")
	resp, err = svc.Balance(t.Context(), &wavewalletrpc.BalanceRequest{})
	require.NoError(t, err)
	require.Equal(t, int64(99_600), resp.GetChannelSat())
	require.Empty(t, resp.GetChannelPayoutsSat())
	require.True(t, resp.GetChannelIncomplete())
}
