//go:build swapruntime

package swapclientserver

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/lightninglabs/wavelength/credit"
	"github.com/lightninglabs/wavelength/rpc/swapclientrpc"
	"github.com/lightninglabs/wavelength/sdk/swaps"
	"github.com/lightninglabs/wavelength/waved"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/zpay32"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// creditServerBridge adapts the daemon swap subserver to the credit
// subsystem's CreditServer interface. It routes every call through the existing
// swapclientrpc handlers so the credit actor reuses the daemon's account-key
// resolution, payment-hash dedup, and worker registry; it only maps between the
// proto shapes and the credit domain types.
type creditServerBridge struct {
	svc *swapClientService
}

// Compile-time check that the bridge satisfies the credit server surface.
var _ credit.CreditServer = (*creditServerBridge)(nil)

// CreateCredit forwards to the swap subserver's CreateCredit handler. The
// supplied account must match the wallet identity used to sign the request.
//
// A top-up the server refuses with the below-floor reason is wrapped with
// credit.ErrTopUpRejected so the operation fails instead of being redelivered.
// The match is on the reason alone: the same InvalidArgument code also covers
// the expired replay of an existing top-up, which stays retryable. Receive
// credits are returned as is.
func (b *creditServerBridge) CreateCredit(ctx context.Context,
	accountPubKey []byte, idempotencyKey string, source credit.CreditSource,
	amountSat uint64, memo string) (*credit.CreateCreditResult, error) {

	if err := b.validateAccount(ctx, accountPubKey); err != nil {
		return nil, err
	}

	protoSource, err := creditSourceToProto(source)
	if err != nil {
		return nil, err
	}

	resp, err := b.svc.CreateCredit(ctx, &swapclientrpc.CreateCreditRequest{
		IdempotencyKey: idempotencyKey,
		Source:         protoSource,
		AmountSat:      amountSat,
		Memo:           memo,
	})
	if source == credit.SourceArkTopUp && status.Code(err) ==
		codes.InvalidArgument &&
		hasCreditReason(err, creditReasonTopUpBelowFloor) {
		return nil, fmt.Errorf("%w: %w", credit.ErrTopUpRejected, err)
	}
	if err != nil {
		return nil, err
	}

	return &credit.CreateCreditResult{
		OperationID:       resp.GetOperationId(),
		State:             creditStateFromProtoEnum(resp.GetState()),
		Invoice:           resp.GetInvoice(),
		PaymentHash:       decodeHexHash(resp.GetPaymentHash()),
		AmountSat:         resp.GetAmountSat(),
		DestinationPubkey: resp.GetDestinationPubkey(),
	}, nil
}

// ListCredits forwards to the swap subserver's ListCredits handler.
func (b *creditServerBridge) ListCredits(ctx context.Context,
	accountPubKey []byte) (*credit.CreditSnapshot, error) {

	if err := b.validateAccount(ctx, accountPubKey); err != nil {
		return nil, err
	}

	resp, err := b.svc.ListCredits(ctx, &swapclientrpc.ListCreditsRequest{
		Limit: math.MaxUint32,
	})
	if err != nil {
		return nil, err
	}

	snapshot := &credit.CreditSnapshot{
		FinalizedSat: resp.GetFinalizedSat(),
		ReservedSat:  resp.GetReservedSat(),
		AvailableSat: resp.GetAvailableSat(),
	}
	for _, op := range resp.GetOperations() {
		snapshot.Operations = append(snapshot.Operations,
			credit.ServerCreditOp{
				OperationID: op.GetOperationId(),
				AmountSat:   op.GetAmountSat(),
				State: creditStateFromProtoEnum(
					op.GetState(),
				),
				PaymentHash: decodeHexHash(op.GetPaymentHash()),
			})
	}

	return snapshot, nil
}

