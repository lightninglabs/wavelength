//go:build wavewalletrpc && swapruntime

package swapwallet

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/lightninglabs/wavelength/coinselect"
	"github.com/lightninglabs/wavelength/credit"
	"github.com/lightninglabs/wavelength/rpc/swapclientrpc"
	"github.com/lightninglabs/wavelength/rpc/wavewalletrpc"
	"github.com/lightninglabs/wavelength/sdk/bolt11"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/zpay32"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// router dispatches outbound Send requests to the appropriate daemon
// subsystem based on the destination oneof. It owns no business logic of
// its own: invoice sends route through swapclientserver.StartPay (where
// the swap server transparently picks same-Ark p2p vHTLC vs real
// Lightning per PR #339), and onchain sends route through
// RPCServer.LeaveVTXOs (the existing cooperative-exit RPC, daemon.proto:91).
type router struct {
	deps    *Deps
	runtime *Runtime
	intents *preparedSendStore

	// invoiceSends holds one lock per payment hash while a Send decides who
	// pays the invoice.
	invoiceSends requestLocks
}

// newRouter constructs a router bound to the shared wallet runtime.
func newRouter(deps *Deps, runtime *Runtime) *router {
	return &router{
		deps:    deps,
		runtime: runtime,
		intents: newPreparedSendStore(),
	}
}

// PrepareSend validates an outbound payment and records the exact intent that
// a later Send call may consume.
func (r *router) PrepareSend(ctx context.Context,
	req *wavewalletrpc.PrepareSendRequest) (
	*wavewalletrpc.PrepareSendResponse, error) {

	if r == nil || r.deps == nil {
		return nil, ErrSwapBackendUnavailable
	}
	if req == nil {
		return nil, ErrInvalidDestination
	}
	if len(req.GetNote()) > maxPreparedSendNoteBytes {
		return nil, status.Errorf(codes.InvalidArgument, "note "+
			"exceeds maximum length of %d bytes",
			maxPreparedSendNoteBytes)
	}

	switch dest := req.GetDestination().(type) {
	case *wavewalletrpc.PrepareSendRequest_Invoice:
		return r.prepareInvoice(ctx, dest.Invoice, req)

	case *wavewalletrpc.PrepareSendRequest_OnchainAddress:
		return r.prepareOnchain(ctx, dest.OnchainAddress, req)

	default:
		return nil, ErrInvalidDestination
	}
}

// Send consumes a prepared send intent and dispatches it to the right backend.
func (r *router) Send(ctx context.Context, req *wavewalletrpc.SendRequest) (
	*wavewalletrpc.SendResponse, error) {

	if r == nil || r.deps == nil {
		return nil, ErrSwapBackendUnavailable
	}
	if req == nil {
		return nil, ErrInvalidSendIntent
	}

	intent, err := r.intents.consume(
		strings.TrimSpace(
			req.GetSendIntentId(),
		),
	)
	if err != nil {
		return nil, err
	}

	switch intent.kind {
	case preparedSendInvoice:
		return r.sendInvoiceIntent(ctx, intent)

	case preparedSendOnchain:
		return r.sendOnchainIntent(ctx, intent)

	case preparedSendChannel:
		return r.sendChannelIntent(ctx, intent)

	default:
		return nil, ErrInvalidSendIntent
	}
}

