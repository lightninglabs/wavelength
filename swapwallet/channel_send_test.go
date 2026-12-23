//go:build wavewalletrpc && swapruntime

package swapwallet

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/lightninglabs/wavelength/rpc/swapclientrpc"
	"github.com/lightninglabs/wavelength/rpc/wavewalletrpc"
	"github.com/lightninglabs/wavelength/waved"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	channelTestAmount = 1_000
	channelTestFee    = 3
)

// channelOutcome is one scripted answer about a payment.
type channelOutcome struct {
	result waved.LightningPaymentResult
	err    error
}

// fakeChannelPayments answers from channels, so that a test decides when a
// payment ends. An unanswered call blocks until the daemon stops.
type fakeChannelPayments struct {
	quoteErr error
	fee      btcutil.Amount
	quotes   int
	hash     string

	pays     chan btcutil.Amount
	paid     chan channelOutcome
	resolved chan channelOutcome

	// payouts is what a close gives back, and freed collects the amounts
	// that sends asked for. onFree, when set, runs on each of them.
	payouts    []waved.ArkChannelPayout
	payoutsErr error
	freed      []btcutil.Amount
	onFree     func() error
}

// ListArkChannelPayouts returns the scripted payouts.
func (f *fakeChannelPayments) ListArkChannelPayouts(context.Context) (
	[]waved.ArkChannelPayout, error) {

	return f.payouts, f.payoutsErr
}

// FreeWalletFunds records the request.
func (f *fakeChannelPayments) FreeWalletFunds(_ context.Context,
	amount btcutil.Amount) error {

	f.freed = append(f.freed, amount)
	if f.onFree != nil {
		return f.onFree()
	}

	return nil
}

func (f *fakeChannelPayments) QuoteArkChannelPayment(context.Context, string) (
	waved.LightningPaymentQuote, error) {

	f.quotes++
	if f.quoteErr != nil {
		return waved.LightningPaymentQuote{}, f.quoteErr
	}
	hash, err := lntypes.MakeHashFromStr(f.hash)

	return waved.LightningPaymentQuote{
		PaymentHash: hash,
		Amount:      channelTestAmount,
		Fee:         f.fee,
	}, err
}

func (f *fakeChannelPayments) PayArkChannelInvoice(ctx context.Context,
	_ string, maxFee btcutil.Amount) (waved.LightningPaymentResult, error) {

	f.pays <- maxFee

	return awaitOutcome(ctx, f.paid)
}

func (f *fakeChannelPayments) ResolveArkChannelPayment(ctx context.Context,
	_ string) (waved.LightningPaymentResult, error) {

	return awaitOutcome(ctx, f.resolved)
}

// awaitOutcome returns the next scripted answer.
func awaitOutcome(ctx context.Context,
	outcomes chan channelOutcome) (waved.LightningPaymentResult, error) {

	select {
	case outcome := <-outcomes:
		return outcome.result, outcome.err

	case <-ctx.Done():
		return waved.LightningPaymentResult{}, ctx.Err()
	}
}

// channelSendHarness is a wallet with an activity store and a scripted channel.
type channelSendHarness struct {
	router   *router
	runtime  *Runtime
	swap     *fakeSwapService
	channel  *fakeChannelPayments
	invoice  string
	hash     string
	preimage lntypes.Preimage
}

func newChannelSendHarness(t *testing.T) *channelSendHarness {
	t.Helper()

	runtime, _, swap, _ := newDualWriteFixture(t)
	invoice, hash := testPreparedInvoice(t, channelTestAmount, "coffee")
	channel := &fakeChannelPayments{
		fee:      channelTestFee,
		hash:     hash,
		pays:     make(chan btcutil.Amount, 2),
		paid:     make(chan channelOutcome, 2),
		resolved: make(chan channelOutcome, 2),
	}
	runtime.deps.ChannelPayments = channel
	runtime.deps.ChainParams = &chaincfg.RegressionNetParams

	return &channelSendHarness{
		router:  newRouter(runtime.deps, runtime),
		runtime: runtime,
		swap:    swap,
		channel: channel,
		invoice: invoice,
		hash:    hash,

		// This is the preimage behind testPreparedInvoice.
		preimage: lntypes.Preimage{
			1,
			2,
			3,
			4,
		},
	}
}