// RedeemCredit forwards to the swap subserver's RedeemCredit handler.
//
// An InvalidArgument refusal is wrapped with credit.ErrRedeemRejected so the
// credit operation fails instead of being redelivered. The swap server returns
// that code only while it validates a fresh request (the destination, the
// amount, and the operator VTXO floor), before the reservation row exists, and
// it skips the floor check for a known idempotency key, so a replay of an
// admitted redemption never produces it. Everything else, including transport
// errors and the ambiguous FailedPrecondition and ResourceExhausted codes, is
// returned as is.
func (b *creditServerBridge) RedeemCredit(ctx context.Context,
	accountPubKey []byte, idempotencyKey string, amountSat uint64,
	destinationPubKey []byte) (*credit.RedeemResult, error) {

	if err := b.validateAccount(ctx, accountPubKey); err != nil {
		return nil, err
	}

	resp, err := b.svc.RedeemCredit(ctx, &swapclientrpc.RedeemCreditRequest{
		IdempotencyKey:    idempotencyKey,
		AmountSat:         amountSat,
		DestinationPubkey: destinationPubKey,
	})
	if status.Code(err) == codes.InvalidArgument {
		return nil, fmt.Errorf("%w: %w", credit.ErrRedeemRejected, err)
	}
	if err != nil {
		return nil, err
	}

	return &credit.RedeemResult{
		OperationID: resp.GetOperationId(),
		State:       creditStateFromProtoEnum(resp.GetState()),
		RedeemedSat: resp.GetRedeemedSat(),
	}, nil
}

// StartPay forwards to the swap subserver's StartPay handler, which dedups by
// payment hash and starts (or reuses) the background pay worker.
//
// A refusal that can never succeed on retry is wrapped with
// credit.ErrPayRejected so the credit operation fails instead of being
// redelivered. Everything else, including transport errors, is returned as is.
func (b *creditServerBridge) StartPay(ctx context.Context, invoice string,
	maxFeeSat, maxCreditSat uint64) error {

	return b.StartPayWithAmount(ctx, invoice, maxFeeSat, maxCreditSat, 0)
}

// StartPayWithAmount uses the credit actor's durable principal during retries.
func (b *creditServerBridge) StartPayWithAmount(ctx context.Context,
	invoice string, maxFeeSat, maxCreditSat, amountSat uint64) error {

	// The actor stores a satoshi principal for both invoice kinds. Only an
	// amountless invoice needs an explicit override on the wire.
	if amountSat != 0 && b.svc.chainParams != nil {
		decoded, err := zpay32.Decode(invoice, b.svc.chainParams)
		if err != nil {
			return err
		}
		if decoded.MilliSat != nil {
			amountSat = 0
		}
	}

	_, err := b.svc.StartPay(ctx, &swapclientrpc.StartPayRequest{
		Invoice:      invoice,
		AmountSat:    amountSat,
		MaxFeeSat:    maxFeeSat,
		MaxCreditSat: maxCreditSat,
	})
	if errors.Is(err, swaps.ErrPayAuthorizationMismatch) {
		// A known amountless payment cannot stand in for this actor's
		// exact request. Another prepared intent may have won admission
		// at a different amount while this credit operation was topping
		// up.
		if amountSat != 0 {
			return fmt.Errorf("%w: %w", credit.ErrPayRejected, err)
		}
		// A different request may already own this invoice. Observe
		// that existing obligation without changing its authority or
		// reissuing create; the credit-only ledger check still enforces
		// this actor's cap, and mixed settlement remains owned by the
		// existing swap.
		known, probeErr := b.svc.hasSwapForInvoice(
			ctx, invoice, swaps.SwapDirectionPay,
		)
		if probeErr != nil {
			return err
		}
		if known {
			return nil
		}

		return fmt.Errorf("%w: %w", credit.ErrPayRejected, err)
	}
	if err == nil || !isPayRejection(err) {
		return err
	}

	// A rejection only proves nothing was started when this daemon holds
	// no swap for the invoice. An earlier StartPay of this operation may
	// have created one and been lost before the credit operation recorded
	// it, and the swap server then refuses the repeat. Failing would report
	// FAILED for a pay that is already underway or done, so an existing or
	// unknowable record keeps the error retryable.
	known, probeErr := b.svc.hasSwapForInvoice(ctx, invoice)
	if probeErr != nil || known {
		return err
	}

	return fmt.Errorf("%w: %w", credit.ErrPayRejected, err)
}

// Reasons and domain the swap server attaches, as a gRPC errdetails.ErrorInfo,
// to the credit pay replies that can never succeed on a retry. They are the
// server's wire contract, so they are matched together and only as exact
// strings. A server that predates them sends neither, and its replies stay
// retryable.
const (
	// creditErrorDomain is the ErrorInfo domain of the swap server's
	// credit pay reasons.
	creditErrorDomain = "swapdk.lightning.engineering"

	// creditReasonPayReleased marks a replayed pay whose reservation was
	// released before dispatch. The payment hash is the idempotency key, so
	// the pay can never be reserved, dispatched, or debited again.
	creditReasonPayReleased = "CREDIT_PAY_RELEASED"

	// creditReasonShortfall marks a new pay refused for lack of credit
	// before anything was reserved or debited.
	creditReasonShortfall = "CREDIT_SHORTFALL"

	// creditReasonTopUpBelowFloor marks a new Ark top-up refused because
	// its amount is below the operator VTXO floor. The server sends it
	// before it creates an operation, and not for the expired replay of an
	// existing top-up.
	creditReasonTopUpBelowFloor = "CREDIT_TOPUP_BELOW_FLOOR"
)