func (r *router) prepareInvoice(ctx context.Context, invoice string,
	req *wavewalletrpc.PrepareSendRequest) (
	*wavewalletrpc.PrepareSendResponse, error) {

	invoice = strings.TrimSpace(invoice)
	if invoice == "" {
		return nil, ErrInvalidDestination
	}

	decoded, err := decodePreparedInvoice(invoice, r.deps.ChainParams)
	if err != nil {
		return nil, err
	}

	amountSat, err := preparedInvoiceAmountSat(decoded, req.GetAmtSat())
	if err != nil {
		return nil, err
	}
	if amountSat > math.MaxInt64 {
		return nil, fmt.Errorf("%w: invoice amount exceeds int64 range",
			ErrAmountInvalid)
	}

	paymentHash := ""
	if decoded.PaymentHash != nil {
		paymentHash = hex.EncodeToString(decoded.PaymentHash[:])
	}

	description := ""
	if decoded.Description != nil {
		description = strings.TrimSpace(*decoded.Description)
	}

	if r.deps.SwapService == nil {
		return nil, ErrSwapBackendUnavailable
	}

	// A channel payment needs no VTXO and no credit, so prefer it. It is
	// optional: whenever the channel cannot pay, the swap below does.
	channelQuote, err := r.quoteChannel(
		ctx, invoice, paymentHash, req.GetMaxFeeSat(),
	)
	if err != nil {
		return nil, err
	}
	if channelQuote != nil {
		return r.prepareChannelInvoice(
			invoice, description, *channelQuote, req,
		)
	}

	quote, err := r.deps.SwapService.QuotePay(
		ctx, &swapclientrpc.QuotePayRequest{
			Invoice:      invoice,
			AmountSat:    req.GetAmtSat(),
			MaxFeeSat:    req.GetMaxFeeSat(),
			MaxCreditSat: req.GetMaxCreditSat(),
		},
	)
	if err != nil {
		if !quotePayUnavailable(err) {
			return nil, fmt.Errorf("quote pay: %w", err)
		}
	}

	intent := &preparedSendIntent{
		kind:              preparedSendInvoice,
		invoice:           invoice,
		paymentHash:       paymentHash,
		amountSat:         amountSat,
		callerAmountSat:   req.GetAmtSat(),
		note:              req.GetNote(),
		maxFeeSat:         req.GetMaxFeeSat(),
		maxCreditSat:      req.GetMaxCreditSat(),
		maxCreditTopupSat: req.GetMaxCreditTopupSat(),
		creditEarmarkSat:  req.GetMaxCreditSat(),
	}

	preview, err := prepareInvoicePreview(
		invoice, description, paymentHash, amountSat,
		req.GetMaxCreditSat(), req.GetMaxCreditTopupSat(), quote, err,
	)
	if err != nil {
		return nil, err
	}

	if err := r.checkInvoiceFunds(ctx, preview); err != nil {
		return nil, err
	}
	intent.fundingSat = btcutil.Amount(preview.expectedTotalOutflowSat)

	if quote != nil {
		// A complete quote replaces the conservative fallback earmark
		// with the exact amount this plan reserves. No credit quote
		// means the plan reserves no credit at all.
		intent.creditEarmarkSat = 0
	}
	if quote != nil && quote.GetCreditQuote() != nil {
		intent.creditPreview = preview.creditPreview
		intent.creditEarmarkSat, err = creditRequirementSat(
			preview.creditPreview.GetCreditAppliedSat(),
			preview.creditPreview.GetCreditShortfallSat(),
		)
		if err != nil {
			return nil, err
		}
	}

	if _, err := r.intents.put(intent); err != nil {
		return nil, err
	}

	return prepareResponseFromIntent(intent, preview), nil
}

// checkInvoiceFunds checks the quoted wallet debit before storing an intent.
// The snapshot reserves no inputs. Dispatch still selects and reserves them.
func (r *router) checkInvoiceFunds(ctx context.Context,
	preview prepareSendPreview) error {

	// Local previews have no final quote. Existing credit can also
	// cover the entire payment without touching the wallet.
	if !preview.totalOutflowKnown || preview.expectedTotalOutflowSat == 0 {
		return nil
	}

	rpc := r.deps.RPCServer
	if rpc == nil {
		return ErrSwapBackendUnavailable
	}

	info, err := rpc.GetInfo(ctx, &waverpc.GetInfoRequest{})
	if err != nil {
		return fmt.Errorf("read funding policy: %w", err)
	}

	// A swap quote can succeed before the daemon has cached the Ark
	// operator's terms. Never assume a zero change floor in that case.
	terms := info.GetServerInfo()
	if terms == nil {
		return status.Error(
			codes.Unavailable, "operator terms unavailable, "+
				"reconnect to check invoice funding",
		)
	}

	floor := max(terms.GetDustLimit(), terms.GetMinVtxoAmountSat())
	if floor > math.MaxInt64 {
		return status.Error(
			codes.Internal,
			"invalid operator minimum change amount",
		)
	}

	// Only amounts matter here. Exclude checkpoint data to avoid an
	// extra artifact lookup per output on every invoice preview.
	list, err := rpc.ListVTXOs(ctx, &waverpc.ListVTXOsRequest{
		StatusFilter:           waverpc.VTXOStatus_VTXO_STATUS_LIVE,
		ExcludeCheckpointPsbts: true,
	})
	if err != nil {
		return fmt.Errorf("list invoice funding inputs: %w", err)
	}

	coins := make([]btcutil.Amount, 0, len(list.GetVtxos()))
	for _, v := range list.GetVtxos() {
		if v.IsLiveBitcoin() {
			coins = append(coins, btcutil.Amount(v.GetAmountSat()))
		}
	}

	// The preview already checked the sum of the top-up and the
	// payment. Dispatch spends the top-up first and can reuse its change.
	total := btcutil.Amount(preview.expectedTotalOutflowSat)
	topup := btcutil.Amount(preview.creditPreview.GetCreditTopupSat())
	covers := func() error {
		return coinselect.SelectSequential(
			coins, btcutil.Amount(floor), topup, total-topup,
		)
	}

	// Send closes a channel if it needs the money, so that counts too.
	err = covers()
	if err != nil {
		payouts, listErr := r.deps.channelPayouts(ctx)
		if listErr != nil {
			return listErr
		}
		for _, v := range payouts {
			coins = append(coins, btcutil.Amount(v.GetAmountSat()))
		}
		err = covers()
	}
	var available btcutil.Amount
	for _, coin := range coins {
		available += coin
	}
	switch {
	case errors.Is(err, coinselect.ErrChangeBelowMin):
		return fmt.Errorf("%w: cannot meet minimum change of %d sat",
			ErrInsufficientFunds, floor)

	case errors.Is(err, coinselect.ErrSelectionShortfall),
		errors.Is(err, coinselect.ErrNoCandidates):
		return fmt.Errorf("%w: need %d sat, %d sat spendable",
			ErrInsufficientFunds, int64(total), int64(available))

	default:
		return err
	}
}

