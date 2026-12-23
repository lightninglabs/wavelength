//go:build wavewalletrpc && swapruntime

package swapwallet

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/db/sqlc"
	"github.com/lightninglabs/wavelength/rpc/swapclientrpc"
	"github.com/lightninglabs/wavelength/rpc/wavewalletrpc"
	"github.com/lightninglabs/wavelength/waved"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// channelQuoteTimeout bounds the hub round trip in PrepareSend. A slow
	// hub costs the user this long once, and then a swap is quoted.
	channelQuoteTimeout = 3 * time.Second

	// defaultChannelRetry is the pause before the next try to finish a
	// payment, for example while the channel runtime starts.
	defaultChannelRetry = 5 * time.Second
)

// ChannelPayments pays Lightning invoices from the wallet's own Ark channel.
// *waved.RPCServer implements it.
type ChannelPayments interface {
	// QuoteArkChannelPayment prices an invoice and reserves nothing. Any
	// error means that the channel cannot pay the invoice now.
	QuoteArkChannelPayment(ctx context.Context,
		paymentRequest string) (waved.LightningPaymentQuote, error)

	// PayArkChannelInvoice pays an invoice and waits for the preimage. An
	// error does not prove that the payment failed.
	PayArkChannelInvoice(ctx context.Context, paymentRequest string,
		maxFee btcutil.Amount) (waved.LightningPaymentResult, error)

	// ResolveArkChannelPayment waits for the outcome of an earlier payment.
	// Only waved.ErrLightningPaymentFailed proves that no money moved.
	ResolveArkChannelPayment(ctx context.Context,
		paymentRequest string) (waved.LightningPaymentResult, error)

	// ListArkChannelPayouts returns what closing the wallet's channels
	// would give back. It is empty if the wallet may not close them.
	ListArkChannelPayouts(ctx context.Context) (
		[]waved.ArkChannelPayout,
		error,
	)

	// FreeWalletFunds closes the wallet's channel if its VTXOs do not cover
	// amount, and waits until the money is there.
	FreeWalletFunds(ctx context.Context, amount btcutil.Amount) error
}

// quoteChannel returns a price if a channel can pay the invoice, and nil if a
// swap must. It fails only for an invoice that a channel is paying or has paid.
func (r *router) quoteChannel(ctx context.Context, invoice, paymentHash string,
	maxFeeSat uint64) (*waved.LightningPaymentQuote, error) {

	// Without a store there is no durable record of who pays the invoice.
	if r.deps.ChannelPayments == nil || r.deps.ActivityStore == nil {
		return nil, nil
	}
	row, err := r.deps.ActivityStore.GetEntry(ctx, paymentHash)
	if err == nil {

		// Only the first payment of an invoice uses a channel. A later
		// attempt is a swap, unless the channel payment still counts.
		return nil, checkChannelRow(row)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("look up earlier payment: %w", err)
	}

	quoteCtx, cancel := context.WithTimeout(ctx, channelQuoteTimeout)
	defer cancel()
	quote, err := r.deps.ChannelPayments.QuoteArkChannelPayment(
		quoteCtx, invoice,
	)
	if err != nil {
		r.deps.resolveLog().DebugS(ctx, "Quoting a swap, the channel "+
			"cannot pay",
			slog.String("payment_hash", paymentHash),
			slog.String("reason", err.Error()),
		)

		return nil, nil
	}
	if maxFeeSat > 0 && uint64(quote.Fee) > maxFeeSat {
		return nil, nil
	}

	return &quote, nil
}

// lockInvoice makes Send calls for one invoice take turns, and refuses the
// invoice if a channel owns its payment. PrepareSend checks that too, but its
// preview may be minutes old by the time the user sends.
func (r *router) lockInvoice(ctx context.Context, paymentHash string) (func(),
	error) {

	unlock, err := r.invoiceSends.lock(ctx, paymentHash)
	if err != nil || r.deps.ActivityStore == nil {
		return unlock, err
	}
	row, err := r.deps.ActivityStore.GetEntry(ctx, paymentHash)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return unlock, nil

	case err != nil:
		err = fmt.Errorf("look up earlier payment: %w", err)

	default:
		err = checkChannelRow(row)
	}
	if err != nil {
		unlock()

		return nil, err
	}

	return unlock, nil
}