// isPayRejection reports a StartPay error that the swap client or swap server
// returns as a final refusal of the request: an invalid argument, which covers
// a malformed invoice and the swap server's max-fee rejection, an unimplemented
// method on a swap server that does not support the pay, or a failed
// precondition the server marks with a credit pay reason that no retry can
// clear. All are returned before the pay is dispatched or debited, so a
// rejection never leaves anything that could complete the pay. The code and
// reason are read from the status the handler preserves through its wrapping,
// so a transport failure (Unavailable, DeadlineExceeded, Canceled) and an
// error without a status (Unknown) never match. A plain failed precondition,
// such as the server's post-dispatch replay states, carries no reason and stays
// retryable.
func isPayRejection(err error) bool {
	switch status.Code(err) {
	case codes.InvalidArgument, codes.Unimplemented:
		return true

	case codes.FailedPrecondition:
		return hasCreditReason(
			err, creditReasonPayReleased, creditReasonShortfall,
		)

	default:
		return false
	}
}

// hasCreditReason reports whether the status in err carries an ErrorInfo
// detail in the swap server's credit domain naming one of the given reasons.
func hasCreditReason(err error, reasons ...string) bool {
	for _, detail := range status.Convert(err).Details() {
		info, ok := detail.(*errdetails.ErrorInfo)
		if !ok || info.GetDomain() != creditErrorDomain {
			continue
		}

		if slices.Contains(reasons, info.GetReason()) {
			return true
		}
	}

	return false
}

// creditDaemonBridge adapts the daemon and Ark facade to the credit
// subsystem's CreditDaemon interface.
type creditDaemonBridge struct {
	daemon swaps.DaemonConn
	rpc    *waved.RPCServer
}

// Compile-time check that the bridge satisfies the credit daemon surface.
var _ credit.CreditDaemon = (*creditDaemonBridge)(nil)

// IdentityPubKey returns the compressed wallet identity pubkey.
func (b *creditDaemonBridge) IdentityPubKey(ctx context.Context) ([]byte,
	error) {

	key, err := b.daemon.IdentityPubKey(ctx)
	if err != nil {
		return nil, err
	}
	if key == nil {
		return nil, fmt.Errorf("identity pubkey is required")
	}

	return key.SerializeCompressed(), nil
}

// VTXOFloor fetches the operator's live effective VTXO minimum. Credit
// redemptions fail closed when the operator terms cannot be refreshed.
func (b *creditDaemonBridge) VTXOFloor(ctx context.Context) (uint64, error) {
	floor, err := b.rpc.OperatorVTXOFloor(ctx)
	if err != nil {
		return 0, fmt.Errorf("fetch operator VTXO floor: %w", err)
	}

	return floor, nil
}

// SendOOR submits an idempotency-keyed OOR transfer to a pubkey-backed
// destination through the daemon, so the OOR registry dedups the transfer.
func (b *creditDaemonBridge) SendOOR(ctx context.Context,
	destinationPubKey []byte, amountSat uint64, idempotencyKey string,
	existingOnly bool) (string, error) {

	if amountSat > math.MaxInt64 {
		return "", fmt.Errorf("oor amount exceeds int64 range")
	}

	resp, err := b.rpc.SendOOR(ctx, &waverpc.SendOORRequest{
		Recipients: []*waverpc.Output{{
			Destination: &waverpc.Output_Pubkey{
				Pubkey: append(
					[]byte(nil), destinationPubKey...,
				),
			},
			AmountSat: int64(amountSat),
		}},
		IdempotencyKey: idempotencyKey,
		ExistingOnly:   existingOnly,
	})
	if err != nil {
		return "", err
	}

	return resp.GetSessionId(), nil
}

// AllocateReceiveScript allocates a fresh wallet-owned receive destination.
func (b *creditDaemonBridge) AllocateReceiveScript(ctx context.Context,
	label string) ([]byte, []byte, error) {

	var (
		info *swaps.ReceiveInfo
		err  error
	)
	if allocator, ok := b.daemon.(swaps.SingleUseReceiveScriptAllocator); ok {
		info, err = allocator.AllocateSingleUseReceiveScript(
			ctx, label, "", false,
		)
	} else {
		info, err = b.daemon.AllocateReceiveScript(ctx, label)
	}

	if err != nil {
		return nil, nil, err
	}
	if info == nil || len(info.PubKeyXOnly) == 0 ||
		len(info.PkScript) == 0 {
		return nil, nil, fmt.Errorf("receive script is required")
	}

	return append([]byte(nil), info.PubKeyXOnly...),
		append([]byte(nil), info.PkScript...), nil
}