// prepare previews the test invoice with an optional fee cap.
func (h *channelSendHarness) prepare(t *testing.T, maxFeeSat uint64) (
	*wavewalletrpc.PrepareSendResponse, error) {

	t.Helper()

	return h.router.PrepareSend(
		t.Context(), &wavewalletrpc.PrepareSendRequest{
			Destination: &wavewalletrpc.PrepareSendRequest_Invoice{
				Invoice: h.invoice,
			},
			MaxFeeSat: maxFeeSat,
		},
	)
}

// send prepares and sends the test invoice, and returns the cap that reached
// the channel.
func (h *channelSendHarness) send(t *testing.T,
	maxFeeSat uint64) btcutil.Amount {

	t.Helper()

	prepared, err := h.prepare(t, maxFeeSat)
	require.NoError(t, err)
	resp, err := sendPrepared(t, h.router, prepared)
	require.NoError(t, err)
	require.Equal(t, h.hash, resp.GetEntry().GetId())
	require.Equal(
		t, wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING,
		resp.GetEntry().GetStatus(),
	)

	// The row must exist by the time Send returns. A restart from here on
	// has to find the payment.
	require.True(t, paidByChannel(h.row(t)))

	return <-h.channel.pays
}

// row reads the stored activity row of the payment.
func (h *channelSendHarness) row(t *testing.T) *wavewalletrpc.WalletEntry {
	t.Helper()

	row, err := h.runtime.deps.ActivityStore.GetEntry(t.Context(), h.hash)
	require.NoError(t, err)
	entry, err := rowToWalletEntry(row)
	require.NoError(t, err)

	return entry
}

// awaitRow waits until the stored row satisfies the condition.
func (h *channelSendHarness) awaitRow(t *testing.T,
	done func(*wavewalletrpc.WalletEntry) bool) *wavewalletrpc.WalletEntry {

	t.Helper()
	require.Eventually(t, func() bool {
		return done(h.row(t))
	}, 5*time.Second, 5*time.Millisecond)

	return h.row(t)
}

// hasStatus matches a row by status.
func hasStatus(
	want wavewalletrpc.EntryStatus) func(*wavewalletrpc.WalletEntry) bool {

	return func(entry *wavewalletrpc.WalletEntry) bool {
		return entry.GetStatus() == want
	}
}

// settled is the outcome of a payment that reached the destination.
func (h *channelSendHarness) settled() channelOutcome {
	return channelOutcome{result: waved.LightningPaymentResult{
		Preimage: h.preimage,
		Fee:      channelTestFee,
	}}
}

// notPaid is the outcome of a payment that moved no money.
func notPaid() channelOutcome {
	return channelOutcome{err: waved.ErrLightningPaymentFailed}
}

// acceptSwap makes the swap backend take the test payment.
func (h *channelSendHarness) acceptSwap() {
	h.swap.startPayResp = &swapclientrpc.StartPayResponse{
		Swap: &swapclientrpc.SwapSummary{
			PaymentHash: h.hash,
			Direction: swapclientrpc.
				SwapDirection_SWAP_DIRECTION_PAY,
			State: swapclientrpc.
				SwapState_SWAP_STATE_CREATED,
			Pending:   true,
			AmountSat: channelTestAmount,
			Invoice:   h.invoice,
		},
	}
}