// checkChannelRow refuses to pay an invoice again while a channel still owns
// it. Swaps refuse a known payment hash themselves, but know nothing of
// channels.
func checkChannelRow(row sqlc.ActivityEntry) error {
	entry, err := rowToWalletEntry(row)
	if err != nil {
		return err
	}
	if !paidByChannel(entry) {
		return nil
	}

	switch entry.GetStatus() {
	case wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING:
		return status.Error(
			codes.AlreadyExists, "invoice is already being paid",
		)

	case wavewalletrpc.EntryStatus_ENTRY_STATUS_COMPLETE:
		return status.Error(
			codes.AlreadyExists, "invoice is already paid",
		)

	default:
		return nil
	}
}

// paidByChannel reports whether a channel owns the payment behind a row.
func paidByChannel(entry *wavewalletrpc.WalletEntry) bool {
	return entry.GetRequest().GetLightningInvoice().GetRail() ==
		wavewalletrpc.SendRail_SEND_RAIL_CHANNEL
}

// channelSendEntry builds the pending row of a channel payment. The fee stays
// empty until it is paid, because a swap that takes over charges its own. The
// cap holds for that swap as well.
func channelSendEntry(intent *preparedSendIntent,
	maxFeeSat uint64) *wavewalletrpc.WalletEntry {

	now := nowUnix()

	return &wavewalletrpc.WalletEntry{
		Id:        intent.paymentHash,
		Kind:      wavewalletrpc.EntryKind_ENTRY_KIND_SEND,
		Status:    wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING,
		AmountSat: -int64(intent.amountSat),
		Counterparty: truncate(
			intent.invoice, truncatedCounterpartyLen,
		),
		CreatedAtUnix: now,
		UpdatedAtUnix: now,
		Note:          entryNote(intent.note, intent.invoice),
		Request: &wavewalletrpc.WalletEntryRequest{
			Request: &wavewalletrpc.WalletEntryRequest_LightningInvoice{
				LightningInvoice: &wavewalletrpc.
					LightningInvoiceRequest{
					Invoice:     intent.invoice,
					PaymentHash: intent.paymentHash,
					Rail: wavewalletrpc.
						SendRail_SEND_RAIL_CHANNEL,
					MaxFeeSat: maxFeeSat,
				},
			},
		},
		Progress: &wavewalletrpc.WalletEntryProgress{
			Phase: wavewalletrpc.
				WalletEntryPhase_WALLET_ENTRY_PHASE_SETTLING,
			PhaseLabel:  "settling",
			PaymentHash: intent.paymentHash,
		},
	}
}

// prepareChannelInvoice stores a quoted channel payment for a later Send.
func (r *router) prepareChannelInvoice(invoice, description string,
	quote waved.LightningPaymentQuote,
	req *wavewalletrpc.PrepareSendRequest) (
	*wavewalletrpc.PrepareSendResponse, error) {

	intent := &preparedSendIntent{
		kind:         preparedSendChannel,
		invoice:      invoice,
		paymentHash:  quote.PaymentHash.String(),
		amountSat:    uint64(quote.Amount),
		note:         req.GetNote(),
		maxFeeSat:    req.GetMaxFeeSat(),
		quotedFeeSat: uint64(quote.Fee),
	}
	if _, err := r.intents.put(intent); err != nil {
		return nil, err
	}

	return prepareResponseFromIntent(intent, prepareSendPreview{
		rail: wavewalletrpc.SendRail_SEND_RAIL_CHANNEL,
		quoteStatus: wavewalletrpc.
			SendQuoteStatus_SEND_QUOTE_STATUS_COMPLETE,
		amountSat:               int64(quote.Amount),
		expectedFeeSat:          int64(quote.Fee),
		feeKnown:                true,
		expectedTotalOutflowSat: int64(quote.Amount + quote.Fee),
		totalOutflowKnown:       true,
		destinationSummary:      truncate(invoice, 32),
		invoiceDescription:      description,
		paymentHash:             intent.paymentHash,
	}), nil
}