// sendInvoiceIntent routes a prepared BOLT-11 invoice. A credit-backed pay
// (credit-only or mixed rail) is handed off to the durable credit subsystem,
// which performs any Ark top-up and the pay crash-safely under a stable
// idempotency key. A pure-Lightning pay goes straight to the swap subserver.
func (r *router) sendInvoiceIntent(ctx context.Context,
	intent *preparedSendIntent) (*wavewalletrpc.SendResponse, error) {

	if r.deps.SwapService == nil {
		return nil, ErrSwapBackendUnavailable
	}

	unlock, err := r.lockInvoice(ctx, intent.paymentHash)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if err := r.deps.freeFunds(ctx, intent.fundingSat); err != nil {
		return nil, err
	}

	if intentUsesCredit(intent) {
		return r.sendCreditInvoiceIntent(ctx, intent)
	}

	startResp, err := r.deps.SwapService.StartPay(
		ctx, &swapclientrpc.StartPayRequest{
			Invoice:      intent.invoice,
			AmountSat:    intent.callerAmountSat,
			MaxFeeSat:    intent.maxFeeSat,
			MaxCreditSat: intent.maxCreditSat,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("start pay: %w", err)
	}

	entry := swapEntryFromSummary(
		startResp.GetSwap(), intent.note, intent.invoice,
		wavewalletrpc.EntryKind_ENTRY_KIND_SEND,
	)

	// Eagerly project the just-dispatched entry into the canonical activity
	// store so it is inspectable the instant Send returns. The swap monitor
	// stays the terminal authority and supersedes this row idempotently
	// (keyed by payment hash) as the pay progresses, but its SubscribeSwaps
	// projection is asynchronous: without this eager write a caller that
	// polls InspectActivity to block on settlement — `da send` does exactly
	// this by default — races the monitor and sees NOT_FOUND on the first
	// poll, aborting the wait and surfacing a still-in-flight pay as merely
	// pending. Projected off the RPC context so a client disconnect cannot
	// cancel the write of an already-accepted pay. This mirrors the credit
	// pay path, which projects its pending row for the same reason.
	//
	// We call project rather than projectAndEmit on purpose: this row is
	// swap-backed, so the monitor loop owns the live SubscribeWallet emit
	// for it. Emitting here too would fan the same pending row out twice.
	// We only need the durable store write so pollers
	// (InspectActivity/List) can see it immediately; the monitor's first
	// update handles the live emit.
	r.runtime.project(context.WithoutCancel(ctx), entry)

	// For invoice sends actual_amount_sat is the swap's negotiated
	// principal: that's what is being paid to the BOLT-11 destination
	// (routing fees are tracked separately via fee_sat on the entry).
	actualAmountSat := startResp.GetSwap().GetAmountSat()
	if actualAmountSat == 0 {
		actualAmountSat = int64(intent.amountSat)
	}

	return &wavewalletrpc.SendResponse{
		Entry:           entry,
		ActualAmountSat: actualAmountSat,
	}, nil
}

// sendCreditInvoiceIntent hands a credit-backed pay to the durable credit
// registry under a payment-hash-derived idempotency key, then returns a pending
// wallet entry. The registry's per-operation actor performs the Ark top-up
// (idempotently) and the pay on the daemon root context, so a client disconnect
// or restart never strands or double-funds the credits.
func (r *router) sendCreditInvoiceIntent(ctx context.Context,
	intent *preparedSendIntent) (*wavewalletrpc.SendResponse, error) {

	if r.deps.CreditRegistry == nil {
		return nil, fmt.Errorf("%w: credit subsystem unavailable",
			ErrSwapBackendUnavailable)
	}

	decoded, err := decodePreparedInvoice(
		intent.invoice, r.deps.ChainParams,
	)
	if err != nil {
		return nil, err
	}
	if decoded.PaymentHash == nil {
		return nil, fmt.Errorf("%w: invoice payment hash is required",
			ErrInvalidDestination)
	}
	paymentHash := *decoded.PaymentHash

	var (
		topupSat   uint64
		creditOnly bool
	)
	if cp := intent.creditPreview; cp != nil {
		if err := validateCreditPlan(
			cp, intent.maxCreditSat, intent.maxCreditTopupSat,
		); err != nil {
			return nil, err
		}

		topupSat = cp.GetCreditTopupSat()

		// A pay is credit-only when it carries no Lightning swap leg:
		// either the server pins it to credit (sub-dust), or the
		// applied credits plus the planned top-up already cover the
		// full principal. A mixed pay leaves this false so the swap
		// monitor stays the single terminal authority for the shared
		// payment-hash row. The cover sum is computed overflow-safe so
		// a wrapped server quote cannot flip the routing decision.
		creditOnly = cp.GetMustUseCredit() || creditCoversSat(
			cp.GetCreditAppliedSat(), cp.GetCreditTopupSat(),
			intent.amountSat,
		)
	}

	opKey := "pay:" + hex.EncodeToString(paymentHash[:])
	paymentHashHex := hex.EncodeToString(paymentHash[:])
	resp, err := r.deps.CreditRegistry.Ask(ctx, &credit.StartCreditPayRequest{
		OpKey:        opKey,
		Invoice:      intent.invoice,
		PaymentHash:  paymentHash,
		AmountSat:    intent.amountSat,
		TopupSat:     topupSat,
		MaxCreditSat: intent.maxCreditSat,
		MaxFeeSat:    intent.maxFeeSat,
		CreditOnly:   creditOnly,
	}).Await(ctx).Unpack()
	if err != nil {
		return nil, fmt.Errorf("start credit pay: %w", err)
	}
	if _, ok := resp.(*credit.StartCreditResponse); !ok {
		return nil, fmt.Errorf("unexpected credit pay response %T",
			resp)
	}
	if creditOnly {
		r.runtime.markCreditProjectorOwned(paymentHashHex)
	}

	// Emit a pending entry keyed by the payment hash. A mixed pay's swap
	// session updates this same row through the monitor loop; a credit-only
	// pay completes server-side and the row is reconciled from credit
	// state. Project off the RPC context so a CLI disconnect cannot cancel
	// the write of an already-accepted pay.
	entry := creditPayEntry(intent, paymentHash)
	r.runtime.trackPendingEntryWithoutTimeout(entry)
	r.runtime.projectAndEmit(context.WithoutCancel(ctx), entry)

	return &wavewalletrpc.SendResponse{
		Entry:           entry,
		ActualAmountSat: int64(intent.amountSat),
	}, nil
}

// intentUsesCredit reports whether a prepared invoice intent's quote actually
// reserves or requires credits, in which case the send must route through the
// durable credit subsystem rather than the direct pay path.
func intentUsesCredit(intent *preparedSendIntent) bool {
	return creditPlanUsesCredit(intent.creditPreview)
}

// creditPayEntry builds the pending wallet entry for a credit-backed pay,
// keyed by the payment hash so later swap-session or credit-state updates
// reconcile the same row.
func creditPayEntry(intent *preparedSendIntent,
	paymentHash [32]byte) *wavewalletrpc.WalletEntry {

	now := nowUnix()
	paymentHashHex := hex.EncodeToString(paymentHash[:])

	return &wavewalletrpc.WalletEntry{
		Id:     paymentHashHex,
		Kind:   wavewalletrpc.EntryKind_ENTRY_KIND_SEND,
		Status: wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING,

		// A SEND is an outflow, so the pending credit-pay row carries a
		// negative amount to match every other outgoing row; otherwise
		// a sub-dust send renders as an incoming transfer (issue #829).
		AmountSat:     -int64(intent.amountSat),
		Counterparty:  "credit",
		CreatedAtUnix: now,
		UpdatedAtUnix: now,
		Note:          intent.note,
		Request: &wavewalletrpc.WalletEntryRequest{
			Request: &wavewalletrpc.WalletEntryRequest_LightningInvoice{
				LightningInvoice: &wavewalletrpc.
					LightningInvoiceRequest{
					Invoice:     intent.invoice,
					PaymentHash: paymentHashHex,
				},
			},
		},
		Progress: &wavewalletrpc.WalletEntryProgress{
			Phase: wavewalletrpc.
				WalletEntryPhase_WALLET_ENTRY_PHASE_SETTLING,
			PhaseLabel:  "settling",
			PaymentHash: paymentHashHex,
		},
	}
}

// prepareOnchain validates an onchain destination and builds a fee-aware
// preview. The router selects live VTXOs through the shared coinselect
// package (the same largest-first algorithm the daemon runs), so it does
// not grow a parallel coin-selection primitive.
//
// A bounded send delivers exactly amt_sat to the destination and pays the
// fee on top; the residual returns as a change VTXO under the #270
// seal-time handshake, so the net outflow reported is amt_sat plus the
// estimated fee, not the gross sum of the selected VTXOs. Selection uses
// the same amount + operator-fee + dust headroom the daemon applies, and
// the preview is rejected if the selected funds cannot cover amt_sat plus
// the fee, so a confirmed preview is always fundable.
//
// Sweep semantics are gated on the explicit PrepareSendRequest.sweep_all flag:
// amt_sat = 0 with sweep_all = false is rejected (the most common typo)
// and amt_sat > 0 with sweep_all = true is rejected (contradictory).
// This keeps "drain the wallet" structurally distinct from a defaulted
// zero amount. PrepareSend snapshots sweep_all as an explicit outpoint list;
// VTXOs arriving after prepare are not included in the subsequent Send.
func (r *router) prepareOnchain(ctx context.Context, addr string,
	req *wavewalletrpc.PrepareSendRequest) (
	*wavewalletrpc.PrepareSendResponse, error) {

	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil, ErrInvalidDestination
	}
	if r.deps.RPCServer == nil {
		return nil, ErrSwapBackendUnavailable
	}

	amtSat := req.GetAmtSat()
	sweepAll := req.GetSweepAll()

	switch {
	case sweepAll && amtSat != 0:
		return nil, fmt.Errorf("%w: sweep_all requires amt_sat=0",
			ErrAmountInvalid)

	case !sweepAll && amtSat == 0:
		return nil, fmt.Errorf("%w: amt_sat is required for onchain "+
			"sends (set sweep_all to drain the wallet)",
			ErrAmountRequired)

	case amtSat > math.MaxInt64:
		return nil, fmt.Errorf("%w: amt_sat exceeds int64 range",
			ErrAmountInvalid)
	}

	liveVTXOs, err := r.listLiveVTXOsForLeave(ctx)
	if err != nil {
		return nil, err
	}

	// Fetch the operator terms once: they size the coin-selection
	// headroom and the local fee floor.
	terms := r.fetchOnchainTerms(ctx)

	// A sweep always closes the channel, and a smaller send closes it only
	// if the other coins are not enough.
	var funding onchainFunding
	if !sweepAll {
		funding, err = r.fundOnchain(
			ctx, liveVTXOs, int64(amtSat), false, terms,
		)
	}
	if sweepAll || errors.Is(err, ErrAmountRequired) {
		payouts, listErr := r.deps.channelPayouts(ctx)
		if listErr != nil {
			return nil, listErr
		}
		if len(payouts) == 0 && err != nil {
			return nil, err
		}
		funding, err = r.fundOnchain(
			ctx, append(liveVTXOs, payouts...), int64(amtSat),
			sweepAll, terms,
		)
	}
	if err != nil {
		return nil, err
	}

	intent := &preparedSendIntent{
		kind:              preparedSendOnchain,
		onchainAddress:    addr,
		amountSat:         amtSat,
		note:              req.GetNote(),
		maxFeeSat:         req.GetMaxFeeSat(),
		sweepAll:          sweepAll,
		fundingSat:        funding.needed,
		selectedOutpoints: funding.outpoints,
		actualAmountSat:   funding.total,
	}

	if _, err := r.intents.put(intent); err != nil {
		return nil, err
	}

	// Net outflow is what actually leaves the wallet. A bounded send
	// delivers exactly amtSat and pays the fee on top; the residual
	// returns as a change VTXO, so the gross selected total is NOT the
	// outflow. A sweep moves the entire selected balance (the fee is
	// absorbed out of the single leave output).
	previewAmount := int64(amtSat)
	expectedOutflow := int64(amtSat) + funding.fee.feeSat
	if sweepAll {
		previewAmount = funding.total
		expectedOutflow = funding.total
	}

	return prepareResponseFromIntent(
		intent, prepareSendPreview{
			rail:                    wavewalletrpc.SendRail_SEND_RAIL_ONCHAIN,
			quoteStatus:             funding.fee.quoteStatus,
			amountSat:               previewAmount,
			expectedFeeSat:          funding.fee.feeSat,
			feeKnown:                funding.fee.feeKnown,
			expectedTotalOutflowSat: expectedOutflow,
			totalOutflowKnown:       true,
			destinationSummary:      addr,
			warning:                 funding.fee.warning,
		},
	), nil
}