// TestPrepareSendPrefersChannel covers which invoices a channel previews and
// that every obstacle leads to a swap quote rather than an error.
func TestPrepareSendPrefersChannel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		maxFeeSat uint64
		setup     func(*channelSendHarness)
		channel   bool
	}{
		{
			name:    "channel pays",
			setup:   func(*channelSendHarness) {},
			channel: true,
		},
		{
			name:      "fee at cap",
			maxFeeSat: channelTestFee,
			setup:     func(*channelSendHarness) {},
			channel:   true,
		},
		{
			name:      "fee over cap",
			maxFeeSat: channelTestFee - 1,
			setup:     func(*channelSendHarness) {},
		},
		{
			name: "channel cannot pay",
			setup: func(h *channelSendHarness) {
				h.channel.quoteErr = errors.New("too small")
			},
		},
		{
			name: "no channel support",
			setup: func(h *channelSendHarness) {
				h.runtime.deps.ChannelPayments = nil
			},
		},
		{
			name: "no activity store",
			setup: func(h *channelSendHarness) {
				h.runtime.deps.ActivityStore = nil
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			h := newChannelSendHarness(t)
			test.setup(h)
			h.swap.quotePayErr = status.Error(
				codes.Unimplemented, "no quotes",
			)

			resp, err := h.prepare(t, test.maxFeeSat)
			require.NoError(t, err)
			if !test.channel {
				require.Equal(t, 1, h.swap.quotePayCalls)
				require.NotEqual(
					t,
					wavewalletrpc.SendRail_SEND_RAIL_CHANNEL,
					resp.GetRail(),
				)

				return
			}
			require.Zero(t, h.swap.quotePayCalls)
			require.Equal(
				t, wavewalletrpc.SendRail_SEND_RAIL_CHANNEL,
				resp.GetRail(),
			)
			require.True(t, resp.GetFeeKnown())
			require.Equal(
				t, int64(channelTestFee),
				resp.GetExpectedFeeSat(),
			)
			require.Equal(
				t, int64(channelTestAmount+channelTestFee),
				resp.GetExpectedTotalOutflowSat(),
			)
			require.Equal(t, h.hash, resp.GetPaymentHash())
			require.Equal(t, "coffee", resp.GetInvoiceDescription())
		})
	}
}

// TestChannelSendCompletes verifies the finished row and the fee cap. Without
// an explicit cap, the fee the user confirmed is the most the payment may cost.
func TestChannelSendCompletes(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		maxFeeSat uint64
		want      btcutil.Amount
	}{
		{
			0,
			channelTestFee,
		}, {
			10,
			10,
		},
	} {
		h := newChannelSendHarness(t)
		require.Equal(t, test.want, h.send(t, test.maxFeeSat))
		h.channel.paid <- h.settled()

		row := h.awaitRow(
			t, hasStatus(
				wavewalletrpc.EntryStatus_ENTRY_STATUS_COMPLETE,
			),
		)
		require.Equal(t, int64(-channelTestAmount), row.GetAmountSat())
		require.Equal(t, int64(channelTestFee), row.GetFeeSat())
		require.Equal(t, "coffee", row.GetNote())
		require.Equal(
			t, h.preimage.String(), row.GetProgress().GetPreimage(),
		)
		require.True(t, paidByChannel(row))

		h.runtime.stop()
		require.Zero(t, h.swap.startPayCalls)
	}
}

// TestChannelSendOutcomeAfterError verifies that an error from the payment call
// decides nothing. Starting a swap for a payment that had settled, or was still
// in flight, would pay twice.
func TestChannelSendOutcomeAfterError(t *testing.T) {
	t.Parallel()

	h := newChannelSendHarness(t)
	h.send(t, 0)
	h.channel.paid <- channelOutcome{err: errors.New("hub went away")}

	// The HTLC is still in flight.
	require.Never(t, func() bool {
		return h.row(t).GetStatus() !=
			wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING
	}, 50*time.Millisecond, 10*time.Millisecond)

	h.channel.resolved <- h.settled()
	h.awaitRow(
		t, hasStatus(
			wavewalletrpc.EntryStatus_ENTRY_STATUS_COMPLETE,
		),
	)
	h.runtime.stop()
	require.Zero(t, h.swap.startPayCalls)
}

// TestChannelSendContinuesAsSwap verifies that a payment that moved no money
// keeps its row, note and fee cap when a swap takes over.
func TestChannelSendContinuesAsSwap(t *testing.T) {
	t.Parallel()

	h := newChannelSendHarness(t)
	h.acceptSwap()
	h.send(t, 10)
	h.channel.paid <- channelOutcome{err: errors.New("no route")}
	h.channel.resolved <- notPaid()

	row := h.awaitRow(t, func(entry *wavewalletrpc.WalletEntry) bool {
		return !paidByChannel(entry)
	})
	require.Equal(
		t, wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING,
		row.GetStatus(),
	)
	require.Equal(t, "coffee", row.GetNote())
	require.Zero(t, row.GetFeeSat())

	h.runtime.stop()
	require.Equal(t, 1, h.swap.startPayCalls)
	require.Equal(t, h.invoice, h.swap.startPayLastReq.GetInvoice())
	require.Equal(t, uint64(10), h.swap.startPayLastReq.GetMaxFeeSat())

	// The money was in the channel, so the swap needs it back first.
	require.Equal(
		t, []btcutil.Amount{channelTestAmount + 10}, h.channel.freed,
	)
}