// sendChannelIntent records a pending row and pays in the background. The row
// is durable before the payment starts, so a restart can always finish it.
func (r *router) sendChannelIntent(ctx context.Context,
	intent *preparedSendIntent) (*wavewalletrpc.SendResponse, error) {

	unlock, err := r.lockInvoice(ctx, intent.paymentHash)
	if err != nil {
		return nil, err
	}
	defer unlock()

	// The user confirmed the quoted fee, so without an explicit cap that is
	// the most this payment may cost, on either rail. If the price has
	// moved since, the payment fails and the user sees a new quote.
	maxFee := intent.maxFeeSat
	if maxFee == 0 {
		maxFee = intent.quotedFeeSat
	}

	// A swap reads a cap of zero as its own default, so a free quote is
	// stored as the smallest cap there is.
	entry := channelSendEntry(intent, max(maxFee, 1))
	err = r.runtime.startChannelSend(
		context.WithoutCancel(ctx), entry, btcutil.Amount(maxFee),
	)
	if err != nil {
		return nil, err
	}

	return &wavewalletrpc.SendResponse{
		Entry:           entry,
		ActualAmountSat: int64(intent.amountSat),
	}, nil
}

// startChannelSend claims the payment hash by creating its row, and then starts
// the worker that pays. The claim fails if any payment already has the hash.
// The caller holds the invoice lock.
func (r *Runtime) startChannelSend(ctx context.Context,
	entry *wavewalletrpc.WalletEntry, maxFee btcutil.Amount) error {

	// The startup scan waits here, so it sees either no row or a row that
	// already has its worker.
	r.channelSendMu.Lock()
	defer r.channelSendMu.Unlock()

	_, err := r.deps.ActivityStore.GetEntry(ctx, entry.GetId())
	if err == nil {
		return status.Error(
			codes.AlreadyExists, "invoice already has a payment",
		)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("look up earlier payment: %w", err)
	}
	if _, err := r.projectEmitLocked(ctx, entry); err != nil {
		return fmt.Errorf("record channel payment: %w", err)
	}
	r.channelSends[entry.GetId()] = struct{}{}

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()

		invoice := entry.GetRequest().GetLightningInvoice().GetInvoice()
		result, err := r.deps.ChannelPayments.PayArkChannelInvoice(
			r.rootCtx, invoice, maxFee,
		)
		if err == nil {
			r.completeChannelSend(entry, result)

			return
		}
		r.deps.resolveLog().DebugS(r.rootCtx, "Channel payment "+
			"returned an error, checking its outcome",
			slog.String("payment_hash", entry.GetId()),
			slog.String("err", err.Error()),
		)
		r.finishChannelSend(entry)
	}()

	return nil
}

// claimChannelSend reports whether a stored payment still needs a worker, and
// if so leaves starting it to the caller.
func (r *Runtime) claimChannelSend(paymentHash string) bool {
	r.channelSendMu.Lock()
	defer r.channelSendMu.Unlock()

	if _, ok := r.channelSends[paymentHash]; ok {
		return false
	}
	r.channelSends[paymentHash] = struct{}{}

	return true
}

// resumeChannelSends finishes the channel payments that an earlier run left
// pending. It never offers a new HTLC.
func (r *Runtime) resumeChannelSends(ctx context.Context) {
	if r.deps.ChannelPayments == nil || r.deps.ActivityStore == nil {
		return
	}

	log := r.deps.resolveLog()
	pageSize := r.rehydratePageSize
	var cursor string
	for {
		rows, err := r.deps.ActivityStore.ListEntriesByKindStatus(
			ctx, int64(wavewalletrpc.EntryKind_ENTRY_KIND_SEND),
			int64(wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING),
			cursor, pageSize,
		)
		if err != nil {
			log.WarnS(ctx, "Pending channel payments not resumed; "+
				"restart the daemon to retry", err)

			return
		}
		for _, row := range rows {
			cursor = row.CanonicalID
			entry, err := rowToWalletEntry(row)
			if err != nil {
				log.WarnS(ctx, "Skipping undecodable pending "+
					"payment", err,
					slog.String("id", row.CanonicalID),
				)

				continue
			}
			if !paidByChannel(entry) ||
				!r.claimChannelSend(entry.GetId()) {

				continue
			}

			r.wg.Add(1)
			go func() {
				defer r.wg.Done()

				r.finishChannelSend(entry)
			}()
		}
		if len(rows) < int(pageSize) {
			return
		}
	}
}

// finishChannelSend waits until lnd has an outcome. A payment that moved no
// money continues as a swap in the same row, so the user sees one payment. On
// shutdown the row stays pending for the next start.
func (r *Runtime) finishChannelSend(entry *wavewalletrpc.WalletEntry) {
	invoice := entry.GetRequest().GetLightningInvoice().GetInvoice()
	for {
		result, err := r.deps.ChannelPayments.ResolveArkChannelPayment(
			r.rootCtx, invoice,
		)
		if err == nil {
			r.completeChannelSend(entry, result)

			return
		}
		if errors.Is(err, waved.ErrLightningPaymentFailed) {
			r.continueAsSwap(entry)

			return
		}

		if !r.waitChannelRetry(entry, "outcome", err) {
			return
		}
	}
}