// onchainFunding is one way to pay for an on-chain send.
type onchainFunding struct {
	// outpoints are the selected VTXOs. A channel payout has none yet.
	outpoints []string

	// total is the value of all selected coins.
	total int64

	// needed is what the wallet's VTXOs have to cover at Send.
	needed btcutil.Amount

	fee onchainFeeQuote
}

// fundOnchain selects coins for an on-chain send and prices them. It returns
// ErrAmountRequired if the coins do not cover the amount and the fee.
func (r *router) fundOnchain(ctx context.Context, coins []*waverpc.VTXO,
	amtSat int64, sweepAll bool, terms onchainTerms) (onchainFunding,
	error) {

	var none onchainFunding

	// Select live VTXOs through the shared selector so the preview
	// mirrors the largest-first selection the daemon will run for the
	// real send, rather than a parallel greedy walk. For a bounded send
	// we select against the same amount + operator-fee + dust headroom
	// the daemon uses (wallet.handleSendOnChain), so the preview does not
	// under-select relative to what the real send needs. Selection stays
	// local (over the daemon's live-VTXO view) so a preview is still
	// produced when the operator is offline; only the fee quote below
	// reaches out to the operator.
	selectTarget := btcutil.Amount(amtSat)
	if !sweepAll {
		selectTarget += terms.minOperatorFee + terms.dustLimit
	}

	vtxoAmount := func(v *waverpc.VTXO) btcutil.Amount {
		return btcutil.Amount(v.GetAmountSat())
	}
	res, err := coinselect.LargestFirst(
		coins, vtxoAmount, coinselect.Request{
			Target:   selectTarget,
			SweepAll: sweepAll,
		},
	)
	switch {
	case errors.Is(err, coinselect.ErrNoCandidates):
		if sweepAll {
			return none, fmt.Errorf("%w: no live VTXOs to sweep",
				ErrAmountRequired)
		}

		return none, fmt.Errorf("%w: no live VTXOs to cover %d sat",
			ErrAmountRequired, amtSat)

	case errors.Is(err, coinselect.ErrSelectionShortfall):
		return none, fmt.Errorf("%w: live VTXOs cover %d of %d sat",
			ErrAmountRequired, int64(res.Total),
			int64(selectTarget))

	case err != nil:
		return none, err
	}

	selectedTotal := int64(res.Total)
	funding := onchainFunding{
		total:  selectedTotal,
		needed: btcutil.MaxSatoshi,
	}
	for _, v := range res.Selected {
		if v.GetOutpoint() != "" {
			funding.outpoints = append(
				funding.outpoints, v.GetOutpoint(),
			)
		}
	}

	feeQuote, err := r.estimateOnchainFee(
		ctx, res.Selected, sweepAll, terms,
	)
	if err != nil {
		return none, err
	}
	funding.fee = feeQuote

	// Guard the preview's coherence: a bounded send must not report an
	// outflow its own selected funds cannot cover. The daemon re-selects
	// for the real send, but the preview should reject an unaffordable
	// amount + fee here rather than confirm a stale, unfundable quote
	// that the SendOnChain path will later fail. A sweep absorbs the fee
	// into its leave output, which must remain positive and meet the
	// operator's advertised output floor.
	if !sweepAll {
		needed := amtSat + feeQuote.feeSat
		funding.needed = max(selectTarget, btcutil.Amount(needed))
		if selectedTotal < needed {
			return none, fmt.Errorf("%w: live VTXOs cover %d sat, "+
				"need %d sat (amount plus fee)",
				ErrAmountRequired, selectedTotal, needed)
		}
	} else {
		remaining := selectedTotal - feeQuote.feeSat
		minOutput := max(int64(terms.dustLimit), 1)
		if remaining < minOutput {
			return none, status.Errorf(codes.FailedPrecondition,
				"sweep leaves %d sat after fees, below the "+
					"minimum output of %d sat", remaining,
				minOutput)
		}
	}

	return funding, nil
}