// TestChannelSendFallbackKeepsQuotedFee verifies that without an explicit cap a
// swap may cost no more than the fee the user saw for the channel.
func TestChannelSendFallbackKeepsQuotedFee(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		fee  btcutil.Amount
		want uint64
	}{
		{
			name: "fee",
			fee:  channelTestFee,
			want: channelTestFee,
		},

		// A swap would read zero as "use the default cap".
		{
			name: "free",
			fee:  0,
			want: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			h := newChannelSendHarness(t)
			h.channel.fee = test.fee
			h.acceptSwap()
			require.Equal(t, test.fee, h.send(t, 0))
			h.channel.paid <- channelOutcome{
				err: errors.New("no route"),
			}
			h.channel.resolved <- notPaid()
			h.awaitRow(t, func(e *wavewalletrpc.WalletEntry) bool {
				return !paidByChannel(e)
			})

			h.runtime.stop()
			require.Equal(
				t, test.want,
				h.swap.startPayLastReq.GetMaxFeeSat(),
			)
		})
	}
}

// TestChannelSendWaitsForSwapServer verifies that an unreachable swap server
// does not fail a payment that a swap can still make.
func TestChannelSendWaitsForSwapServer(t *testing.T) {
	t.Parallel()

	h := newChannelSendHarness(t)
	h.runtime.channelRetry = time.Millisecond
	h.acceptSwap()
	h.swap.startPayTransient = []error{
		status.Error(codes.Unavailable, "connection refused"),
		fmt.Errorf("start pay swap: %w", context.DeadlineExceeded),
	}
	h.send(t, 10)
	h.channel.paid <- channelOutcome{err: errors.New("no route")}
	h.channel.resolved <- channelOutcome{err: errors.New("not ready")}
	h.channel.resolved <- notPaid()

	row := h.awaitRow(t, func(entry *wavewalletrpc.WalletEntry) bool {
		return !paidByChannel(entry)
	})
	require.Equal(
		t, wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING,
		row.GetStatus(),
	)

	h.runtime.stop()
	require.Equal(t, 3, h.swap.startPayCalls)
}

// TestChannelSendFails verifies the row when neither rail can pay.
func TestChannelSendFails(t *testing.T) {
	t.Parallel()

	h := newChannelSendHarness(t)
	h.swap.startPayErr = errors.New("insufficient funds")
	h.send(t, 0)
	h.channel.paid <- channelOutcome{err: errors.New("no route")}
	h.channel.resolved <- notPaid()

	row := h.awaitRow(
		t, hasStatus(
			wavewalletrpc.EntryStatus_ENTRY_STATUS_FAILED,
		),
	)
	require.Contains(t, row.GetFailureReason(), "insufficient funds")
	require.Equal(
		t, wavewalletrpc.EntryFailureCode_ENTRY_FAILURE_CODE_FAILED,
		row.GetFailureCode(),
	)

	// The invoice can be tried again, but only as a swap.
	h.swap.quotePayErr = status.Error(codes.Unimplemented, "no quotes")
	resp, err := h.prepare(t, 0)
	require.NoError(t, err)
	require.NotEqual(
		t, wavewalletrpc.SendRail_SEND_RAIL_CHANNEL, resp.GetRail(),
	)
}

// TestChannelSendRefusesSecondPayment verifies that one invoice is paid once,
// whether the first payment is in flight or done.
func TestChannelSendRefusesSecondPayment(t *testing.T) {
	t.Parallel()

	h := newChannelSendHarness(t)

	// Both previews come before either Send, as from two open screens.
	second, err := h.prepare(t, 0)
	require.NoError(t, err)
	h.send(t, 0)

	_, err = sendPrepared(t, h.router, second)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	_, err = h.prepare(t, 0)
	require.ErrorContains(t, err, "already being paid")

	h.channel.paid <- h.settled()
	h.awaitRow(
		t, hasStatus(
			wavewalletrpc.EntryStatus_ENTRY_STATUS_COMPLETE,
		),
	)
	_, err = h.prepare(t, 0)
	require.ErrorContains(t, err, "already paid")
	require.Zero(t, h.swap.quotePayCalls)
	require.Empty(t, h.channel.pays)
}

