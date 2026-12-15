//go:build wavewalletrpc && swapruntime

package swapwallet

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/rpc/swapclientrpc"
	"github.com/lightninglabs/wavelength/rpc/wavewalletrpc"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fundInvoiceWallet gives a quote one live Bitcoin input. The operator's
// minimum is deliberately higher than dust to exercise both constraints.
func fundInvoiceWallet(rpc *fakeRPCServer, amount int64) {
	rpc.getInfoResp = &waverpc.GetInfoResponse{
		ServerInfo: &waverpc.ServerInfo{
			DustLimit:        354,
			MinVtxoAmountSat: 1000,
		},
	}
	rpc.listVTXOsResp = &waverpc.ListVTXOsResponse{
		Vtxos: []*waverpc.VTXO{{
			Outpoint:  "funding:0",
			Status:    waverpc.VTXOStatus_VTXO_STATUS_LIVE,
			AmountSat: amount,
		}},
	}
}

// TestPrepareInvoiceFunds replays the reported fee shortfall, exact spend
// and rejected change. A rejected quote must never leave a usable intent.
func TestPrepareInvoiceFunds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		amount     uint64
		amountless bool
		asset      bool
		wantError  string
	}{
		{
			name:      "fee exceeds balance",
			amount:    2500,
			wantError: "2508 sat",
		},
		{
			name:   "exact spend",
			amount: 2492,
		},
		{
			name:      "small change",
			amount:    2000,
			wantError: "minimum change",
		},
		{
			name:   "change at minimum",
			amount: 1492,
		},
		{
			name:       "payer amount",
			amount:     2500,
			amountless: true,
			wantError:  "2508 sat",
		},
		{
			name:      "asset carrier",
			amount:    2500,
			asset:     true,
			wantError: "2500 sat spendable",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, swap, rpc := newRouterFixture(t)
			fundInvoiceWallet(rpc, 2500)
			if tc.asset {
				// Counting this carrier would leave 1992 sat
				// change and incorrectly pass the preview.
				list := rpc.listVTXOsResp
				list.Vtxos = append(list.Vtxos, &waverpc.VTXO{
					Status:    waverpc.VTXOStatus_VTXO_STATUS_LIVE,
					AmountSat: 2000,
					AssetRoot: "asset-root",
				})
			}

			signed := btcutil.Amount(tc.amount)
			var entered uint64
			if tc.amountless {
				signed, entered = -1, tc.amount
			}
			invoice, hash := testPreparedInvoice(
				t, signed, "coffee",
			)
			swap.quotePayResp = &swapclientrpc.QuotePayResponse{
				PaymentHash:      hash,
				InvoiceAmountSat: tc.amount,
				AmountSat:        tc.amount + 8,
				FeeSat:           8,
				SettlementType: swapclientrpc.
					SwapSettlementType_SWAP_SETTLEMENT_TYPE_LIGHTNING,
			}
			req := &wavewalletrpc.PrepareSendRequest{
				Destination: &wavewalletrpc.PrepareSendRequest_Invoice{
					Invoice: invoice,
				},
				AmtSat: entered,
			}
			resp, err := r.PrepareSend(t.Context(), req)
			require.Zero(t, swap.startPayCalls)
			if tc.wantError != "" {
				require.ErrorIs(t, err, ErrInsufficientFunds)
				require.ErrorContains(t, err, tc.wantError)
				require.Nil(t, resp)
				require.Zero(t, preparedIntentCount(r))

				return
			}

			require.NoError(t, err)
			require.NotEmpty(t, resp.GetSendIntentId())
			list := rpc.listVTXOsLastReq
			require.Equal(
				t, waverpc.VTXOStatus_VTXO_STATUS_LIVE,
				list.GetStatusFilter(),
			)
			require.True(t, list.GetExcludeCheckpointPsbts())
		})
	}
}

// TestPrepareInvoiceWithoutWalletDebit keeps credit-only and local previews
// independent of wallet inventory and chain backend availability.
func TestPrepareInvoiceWithoutWalletDebit(t *testing.T) {
	t.Parallel()

	for _, local := range []bool{false, true} {
		r, swap, rpc := newRouterFixture(t)
		invoice, hash := testPreparedInvoice(t, 500, "coffee")
		rpc.getInfoErr = errors.New("chain unavailable")
		rpc.listVTXOsErr = errors.New("inventory unavailable")
		if local {
			swap.quotePayErr = status.Error(
				codes.Unimplemented, "no quote",
			)
		} else {
			swap.quotePayResp = creditOnlyQuote(
				hash, 500, 500, 0, 0,
			)
		}

		resp, err := r.PrepareSend(
			t.Context(), &wavewalletrpc.PrepareSendRequest{
				Destination: &wavewalletrpc.PrepareSendRequest_Invoice{
					Invoice: invoice,
				},
				MaxCreditSat: 500,
			},
		)
		require.NoError(t, err)
		require.NotEmpty(t, resp.GetSendIntentId())
		require.Equal(t, !local, resp.GetTotalOutflowKnown())
		require.Zero(t, rpc.listVTXOsCalls)
	}
}

// TestPrepareInvoiceMixedFunding checks that the top-up's change can
// fund the second payment and that a top-up alone still needs an input.
func TestPrepareInvoiceMixedFunding(t *testing.T) {
	t.Parallel()

	r, swap, rpc := newRouterFixture(t)
	invoice, hash := testPreparedInvoice(t, 2500, "coffee")
	req := &wavewalletrpc.PrepareSendRequest{
		Destination: &wavewalletrpc.PrepareSendRequest_Invoice{
			Invoice: invoice,
		},
		MaxCreditSat:      1000,
		MaxCreditTopupSat: 1000,
	}
	swap.quotePayResp = &swapclientrpc.QuotePayResponse{
		PaymentHash:      hash,
		InvoiceAmountSat: 2500,
		AmountSat:        1500,
		SettlementType:   swapclientrpc.SwapSettlementType_SWAP_SETTLEMENT_TYPE_MIXED,
		CreditQuote: &swapclientrpc.CreditQuote{
			CreditShortfallSat: 1000,
			CreditTopupSat:     1000,
			ArkFundingSat:      1500,
		},
	}
	fundInvoiceWallet(rpc, 2500)
	resp, err := r.PrepareSend(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, int64(2500), resp.GetExpectedTotalOutflowSat())

	swap.quotePayResp = creditOnlyQuote(hash, 2500, 1500, 1000, 1000)
	req.MaxCreditSat = 2500
	rpc.listVTXOsResp = nil
	_, err = r.PrepareSend(t.Context(), req)
	require.ErrorIs(t, err, ErrInsufficientFunds)

	rpc.listVTXOsErr = errors.New("inventory unavailable")
	_, err = r.PrepareSend(t.Context(), req)
	require.ErrorIs(t, err, rpc.listVTXOsErr)
	require.NotErrorIs(t, err, ErrInsufficientFunds)

	// Missing policy cannot be interpreted as a zero change floor.
	rpc.listVTXOsErr = nil
	rpc.getInfoResp = &waverpc.GetInfoResponse{}
	_, err = r.PrepareSend(t.Context(), req)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.ErrorContains(t, err, "operator terms")
	require.NotErrorIs(t, err, ErrSwapBackendUnavailable)
}