// sendOnchainIntent routes a prepared onchain destination through the
// daemon's SendOnChain RPC. The daemon owns VTXO selection, intent
// composition (forfeits + one fixed leave output + one change VTXO in
// bounded mode; forfeits + one fee-absorbing leave output in sweep-all
// mode), and atomic round registration — the wallet layer is a thin
// translator from the prepared intent to waverpc.SendOnChainRequest
// plus the WalletEntry stub the deadline watcher needs.
//
// Exact-amount semantics: a bounded send (--amt N) lands exactly N
// sats at the destination; any residual returns to the caller as a
// change VTXO under the #270 seal-time fee handshake. The earlier
// "whole-VTXO sweep semantics" overpay (issue #634) is gone.
func (r *router) sendOnchainIntent(ctx context.Context,
	intent *preparedSendIntent) (*wavewalletrpc.SendResponse, error) {

	if r.deps.RPCServer == nil {
		return nil, ErrSwapBackendUnavailable
	}
	if err := r.deps.freeFunds(ctx, intent.fundingSat); err != nil {
		return nil, err
	}

	sendReq := &waverpc.SendOnChainRequest{
		Destination: &waverpc.LeaveDestination{
			Target: &waverpc.LeaveDestination_Address{
				Address: intent.onchainAddress,
			},
		},
	}
	if intent.sweepAll {
		sendReq.Amount = &waverpc.SendOnChainRequest_SweepAll{
			SweepAll: true,
		}
	} else {
		sendReq.Amount = &waverpc.SendOnChainRequest_AmountSat{
			AmountSat: int64(intent.amountSat),
		}
	}

	sendResp, err := r.deps.RPCServer.SendOnChain(ctx, sendReq)
	if err != nil {
		return nil, fmt.Errorf("send on-chain: %w", err)
	}

	// SendOnChain registers the intent atomically (TriggerRegistration
	// is set inside the daemon handler), so there is no explicit
	// JoinNextRound call to make here — that was an artifact of the
	// previous LeaveVTXOs-based implementation that queued without
	// committing.

	// In sweep-all mode the caller's amount_sat is zero, so the
	// pending entry must carry the daemon-reported actual amount
	// rather than logging a zero-sat exit row in
	// List/SubscribeWallet. In bounded mode actual_amount_sat equals
	// the requested --amt exactly under the new exact-amount path.
	actualSat := sendResp.GetActualAmountSat()
	entryAmt := int64(intent.amountSat)
	if intent.sweepAll {
		entryAmt = actualSat
	}
	entry := leaveEntryStub(
		sendResp.GetSendJobId(), sendResp.GetSelectedOutpoints(),
		intent.onchainAddress, entryAmt, intent.note, intent.sweepAll,
	)

	// The row is keyed by the daemon's stable leave-job id (id above).
	// The forfeit-driven completion still correlates via the retained
	// consumed outpoint (Progress.VtxoOutpoint); the live, cross-restart
	// terminal reconciliation under this id is C2.
	r.runtime.trackPendingEntryWithoutTimeout(entry)

	// Project off the RPC context so a CLI disconnect cannot cancel the
	// write of an already-accepted leave intent; the daemon owns this row.
	r.runtime.projectAndEmit(context.WithoutCancel(ctx), entry)

	return &wavewalletrpc.SendResponse{
		Entry:           entry,
		ActualAmountSat: actualSat,
	}, nil
}