// TestEarlierSwapPreviewCannotPayAgain verifies that a swap previewed before
// the channel was available cannot pay an invoice that the channel now pays.
func TestEarlierSwapPreviewCannotPayAgain(t *testing.T) {
	t.Parallel()

	h := newChannelSendHarness(t)
	h.acceptSwap()
	h.channel.quoteErr = errors.New("channel is reconnecting")
	h.swap.quotePayErr = status.Error(codes.Unimplemented, "no quotes")
	swap, err := h.prepare(t, 0)
	require.NoError(t, err)
	require.NotEqual(
		t, wavewalletrpc.SendRail_SEND_RAIL_CHANNEL, swap.GetRail(),
	)

	h.channel.quoteErr = nil
	h.send(t, 0)
	_, err = sendPrepared(t, h.router, swap)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	require.Zero(t, h.swap.startPayCalls)
}

// TestResumeSkipsRunningChannelSend verifies that the startup scan leaves a
// payment alone that Send has just begun.
func TestResumeSkipsRunningChannelSend(t *testing.T) {
	t.Parallel()

	h := newChannelSendHarness(t)
	h.acceptSwap()
	h.send(t, 0)

	// A second worker would consume this outcome and start a swap.
	h.channel.resolved <- notPaid()
	h.runtime.resumeChannelSends(t.Context())
	h.channel.paid <- h.settled()
	h.awaitRow(
		t, hasStatus(
			wavewalletrpc.EntryStatus_ENTRY_STATUS_COMPLETE,
		),
	)

	h.runtime.stop()
	require.Len(t, h.channel.resolved, 1)
	require.Zero(t, h.swap.startPayCalls)
}

// TestChannelSendResumesAfterRestart verifies that a restart finds the payment
// again, asks lnd for its outcome, and never offers a second HTLC.
func TestChannelSendResumesAfterRestart(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name    string
		outcome func(*channelSendHarness) channelOutcome
		done    func(*wavewalletrpc.WalletEntry) bool
		swaps   int
	}{
		{
			name:    "settled",
			outcome: (*channelSendHarness).settled,
			done: hasStatus(
				wavewalletrpc.
					EntryStatus_ENTRY_STATUS_COMPLETE,
			),
		},
		{
			name: "never started",
			outcome: func(*channelSendHarness) channelOutcome {
				return notPaid()
			},
			done: func(entry *wavewalletrpc.WalletEntry) bool {
				return !paidByChannel(entry)
			},
			swaps: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			h := newChannelSendHarness(t)
			h.acceptSwap()
			h.send(t, 10)

			// Stopping cancels the payment call. That says nothing
			// about the HTLC, so the row has to stay pending.
			h.runtime.stop()
			require.True(t, paidByChannel(h.row(t)))
			require.Equal(
				t,
				wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING,
				h.row(t).GetStatus(),
			)

			h.runtime = newRuntime(t.Context(), h.runtime.deps)
			t.Cleanup(h.runtime.stop)
			h.runtime.resumeChannelSends(t.Context())
			h.channel.resolved <- test.outcome(h)
			h.awaitRow(t, test.done)

			h.runtime.stop()
			require.Empty(t, h.channel.pays)
			require.Equal(t, test.swaps, h.swap.startPayCalls)
			if test.swaps == 1 {
				require.Equal(
					t, uint64(10),
					h.swap.startPayLastReq.GetMaxFeeSat(),
				)
			}
		})
	}
}

// TestResumeChannelSendsSkipsSwaps verifies that a pending swap is left to the
// swap runtime.
func TestResumeChannelSendsSkipsSwaps(t *testing.T) {
	t.Parallel()

	h := newChannelSendHarness(t)
	h.acceptSwap()
	h.runtime.projectAndEmit(t.Context(), swapEntryFromSummary(
		h.swap.startPayResp.GetSwap(), "", h.invoice,
		wavewalletrpc.EntryKind_ENTRY_KIND_SEND,
	))

	// Nothing will answer a resolve, so a wrongly started worker would
	// consume this outcome.
	h.channel.resolved <- h.settled()
	h.runtime.resumeChannelSends(t.Context())
	h.runtime.stop()
	require.Len(t, h.channel.resolved, 1)
}