// FindLiveVTXOByPkScript returns the redemption payout even when it has
// already materialized and its indexer registration was removed.
func (b *creditDaemonBridge) FindLiveVTXOByPkScript(ctx context.Context,
	pkScript []byte) (bool, int64, error) {

	vtxo, err := swaps.FindWalletPayout(ctx, b.daemon, pkScript)
	if err != nil {
		return false, 0, err
	}
	if vtxo == nil {
		return false, 0, nil
	}

	return true, vtxo.AmountSat, nil
}

// creditSourceToProto maps a credit funding source to its proto enum.
func creditSourceToProto(source credit.CreditSource) (
	swapclientrpc.CreditFundingSource, error) {

	switch source {
	case credit.SourceLightningReceive:
		return swapclientrpc.
				CreditFundingSource_CREDIT_FUNDING_SOURCE_LIGHTNING_RECEIVE,
			nil

	case credit.SourceArkTopUp:
		return swapclientrpc.
			CreditFundingSource_CREDIT_FUNDING_SOURCE_ARK_TOPUP, nil

	default:
		return 0, fmt.Errorf("unknown credit funding source %d", source)
	}
}

// creditStateFromProtoEnum maps a proto credit state enum to the credit
// domain state. An unknown value maps to the empty state, which the credit
// actor treats as not-yet-terminal.
func creditStateFromProtoEnum(
	state swapclientrpc.CreditOperationState) credit.ServerCreditState {

	switch state {
	case swapclientrpc.CreditOperationState_CREDIT_OPERATION_STATE_CREATED:
		return credit.ServerStateCreated

	case swapclientrpc.
		CreditOperationState_CREDIT_OPERATION_STATE_AWAITING_PAYMENT:
		return credit.ServerStateAwaitingPayment

	case swapclientrpc.CreditOperationState_CREDIT_OPERATION_STATE_CREDITED:
		return credit.ServerStateCredited

	case swapclientrpc.CreditOperationState_CREDIT_OPERATION_STATE_RESERVED:
		return credit.ServerStateReserved

	case swapclientrpc.
		CreditOperationState_CREDIT_OPERATION_STATE_PAYING_LIGHTNING:
		return credit.ServerStatePayingLightning

	case swapclientrpc.CreditOperationState_CREDIT_OPERATION_STATE_DEBITED:
		return credit.ServerStateDebited

	case swapclientrpc.
		CreditOperationState_CREDIT_OPERATION_STATE_SENDING_OOR:
		return credit.ServerStateSendingOOR

	case swapclientrpc.CreditOperationState_CREDIT_OPERATION_STATE_REDEEMED:
		return credit.ServerStateRedeemed

	case swapclientrpc.CreditOperationState_CREDIT_OPERATION_STATE_RELEASED:
		return credit.ServerStateReleased

	case swapclientrpc.CreditOperationState_CREDIT_OPERATION_STATE_EXPIRED:
		return credit.ServerStateExpired

	case swapclientrpc.CreditOperationState_CREDIT_OPERATION_STATE_FAILED:
		return credit.ServerStateFailed

	default:
		return ""
	}
}

// decodeHexHash decodes a hex payment hash to bytes, returning nil on an empty
// or malformed value (the field is informational on the credit row).
func decodeHexHash(hexHash string) []byte {
	if hexHash == "" {
		return nil
	}

	raw, err := hex.DecodeString(hexHash)
	if err != nil {
		return nil
	}

	return raw
}

// validateAccount keeps the credit actor's account binding intact across the
// RPC bridge. The downstream SDK signs with this daemon's wallet identity.
func (b *creditServerBridge) validateAccount(ctx context.Context,
	account []byte) error {

	if b.svc.daemonConn == nil {
		return fmt.Errorf("credit account identity is unavailable")
	}
	key, err := b.svc.daemonConn.IdentityPubKey(ctx)
	if err != nil {
		return err
	}
	if key == nil || !bytes.Equal(account, key.SerializeCompressed()) {
		return status.Error(
			codes.PermissionDenied,
			"credit account does not match wallet identity",
		)
	}

	return nil
}