// listLiveVTXOsForLeave returns the daemon's view of VTXOs that are
// safe to feed into a fresh LeaveVTXOs call. The default ListVTXOs
// response also includes VTXOs in PendingForfeit / Forfeiting /
// Spending — those are "not yet terminal" but already committed to
// another in-flight operation, and reselecting them races into the
// VTXO manager's reservation gate (issue wavelength#577: a second
// onchain send while the first leave round is still unconfirmed
// fails with "forfeiting: bad event: *round.PendingForfeitEvent").
// Filtering to VTXO_STATUS_LIVE at the source closes that race for
// every caller — both `--sweep-all` totalling and bounded-amount
// coin selection.
func (r *router) listLiveVTXOsForLeave(ctx context.Context) ([]*waverpc.VTXO,
	error) {

	listResp, err := r.deps.RPCServer.ListVTXOs(
		ctx, &waverpc.ListVTXOsRequest{
			StatusFilter: waverpc.VTXOStatus_VTXO_STATUS_LIVE,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("list vtxos: %w", err)
	}

	return listResp.GetVtxos(), nil
}

func decodePreparedInvoice(invoice string,
	chainParams *chaincfg.Params) (*zpay32.Invoice, error) {

	if chainParams == nil {
		return nil, fmt.Errorf("%w: invoice chain params are required",
			ErrSwapBackendUnavailable)
	}

	decoded, err := zpay32.Decode(invoice, chainParams)
	if err != nil {
		return nil, fmt.Errorf("%w: decode invoice: %v",
			ErrInvalidDestination, err)
	}

	return decoded, nil
}

// preparedInvoiceAmountSat binds a payer amount without rewriting the invoice.
func preparedInvoiceAmountSat(decoded *zpay32.Invoice,
	amountSat uint64) (uint64, error) {

	if decoded != nil && decoded.MilliSat == nil && amountSat > 0 {
		msat, err := bolt11.AmountMSat(decoded, amountSat)
		if err != nil {
			return 0, fmt.Errorf("%w: %w", ErrAmountInvalid, err)
		}

		return msat / 1000, nil
	}
	if decoded != nil && decoded.MilliSat != nil {
		if _, err := bolt11.AmountMSat(decoded, amountSat); err != nil {
			return 0, fmt.Errorf("%w: %w", ErrAmountInvalid, err)
		}
	}
	if decoded == nil || decoded.MilliSat == nil {
		return 0, fmt.Errorf("%w: invoice amount is required",
			ErrAmountRequired)
	}

	amountMSat := uint64(*decoded.MilliSat)
	if amountMSat == 0 {
		return 0, fmt.Errorf("%w: invoice amount must be positive",
			ErrAmountInvalid)
	}

	return ceilMsatToSat(amountMSat), nil
}

// quotePayUnavailable reports whether a quote failure means the configured
// daemon or swap server is older than the quote RPC.
func quotePayUnavailable(err error) bool {
	switch status.Code(err) {
	case codes.Unimplemented, codes.NotFound:
		return true

	default:
		return false
	}
}

// prepareInvoicePreview builds a remote quote preview when available and keeps
// mixed-version deployments usable with a local-only fallback otherwise.
func prepareInvoicePreview(invoice, description, paymentHash string, amountSat,
	maxCreditSat, maxCreditTopupSat uint64,
	quote *swapclientrpc.QuotePayResponse,
	quoteErr error) (prepareSendPreview, error) {

	if quoteErr != nil {
		return prepareInvoiceLocalPreview(
			invoice, description, paymentHash, amountSat,
		), nil
	}

	return prepareInvoicePreviewFromQuote(
		invoice, description, paymentHash, maxCreditSat,
		maxCreditTopupSat, quote,
	)
}

// prepareInvoiceLocalPreview records only invoice facts the wallet can verify
// locally. The fee and exact off-chain rail remain unknown until Send starts.
func prepareInvoiceLocalPreview(invoice, description, paymentHash string,
	amountSat uint64) prepareSendPreview {

	return prepareSendPreview{
		rail:                    wavewalletrpc.SendRail_SEND_RAIL_OFFCHAIN_UNKNOWN,
		quoteStatus:             wavewalletrpc.SendQuoteStatus_SEND_QUOTE_STATUS_LOCAL_ONLY,
		amountSat:               int64(amountSat),
		expectedFeeSat:          0,
		feeKnown:                false,
		expectedTotalOutflowSat: int64(amountSat),
		totalOutflowKnown:       false,
		destinationSummary:      truncate(invoice, 32),
		invoiceDescription:      description,
		paymentHash:             paymentHash,
		warning: "server quote unavailable; fee and rail will be " +
			"resolved when Send starts",
	}
}

func prepareInvoicePreviewFromQuote(invoice, description, paymentHash string,
	maxCreditSat, maxCreditTopupSat uint64,
	quote *swapclientrpc.QuotePayResponse) (prepareSendPreview, error) {

	if quote == nil {
		return prepareSendPreview{}, fmt.Errorf("quote pay response " +
			"is required")
	}

	if quote.GetInvoiceAmountSat() > math.MaxInt64 ||
		quote.GetAmountSat() > math.MaxInt64 ||
		quote.GetFeeSat() > math.MaxInt64 {
		return prepareSendPreview{}, fmt.Errorf("%w: quote amount "+
			"exceeds int64 range", ErrAmountInvalid)
	}

	if paymentHash != "" && quote.GetPaymentHash() != paymentHash {
		return prepareSendPreview{}, fmt.Errorf("%w: quote payment "+
			"hash does not match invoice", ErrInvalidDestination)
	}

	rail, err := sendRailFromQuoteSettlement(quote.GetSettlementType())
	if err != nil {
		return prepareSendPreview{}, err
	}

	warning := ""
	if quote.GetExceedsMaxFee() {
		warning = "quoted fee exceeds max_fee_sat; Send will fail " +
			"unless prepared with a higher fee cap"
	}
	creditPreview := creditPreviewFromQuote(quote.GetCreditQuote())
	if err := validateCreditPlan(
		creditPreview, maxCreditSat, maxCreditTopupSat,
	); err != nil {
		return prepareSendPreview{}, err
	}

	// The swap quote's amount is the Ark funding leg. A credit top-up is a
	// second wallet outflow, so display and authorize their checked sum.
	creditTopupSat := uint64(0)
	if creditPreview != nil {
		creditTopupSat = creditPreview.GetCreditTopupSat()
	}
	expectedTotalOutflowSat, err := checkedOutflowSat(
		quote.GetAmountSat(), creditTopupSat,
	)
	if err != nil {
		return prepareSendPreview{}, err
	}

	if creditPreview != nil && creditPreview.GetCreditShortfallSat() > 0 {
		warning = fmt.Sprintf("credit shortfall requires %d sat top-up",
			creditPreview.GetCreditTopupSat())
	}

	return prepareSendPreview{
		rail: rail,
		quoteStatus: wavewalletrpc.
			SendQuoteStatus_SEND_QUOTE_STATUS_COMPLETE,
		amountSat:               int64(quote.GetInvoiceAmountSat()),
		expectedFeeSat:          int64(quote.GetFeeSat()),
		feeKnown:                true,
		expectedTotalOutflowSat: expectedTotalOutflowSat,
		totalOutflowKnown:       true,
		destinationSummary:      truncate(invoice, 32),
		invoiceDescription:      description,
		paymentHash:             quote.GetPaymentHash(),
		warning:                 warning,
		creditPreview:           creditPreview,
	}, nil
}

func creditPreviewFromQuote(
	quote *swapclientrpc.CreditQuote) *wavewalletrpc.CreditPreview {

	if quote == nil {
		return nil
	}

	return &wavewalletrpc.CreditPreview{
		MustUseCredit:      quote.GetMustUseCredit(),
		CreditAppliedSat:   quote.GetCreditAppliedSat(),
		CreditShortfallSat: quote.GetCreditShortfallSat(),
		CreditTopupSat:     quote.GetCreditTopupSat(),
		ArkFundingSat:      quote.GetArkFundingSat(),
	}
}

func sendRailFromQuoteSettlement(
	settlementType swapclientrpc.SwapSettlementType) (
	wavewalletrpc.SendRail, error) {

	switch settlementType {
	case swapclientrpc.
		SwapSettlementType_SWAP_SETTLEMENT_TYPE_LIGHTNING:
		return wavewalletrpc.SendRail_SEND_RAIL_LIGHTNING, nil

	case swapclientrpc.SwapSettlementType_SWAP_SETTLEMENT_TYPE_IN_ARK:
		return wavewalletrpc.SendRail_SEND_RAIL_IN_ARK, nil

	case swapclientrpc.SwapSettlementType_SWAP_SETTLEMENT_TYPE_CREDIT:
		return wavewalletrpc.SendRail_SEND_RAIL_CREDIT, nil

	case swapclientrpc.SwapSettlementType_SWAP_SETTLEMENT_TYPE_MIXED:
		return wavewalletrpc.SendRail_SEND_RAIL_MIXED, nil

	default:
		return wavewalletrpc.SendRail_SEND_RAIL_OFFCHAIN_UNKNOWN, nil
	}
}