// waitChannelRetry logs why a channel payment is not finished and pauses before
// the next try. It reports false on shutdown.
func (r *Runtime) waitChannelRetry(entry *wavewalletrpc.WalletEntry,
	step string, err error) bool {

	if r.rootCtx.Err() != nil {
		return false
	}
	r.deps.resolveLog().InfoS(r.rootCtx, "Channel payment will retry",
		slog.String("payment_hash", entry.GetId()),
		slog.String("step", step),
		slog.String("err", err.Error()),
	)

	select {
	case <-r.rootCtx.Done():
		return false

	case <-time.After(r.channelRetry):
		return true
	}
}

// completeChannelSend records the proof of payment and the fee that was paid.
func (r *Runtime) completeChannelSend(entry *wavewalletrpc.WalletEntry,
	result waved.LightningPaymentResult) {

	done := cloneWalletEntry(entry)
	done.Status = wavewalletrpc.EntryStatus_ENTRY_STATUS_COMPLETE
	done.FeeSat = int64(result.Fee)
	done.UpdatedAtUnix = nowUnix()
	done.Progress = &wavewalletrpc.WalletEntryProgress{
		Phase: wavewalletrpc.
			WalletEntryPhase_WALLET_ENTRY_PHASE_CONFIRMED,
		PhaseLabel:  "confirmed",
		PaymentHash: entry.GetId(),
		Preimage:    result.Preimage.String(),
	}
	r.projectAndEmit(context.WithoutCancel(r.rootCtx), done)
}

// continueAsSwap hands the row to the swap runtime. StartPay returns the
// existing swap for a hash it knows, so a restart in between is harmless. A
// server that already registered the channel payment refuses the swap, because
// one invoice must never have two payers. The row then fails, no money moved,
// and the user needs a new invoice.
func (r *Runtime) continueAsSwap(entry *wavewalletrpc.WalletEntry) {
	request := entry.GetRequest().GetLightningInvoice()
	start := func() (*swapclientrpc.StartPayResponse, error) {
		// A swap spends VTXOs, and the money is still in the channel.
		maxFee := min(request.GetMaxFeeSat(), btcutil.MaxSatoshi)
		amount := btcutil.Amount(-entry.GetAmountSat()) +
			btcutil.Amount(maxFee)
		if err := r.deps.freeFunds(r.rootCtx, amount); err != nil {
			return nil, err
		}

		return r.deps.SwapService.StartPay(
			r.rootCtx, &swapclientrpc.StartPayRequest{
				Invoice:   request.GetInvoice(),
				MaxFeeSat: request.GetMaxFeeSat(),
			},
		)
	}

	// A failed row is final, so an unreachable server must not fail it.
	resp, err := start()
	for err != nil && isTransientSwapErr(err) {
		if !r.waitChannelRetry(entry, "swap", err) {
			return
		}
		resp, err = start()
	}
	if err == nil {
		// The swap monitor owns the row from here. Its request has no
		// rail, which releases the channel's claim.
		r.projectAndEmit(
			context.WithoutCancel(r.rootCtx),
			swapEntryFromSummary(
				resp.GetSwap(), entry.GetNote(),
				request.GetInvoice(),
				wavewalletrpc.EntryKind_ENTRY_KIND_SEND,
			),
		)

		return
	}
	if r.rootCtx.Err() != nil {
		return
	}

	failed := cloneWalletEntry(entry)
	failed.Status = wavewalletrpc.EntryStatus_ENTRY_STATUS_FAILED
	failed.UpdatedAtUnix = nowUnix()
	failed.FailureReason = err.Error()
	failed.FailureCode = failureCodePtr(
		wavewalletrpc.EntryFailureCode_ENTRY_FAILURE_CODE_FAILED,
	)
	failed.Progress = &wavewalletrpc.WalletEntryProgress{
		Phase: wavewalletrpc.
			WalletEntryPhase_WALLET_ENTRY_PHASE_FAILED,
		PhaseLabel:  "failed",
		PaymentHash: entry.GetId(),
	}
	r.projectAndEmit(context.WithoutCancel(r.rootCtx), failed)
}
