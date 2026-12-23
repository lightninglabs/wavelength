package swaps

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btclog/v2"
	loopfsm "github.com/lightninglabs/loop/fsm"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/sdk/bolt11"
	"github.com/lightninglabs/wavelength/swaprpc"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	refundLocktimeNearBlocks      = uint32(3)
	refundLocktimeMaxPollMultiple = uint32(30)
	refundLocktimeMaxPollInterval = time.Minute

	// cooperativeRefundAuthTimeout prevents a wait-for-ready signer from
	// starving the independent sender-only timeout and exit paths.
	cooperativeRefundAuthTimeout = 5 * time.Second

	// maxPayRefundWindowBlocks caps both the absolute locktime horizon and
	// the relative CSV delay on a new pay-side sender-only refund. The
	// invoice's final CLTV delta cannot cap the total Lightning route.
	// One week leaves room for routing and claim recovery.
	maxPayRefundWindowBlocks = uint32(1008)
)

// InSwapFundingIdempotencyKeyPrefix prefixes the idempotency key carried by
// every in-swap funding OOR dispatch. The wallet history layer parses this
// prefix to correlate funding legs whose swap record never persisted its
// funding session id. It is part of the durable dispatch contract: keys
// written with it live in the dispatch-attempt registry, so it must not
// change.
const InSwapFundingIdempotencyKeyPrefix = "in-swap-funding:"

// inSwapFundingIdempotencyKey derives the daemon-side OOR identity for one
// Ark-to-Lightning vHTLC funding intent. The payment hash is the durable swap
// identity, so this format must remain stable across process restarts.
func inSwapFundingIdempotencyKey(hash lntypes.Hash) string {
	return InSwapFundingIdempotencyKeyPrefix + hash.String()
}

// PayState identifies the client-side lifecycle state of an Ark-to-Lightning
// pay flow.
type PayState uint8

const (
	// PayStateCreated means the local SDK session exists but has not yet
	// requested swap parameters from the server.
	PayStateCreated PayState = iota

	// PayStateSwapCreated means the server has accepted the invoice and
	// returned the vHTLC parameters, but the client has not funded it yet.
	PayStateSwapCreated

	// PayStateFundingInitiated means the client durably recorded funding
	// intent and is reconciling or submitting the OOR transfer that funds
	// the vHTLC.
	PayStateFundingInitiated

	// PayStateVHTLCFunded means the expected vHTLC is indexed as live.
	PayStateVHTLCFunded

	// PayStateWaitingForClaim means the server can claim the funded vHTLC
	// after paying the Lightning invoice, and the client is waiting for the
	// claim preimage to become indexed.
	PayStateWaitingForClaim

	// PayStateCompleted means the client observed a valid claim preimage
	// for the payment hash.
	PayStateCompleted

	// PayStateExpired means the negotiated swap deadline elapsed before the
	// client funded a vHTLC or before any accepted funding attempt needed
	// recovery.
	PayStateExpired

	// PayStateRefundInitiated means the funded vHTLC timed out and the
	// client durably recorded refund intent before submitting or
	// reconciling the timeout refund spend.
	PayStateRefundInitiated

	// PayStateRefunded means the client observed or submitted a timeout
	// refund spend for the funded vHTLC. This is terminal because the
	// Lightning invoice was not paid, but the client's Ark funds were
	// recovered.
	PayStateRefunded

	// PayStateNeedsIntervention means the client observed anomalous
	// funding or claim data that should be preserved for operator
	// inspection instead of being collapsed into a generic failure.
	PayStateNeedsIntervention

	// PayStateFailed means the local client flow hit an unrecoverable
	// error.
	PayStateFailed
)

// String returns a human-readable pay state name.
func (s PayState) String() string {
	switch s {
	case PayStateCreated:
		return "Created"

	case PayStateSwapCreated:
		return "SwapCreated"

	case PayStateFundingInitiated:
		return "FundingInitiated"

	case PayStateVHTLCFunded:
		return "VHTLCFunded"

	case PayStateWaitingForClaim:
		return "WaitingForClaim"

	case PayStateCompleted:
		return "Completed"

	case PayStateExpired:
		return "Expired"

	case PayStateRefundInitiated:
		return "RefundInitiated"

	case PayStateRefunded:
		return "Refunded"

	case PayStateNeedsIntervention:
		return "NeedsIntervention"

	case PayStateFailed:
		return "Failed"

	default:
		return fmt.Sprintf("Unknown(%d)", s)
	}
}

// IsTerminal returns true if no more pay lifecycle work should run.
func (s PayState) IsTerminal() bool {
	return s == PayStateCompleted ||
		s == PayStateExpired ||
		s == PayStateRefunded ||
		s == PayStateNeedsIntervention ||
		s == PayStateFailed
}

// payEvent identifies one transition edge in the pay FSM.
type payEvent = loopfsm.EventType

const (
	// payEventAdvance asks the current Loop FSM state to reconcile the pay
	// session against daemon, server, and indexer state.
	payEventAdvance = loopfsm.EventType("OnAdvance")

	// payEventSwapCreated records that the server returned the in-swap
	// configuration and the SDK derived the matching vHTLC script.
	payEventSwapCreated = loopfsm.EventType("OnSwapCreated")

	// payEventFundingInitiated records durable funding intent before the
	// client submits or retries the OOR funding transfer.
	payEventFundingInitiated = loopfsm.EventType("OnFundingInitiated")

	// payEventVHTLCFunded records that the expected vHTLC is live.
	payEventVHTLCFunded = loopfsm.EventType("OnVHTLCFunded")

	// payEventWaitForClaim records that the funded vHTLC can now be claimed
	// by the server after it pays the Lightning invoice.
	payEventWaitForClaim = loopfsm.EventType("OnWaitForClaim")

	// payEventCompleted records terminal success.
	payEventCompleted = loopfsm.EventType("OnCompleted")

	// payEventExpired records terminal expiry.
	payEventExpired = loopfsm.EventType("OnExpired")

	// payEventRefundInitiated records durable refund intent before the
	// client submits or reconciles a timeout refund spend.
	payEventRefundInitiated = loopfsm.EventType("OnRefundInitiated")

	// payEventRefunded records terminal recovery of the timed-out vHTLC.
	payEventRefunded = loopfsm.EventType("OnRefunded")

	// payEventNeedsIntervention records a terminal anomalous state that
	// requires operator inspection.
	payEventNeedsIntervention = loopfsm.EventType("OnNeedsIntervention")

	// payEventFailed records terminal local failure.
	payEventFailed = loopfsm.EventType("OnFailed")
)

// payTransitions is the complete transition descriptor for client-side
// Ark-to-Lightning payments.
var payTransitions = map[PayState]map[payEvent]PayState{
	PayStateCreated: {
		payEventSwapCreated:       PayStateSwapCreated,
		payEventExpired:           PayStateExpired,
		payEventNeedsIntervention: PayStateNeedsIntervention,
		payEventFailed:            PayStateFailed,
	},
	PayStateSwapCreated: {
		payEventFundingInitiated:  PayStateFundingInitiated,
		payEventVHTLCFunded:       PayStateVHTLCFunded,
		payEventCompleted:         PayStateCompleted,
		payEventExpired:           PayStateExpired,
		payEventRefundInitiated:   PayStateRefundInitiated,
		payEventNeedsIntervention: PayStateNeedsIntervention,
		payEventFailed:            PayStateFailed,
	},
	PayStateFundingInitiated: {
		payEventVHTLCFunded:       PayStateVHTLCFunded,
		payEventCompleted:         PayStateCompleted,
		payEventExpired:           PayStateExpired,
		payEventRefundInitiated:   PayStateRefundInitiated,
		payEventNeedsIntervention: PayStateNeedsIntervention,
		payEventFailed:            PayStateFailed,
	},
	PayStateVHTLCFunded: {
		payEventWaitForClaim:      PayStateWaitingForClaim,
		payEventCompleted:         PayStateCompleted,
		payEventExpired:           PayStateExpired,
		payEventRefundInitiated:   PayStateRefundInitiated,
		payEventNeedsIntervention: PayStateNeedsIntervention,
		payEventFailed:            PayStateFailed,
	},
	PayStateWaitingForClaim: {
		payEventCompleted:         PayStateCompleted,
		payEventExpired:           PayStateExpired,
		payEventRefundInitiated:   PayStateRefundInitiated,
		payEventRefunded:          PayStateRefunded,
		payEventNeedsIntervention: PayStateNeedsIntervention,
		payEventFailed:            PayStateFailed,
	},
	PayStateRefundInitiated: {
		payEventCompleted:         PayStateCompleted,
		payEventRefunded:          PayStateRefunded,
		payEventNeedsIntervention: PayStateNeedsIntervention,
		payEventFailed:            PayStateFailed,
	},
}

// paySession owns one blocking Ark-to-Lightning payment flow.
type paySession struct {
	client *SwapClient

	invoice          string
	amountSat        uint64
	assetRef         string
	assetAmount      uint64
	taprootAssetRoot []byte
	htlcPublished    bool
	refundAttempt    uint32
	// publishPermanentFailure stops tight retry spam in this process if the
	// swap server rejected PublishInArkHtlc with a permanent status code.
	publishPermanentFailure bool
	// assetSealedPackage caches the verified sealed Ark asset package in
	// memory for custom-input timeout refunds; it is re-fetched from the
	// daemon on restart rather than persisted in SQLite.
	assetSealedPackage []byte
	maxFeeSat          uint64
	maxCreditSat       uint64
	state              PayState
	createdAt          time.Time
	updatedAt          time.Time

	cfg                 *InSwapConfig
	vhtlcPolicy         *arkscript.VHTLCPolicy
	vhtlcPkScript       []byte
	vhtlcPolicyTemplate []byte
	vhtlcOutpoint       string
	vhtlcAmount         int64
	fundingSessionID    string
	refundReceivePubKey []byte
	refundReceiveScript []byte
	// refundSessionID stores the daemon OOR session id when this process
	// submitted the refund, or the observed spender txid when a resume
	// adopts an already-indexed refund spend.
	refundSessionID         string
	refundRecoveryID        string
	refundRecoveryFailureAt time.Time
	preimage                *lntypes.Preimage
	interventionReason      string
	clientPubKey            *btcec.PublicKey
	operatorPubKey          *btcec.PublicKey
	serverPubKey            *btcec.PublicKey
}

// PaySession is the exported alias for the client-side Ark-to-Lightning swap
// session type. A session is not safe for concurrent method calls; callers
// should not call Wait, State, or other methods from multiple goroutines at
// the same time.
type PaySession = paySession

// State returns the current client-side pay lifecycle state.
func (s *paySession) State() PayState {
	if s == nil {
		return PayStateFailed
	}

	return s.state
}

// AssetRef returns the canonical Taproot Asset reference for an in-Ark asset
// pay session, or an empty string for plain Bitcoin payments.
func (s *paySession) AssetRef() string {
	if s == nil {
		return ""
	}

	return s.assetRef
}

// AssetAmount returns the Taproot Asset unit count for an in-Ark asset pay
// session, or zero for plain Bitcoin payments.
func (s *paySession) AssetAmount() uint64 {
	if s == nil {
		return 0
	}

	return s.assetAmount
}

// isAsset reports whether this pay session settles a Taproot Asset inside Ark
// rather than plain Bitcoin.
func (s *paySession) isAsset() bool {
	return s != nil && (s.assetRef != "" || s.assetAmount > 0)
}

// composedVHTLCPolicy composes the session's vHTLC policy with its 32-byte
// Taproot Asset commitment sibling root returned by SendAssetOOR.
func (s *paySession) composedVHTLCPolicy() (*arkscript.ComposedVHTLCPolicy,
	error) {

	if s == nil || s.vhtlcPolicy == nil {
		return nil, fmt.Errorf("pay vHTLC policy is not initialized")
	}
	if !isNonZeroAssetRoot(s.taprootAssetRoot) {
		return nil, fmt.Errorf("pay taproot asset root must be 32 " +
			"non-zero bytes")
	}

	var root chainhash.Hash
	copy(root[:], s.taprootAssetRoot)

	return s.vhtlcPolicy.ComposeWithSiblingRoot(root)
}

// PaymentHash returns the Lightning payment hash for this pay session.
//
// The value becomes available once the swap server has accepted the payment
// request and the session has enough durable identity to be resumed later. A
// daemon-owned background executor can use it as the worker key without
// re-parsing the BOLT-11 invoice or reaching into unexported session config.
func (s *paySession) PaymentHash() lntypes.Hash {
	if s == nil || s.cfg == nil {
		return lntypes.Hash{}
	}

	return s.cfg.PaymentHash
}

// InterventionReason returns the durable operator-facing reason for a
// NeedsIntervention pay session.
func (s *paySession) InterventionReason() string {
	if s == nil || s.state != PayStateNeedsIntervention {
		return ""
	}

	return s.interventionReason
}

// TerminalReason returns the durable explanation for a terminal pay session.
func (s *paySession) TerminalReason() string {
	if s == nil {
		return ""
	}

	return s.interventionReason
}

// terminalErr converts one terminal pay state into the public blocking API
// error returned by runUntil.
func (s *paySession) terminalErr() error {
	if s == nil {
		return fmt.Errorf("pay session must be provided")
	}

	switch s.state {
	case PayStateExpired:
		return errSwapExpired

	case PayStateRefunded:
		return ErrSwapRefunded

	case PayStateNeedsIntervention:
		return newInterventionError(s.interventionReason, nil)

	case PayStateFailed:
		return newFailureError(s.interventionReason, nil)

	default:
		return fmt.Errorf("pay session stopped in terminal state %s",
			s.state)
	}
}

// markExpired persists terminal expiry for the pay session and returns the
// canonical expiry error.
func (s *paySession) markExpired(ctx context.Context, reason string) error {
	if s == nil {
		return errSwapExpired
	}

	if s.state != PayStateExpired {
		s.client.log.InfoS(ctx, "Pay swap expired",
			btclog.Hex("hash", s.cfg.PaymentHash[:]),
			slog.String("reason", reason),
		)

		err := s.mutateAndPersist(ctx, func() error {
			return s.transition(payEventExpired)
		})
		if err != nil {
			return err
		}
	}

	return errSwapExpired
}

// initiateRefund records timeout-refund intent for a funded pay-side vHTLC.
func (s *paySession) initiateRefund(ctx context.Context, reason string) error {
	if s == nil {
		return errSwapExpired
	}

	if s.state == PayStateRefundInitiated {
		return nil
	}

	s.client.log.InfoS(ctx, "Pay swap refund initiated",
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("reason", reason),
		slog.String("outpoint", s.vhtlcOutpoint),
		slog.Int64("amount_sat", s.vhtlcAmount),
	)

	return s.mutateAndPersist(ctx, func() error {
		s.interventionReason = reason

		return s.transition(payEventRefundInitiated)
	})
}

// needsIntervention persists one anomalous pay-side condition and returns the
// canonical intervention error for the blocking API surface.
func (s *paySession) needsIntervention(ctx context.Context, reason string,
	cause error, mutate func()) error {

	if s == nil {
		return newInterventionError(reason, cause)
	}

	s.client.log.WarnS(ctx, "Pay swap needs intervention",
		cause,
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("reason", reason),
		slog.String("outpoint", s.vhtlcOutpoint),
		slog.Int64("amount_sat", s.vhtlcAmount),
	)

	err := s.mutateAndPersist(ctx, func() error {
		if mutate != nil {
			mutate()
		}

		s.interventionReason = reason
		if s.state == PayStateNeedsIntervention {
			return nil
		}

		return s.transition(payEventNeedsIntervention)
	})
	if err != nil {
		return err
	}

	return newInterventionError(reason, cause)
}

// failTerminal persists one safely-classified pay-side terminal failure and
// returns the canonical failure error for the blocking API surface.
func (s *paySession) failTerminal(ctx context.Context, reason string,
	cause error, mutate func()) error {

	if s == nil {
		return newFailureError(reason, cause)
	}

	s.client.log.WarnS(ctx, "Pay swap failed",
		cause,
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("reason", reason),
		slog.String("outpoint", s.vhtlcOutpoint),
		slog.Int64("amount_sat", s.vhtlcAmount),
	)

	err := s.mutateAndPersist(ctx, func() error {
		if mutate != nil {
			mutate()
		}

		s.interventionReason = reason
		if s.state == PayStateFailed {
			return nil
		}

		return s.transition(payEventFailed)
	})
	if err != nil {
		return err
	}

	return newFailureError(reason, cause)
}

// PayViaLightning performs a complete Ark-to-Lightning swap in a single
// blocking call. The client creates an in-swap with the server, funds the
// server-claimable vHTLC, then waits until the authoritative indexer exposes
// the vHTLC claim preimage.
func (c *SwapClient) PayViaLightning(ctx context.Context, invoice string,
	maxFeeSat uint64) (*PayResult, error) {

	session, err := c.StartPayViaLightning(ctx, invoice, maxFeeSat)
	if err != nil {
		return nil, err
	}

	return session.Wait(ctx)
}

// StartPayViaLightning creates an Ark-to-Lightning pay session and advances it
// until the server has accepted the swap and the client derived the exact
// vHTLC script it must fund.
func (c *SwapClient) StartPayViaLightning(ctx context.Context, invoice string,
	maxFeeSat uint64) (*PaySession, error) {

	return c.StartPayViaLightningWithCredits(ctx, invoice, maxFeeSat, 0)
}

// StartPayViaLightningWithCredits creates an Ark-to-Lightning pay session and
// allows the swap server to reserve up to maxCreditSat credits.
func (c *SwapClient) StartPayViaLightningWithCredits(ctx context.Context,
	invoice string, maxFeeSat uint64, maxCreditSat uint64) (*PaySession,
	error) {

	return c.StartPayViaLightningWithAmount(
		ctx, invoice, maxFeeSat, maxCreditSat, 0,
	)
}

// StartPayViaLightningWithAmount persists the exact amount before server
// admission.
func (c *SwapClient) StartPayViaLightningWithAmount(ctx context.Context,
	invoice string, maxFeeSat, maxCreditSat, amountSat uint64) (*PaySession,
	error) {

	key, err := c.daemon.IdentityPubKey(ctx)
	if err != nil {
		return nil, newRetryableActionError(
			fmt.Errorf("get client pubkey: %w", err),
		)
	}
	decoded, err := decodePayInvoice(invoice, c.chainParams)
	if err != nil {
		return nil, err
	}
	if decoded.PaymentHash == nil {
		return nil, fmt.Errorf("invoice payment hash is required")
	}
	if _, err := bolt11.AmountMSat(decoded, amountSat); err != nil {
		return nil, err
	}
	if decoded.MilliSat != nil {
		amountSat = 0
	}

	if c.store != nil {
		row, err := c.store.queries.GetPaySwap(
			ctx, decoded.PaymentHash[:],
		)
		if err == nil {
			if err := c.ValidatePayAuthorizationWithAmount(
				ctx, invoice, maxFeeSat, maxCreditSat,
				amountSat,
			); err != nil {
				return nil, err
			}

			return paySessionFromRow(ctx, c, row)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if _, err := c.authorizePay(
		ctx, invoice, maxFeeSat, maxCreditSat, key, amountSat,
	); err != nil {
		return nil, err
	}

	session := &paySession{
		client:       c,
		invoice:      invoice,
		amountSat:    amountSat,
		maxFeeSat:    maxFeeSat,
		maxCreditSat: maxCreditSat,
		state:        PayStateCreated,
	}

	if err := session.runUntil(ctx, PayStateSwapCreated); err != nil {
		return c.resumePayAdmission(ctx, err)
	}

	return session, nil
}

// PayInArkAsset performs a complete same-Ark Taproot Asset BOLT-11 payment in
// a single blocking call. The caller must explicitly confirm expectedAssetRef
// and expectedAssetAmount (typically obtained from QuotePayInArkAsset).
func (c *SwapClient) PayInArkAsset(ctx context.Context, invoice string,
	expectedAssetRef string, expectedAssetAmount uint64) (*PayResult,
	error) {

	session, err := c.StartPayInArkAsset(
		ctx, invoice, expectedAssetRef, expectedAssetAmount,
	)
	if err != nil {
		return nil, err
	}

	return session.Wait(ctx)
}

// StartPayInArkAsset creates a same-Ark Taproot Asset pay session for an
// amountless BOLT-11 invoice after verifying the server's returned asset ref
// and amount match the caller's explicitly confirmed terms.
func (c *SwapClient) StartPayInArkAsset(ctx context.Context, invoice string,
	expectedAssetRef string, expectedAssetAmount uint64) (*PaySession,
	error) {

	if c == nil || c.server == nil {
		return nil, fmt.Errorf("swap server is required")
	}
	if _, ok := c.server.(AssetSwapServerConn); !ok {
		return nil, fmt.Errorf("swap server transport does not " +
			"support in-Ark asset payments")
	}
	if c.daemon == nil {
		return nil, fmt.Errorf("daemon connection is required")
	}
	assetDaemon, ok := c.daemon.(AssetDaemonConn)
	if !ok {
		return nil, fmt.Errorf("daemon connection does not support " +
			"Taproot Asset swaps")
	}

	parsedExpectedRef, err := tapsdk.ParseAssetRef(expectedAssetRef)
	if err != nil {
		return nil, fmt.Errorf("invalid expected asset ref: %w", err)
	}
	if expectedAssetAmount == 0 || expectedAssetAmount > math.MaxInt64 {
		return nil, fmt.Errorf("expected asset amount must be a " +
			"positive int64")
	}

	decoded, err := decodePayInvoice(invoice, c.chainParams)
	if err != nil {
		return nil, err
	}
	if decoded.PaymentHash == nil {
		return nil, fmt.Errorf("invoice payment hash is required")
	}
	if decoded.MilliSat != nil {
		return nil, fmt.Errorf("in-Ark asset invoice must be " +
			"amountless")
	}

	key, err := c.daemon.IdentityPubKey(ctx)
	if err != nil {
		return nil, newRetryableActionError(
			fmt.Errorf("get client pubkey: %w", err),
		)
	}

	expectedRef := parsedExpectedRef.String()
	if c.store != nil {
		row, err := c.store.queries.GetPaySwap(
			ctx, decoded.PaymentHash[:],
		)
		if err == nil {
			sameAmt := uint64(row.AssetAmount) ==
				expectedAssetAmount
			if row.Invoice != invoice ||
				row.AssetRef != expectedRef ||
				!sameAmt ||
				!bytes.Equal(
					row.ClientPubkey,
					key.SerializeCompressed(),
				) {
				return nil, ErrPayAuthorizationMismatch
			}

			return paySessionFromRow(ctx, c, row)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}

	// Preflight daemon support (assets enabled, modern RPCs, and a valid
	// assets.defaultexitaddress for this asset ref) before writing durable
	// state or claiming the receive intent on the swap server.
	if err := assetDaemon.CheckInArkAssetSwapReadiness(
		ctx, expectedRef,
	); err != nil {
		return nil, fmt.Errorf("in-Ark asset swap readiness check "+
			"failed: %w", err)
	}

	if _, err := c.authorizeAssetPay(
		ctx, invoice, expectedRef, expectedAssetAmount, key,
	); err != nil {
		return nil, err
	}

	session := &paySession{
		client:      c,
		invoice:     invoice,
		assetRef:    expectedRef,
		assetAmount: expectedAssetAmount,
		state:       PayStateCreated,
	}

	if err := session.runUntil(ctx, PayStateSwapCreated); err != nil {
		existing, resumeErr := c.resumePayAdmission(ctx, err)
		if resumeErr != nil {
			return nil, resumeErr
		}
		if !existing.isAsset() ||
			existing.invoice != invoice ||
			existing.assetRef != parsedExpectedRef.String() ||
			existing.assetAmount != expectedAssetAmount {
			return nil, ErrPayAuthorizationMismatch
		}

		return existing, nil
	}

	return session, nil
}

// Wait blocks until the server either claims the funded vHTLC with the
// expected preimage or the pay session reaches a terminal error state.
func (s *paySession) Wait(ctx context.Context) (*PayResult, error) {
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("pay session must be provided")
	}

	if err := s.runUntil(ctx, PayStateCompleted); err != nil {
		return nil, err
	}

	return &PayResult{
		PaymentHash:      s.cfg.PaymentHash,
		Preimage:         *s.preimage,
		FundingSessionID: s.fundingSessionID,
		FeeSat:           s.cfg.FeeSat,
		AssetRef:         s.assetRef,
		AssetAmount:      s.assetAmount,
	}, nil
}

// runUntil advances the pay FSM until the target or a terminal state is
// reached.
func (s *paySession) runUntil(ctx context.Context, target PayState) error {
	machine := newPayLoopFSM(s, target)

	for s.state != target {
		if s.state.IsTerminal() {
			if s.state == PayStateCompleted {
				return nil
			}

			return s.terminalErr()
		}

		if err := machine.advance(ctx); err != nil {
			return err
		}
	}

	return nil
}

// transition applies one pay FSM event to the current state.
func (s *paySession) transition(event payEvent) error {
	next, ok := payTransitions[s.state][event]
	if !ok {
		return fmt.Errorf("invalid pay transition %s -> %s", s.state,
			event)
	}

	s.state = next

	return nil
}

// createSwap requests in-swap parameters from the server and derives the
// exact vHTLC script the client must fund.
func (s *paySession) createSwap(ctx context.Context) error {
	if s.isAsset() {
		return s.createAssetSwap(ctx)
	}
	clientKey, err := s.client.daemon.IdentityPubKey(ctx)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("get client pubkey: %w", err),
		)
	}

	if _, err := s.client.authorizePay(
		ctx, s.invoice, s.maxFeeSat, s.maxCreditSat, clientKey,
		s.amountSat,
	); err != nil {
		return err
	}

	// The recovery proof also binds the participant script key even though
	// it currently equals the daemon identity key.
	ownerFields := [][]byte{
		clientKey.SerializeCompressed(),
		[]byte(s.invoice),
		recoveryUint64Field(s.maxFeeSat),
	}
	if s.amountSat != 0 {
		ownerFields = append(
			ownerFields, recoveryUint64Field(s.amountSat),
		)
	}
	ownerProof, err := newSwapOwnerProof(
		ctx, s.client.daemon, clientKey, swapRecoveryAuthCreateIn,
		s.client.currentTime().Unix(), ownerFields...,
	)
	if err != nil {
		return fmt.Errorf("create owner proof: %w", err)
	}

	var cfg *InSwapConfig
	if s.amountSat != 0 {
		server, ok := s.client.server.(interface {
			CreateInSwapWithAmount(context.Context, string, uint64,
				*btcec.PublicKey, []byte, uint64,
				*swaprpc.SwapOwnerProof,
				uint64) (*InSwapConfig, error)
		})
		if !ok {
			return fmt.Errorf("swap transport does not support " +
				"payer amounts")
		}
		cfg, err = server.CreateInSwapWithAmount(
			ctx, s.invoice, s.maxFeeSat, clientKey,
			clientKey.SerializeCompressed(), s.maxCreditSat,
			ownerProof, s.amountSat,
		)
	} else if server, ok := s.client.server.(interface {
		CreateInSwapWithCredits(context.Context, string, uint64,
			*btcec.PublicKey, []byte, uint64,
			*swaprpc.SwapOwnerProof) (*InSwapConfig, error)
	}); ok {

		cfg, err = server.CreateInSwapWithCredits(
			ctx, s.invoice, s.maxFeeSat, clientKey,
			clientKey.SerializeCompressed(), s.maxCreditSat,
			ownerProof,
		)
	} else {
		cfg, err = s.client.server.CreateInSwap(
			ctx, s.invoice, s.maxFeeSat, clientKey, ownerProof,
		)
	}
	if err != nil {
		return fmt.Errorf("create in-swap: %w", err)
	}
	if cfg == nil {
		return fmt.Errorf("in-swap config is required")
	}
	if cfg.SettlementType == "" {
		cfg.SettlementType = SettlementTypeLightning
	}

	err = validateInSwapQuote(
		s.invoice, s.maxFeeSat, s.maxCreditSat, cfg,
		s.client.chainParams, s.amountSat,
	)
	if err != nil {
		return fmt.Errorf("validate in-swap quote: %w", err)
	}

	if cfg.SettlementType == SettlementTypeCredit {
		var creditAppliedSat uint64
		if cfg.CreditQuote != nil {
			creditAppliedSat = cfg.CreditQuote.CreditAppliedSat
		}

		s.client.log.InfoS(ctx, "Credit in-swap completed",
			btclog.Hex("hash", cfg.PaymentHash[:]),
			slog.Uint64("credit_applied_sat", creditAppliedSat),
			slog.Time("deadline", cfg.Expiry),
		)

		return s.mutateAndPersist(ctx, func() error {
			if s.createdAt.IsZero() {
				s.createdAt = s.client.currentTime()
			}
			s.cfg = cfg
			s.preimage = cfg.Preimage
			s.clientPubKey = clientKey
			s.operatorPubKey = clientKey
			s.serverPubKey = clientKey
			if err := s.transition(
				payEventSwapCreated,
			); err != nil {
				return err
			}

			return s.transition(payEventCompleted)
		})
	}

	if err := vhtlcTiming(cfg.VHTLCConfig).ValidateOrder(); err != nil {
		return fmt.Errorf("validate in-swap vHTLC timing: %w", err)
	}

	operatorKey, err := s.client.daemon.OperatorPubKey(ctx)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("get operator pubkey: %w", err),
		)
	}

	// The LN payment hash is already SHA256(preimage), which is the value
	// the vHTLC script commits to for its hashlock branch.
	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:       clientKey,
		Receiver:     cfg.ServerPubkey,
		Server:       operatorKey,
		PreimageHash: cfg.PaymentHash,
		RefundLocktime: cfg.VHTLCConfig.
			RefundLocktime,
		UnilateralClaimDelay: cfg.VHTLCConfig.
			UnilateralClaimDelay,
		UnilateralRefundDelay: cfg.VHTLCConfig.
			UnilateralRefundDelay,
		UnilateralRefundWithoutReceiverDelay: cfg.
			VHTLCConfig.
			UnilateralRefundWithoutReceiverDelay,
	})
	if err != nil {
		return fmt.Errorf("build vHTLC policy: %w", err)
	}

	pkScript, err := policy.PkScript()
	if err != nil {
		return fmt.Errorf("get vHTLC pkScript: %w", err)
	}

	policyTemplate, err := encodeVHTLCPolicyTemplate(policy)
	if err != nil {
		return fmt.Errorf("encode vHTLC policy: %w", err)
	}

	s.client.log.InfoS(ctx, "In-swap created",
		btclog.Hex("hash", cfg.PaymentHash[:]),
		slog.Int64("amount_sat", cfg.AmountSat),
		slog.Uint64("fee_sat", cfg.FeeSat),
		slog.String("settlement_type", string(cfg.SettlementType)),
		slog.Time("deadline", cfg.Expiry),
	)

	return s.mutateAndPersist(ctx, func() error {
		if s.createdAt.IsZero() {
			s.createdAt = s.client.currentTime()
		}
		s.cfg = cfg
		s.vhtlcPolicy = policy
		s.vhtlcPkScript = pkScript
		s.vhtlcPolicyTemplate = policyTemplate
		s.clientPubKey = clientKey
		s.operatorPubKey = operatorKey
		s.serverPubKey = cfg.ServerPubkey

		return s.transition(payEventSwapCreated)
	})
}

// createAssetSwap claims an in-Ark Taproot Asset receive intent on the swap
// server and derives the uncomposed vHTLC policy template that SendAssetOOR
// will compose with the transfer's Taproot Asset commitment root.
func (s *paySession) createAssetSwap(ctx context.Context) error {
	clientKey, err := s.client.daemon.IdentityPubKey(ctx)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("get client pubkey: %w", err),
		)
	}

	ownerFields := [][]byte{
		clientKey.SerializeCompressed(),
		[]byte(s.invoice),
		recoveryUint64Field(0),
	}
	ownerProof, err := newSwapOwnerProof(
		ctx, s.client.daemon, clientKey, swapRecoveryAuthCreateIn,
		s.client.currentTime().Unix(), ownerFields...,
	)
	if err != nil {
		return fmt.Errorf("create owner proof: %w", err)
	}

	cfg, err := s.client.server.CreateInSwap(
		ctx, s.invoice, 0, clientKey, ownerProof,
	)
	if err != nil {
		return fmt.Errorf("create in-ark asset swap: %w", err)
	}
	if err := validateInArkAssetSwapConfig(
		s.invoice, s.assetRef, s.assetAmount, cfg, s.client.chainParams,
	); err != nil {
		return fmt.Errorf("validate in-ark asset swap: %w", err)
	}

	if err := vhtlcTiming(cfg.VHTLCConfig).ValidateOrder(); err != nil {
		return fmt.Errorf("validate in-swap vHTLC timing: %w", err)
	}

	operatorKey, err := s.client.daemon.OperatorPubKey(ctx)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("get operator pubkey: %w", err),
		)
	}

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:       clientKey,
		Receiver:     cfg.ServerPubkey,
		Server:       operatorKey,
		PreimageHash: cfg.PaymentHash,
		RefundLocktime: cfg.VHTLCConfig.
			RefundLocktime,
		UnilateralClaimDelay: cfg.VHTLCConfig.
			UnilateralClaimDelay,
		UnilateralRefundDelay: cfg.VHTLCConfig.
			UnilateralRefundDelay,
		UnilateralRefundWithoutReceiverDelay: cfg.
			VHTLCConfig.
			UnilateralRefundWithoutReceiverDelay,
	})
	if err != nil {
		return fmt.Errorf("build asset vHTLC policy: %w", err)
	}

	policyTemplate, err := encodeVHTLCPolicyTemplate(policy)
	if err != nil {
		return fmt.Errorf("encode asset vHTLC policy: %w", err)
	}

	s.client.log.InfoS(ctx, "In-Ark asset swap created",
		btclog.Hex("hash", cfg.PaymentHash[:]),
		slog.String("asset_ref", s.assetRef),
		slog.Uint64("asset_amount", s.assetAmount),
		slog.Time("deadline", cfg.Expiry),
	)

	// Keep vhtlcPkScript empty until SendAssetOOR returns the composed
	// Taproot Asset root so no lookup can query an uncomposed script.
	return s.mutateAndPersist(ctx, func() error {
		if s.createdAt.IsZero() {
			s.createdAt = s.client.currentTime()
		}
		s.cfg = cfg
		s.vhtlcPolicy = policy
		s.vhtlcPkScript = nil
		s.vhtlcPolicyTemplate = policyTemplate
		s.clientPubKey = clientKey
		s.operatorPubKey = operatorKey
		s.serverPubKey = cfg.ServerPubkey

		return s.transition(payEventSwapCreated)
	})
}

// ensureFundingStillSafe refuses fresh funding once the local wall-clock
// deadline is exhausted or the sender-only refund timing is unsafe.
// Already-initiated funding remains eligible for keyed reconciliation.
func (s *paySession) ensureFundingStillSafe(ctx context.Context) error {
	if s.fundingAdmissionClosed() {
		return s.markExpired(
			ctx, fmt.Sprintf("funding deadline %s is too close "+
				"or already reached", s.cfg.Expiry),
		)
	}

	height, err := s.client.daemon.BlockHeight(ctx)
	if err != nil {

		// A failed height lookup is not chain state. Refuse nothing and
		// retry the admission decision once a height is readable.
		return newRetryableActionError(
			fmt.Errorf("get block height: %w", err),
		)
	}

	if height+s.client.refundLocktimeBuffer >=
		s.cfg.VHTLCConfig.RefundLocktime {
		return s.failTerminal(
			ctx, fmt.Sprintf("refund locktime %d is too close at "+
				"height %d", s.cfg.VHTLCConfig.RefundLocktime,
				height),
			nil,
			nil,
		)
	}
	// FundingInitiated can represent a previously accepted OOR whose reply
	// was lost. Keep reconciling those sessions after an upgrade; only a
	// fresh SwapCreated session can be rejected without stranding funds.
	if s.state == PayStateSwapCreated {
		if err := vhtlcTiming(s.cfg.VHTLCConfig).ValidateRefundWindow(
			height, maxPayRefundWindowBlocks,
		); err != nil {
			return s.failTerminal(
				ctx, fmt.Sprintf("unsafe refund window: %v",
					err),
				nil,
				nil,
			)
		}
	}

	return nil
}

// fundingAdmissionDeadline returns the wall-clock cutoff shared with Waved.
// The local safety buffer closes admission before the swap's hard expiry so a
// newly accepted vHTLC still has time to propagate and be reconciled.
func (s *paySession) fundingAdmissionDeadline() time.Time {
	if s == nil || s.cfg == nil || s.cfg.Expiry.IsZero() {
		return time.Time{}
	}

	return s.cfg.Expiry.Add(-s.client.fundingExpiryBuffer)
}

func (s *paySession) fundingAdmissionClosed() bool {
	deadline := s.fundingAdmissionDeadline()

	return !deadline.IsZero() &&
		!s.client.currentTime().Before(deadline)
}

// fundOrAdoptVHTLC reconciles already-indexed state before submitting funding,
// then records funding intent once the daemon accepts the OOR transfer.
func (s *paySession) fundOrAdoptVHTLC(ctx context.Context) error {
	if !s.isAsset() || isNonZeroAssetRoot(s.taprootAssetRoot) {
		funded, err := s.observeLiveVHTLC(ctx)
		switch {
		// A fresh in-swap has not funded its vHTLC yet, so the script
		// is not registered with the authoritative indexer and the
		// pre-funding adopt query is expected to be rejected on the
		// first pass. Log it at debug so it is not mistaken for the
		// genuine receive-side registration loop tracked in #538; only
		// real query failures warrant a warning.
		case err != nil && isUnregisteredScriptErr(err):
			s.client.log.DebugS(
				ctx,
				"In-swap vHTLC not yet registered before "+
					"funding",
				slog.String("err", err.Error()),
				btclog.Hex("hash", s.cfg.PaymentHash[:]),
			)

		case err != nil:
			s.client.log.WarnS(
				ctx,
				"Unable to query in-swap vHTLC before funding",
				err,
				btclog.Hex("hash", s.cfg.PaymentHash[:]),
			)
		}
		if s.state == PayStateRefundInitiated {
			return nil
		}
		if funded {
			return s.mutateAndPersist(ctx, func() error {
				return s.transition(payEventVHTLCFunded)
			})
		}
	}

	if err := s.ensureFundingStillSafe(ctx); err != nil {
		return err
	}

	if s.state == PayStateSwapCreated {
		if err := s.mutateAndPersist(ctx, func() error {
			return s.transition(payEventFundingInitiated)
		}); err != nil {
			return err
		}
	}

	return s.ensureFundingSubmitted(ctx, true)
}

// waitForFundedVHTLC waits until either the funded vHTLC becomes live or the
// server claims it quickly enough that the preimage is indexed first.
func (s *paySession) waitForFundedVHTLC(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		// A funding OOR the operator rejected means no vHTLC was
		// created; fail fast with the reason rather than waiting for
		// funding that can never land.
		if err := s.checkFundingRejected(ctx); err != nil {
			return err
		}

		if !s.isAsset() || (isNonZeroAssetRoot(s.taprootAssetRoot) &&
			len(s.vhtlcPkScript) > 0) {

			done, err := s.pollFundedOrClaimedVHTLC(ctx)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
		}

		// Once admission closes, a FundingInitiated session is
		// ambiguous: the original detached OOR may have committed even
		// when its RPC response was lost. Skip terminal expiry here and
		// issue a read-only keyed reconciliation below. Waved's
		// matching admission deadline guarantees that a NotFound
		// response cannot later turn into a fresh transfer.
		if s.fundingSessionID == "" && !s.fundingAdmissionClosed() {
			if err := s.ensureFundingStillSafe(ctx); err != nil {
				return err
			}
		}

		if err := s.ensureFundingSubmitted(ctx, false); err != nil {
			return err
		}
		if s.state == PayStateVHTLCFunded {

			// A keyed replay can recover the original outpoint and
			// advance the durable state without waiting for the
			// authoritative indexer. Return control to the FSM so
			// it can enter WaitingForClaim instead of remaining
			// inside the FundingInitiated action after its state
			// already changed.
			return nil
		}

		if err := s.waitForNextPoll(ctx); err != nil {
			if errors.Is(err, errSwapExpired) {
				if s.fundingSessionID != "" {
					return waitForFixedPoll(
						ctx, s.client.waitPollInterval,
					)
				}

				// The ambiguity grace can span the hard swap
				// expiry. Never let that timer bypass
				// authoritative keyed reconciliation: force an
				// immediate existing-only probe, which either
				// recovers the winner, expires on NotFound, or
				// remains retryable.
				return s.ensureFundingSubmitted(ctx, true)
			}

			return err
		}
	}
}

// ensureFundingSubmitted records or retries the pay-side OOR funding send.
// When a session resumes in FundingInitiated without a persisted session id,
// the method waits through a short ambiguity window before retrying the send so
// an accepted-but-not-yet-indexed funding attempt is not duplicated
// immediately after restart.
func (s *paySession) ensureFundingSubmitted(ctx context.Context,
	allowImmediate bool) error {

	if s.isAsset() {
		return s.ensureAssetFundingSubmitted(ctx, allowImmediate)
	}

	if s.fundingSessionID != "" {
		if s.vhtlcOutpoint != "" && s.vhtlcAmount > 0 {
			return s.markVHTLCFundedFromLocalMetadata(ctx)
		}

		return nil
	}

	if !allowImmediate {
		grace := s.client.fundingResumeGracePeriod
		lastUpdate := s.updatedAt
		if grace > 0 && !lastUpdate.IsZero() &&
			s.client.currentTime().Before(lastUpdate.Add(grace)) {
			return nil
		}
	}

	admissionClosed := s.fundingAdmissionClosed()
	existingOnly := admissionClosed
	if !existingOnly {
		height, err := s.client.daemon.BlockHeight(ctx)
		if err != nil {
			return newRetryableActionError(
				fmt.Errorf("get block height: %w", err),
			)
		}

		// A legacy FundingInitiated row may have been persisted before
		// its first OOR send. An unsafe quote can only be reconciled; a
		// keyed miss must not turn into a new transfer after upgrade.
		timing := vhtlcTiming(s.cfg.VHTLCConfig)
		existingOnly = timing.ValidateRefundWindow(
			height, maxPayRefundWindowBlocks,
		) != nil
	}
	result, err := s.client.daemon.SendOORWithPolicyOptionsDetails(
		ctx, s.cfg.AmountSat, s.vhtlcPolicyTemplate, OORSendOptions{
			IdempotencyKey: inSwapFundingIdempotencyKey(
				s.cfg.PaymentHash,
			),
			AdmissionDeadline: s.fundingAdmissionDeadline(),
			ExistingOnly:      existingOnly,
		},
	)
	if err != nil {
		if existingOnly && status.Code(err) == codes.NotFound {
			if !admissionClosed {

				// An older send can still be in flight before
				// the admission deadline. Keep probing its key.
				return nil
			}

			return s.markExpired(
				ctx, "funding admission closed with no "+
					"accepted OOR transfer",
			)
		}

		// A retry can race with a funding attempt that was accepted but
		// not yet observed by this SDK instance. Reconcile once before
		// surfacing the send failure.
		funded, reconcileErr := s.observeLiveVHTLC(ctx)
		if reconcileErr != nil {
			s.client.log.DebugS(
				ctx,
				"Unable to reconcile in-swap vHTLC after "+
					"funding error",
				slog.String("err", reconcileErr.Error()),
				btclog.Hex("hash", s.cfg.PaymentHash[:]),
			)
		}
		if s.state == PayStateRefundInitiated {
			return nil
		}
		if funded {
			return s.mutateAndPersist(ctx, func() error {
				return s.transition(payEventVHTLCFunded)
			})
		}

		// Any transport-level send failure is ambiguous: the daemon can
		// durably accept the detached OOR before this RPC loses its
		// response. Keep FundingInitiated retryable so the next attempt
		// replays the same payment-scoped key instead of terminalizing
		// a potentially funded swap.
		if !isFundingAdmissionRejected(err) {
			return newRetryableActionError(
				fmt.Errorf("fund vHTLC: %w", err),
			)
		}

		// The daemon rejects a send for lack of spendable funds,
		// because the liquidity is reserved by another operation, or
		// because every covering selection leaves sub-minimum change,
		// before it selects or locks any input and before it records a
		// keyed dispatch attempt. That rejection can also be this
		// swap's own earlier attempt: it holds the only spendable
		// inputs while its response was lost and its attempt row is
		// not yet committed, so the keyed replay misses it. Probe the
		// in-flight registry with an existing-only send before
		// concluding that nothing was funded.
		daemon := s.client.daemon
		probed, probeErr := daemon.SendOORWithPolicyOptionsDetails(
			ctx, s.cfg.AmountSat, s.vhtlcPolicyTemplate,
			OORSendOptions{
				IdempotencyKey: inSwapFundingIdempotencyKey(
					s.cfg.PaymentHash,
				),
				AdmissionDeadline: s.fundingAdmissionDeadline(),
				ExistingOnly:      true,
			},
		)
		switch {
		// An own attempt is in flight or accepted, so continue through
		// the normal success path below.
		case probeErr == nil:
			result = probed

		// Nothing exists for this key, so no input was locked and no
		// vHTLC can exist. Fail terminally: leaving the swap
		// retryable would let a resume pay long after the caller has
		// given up.
		case status.Code(probeErr) == codes.NotFound:
			return s.failTerminal(
				ctx, fmt.Sprintf("fund vHTLC: %v", err), err,
				nil,
			)

		// The probe itself failed, so the state is unknown.
		default:
			return newRetryableActionError(
				fmt.Errorf("fund vHTLC: %w", err),
			)
		}
	}
	if result == nil || result.SessionID == "" {
		return newRetryableActionError(
			fmt.Errorf("fund vHTLC: daemon returned empty OOR " +
				"session id"),
		)
	}
	if result.Failed {
		return s.handleFailedFundingReplay(ctx, result)
	}
	if result.RecipientOutpoint == "" {

		// Do not persist a session without the exact vHTLC output. The
		// payment-hash key makes another call a read-only replay of
		// this funding intent, while persisting incomplete metadata
		// could strand same-Ark swaps whose script is not queryable
		// through the payer's authoritative indexer principal.
		return newRetryableActionError(
			fmt.Errorf("fund vHTLC: daemon returned empty " +
				"recipient outpoint"),
		)
	}

	s.client.log.InfoS(ctx, "In-swap vHTLC funding submitted",
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("txid", result.SessionID),
		slog.String("outpoint", result.RecipientOutpoint),
	)

	if err := s.persistFundingResult(
		ctx, result.SessionID, result.RecipientOutpoint,
		s.cfg.AmountSat,
	); err != nil {
		return newRetryableActionError(err)
	}

	return s.markVHTLCFundedFromLocalMetadata(ctx)
}

// ensureAssetFundingSubmitted records or reconciles the sender-side
// SendAssetOOR transfer that funds a composed Taproot Asset vHTLC. Once the
// daemon returns TaprootAssetRoot and RecipientPkScript, the session verifies
// the composed script locally, persists the root/outpoint, and probes the
// live indexed VTXO to capture the exact carrier satoshi amount before arming
// recovery and transitioning to VHTLCFunded.
func (s *paySession) ensureAssetFundingSubmitted(ctx context.Context,
	allowImmediate bool) error {

	assetDaemon, ok := s.client.daemon.(AssetDaemonConn)
	if !ok {
		return fmt.Errorf("daemon connection does not support " +
			"Taproot Asset swaps")
	}

	if s.fundingSessionID != "" {
		if s.vhtlcOutpoint != "" && s.vhtlcAmount > 0 &&
			isNonZeroAssetRoot(s.taprootAssetRoot) &&
			len(s.vhtlcPkScript) > 0 {
			return s.markVHTLCFundedFromLocalMetadata(ctx)
		}

		return nil
	}

	if !allowImmediate {
		grace := s.client.fundingResumeGracePeriod
		lastUpdate := s.updatedAt
		if grace > 0 && !lastUpdate.IsZero() &&
			s.client.currentTime().Before(lastUpdate.Add(grace)) {
			return nil
		}
	}

	admissionClosed := s.fundingAdmissionClosed()
	existingOnly := admissionClosed
	if !existingOnly {
		height, err := s.client.daemon.BlockHeight(ctx)
		if err != nil {
			return newRetryableActionError(
				fmt.Errorf("get block height: %w", err),
			)
		}

		timing := vhtlcTiming(s.cfg.VHTLCConfig)
		existingOnly = timing.ValidateRefundWindow(
			height, maxPayRefundWindowBlocks,
		) != nil
	}

	sendOpts := OORSendOptions{
		IdempotencyKey: inSwapFundingIdempotencyKey(
			s.cfg.PaymentHash,
		),
		AdmissionDeadline: s.fundingAdmissionDeadline(),
		ExistingOnly:      existingOnly,
	}
	result, err := assetDaemon.SendAssetOORWithPolicyOptionsDetails(
		ctx, s.assetRef, s.assetAmount, s.vhtlcPolicyTemplate, sendOpts,
	)
	if err != nil {
		if existingOnly && status.Code(err) == codes.NotFound {
			if !admissionClosed {
				return nil
			}

			return s.markExpired(
				ctx, "funding admission closed with no "+
					"accepted asset OOR transfer",
			)
		}

		if !isFundingAdmissionRejected(err) {
			return newRetryableActionError(
				fmt.Errorf("fund asset vHTLC: %w", err),
			)
		}

		probeOpts := sendOpts
		probeOpts.ExistingOnly = true
		probed, probeErr := assetDaemon.
			SendAssetOORWithPolicyOptionsDetails(
				ctx, s.assetRef, s.assetAmount,
				s.vhtlcPolicyTemplate, probeOpts,
			)
		switch {
		case probeErr == nil:
			result = probed

		case status.Code(probeErr) == codes.NotFound:
			return s.failTerminal(
				ctx, fmt.Sprintf("fund asset vHTLC: %v", err),
				err, nil,
			)

		default:
			return newRetryableActionError(
				fmt.Errorf("fund asset vHTLC: %w", err),
			)
		}
	}
	if result == nil || result.SessionID == "" {
		return newRetryableActionError(
			fmt.Errorf("fund asset vHTLC: daemon returned empty " +
				"OOR session id"),
		)
	}
	if result.Failed {
		return s.handleFailedFundingReplay(ctx, &OORSendResult{
			SessionID:        result.SessionID,
			Failed:           result.Failed,
			FailedBeforePONR: result.FailedBeforePONR,
		})
	}
	if result.RecipientOutpoint == "" {
		return newRetryableActionError(
			fmt.Errorf("fund asset vHTLC: daemon returned empty " +
				"recipient outpoint"),
		)
	}
	if !isNonZeroAssetRoot(result.TaprootAssetRoot) {
		return newRetryableActionError(
			fmt.Errorf("fund asset vHTLC: daemon returned empty " +
				"or invalid taproot asset root"),
		)
	}

	var assetRoot chainhash.Hash
	copy(assetRoot[:], result.TaprootAssetRoot)

	composedPolicy, err := s.vhtlcPolicy.ComposeWithSiblingRoot(assetRoot)
	if err != nil {
		return fmt.Errorf("compose funded asset vHTLC policy: %w", err)
	}
	composedPkScript, err := composedPolicy.PkScript()
	if err != nil {
		return fmt.Errorf("derive composed asset vHTLC pkScript: %w",
			err)
	}
	if !bytes.Equal(composedPkScript, result.RecipientPkScript) {
		return s.needsIntervention(
			ctx, "funded asset vHTLC script does not match "+
				"composed policy", nil, func() {
				s.fundingSessionID = result.SessionID
				s.vhtlcOutpoint = result.RecipientOutpoint
				s.taprootAssetRoot = append(
					[]byte(nil), assetRoot[:]...,
				)
			},
		)
	}

	s.client.log.InfoS(ctx, "In-Ark asset vHTLC funding submitted",
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("asset_ref", s.assetRef),
		slog.Uint64("asset_amount", s.assetAmount),
		slog.String("txid", result.SessionID),
		slog.String("outpoint", result.RecipientOutpoint),
		slog.Uint64("carrier_sat", result.RecipientCarrierSat),
	)

	if err := s.persistAssetFundingResult(
		ctx, result.SessionID, result.RecipientOutpoint,
		int64(result.RecipientCarrierSat), assetRoot[:],
		composedPkScript,
	); err != nil {
		return newRetryableActionError(err)
	}

	// When the daemon returned the local recipient carrier amount (all
	// current daemons and v5 replays), arm recovery and advance directly
	// from local send metadata without depending on the operator indexer.
	if s.vhtlcAmount > 0 {
		return s.markVHTLCFundedFromLocalMetadata(ctx)
	}

	funded, err := s.observeLiveVHTLC(ctx)
	if err != nil {
		s.client.log.DebugS(
			ctx,
			"Funded asset vHTLC not yet indexed after submit",
			slog.String("err", err.Error()),
			btclog.Hex("hash", s.cfg.PaymentHash[:]),
		)

		return nil
	}
	if s.state == PayStateRefundInitiated {
		return nil
	}
	if funded {
		return s.mutateAndPersist(ctx, func() error {
			return s.transition(payEventVHTLCFunded)
		})
	}

	return nil
}

// isPermanentPublishHTLCErr reports gRPC codes indicating PublishInArkHtlc
// will not succeed on unchanged retries.
func isPermanentPublishHTLCErr(err error) bool {
	switch status.Code(err) {
	case codes.InvalidArgument, codes.NotFound, codes.FailedPrecondition,
		codes.PermissionDenied, codes.AlreadyExists,
		codes.Unimplemented:
		return true

	default:
		return false
	}
}

// tryPublishInArkHTLCBestEffort notifies the swap server of the funded
// composed asset vHTLC without ever gating claim polling or timeout refunds.
func (s *paySession) tryPublishInArkHTLCBestEffort(ctx context.Context) {
	if !s.isAsset() || s.htlcPublished || s.publishPermanentFailure {
		return
	}
	if err := s.ensureInArkHTLCPublished(ctx); err != nil {
		if isPermanentPublishHTLCErr(err) {
			s.publishPermanentFailure = true
			s.client.log.WarnS(ctx, "PublishInArkHtlc rejected "+
				"permanently; continuing claim and refund "+
				"monitoring", err,
				btclog.Hex("hash", s.cfg.PaymentHash[:]),
			)

			return
		}
		s.client.log.DebugS(ctx, "PublishInArkHtlc failed; will "+
			"retry best-effort alongside claim monitoring",
			slog.String("err", err.Error()),
			btclog.Hex("hash", s.cfg.PaymentHash[:]),
		)
	}
}

// ensureInArkHTLCPublished notifies the swap server (and through it the
// receiver's mailbox) of the funded composed asset vHTLC metadata and records
// durable publication progress so restarts retry until published.
func (s *paySession) ensureInArkHTLCPublished(ctx context.Context) error {
	if !s.isAsset() || s.htlcPublished {
		return nil
	}
	assetServer, ok := s.client.server.(AssetSwapServerConn)
	if !ok {
		return fmt.Errorf("swap server transport does not support " +
			"PublishInArkHtlc")
	}
	if s.vhtlcOutpoint == "" || s.vhtlcAmount <= 0 {
		return newRetryableActionError(
			fmt.Errorf("funded asset vHTLC outpoint and carrier " +
				"amount are required before PublishInArkHtlc"),
		)
	}
	if !isNonZeroAssetRoot(s.taprootAssetRoot) {
		return newRetryableActionError(
			fmt.Errorf("taproot asset root is required before " +
				"PublishInArkHtlc"),
		)
	}

	var assetRoot [32]byte
	copy(assetRoot[:], s.taprootAssetRoot)

	ownerProof, err := newPublishInArkHtlcOwnerProof(
		ctx, s.client.daemon, s.clientPubKey, s.cfg.PaymentHash,
		s.vhtlcOutpoint, uint64(s.vhtlcAmount), assetRoot,
		s.client.currentTime().Unix(),
	)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("sign publish-in-ark-htlc owner proof: %w",
				err),
		)
	}

	pubTimeout := s.client.publishHTLCTimeout
	if pubTimeout <= 0 {
		pubTimeout = defaultPublishInArkHTLCTimeout
	}
	pubCtx, cancel := context.WithTimeout(ctx, pubTimeout)
	defer cancel()

	if err := assetServer.PublishInArkHTLC(
		pubCtx, s.cfg.PaymentHash, s.clientPubKey, ownerProof,
		s.vhtlcOutpoint, uint64(s.vhtlcAmount), assetRoot[:],
	); err != nil {
		return newRetryableActionError(
			fmt.Errorf("publish in-ark asset HTLC: %w", err),
		)
	}

	s.client.log.InfoS(ctx, "Published in-Ark asset vHTLC to receiver",
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("asset_ref", s.assetRef),
		slog.Uint64("asset_amount", s.assetAmount),
		slog.String("outpoint", s.vhtlcOutpoint),
		slog.Int64("carrier_sat", s.vhtlcAmount),
	)

	if err := s.mutateAndPersist(ctx, func() error {
		s.htlcPublished = true

		return nil
	}); err != nil {
		return newRetryableActionError(err)
	}

	return nil
}

// handleFailedFundingReplay resolves a keyed funding replay that reports the
// earlier OOR attempt durably failed, which can only be observed when the first
// attempt's response was lost before the session id was persisted. Only a
// failure the daemon proves happened before the point of no return is terminal:
// the operator never co-signed a spend, so no vHTLC exists and there is nothing
// to refund. The outgoing OOR also reaches Failed after the point of no return,
// where the operator holds a co-signed spend and the vHTLC may exist even
// though the outpoint is unknown. Failing the swap there would strand a
// possibly funded output with refund recovery never armed, so that case is
// surfaced for intervention instead. A daemon that does not report the
// distinction reads as not proven pre-PONR and takes the same safe path.
func (s *paySession) handleFailedFundingReplay(ctx context.Context,
	result *OORSendResult) error {

	if result.FailedBeforePONR {
		return s.failTerminal(
			ctx, "funding OOR failed before the point of no return",
			nil, nil,
		)
	}

	return s.needsIntervention(
		ctx, fmt.Sprintf("funding OOR %s failed after the point of "+
			"no return, so the vHTLC may exist", result.SessionID),
		nil,
		nil,
	)
}

// markVHTLCFundedFromLocalMetadata records progress from a locally known
// funding outpoint. This lets retries recover even if the OOR metadata was
// persisted but the subsequent state transition did not make it to the swap
// DB.
func (s *paySession) markVHTLCFundedFromLocalMetadata(
	ctx context.Context) error {

	s.client.log.InfoS(ctx, "In-swap vHTLC funded from local OOR metadata",
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("outpoint", s.vhtlcOutpoint),
		slog.Int64("amount_sat", s.vhtlcAmount),
	)

	if err := s.ensurePayRefundRecoveryArmed(ctx); err != nil {
		return newRetryableActionError(err)
	}

	return s.mutateAndPersist(ctx, func() error {
		switch s.state {
		case PayStateVHTLCFunded, PayStateWaitingForClaim:
			return nil

		case PayStateSwapCreated, PayStateFundingInitiated:
			return s.transition(payEventVHTLCFunded)

		default:
			// The funding paths only call this helper before claim
			// handling starts. Leave any unexpected later state
			// alone instead of manufacturing a stale transition.
			return nil
		}
	})
}

// fundingOORFailure describes a funding OOR the daemon's durable record shows
// as failed.
type fundingOORFailure struct {
	// reason is the operator's failure reason, when known.
	reason string

	// beforePONR is true only when the daemon proved the OOR failed before
	// the point of no return, so the operator never co-signed a spend and
	// no vHTLC was created.
	beforePONR bool
}

// fundingOORFailed reports whether the daemon's durable record for the funding
// OOR has reached a terminal failed state, and whether that failure is proven
// to be before the point of no return. The pay flow proceeds on local funding
// metadata even when the authoritative indexer rejects the vHTLC lookup
// (expected for same-Ark receivers whose script is not registered under this
// principal), so the indexer cannot distinguish "funded but not queryable"
// from "funding rejected". The daemon's OOR session status does make that
// distinction. A failure past the point of no return is different: the
// operator holds a co-signed spend, so the vHTLC may exist and the caller must
// not treat it as never created. A missing session, a still-pending session,
// or a transient query error are all treated as "not known failed" so a
// hiccup never fails an otherwise-healthy swap. A daemon that does not report
// the pre-PONR flag reads as not proven.
func (s *paySession) fundingOORFailed(ctx context.Context) *fundingOORFailure {
	if s.fundingSessionID == "" {
		return nil
	}

	session, err := s.client.daemon.GetOORSession(ctx, s.fundingSessionID)
	if err != nil {
		s.client.log.DebugS(
			ctx,
			"Unable to query in-swap funding OOR session",
			slog.String("err", err.Error()),
			btclog.Hex("hash", s.cfg.PaymentHash[:]),
			slog.String("funding_session_id", s.fundingSessionID),
		)

		return nil
	}
	if session == nil || session.GetStatus() !=
		waverpc.OORSessionStatus_OOR_SESSION_STATUS_FAILED {
		return nil
	}

	return &fundingOORFailure{
		reason:     session.GetFailureReason(),
		beforePONR: session.GetFailedBeforePonr(),
	}
}

// checkFundingRejected returns a terminal error when the funding OOR failed,
// and nil otherwise. It is the shared guard used at the top of every pay-side
// wait loop. A failure proven to be before the point of no return fails the
// swap fast (with the operator's reason) instead of polling for a claim or
// refund of a vHTLC that was never created. Any other failure may have created
// the vHTLC, so it keeps refund recovery armed and needs intervention.
func (s *paySession) checkFundingRejected(ctx context.Context) error {
	failure := s.fundingOORFailed(ctx)
	if failure == nil {
		return nil
	}
	if failure.beforePONR {
		return s.failFundingRejected(ctx, failure.reason)
	}

	reason := fmt.Sprintf("funding OOR %s failed after the point of no "+
		"return, so the vHTLC may exist", s.fundingSessionID)
	if failure.reason != "" {
		reason = fmt.Sprintf("%s: %s", reason, failure.reason)
	}

	return s.needsIntervention(ctx, reason, nil, nil)
}

// failFundingRejected terminally fails a pay session whose funding OOR the
// operator rejected. Because the funding transfer rolled back, the funding
// input has been released to the wallet and no vHTLC exists: there is nothing
// to claim or refund. We cancel any armed refund recovery (armed optimistically
// from local funding metadata) and fail the swap with the operator's reason,
// rather than polling until the invoice deadline and then attempting to refund
// a non-existent vHTLC.
func (s *paySession) failFundingRejected(ctx context.Context,
	reason string) error {

	s.client.log.WarnS(ctx, "In-swap funding OOR rejected by operator",
		nil,
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("funding_session_id", s.fundingSessionID),
		slog.String("reason", reason),
	)

	if err := cancelVHTLCRecovery(
		ctx, s.client.daemon, s.refundRecoveryID,
		recoveryReasonFundingRejected, "",
	); err != nil {
		return newRetryableActionError(err)
	}

	// Unlike the markExpired/needsIntervention/failTerminal helpers, the
	// PayStateFailed transition is intentionally left to the caller: this
	// returns from a wait-loop action, so the FSM fail handler classifies
	// the failureError and drives the terminal transition (mirroring how
	// the other wait-loop returns work).
	msg := "in-swap funding OOR rejected by operator"
	if reason != "" {
		msg = fmt.Sprintf("%s: %s", msg, reason)
	}

	return newFailureError(msg, nil)
}

// waitForClaimPreimage waits until the server claim spend is indexed and the
// finalized checkpoint exposes the expected hashlock preimage.
func (s *paySession) waitForClaimPreimage(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		// If the funding OOR was rejected by the operator the vHTLC was
		// never created, so fail fast with the reason instead of
		// polling for a claim that can never arrive.
		if err := s.checkFundingRejected(ctx); err != nil {
			return err
		}

		if s.isAsset() && !s.htlcPublished {
			s.tryPublishInArkHTLCBestEffort(ctx)
		}

		queryStart := time.Now()
		preimage, spentVHTLC, waited, err := s.waitForIndexedClaim(ctx)
		retryElapsed := time.Duration(0)
		if err != nil {
			retryElapsed = time.Since(queryStart)
		} else if waited {
			retryElapsed = s.client.waitPollInterval
		}
		if err != nil {
			s.client.log.DebugS(
				ctx,
				"Unable to query in-swap claim preimage",
				slog.String("err", err.Error()),
				btclog.Hex("hash", s.cfg.PaymentHash[:]),
			)
		}
		if preimage != nil {
			s.client.log.InfoS(ctx, "In-swap completed",
				btclog.Hex("hash", s.cfg.PaymentHash[:]),
			)

			if err := cancelVHTLCRecovery(
				ctx, s.client.daemon, s.refundRecoveryID,
				recoveryReasonServerClaimObserved, "",
			); err != nil {
				return newRetryableActionError(err)
			}

			return s.mutateAndPersist(ctx, func() error {
				s.preimage = preimage

				return s.transition(payEventCompleted)
			})
		}
		if spentVHTLC != nil {
			refundOutput, err := s.observeRefundOutput(ctx)
			if err != nil {
				return newRetryableActionError(
					fmt.Errorf("query in-swap refund "+
						"output after spend: %w", err),
				)
			}
			if refundOutput != nil {
				return s.markRefundOutputIndexed(
					ctx, refundOutput,
				)
			}
			if len(s.refundReceiveScript) > 0 {
				return s.markRefunded(ctx, spentVHTLC)
			}

			reason := "funded vHTLC spent without claim preimage"
			if spentVHTLC.SpentByTxID != "" {
				reason = fmt.Sprintf("%s (spender %s)", reason,
					spentVHTLC.SpentByTxID)
			}

			return s.needsIntervention(
				ctx, reason, nil, func() {
					s.vhtlcOutpoint = spentVHTLC.Outpoint
					s.vhtlcAmount = spentVHTLC.AmountSat
				},
			)
		}

		refunded, err := s.tryCooperativeRefund(ctx)
		if err != nil {
			var retryable *retryableActionError
			if !errors.As(err, &retryable) {
				return err
			}
			s.client.log.DebugS(
				ctx,
				"Retrying cooperative refund observation",
				slog.String("err", err.Error()),
			)
		}
		if err == nil && refunded {
			return nil
		}

		height, err := s.client.daemon.BlockHeight(ctx)
		if err != nil {

			// Without chain state, defer only the height
			// comparison. The wall-clock deadline below must still
			// initiate a refund for this funded swap instead of
			// expiring it.
			s.client.log.DebugS(
				ctx,
				"Block height unavailable; retrying",
				slog.String("err", err.Error()),
			)
		} else if height >= s.cfg.VHTLCConfig.RefundLocktime {
			return s.initiateRefund(
				ctx, "refund locktime reached before claim",
			)
		}

		if err := s.waitForNextPollAfter(
			ctx, retryElapsed,
		); err != nil {

			if errors.Is(err, errSwapExpired) {
				return s.initiateRefund(
					ctx, "claim deadline elapsed",
				)
			}

			return err
		}
	}
}

// completeRefund reconciles or submits the sender-side timeout refund for a
// funded pay-side vHTLC.
func (s *paySession) completeRefund(ctx context.Context) error {
	// For asset swaps, check our own durable refund session first so a
	// completed refund reaches Refunded even if the indexer session lookup
	// is temporarily unavailable.
	if s.isAsset() && s.refundSessionID != "" {
		session, err := s.client.daemon.GetOORSession(
			ctx, s.refundSessionID,
		)
		if err == nil && session != nil &&
			session.GetStatus() == waverpc.
				OORSessionStatus_OOR_SESSION_STATUS_COMPLETED {

			if err := s.markRefundSessionCompleted(
				ctx, session,
			); err != nil {
				return newRetryableActionError(err)
			}

			return nil
		}
	}

	preimage, spentVHTLC, err := s.waitForInSwapClaimObservation(ctx)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("query in-swap claim before refund: %w",
				err),
		)
	}
	if preimage != nil {
		s.client.log.InfoS(ctx, "In-swap completed before refund",
			btclog.Hex("hash", s.cfg.PaymentHash[:]),
		)

		if err := cancelVHTLCRecovery(
			ctx, s.client.daemon, s.refundRecoveryID,
			recoveryReasonServerClaimBeforeRefund, "",
		); err != nil {
			return newRetryableActionError(err)
		}

		return s.mutateAndPersist(ctx, func() error {
			s.preimage = preimage

			return s.transition(payEventCompleted)
		})
	}
	refundOutput, err := s.observeRefundOutput(ctx)
	if err != nil && s.refundSessionID == "" {
		return newRetryableActionError(
			fmt.Errorf("query in-swap refund output: %w", err),
		)
	}
	// An accepted refund can still be co-signed without an indexed output.
	// Its durable session below remains authoritative while indexing waits.
	if refundOutput != nil {
		return s.markRefundOutputIndexed(ctx, refundOutput)
	}
	if spentVHTLC != nil {
		return s.markRefunded(ctx, spentVHTLC)
	}

	recoveryHandled, err := s.reconcilePayRefundRecovery(ctx)
	if err != nil {
		return newRetryableActionError(err)
	}
	if recoveryHandled {
		return nil
	}

	sessionHandled, err := s.reconcilePayRefundSession(ctx)
	if err != nil {
		return newRetryableActionError(err)
	}
	if sessionHandled {
		return nil
	}

	// Restore can enter refund intent before the timeout branch matures.
	// Keep attempting the receiver-authorized path during that wait; the
	// server, not a stale discovery hint, authorizes the exact checkpoint.
	refunded, err := s.tryCooperativeRefund(ctx)
	if err == nil && refunded {
		return waitForFixedPoll(ctx, s.client.waitPollInterval)
	}
	if err != nil {
		var retryable *retryableActionError
		if !errors.As(err, &retryable) {
			return err
		}
	}

	funded, err := s.observeRefundableVHTLC(ctx)
	if err != nil {
		if s.isAsset() {
			h, hErr := s.client.daemon.BlockHeight(ctx)
			if hErr == nil &&
				h >= s.cfg.VHTLCConfig.RefundLocktime {

				escErr := s.maybeEscalatePayRefundRecovery(
					ctx, err,
				)
				if escErr != nil {
					return newRetryableActionError(escErr)
				}
			}
		}

		return newRetryableActionError(
			fmt.Errorf("query in-swap vHTLC before refund: %w",
				err),
		)
	}
	if !funded {
		return waitForFixedPoll(ctx, s.client.waitPollInterval)
	}

	height, err := s.client.daemon.BlockHeight(ctx)
	if err != nil {

		// The refund locktime is an absolute height, so maturity
		// cannot be decided without one. Retry with the refund
		// still pending.
		return newRetryableActionError(
			fmt.Errorf("get block height: %w", err),
		)
	}
	if height < s.cfg.VHTLCConfig.RefundLocktime {
		wait := s.refundLocktimePollInterval(height)
		s.client.log.DebugS(ctx, "Pay swap refund not yet mature",
			btclog.Hex("hash", s.cfg.PaymentHash[:]),
			slog.Uint64("height", uint64(height)),
			slog.Uint64(
				"refund_locktime",
				uint64(s.cfg.VHTLCConfig.RefundLocktime),
			),
			slog.Duration("next_poll", wait),
		)

		return waitForFixedPoll(ctx, wait)
	}

	refundPubKey, err := s.refundPubKey(ctx)
	if err != nil {
		return newRetryableActionError(err)
	}

	refundSessionID, sendErr := s.submitTimeoutRefund(ctx, refundPubKey)
	if sendErr != nil {
		var retryable *retryableActionError
		if errors.As(sendErr, &retryable) {
			return sendErr
		}
		if armErr := s.ensurePayRefundRecoveryArmed(
			ctx,
		); armErr != nil {
			return newRetryableActionError(armErr)
		}

		if escalateErr := s.maybeEscalatePayRefundRecovery(
			ctx, sendErr,
		); escalateErr != nil {
			return newRetryableActionError(escalateErr)
		}

		return waitForFixedPoll(ctx, s.client.waitPollInterval)
	}
	if refundSessionID == "" {
		return fmt.Errorf("refund vHTLC returned empty session id")
	}

	s.refundSessionID = refundSessionID
	if err := s.persist(ctx); err != nil {
		return newRetryableActionError(
			fmt.Errorf("persist pay refund session id: %w", err),
		)
	}

	s.client.log.InfoS(ctx, "Pay swap refund submitted",
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("refund_session_id", refundSessionID),
	)

	return waitForFixedPoll(ctx, s.client.waitPollInterval)
}

// submitTimeoutRefund builds and submits the sender-only timeout refund spend
// for either a composed asset vHTLC or a plain Bitcoin vHTLC.
func (s *paySession) submitTimeoutRefund(ctx context.Context,
	refundPubKey []byte) (string, error) {

	if s.isAsset() {
		return s.submitAssetTimeoutRefund(ctx, refundPubKey)
	}

	refundPath, err := s.vhtlcPolicy.RefundWithoutReceiverPath()
	if err != nil {
		return "", fmt.Errorf("build refund path: %w", err)
	}

	spendPath, err := refundPath.Encode()
	if err != nil {
		return "", fmt.Errorf("encode refund path: %w", err)
	}

	return s.client.daemon.SendOORWithCustomInputs(
		ctx, refundPubKey, s.vhtlcAmount, []CustomInput{{
			Outpoint:           s.vhtlcOutpoint,
			VTXOPolicyTemplate: s.vhtlcPolicyTemplate,
			SpendPath:          spendPath,
			AmountSat:          s.vhtlcAmount,
			PkScript:           s.vhtlcPkScript,
		}},
	)
}

// submitAssetTimeoutRefund builds and submits the composed sender-only timeout
// refund for an in-Ark Taproot Asset vHTLC.
func (s *paySession) submitAssetTimeoutRefund(ctx context.Context,
	refundPubKey []byte) (string, error) {

	assetDaemon, ok := s.client.daemon.(AssetDaemonConn)
	if !ok {
		return "", fmt.Errorf("daemon connection does not support " +
			"Taproot Asset swaps")
	}
	if len(s.assetSealedPackage) == 0 {
		return "", newRetryableActionError(
			fmt.Errorf("verified asset sealed package is " +
				"required before timeout refund"),
		)
	}

	composedPolicy, err := s.composedVHTLCPolicy()
	if err != nil {
		return "", fmt.Errorf("compose asset refund vHTLC policy: %w",
			err)
	}
	refundPath, err := composedPolicy.RefundWithoutReceiverPath()
	if err != nil {
		return "", fmt.Errorf("build composed asset refund path: %w",
			err)
	}
	spendPath, err := refundPath.Encode()
	if err != nil {
		return "", fmt.Errorf("encode composed asset refund path: %w",
			err)
	}

	refundIdempotencyKey := fmt.Sprintf("in-ark-asset-refund:%s:%d",
		s.cfg.PaymentHash.String(), s.refundAttempt)

	res, err := assetDaemon.SendAssetOORWithCustomInputs(
		ctx, s.assetRef, s.assetAmount, refundPubKey, []CustomInput{{
			Outpoint:           s.vhtlcOutpoint,
			VTXOPolicyTemplate: s.vhtlcPolicyTemplate,
			SpendPath:          spendPath,
			AmountSat:          s.vhtlcAmount,
			PkScript:           s.vhtlcPkScript,
			TaprootAssetRoot: append(
				[]byte(nil), s.taprootAssetRoot...,
			),
			TaprootAssetRef:    s.assetRef,
			TaprootAssetAmount: s.assetAmount,
			TaprootAssetSealedPackage: append(
				[]byte(nil), s.assetSealedPackage...,
			),
		}},
		refundIdempotencyKey,
	)
	if err != nil {
		return "", err
	}
	if res == nil {
		return "", fmt.Errorf("refund asset vHTLC returned nil result")
	}
	if res.Failed {
		if res.FailedBeforePONR {
			if pErr := s.mutateAndPersist(ctx, func() error {
				s.refundAttempt++

				return nil
			}); pErr != nil {
				return "", newRetryableActionError(pErr)
			}

			return "", fmt.Errorf("asset timeout refund attempt "+
				"failed before PONR (session %s); rotated key",
				res.SessionID)
		}

		return "", newInterventionError(
			fmt.Sprintf("asset timeout refund session %s failed "+
				"after PONR", res.SessionID),
			nil,
		)
	}

	return res.SessionID, nil
}

// pollFundedOrClaimedVHTLC performs one claim-or-live funding poll during
// FundingInitiated and returns true when the session advanced out of
// FundingInitiated.
func (s *paySession) pollFundedOrClaimedVHTLC(ctx context.Context) (bool,
	error) {

	preimage, spentVHTLC, err := s.waitForInSwapClaimObservation(ctx)
	if err != nil {
		s.client.log.DebugS(
			ctx,
			"Unable to query in-swap claim preimage",
			slog.String("err", err.Error()),
			btclog.Hex("hash", s.cfg.PaymentHash[:]),
		)
	}
	if preimage != nil {
		if err := cancelVHTLCRecovery(
			ctx, s.client.daemon, s.refundRecoveryID,
			recoveryReasonServerClaimObserved, "",
		); err != nil {
			return false, newRetryableActionError(err)
		}

		return true, s.mutateAndPersist(ctx, func() error {
			s.preimage = preimage

			return s.transition(payEventCompleted)
		})
	}
	if spentVHTLC != nil {
		reason := "funded vHTLC spent without claim preimage"
		if spentVHTLC.SpentByTxID != "" {
			reason = fmt.Sprintf("%s (spender %s)", reason,
				spentVHTLC.SpentByTxID)
		}

		return true, s.needsIntervention(ctx, reason, nil, func() {
			s.vhtlcOutpoint = spentVHTLC.Outpoint
			s.vhtlcAmount = spentVHTLC.AmountSat
		})
	}

	funded, err := s.observeLiveVHTLC(ctx)
	if err != nil {
		s.client.log.DebugS(ctx, "Unable to query in-swap vHTLC",
			slog.String("err", err.Error()),
			btclog.Hex("hash", s.cfg.PaymentHash[:]),
		)
	}
	if s.state == PayStateRefundInitiated {
		return true, nil
	}
	if funded {
		return true, s.mutateAndPersist(ctx, func() error {
			return s.transition(payEventVHTLCFunded)
		})
	}

	return false, nil
}

// refundLocktimePollInterval returns a slower timeout-refund poll interval when
// the refund branch is still many blocks away from maturity. The final few
// blocks keep the normal SDK interval so the client remains responsive near the
// first spendable height.
func (s *paySession) refundLocktimePollInterval(height uint32) time.Duration {
	wait := s.client.waitPollInterval
	locktime := s.cfg.VHTLCConfig.RefundLocktime
	if wait <= 0 || height >= locktime {
		return wait
	}

	remaining := locktime - height
	if remaining <= refundLocktimeNearBlocks {
		return wait
	}

	multiple := remaining / 2
	if multiple < 2 {
		multiple = 2
	}
	if multiple > refundLocktimeMaxPollMultiple {
		multiple = refundLocktimeMaxPollMultiple
	}

	backoff := wait * time.Duration(multiple)
	if backoff > refundLocktimeMaxPollInterval {
		return refundLocktimeMaxPollInterval
	}

	return backoff
}

// tryCooperativeRefund attempts an immediate refund before the timeout branch
// matures. The swap server only authorizes this after its Lightning payment
// attempt is terminal and no preimage is known, so an unavailable response just
// means the SDK should keep waiting for either claim or timeout.
func (s *paySession) tryCooperativeRefund(ctx context.Context) (bool, error) {
	if s.refundSessionID != "" {
		return true, s.initiateRefund(
			ctx, "cooperative refund already submitted",
		)
	}

	// Same-Ark settlement has no Lightning attempt whose failure could
	// authorize an early cooperative refund. Keep the timeout refund path
	// and reconciliation of an already submitted refund above unchanged.
	if s.cfg.SettlementType == SettlementTypeInArk {
		return false, nil
	}

	funded, err := s.observeRefundableVHTLC(ctx)
	if err != nil {
		return false, newRetryableActionError(
			fmt.Errorf("query in-swap vHTLC before cooperative "+
				"refund: %w", err),
		)
	}
	if !funded {
		return false, nil
	}

	signer, ok := s.client.server.(refundPayoutAuthorizer)
	var fullPayout bool
	if ok {
		capCtx, cancel := context.WithTimeout(
			ctx, cooperativeRefundAuthTimeout,
		)
		fullPayout, err = signer.SupportsRefundPayout(capCtx)
		cancel()
		if err != nil {
			return false, newRetryableActionError(
				fmt.Errorf("discover refund payout "+
					"support: %w", err),
			)
		}
	}

	refundPubKey, err := s.refundPubKey(ctx)
	if err != nil {
		return false, err
	}

	refundPath, err := s.vhtlcPolicy.RefundPath()
	if err != nil {
		return false, fmt.Errorf("build cooperative refund path: %w",
			err)
	}

	spendPath, err := refundPath.Encode()
	if err != nil {
		return false, fmt.Errorf("encode cooperative refund path: %w",
			err)
	}

	input := CustomInput{
		Outpoint:             s.vhtlcOutpoint,
		VTXOPolicyTemplate:   s.vhtlcPolicyTemplate,
		SpendPath:            spendPath,
		AmountSat:            s.vhtlcAmount,
		PkScript:             s.vhtlcPkScript,
		PreserveSourceOwners: fullPayout,
	}

	prepared, err := s.client.daemon.PrepareOORWithCustomInputs(
		ctx, refundPubKey, s.vhtlcAmount, []CustomInput{input},
	)
	if err != nil {
		return false, newRetryableActionError(
			fmt.Errorf("prepare cooperative in-swap refund: %w",
				err),
		)
	}

	preparedInput, err := preparedCustomInput(prepared, s.vhtlcOutpoint)
	if err != nil {
		return false, err
	}
	var request *swaprpc.AuthorizeInSwapRefundRequest
	if fullPayout {
		request, err = s.refundPayoutRequest(
			ctx, input, preparedInput.CheckpointPSBT,
			prepared.ArkPSBT, refundPubKey,
		)
		if err != nil {
			return false, newRetryableActionError(err)
		}
	}

	// Bound only the external authorization peer. Preparing, submitting
	// and persisting an accepted OOR keep the caller's lifetime so a slow
	// successful send is not cancelled before its session ID is saved.
	authCtx, cancel := context.WithTimeout(
		ctx, cooperativeRefundAuthTimeout,
	)
	var authorization *InSwapRefundAuthorization
	if fullPayout {
		authorization, err = signer.AuthorizeInSwapRefundPackage(
			authCtx, request,
		)
	} else {
		authorization, err = s.client.server.AuthorizeInSwapRefund(
			authCtx, s.cfg.PaymentHash, input.Outpoint,
			input.AmountSat, input.VTXOPolicyTemplate,
			input.SpendPath, preparedInput.CheckpointPSBT,
		)
	}
	cancel()
	if err != nil {
		code := status.Code(err)
		if code == codes.FailedPrecondition ||
			code == codes.Unavailable ||
			code == codes.Unimplemented {

			s.client.log.DebugS(
				ctx,
				"Cooperative in-swap refund not yet available",
				btclog.Hex("hash", s.cfg.PaymentHash[:]),
				slog.String("outpoint", s.vhtlcOutpoint),
			)

			return false, nil
		}

		return false, newRetryableActionError(
			fmt.Errorf("authorize cooperative in-swap refund: %w",
				err),
		)
	}
	if authorization == nil {
		return false, newRetryableActionError(
			fmt.Errorf("authorize cooperative in-swap refund: " +
				"empty response"),
		)
	}
	// A legacy peer may ignore the payout request. Do not record an OOR
	// session that cannot settle, or starve the sender-only timeout.
	if fullPayout && authorization.PayoutSignature == nil {
		return false, nil
	}

	input.ExternalSignatures = []TaprootScriptSignature{
		authorization.Signature,
	}
	if fullPayout {
		input.PayoutSignatures = []TaprootScriptSignature{
			*authorization.PayoutSignature,
		}
	}

	refundSessionID, err := s.client.daemon.SendOORWithCustomInputs(
		ctx, refundPubKey, s.vhtlcAmount, []CustomInput{input},
	)
	if err != nil {
		return false, newRetryableActionError(
			fmt.Errorf("submit cooperative in-swap refund: %w",
				err),
		)
	}
	if refundSessionID == "" {
		return false, fmt.Errorf("cooperative in-swap refund " +
			"returned empty session id")
	}

	reason := authorization.FailureReason
	if reason == "" {
		reason = "swap server safely failed Lightning payment"
	}

	s.client.log.InfoS(ctx, "Cooperative in-swap refund submitted",
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("outpoint", s.vhtlcOutpoint),
		slog.String("refund_session_id", refundSessionID),
		slog.String("reason", reason),
	)

	if err := s.persistRefundSessionID(
		ctx, refundSessionID, reason,
	); err != nil {
		return false, newRetryableActionError(
			fmt.Errorf("persist cooperative refund session id: %w",
				err),
		)
	}
	if err := s.initiateRefund(ctx, reason); err != nil {
		return false, newRetryableActionError(err)
	}

	return true, nil
}

// refundPayoutRequest authorizes this exact package to pay the wallet's fresh
// receive key. The swap server cannot infer that key from the original swap.
func (s *paySession) refundPayoutRequest(ctx context.Context, input CustomInput,
	checkpointPSBT, arkPSBT, refundKey []byte) (
	*swaprpc.AuthorizeInSwapRefundRequest, error) {

	if input.AmountSat <= 0 || len(checkpointPSBT) == 0 ||
		len(arkPSBT) == 0 {
		return nil, fmt.Errorf("incomplete prepared refund package")
	}
	identity, err := s.client.daemon.IdentityPubKey(ctx)
	if err != nil {
		return nil, err
	}
	hash := s.cfg.PaymentHash
	proof, err := newSwapOwnerProof(
		ctx, s.client.daemon, identity, swapRecoveryAuthRefundPayout,
		s.client.currentTime().Unix(), hash[:], checkpointPSBT, arkPSBT,
		refundKey,
	)
	if err != nil {
		return nil, err
	}

	return &swaprpc.AuthorizeInSwapRefundRequest{
		PaymentHash:         hash[:],
		VhtlcOutpoint:       input.Outpoint,
		VhtlcAmountSat:      uint64(input.AmountSat),
		VhtlcPolicyTemplate: input.VTXOPolicyTemplate,
		RefundSpendPath:     input.SpendPath,
		CheckpointPsbt:      checkpointPSBT,
		ArkPsbt:             arkPSBT,
		OwnerProof:          proof,
		RefundPubkey:        refundKey,
	}, nil
}

// preparedCustomInput returns the prepared checkpoint signing data for one
// custom input outpoint.
func preparedCustomInput(prepared *PreparedOOR,
	outpoint string) (*PreparedOORCustomInput, error) {

	if prepared == nil {
		return nil, fmt.Errorf("prepared OOR package is required")
	}

	for i := range prepared.CustomInputs {
		input := &prepared.CustomInputs[i]
		if input.Outpoint != outpoint {
			continue
		}
		if len(input.CheckpointPSBT) == 0 {
			return nil, fmt.Errorf("prepared custom input %s "+
				"missing checkpoint PSBT", outpoint)
		}

		return input, nil
	}

	return nil, fmt.Errorf("prepared OOR package missing custom input %s",
		outpoint)
}

// observeRefundOutput returns the wallet output created by a refund once the
// indexer or local wallet observes the persisted refund destination. Local
// materialization remains proof after the script's registration is retired.
func (s *paySession) observeRefundOutput(ctx context.Context) (*VTXOInfo,
	error) {

	// An asset refund output's script is composed with a fresh Taproot
	// Asset root and will not match the uncomposed refundReceiveScript.
	// Match by the known refund session txid in local wallet inventory.
	if s.isAsset() {
		if s.refundSessionID == "" {
			return nil, nil
		}
		prefix := s.refundSessionID + ":"
		listers := []func(context.Context) ([]VTXOInfo, error){
			s.client.daemon.ListLiveVTXOs,
			s.client.daemon.ListSpentVTXOs,
		}
		for _, list := range listers {
			vtxos, err := list(ctx)
			if err != nil {
				return nil, err
			}
			for i := range vtxos {
				op := vtxos[i].Outpoint
				if strings.HasPrefix(op, prefix) &&
					op != s.vhtlcOutpoint {
					return &vtxos[i], nil
				}
			}
		}

		return nil, nil
	}

	if len(s.refundReceiveScript) == 0 {
		return nil, nil
	}

	refundOutput, err := FindWalletPayout(
		ctx, s.client.daemon, s.refundReceiveScript,
	)
	if err != nil || refundOutput == nil {
		return nil, err
	}
	if refundOutput.Outpoint == s.vhtlcOutpoint {
		return nil, nil
	}

	if s.vhtlcAmount != 0 && refundOutput.AmountSat != s.vhtlcAmount {
		s.client.log.WarnS(
			ctx,
			"Ignoring refund output with unexpected amount",
			nil,
			btclog.Hex("hash", s.cfg.PaymentHash[:]),
			slog.String("outpoint", refundOutput.Outpoint),
			slog.Int64("amount", refundOutput.AmountSat),
			slog.Int64("want_amount", s.vhtlcAmount),
		)

		return nil, nil
	}

	return refundOutput, nil
}

// observeRefundableVHTLC records the live vHTLC while deliberately skipping
// the pre-refund-locktime safety check used before funding and claim waiting.
func (s *paySession) observeRefundableVHTLC(ctx context.Context) (bool, error) {
	if s.isAsset() {
		assetDaemon, ok := s.client.daemon.(AssetDaemonConn)
		if !ok {
			return false, fmt.Errorf("daemon connection does not " +
				"support Taproot Asset swaps")
		}
		if !isNonZeroAssetRoot(s.taprootAssetRoot) ||
			len(s.vhtlcPkScript) == 0 {
			return false, nil
		}

		verified, _, err := assetDaemon.WaitIndexedAssetVTXO(
			ctx, s.vhtlcPkScript, s.vhtlcPolicyTemplate,
			s.taprootAssetRoot, s.assetRef, s.assetAmount,
			waverpc.VTXOStatus_VTXO_STATUS_LIVE, 0,
		)
		if err != nil || verified == nil || verified.VTXO == nil {
			return false, err
		}
		if len(verified.SealedPackage) == 0 {
			return false, fmt.Errorf("verified asset vHTLC " +
				"missing sealed package")
		}

		s.assetSealedPackage = append(
			[]byte(nil), verified.SealedPackage...,
		)
		err = s.mutateAndPersist(ctx, func() error {
			s.vhtlcOutpoint = verified.VTXO.Outpoint
			s.vhtlcAmount = verified.VTXO.AmountSat

			return nil
		})
		if err != nil {
			return false, err
		}
		// Never block the cooperative timeout refund if unilateral
		// recovery arming fails (e.g., missing default exit address).
		if armErr := s.ensurePayRefundRecoveryArmed(
			ctx,
		); armErr != nil {

			s.client.log.DebugS(ctx, "Unable to arm asset refund "+
				"recovery before cooperative timeout refund",
				slog.String("err", armErr.Error()),
				btclog.Hex("hash", s.cfg.PaymentHash[:]),
			)
		}

		return true, nil
	}

	vtxo, err := s.client.daemon.FindLiveVTXOByPkScript(
		ctx, s.vhtlcPkScript,
	)
	if err != nil {
		if isUnregisteredScriptErr(err) && s.vhtlcOutpoint != "" &&
			s.vhtlcAmount > 0 {

			s.client.log.DebugS(
				ctx,
				"Using local in-swap vHTLC metadata for refund",
				slog.String("err", err.Error()),
				btclog.Hex("hash", s.cfg.PaymentHash[:]),
				slog.String("outpoint", s.vhtlcOutpoint),
			)

			if err := s.ensurePayRefundRecoveryArmed(
				ctx,
			); err != nil {
				return false, err
			}

			return true, nil
		}

		return false, err
	}
	if vtxo == nil {
		return false, nil
	}

	err = s.mutateAndPersist(ctx, func() error {
		s.vhtlcOutpoint = vtxo.Outpoint
		s.vhtlcAmount = vtxo.AmountSat

		return nil
	})
	if err != nil {
		return false, err
	}

	if err := s.ensurePayRefundRecoveryArmed(ctx); err != nil {
		return false, err
	}

	return true, nil
}

// reconcilePayRefundSession checks whether the daemon has durable local OOR
// status for an accepted cooperative refund. This avoids depending solely on
// refund output indexing while still keeping retry blocked until the daemon
// reports a terminal refund session.
func (s *paySession) reconcilePayRefundSession(ctx context.Context) (bool,
	error) {

	if s.refundSessionID == "" {
		return false, nil
	}

	session, err := s.client.daemon.GetOORSession(ctx, s.refundSessionID)
	if err != nil {
		return true, err
	}
	if session == nil {
		s.client.log.DebugS(ctx, "Pay refund OOR session not found",
			btclog.Hex("hash", s.cfg.PaymentHash[:]),
			slog.String("refund_session_id", s.refundSessionID),
		)

		return true, waitForFixedPoll(ctx, s.client.waitPollInterval)
	}

	switch session.GetStatus() {
	case waverpc.OORSessionStatus_OOR_SESSION_STATUS_COMPLETED:
		return true, s.markRefundSessionCompleted(ctx, session)

	case waverpc.OORSessionStatus_OOR_SESSION_STATUS_FAILED:
		reason := session.GetFailureReason()
		beforePONR := session.GetFailedBeforePonr()
		s.client.log.WarnS(ctx, "Pay refund OOR session failed",
			nil,
			btclog.Hex("hash", s.cfg.PaymentHash[:]),
			slog.String("refund_session_id", s.refundSessionID),
			slog.String("phase", session.GetPhase()),
			slog.String("reason", reason),
			slog.Bool("failed_before_ponr", beforePONR),
		)

		if s.isAsset() && !beforePONR {
			return true, s.needsIntervention(
				ctx, fmt.Sprintf("asset refund OOR %s failed "+
					"after PONR: %s", s.refundSessionID,
					reason),
				nil,
				nil,
			)
		}

		return false, s.mutateAndPersist(ctx, func() error {
			s.refundSessionID = ""
			if s.isAsset() && beforePONR {
				s.refundAttempt++
			}

			return nil
		})

	default:
		s.client.log.DebugS(ctx, "Pay refund OOR session pending",
			btclog.Hex("hash", s.cfg.PaymentHash[:]),
			slog.String("refund_session_id", s.refundSessionID),
			slog.String("phase", session.GetPhase()),
			slog.String("status", session.GetStatus().String()),
		)

		return true, waitForFixedPoll(ctx, s.client.waitPollInterval)
	}
}

// markRefundSessionCompleted persists terminal recovery after the daemon's
// durable OOR session state confirms cooperative refund completion.
func (s *paySession) markRefundSessionCompleted(ctx context.Context,
	session *waverpc.OORSessionInfo) error {

	s.client.log.InfoS(ctx, "Pay swap refund session completed",
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("refund_session_id", s.refundSessionID),
		slog.String("phase", session.GetPhase()),
	)
	if err := cancelVHTLCRecovery(
		ctx, s.client.daemon, s.refundRecoveryID,
		recoveryReasonRefundSessionCompleted, "",
	); err != nil {
		return err
	}

	return s.mutateAndPersist(ctx, func() error {
		return s.transition(payEventRefunded)
	})
}

// markRefundOutputIndexed persists terminal recovery after the refund output
// itself becomes live in the client wallet.
func (s *paySession) markRefundOutputIndexed(ctx context.Context,
	refundOutput *VTXOInfo) error {

	if refundOutput == nil {
		return nil
	}

	s.client.log.InfoS(ctx, "Pay swap refund output indexed",
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("refund_outpoint", refundOutput.Outpoint),
		slog.Int64("amount_sat", refundOutput.AmountSat),
		slog.String("refund_session_id", s.refundSessionID),
	)
	if err := cancelVHTLCRecovery(
		ctx, s.client.daemon, s.refundRecoveryID,
		recoveryReasonRefundOutputIndexed, "",
	); err != nil {
		return newRetryableActionError(err)
	}

	return s.mutateAndPersist(ctx, func() error {
		return s.transition(payEventRefunded)
	})
}

// markRefunded persists terminal recovery after the vHTLC is spent without the
// expected claim preimage during the timeout-refund phase.
func (s *paySession) markRefunded(ctx context.Context,
	spentVHTLC *VTXOInfo) error {

	if spentVHTLC == nil {
		return nil
	}

	s.client.log.InfoS(ctx, "Pay swap refunded",
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("outpoint", spentVHTLC.Outpoint),
		slog.String("spender", spentVHTLC.SpentByTxID),
	)

	// The refund spend is on-chain, so the daemon-owned recovery armed at
	// funding time is no longer needed. Cancel it before recording the
	// terminal state, mirroring markRefundOutputIndexed and
	// markRefundSessionCompleted so a refund that completes via the spent
	// vHTLC observation (e.g. when the refund output has not been indexed
	// yet) does not leave a dangling armed recovery row behind.
	//
	// This is the unilateral refund-without-receiver (timeout) path, so the
	// spend is not a cooperative settlement: pass an empty cooperative txid
	// like every other cancel call site. A non-empty value would have to be
	// a canonical txid or the daemon rejects the cancel, which our
	// retryable wrapping would then retry forever.
	if err := cancelVHTLCRecovery(
		ctx, s.client.daemon, s.refundRecoveryID,
		recoveryReasonRefundSpendObserved, "",
	); err != nil {
		return newRetryableActionError(err)
	}

	return s.mutateAndPersist(ctx, func() error {
		if spentVHTLC.Outpoint != "" {
			s.vhtlcOutpoint = spentVHTLC.Outpoint
		}
		if spentVHTLC.AmountSat != 0 {
			s.vhtlcAmount = spentVHTLC.AmountSat
		}
		if s.refundSessionID == "" && spentVHTLC.SpentByTxID != "" {
			s.refundSessionID = spentVHTLC.SpentByTxID
		}

		return s.transition(payEventRefunded)
	})
}

// refundPubKey returns the persisted refund destination or allocates one from
// the Ark wallet before the timeout refund is submitted.
func (s *paySession) refundPubKey(ctx context.Context) ([]byte, error) {
	if len(s.refundReceivePubKey) > 0 {
		return append([]byte(nil), s.refundReceivePubKey...), nil
	}

	idempotencyKey := fmt.Sprintf("swap-pay-refund:%x",
		s.cfg.PaymentHash[:])
	receiveInfo, err := allocateSingleUseReceiveScript(
		ctx, s.client.daemon, "swap-pay-refund", idempotencyKey, false,
	)
	if err != nil {
		return nil, fmt.Errorf("allocate refund receive script: %w",
			err)
	}
	if receiveInfo == nil || len(receiveInfo.PubKeyXOnly) == 0 ||
		len(receiveInfo.PkScript) == 0 {
		return nil, fmt.Errorf("refund receive script is required")
	}

	refundPubKey := append([]byte(nil), receiveInfo.PubKeyXOnly...)
	refundScript := append([]byte(nil), receiveInfo.PkScript...)
	err = s.mutateAndPersist(ctx, func() error {
		s.refundReceivePubKey = refundPubKey
		s.refundReceiveScript = refundScript

		return nil
	})
	if err != nil {
		return nil, err
	}

	return append([]byte(nil), s.refundReceivePubKey...), nil
}

// observeLiveVHTLC records the live vHTLC outpoint when the authoritative
// indexer has indexed the expected script.
func (s *paySession) observeLiveVHTLC(ctx context.Context) (bool, error) {
	var (
		vtxo *VTXOInfo
		err  error
	)
	if s.isAsset() {
		assetDaemon, ok := s.client.daemon.(AssetDaemonConn)
		if !ok {
			return false, fmt.Errorf("daemon connection does not " +
				"support Taproot Asset swaps")
		}
		if !isNonZeroAssetRoot(s.taprootAssetRoot) ||
			len(s.vhtlcPkScript) == 0 {
			return false, nil
		}

		vtxo, _, err = assetDaemon.WaitIndexedVTXOWithAssetRoot(
			ctx, s.vhtlcPkScript, s.vhtlcPolicyTemplate,
			s.taprootAssetRoot, waverpc.VTXOStatus_VTXO_STATUS_LIVE,
			s.client.indexedWaitBudget(s.cfg.Expiry),
		)
	} else {
		vtxo, err = s.client.daemon.FindLiveVTXOByPkScript(
			ctx, s.vhtlcPkScript,
		)
	}
	if err != nil || vtxo == nil {
		return false, err
	}

	if s.isAsset() {
		if s.vhtlcOutpoint != "" && vtxo.Outpoint != s.vhtlcOutpoint {
			s.client.log.DebugS(
				ctx,
				"Ignoring indexed asset vHTLC row "+
					"contradicting local funded outpoint",
				btclog.Hex("hash", s.cfg.PaymentHash[:]),
				slog.String("indexed_outpoint", vtxo.Outpoint),
				slog.String("local_outpoint", s.vhtlcOutpoint),
			)

			return false, nil
		}
		if s.vhtlcAmount > 0 && vtxo.AmountSat != s.vhtlcAmount {
			s.client.log.DebugS(
				ctx,
				"Ignoring indexed asset vHTLC row "+
					"contradicting local carrier amount",
				btclog.Hex("hash", s.cfg.PaymentHash[:]),
				slog.Int64("indexed_amount_sat", vtxo.AmountSat),
				slog.Int64("local_amount_sat", s.vhtlcAmount),
			)

			return false, nil
		}
		if vtxo.AmountSat <= 0 {
			reason := fmt.Sprintf("funded asset vHTLC carrier "+
				"amount %d must be positive", vtxo.AmountSat)

			return false, s.mutateAndPersist(ctx, func() error {
				s.vhtlcOutpoint = vtxo.Outpoint
				s.vhtlcAmount = vtxo.AmountSat
				s.interventionReason = reason

				return s.transition(payEventRefundInitiated)
			})
		}
	} else {
		expectedAmount := s.cfg.AmountSat
		if vtxo.AmountSat != expectedAmount {
			reason := fmt.Sprintf("funded vHTLC amount %d does "+
				"not match quote %d", vtxo.AmountSat,
				expectedAmount)

			return false, s.mutateAndPersist(ctx, func() error {
				s.vhtlcOutpoint = vtxo.Outpoint
				s.vhtlcAmount = vtxo.AmountSat
				s.interventionReason = reason

				return s.transition(payEventRefundInitiated)
			})
		}
	}

	height, err := s.client.daemon.BlockHeight(ctx)
	if err != nil {

		// The maturity check needs chain state, so an unavailable
		// height says nothing about the funded vHTLC and stays
		// retryable.
		return false, newRetryableActionError(
			fmt.Errorf("get block height: %w", err),
		)
	}
	if height+s.client.refundLocktimeBuffer >=
		s.cfg.VHTLCConfig.RefundLocktime {

		reason := fmt.Sprintf("funded vHTLC observed too close to "+
			"refund locktime %d at height %d",
			s.cfg.VHTLCConfig.RefundLocktime, height)

		return false, s.mutateAndPersist(ctx, func() error {
			s.vhtlcOutpoint = vtxo.Outpoint
			s.vhtlcAmount = vtxo.AmountSat
			s.interventionReason = reason

			return s.transition(payEventRefundInitiated)
		})
	}

	s.client.log.InfoS(ctx, "In-swap vHTLC funded",
		btclog.Hex("hash", s.cfg.PaymentHash[:]),
		slog.String("outpoint", vtxo.Outpoint),
		slog.Int64("amount_sat", vtxo.AmountSat),
	)

	err = s.mutateAndPersist(ctx, func() error {
		s.vhtlcOutpoint = vtxo.Outpoint
		s.vhtlcAmount = vtxo.AmountSat

		return nil
	})
	if err != nil {
		return false, err
	}

	if err := s.ensurePayRefundRecoveryArmed(ctx); err != nil {
		return false, err
	}

	return true, nil
}

// waitForNextPoll sleeps until the next poll interval or the swap deadline,
// whichever arrives first.
func (s *paySession) waitForNextPoll(ctx context.Context) error {
	return s.waitForNextPollAfter(ctx, 0)
}

// waitForNextPollAfter credits time already consumed by a bounded query while
// preserving the deadline check before another funding or refund iteration.
func (s *paySession) waitForNextPollAfter(ctx context.Context,
	elapsed time.Duration) error {

	if !s.cfg.Expiry.IsZero() &&
		!s.client.currentTime().Before(s.cfg.Expiry) {
		return errSwapExpired
	}

	wait := s.client.waitPollInterval - elapsed
	if elapsed > 0 && wait <= 0 {
		return nil
	}
	if !s.cfg.Expiry.IsZero() {
		until := s.cfg.Expiry.Sub(s.client.currentTime())
		if until < wait {
			wait = until
		}
	}
	if wait <= 0 {
		return errSwapExpired
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()

	case <-timer.C:
		return nil
	}
}

// waitForInSwapClaimObservation checks whether this session's vHTLC has been
// spent, using composed-policy asset lookups for asset swaps.
func (s *paySession) waitForInSwapClaimObservation(ctx context.Context) (
	*lntypes.Preimage, *VTXOInfo, error) {

	if !s.isAsset() {
		return s.client.waitForInSwapClaimObservation(
			ctx, s.cfg.PaymentHash, s.vhtlcPkScript,
		)
	}

	assetDaemon, ok := s.client.daemon.(AssetDaemonConn)
	if !ok {
		return nil, nil, fmt.Errorf("daemon connection does not " +
			"support Taproot Asset swaps")
	}

	return s.client.waitForClaimObservation(
		ctx, s.cfg.PaymentHash, s.vhtlcPkScript,
		func(ctx context.Context) (*VTXOInfo, error) {
			info, _, err := assetDaemon.
				WaitIndexedVTXOWithAssetRoot(
					ctx, s.vhtlcPkScript,
					s.vhtlcPolicyTemplate,
					s.taprootAssetRoot,
					waverpc.VTXOStatus_VTXO_STATUS_SPENT, 0,
				)

			return info, err
		},
		func(ctx context.Context, pkScript []byte, txid string) (
			*OORPackageInfo, error) {

			return assetDaemon.GetIndexedOORSessionWithPolicy(
				ctx, pkScript, s.vhtlcPolicyTemplate,
				s.taprootAssetRoot, txid,
			)
		},
	)
}

// waitForInSwapClaimObservation gives indexed claim-spend metadata a short
// chance to catch up before treating a preimage-less spend as anomalous.
func (c *SwapClient) waitForInSwapClaimObservation(ctx context.Context,
	paymentHash lntypes.Hash, pkScript []byte) (*lntypes.Preimage,
	*VTXOInfo, error) {

	return c.waitForClaimObservation(ctx, paymentHash, pkScript,
		func(ctx context.Context) (*VTXOInfo, error) {
			return c.daemon.FindSpentVTXOByPkScript(ctx, pkScript)
		},
		c.daemon.GetIndexedOORSession,
	)
}

// waitForClaimObservation preserves the checkpoint catch-up policy while
// allowing the first remote read to wait for a committed spend.
func (c *SwapClient) waitForClaimObservation(ctx context.Context,
	paymentHash lntypes.Hash, pkScript []byte,
	lookup func(context.Context) (*VTXOInfo, error),
	lookupSession func(context.Context, []byte, string) (*OORPackageInfo,
		error)) (*lntypes.Preimage, *VTXOInfo, error) {

	var (
		spentVHTLC  *VTXOInfo
		maxAttempts = defaultClaimPreimageLookupAttempts
	)
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		preimage, spent, err := c.findInSwapClaimObservationWithLookup(
			ctx, paymentHash, pkScript, lookup, lookupSession,
		)
		if err != nil || preimage != nil || spent == nil {
			return preimage, spent, err
		}

		spentVHTLC = spent
		if attempt == maxAttempts {
			break
		}

		timer := time.NewTimer(defaultClaimPreimageLookupInterval)
		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, nil, ctx.Err()

		case <-timer.C:
		}
	}

	return nil, spentVHTLC, nil
}

// findInSwapClaimObservation performs one reconciliation pass for an in-swap
// claim. It returns either a verified preimage or an authoritative spent VHTLC
// that still lacks the expected preimage material.
func (c *SwapClient) findInSwapClaimObservation(ctx context.Context,
	paymentHash lntypes.Hash, pkScript []byte) (*lntypes.Preimage,
	*VTXOInfo, error) {

	return c.findInSwapClaimObservationWithLookup(
		ctx, paymentHash, pkScript,
		func(ctx context.Context) (*VTXOInfo, error) {
			return c.daemon.FindSpentVTXOByPkScript(ctx, pkScript)
		},
		c.daemon.GetIndexedOORSession,
	)
}

// findInSwapClaimObservationWithLookup verifies the same local and indexed
// claim evidence regardless of whether the remote read waited for a match.
func (c *SwapClient) findInSwapClaimObservationWithLookup(ctx context.Context,
	paymentHash lntypes.Hash, pkScript []byte,
	lookup func(context.Context) (*VTXOInfo, error),
	lookupSession func(context.Context, []byte, string) (*OORPackageInfo,
		error)) (*lntypes.Preimage, *VTXOInfo, error) {

	if lookupSession == nil {
		lookupSession = c.daemon.GetIndexedOORSession
	}

	pkScriptHex := hex.EncodeToString(pkScript)

	spentVTXOs, err := c.daemon.ListSpentVTXOs(ctx)
	if err != nil {
		return nil, nil, err
	}

	preimage, err := findMatchingPreimageInVTXOs(
		spentVTXOs, pkScriptHex, paymentHash,
	)
	if err != nil {
		return nil, nil, err
	}

	if preimage != nil {
		return preimage, nil, nil
	}

	vtxo, err := lookup(ctx)
	if err != nil {
		return nil, nil, err
	}
	if vtxo != nil {
		preimage, err := findMatchingPreimageInVTXO(
			vtxo, paymentHash,
		)
		if err != nil {
			return nil, nil, err
		}

		if preimage != nil {
			return preimage, nil, nil
		}

		if vtxo.SpentByTxID != "" {
			pkg, err := lookupSession(
				ctx, pkScript, vtxo.SpentByTxID,
			)
			if err != nil {
				return nil, nil, err
			}

			preimage, err = findMatchingPreimageInCheckpoints(
				pkg, paymentHash,
			)
			if err != nil {
				return nil, nil, err
			}

			if preimage != nil {
				return preimage, nil, nil
			}

			return nil, vtxo, nil
		}
	}

	// Some daemon versions surface the received claim output before the
	// spent vHTLC record is visible. Scan local live packages as a wallet
	// recovery fallback, but still require a payment-hash match.
	liveVTXOs, err := c.daemon.ListLiveVTXOs(ctx)
	if err != nil {
		return nil, nil, err
	}
	for i := range liveVTXOs {
		preimage, err := findMatchingPreimageInVTXO(
			&liveVTXOs[i], paymentHash,
		)
		if err != nil {
			return nil, nil, err
		}

		if preimage != nil {
			return preimage, nil, nil
		}
	}

	return nil, nil, nil
}

// waitForSpentVTXOPreimage polls until the authoritative indexer exposes the
// spent vHTLC's finalized checkpoint PSBTs and one yields the expected
// hashlock preimage.
func (c *SwapClient) waitForSpentVTXOPreimage(ctx context.Context,
	paymentHash lntypes.Hash, pkScript []byte, expiry time.Time) (
	*lntypes.Preimage, error) {

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if !expiry.IsZero() && !c.currentTime().Before(expiry) {
			return nil, errSwapExpired
		}

		preimage, spentVHTLC, err := c.waitForInSwapClaimObservation(
			ctx, paymentHash, pkScript,
		)
		if err != nil {
			return nil, err
		}

		if preimage != nil {
			return preimage, nil
		}
		if spentVHTLC != nil {
			return nil, newInterventionError(
				"funded vHTLC spent without claim preimage",
				nil,
			)
		}

		wait := c.waitPollInterval
		if until := expiry.Sub(c.currentTime()); !expiry.IsZero() &&
			until < wait {

			wait = until
		}
		if wait <= 0 {
			return nil, errSwapExpired
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, ctx.Err()

		case <-timer.C:
		}
	}
}

// findMatchingPreimageInVTXOs scans VTXOs matching pkScriptHex for a preimage
// matching paymentHash.
func findMatchingPreimageInVTXOs(vtxos []VTXOInfo, pkScriptHex string,
	paymentHash lntypes.Hash) (*lntypes.Preimage, error) {

	for i := range vtxos {
		if hex.EncodeToString(vtxos[i].PkScript) != pkScriptHex {
			continue
		}

		preimage, err := findMatchingPreimageInVTXO(
			&vtxos[i], paymentHash,
		)
		if err != nil {
			return nil, err
		}

		if preimage != nil {
			return preimage, nil
		}
	}

	return nil, nil
}

// findMatchingPreimageInCheckpoints scans one package's finalized checkpoints
// for a preimage matching paymentHash.
func findMatchingPreimageInCheckpoints(pkg *OORPackageInfo,
	paymentHash lntypes.Hash) (*lntypes.Preimage, error) {

	if pkg == nil {
		return nil, nil
	}

	for i := range pkg.CheckpointPSBTs {
		preimage, err := extractPreimageFromCheckpoint(
			pkg.CheckpointPSBTs[i],
		)
		if err != nil {
			return nil, fmt.Errorf("extract preimage from "+
				"checkpoint: %w", err)
		}

		if preimageMatchesHash(preimage, paymentHash) {
			return preimage, nil
		}
	}

	return nil, nil
}

// findMatchingPreimageInVTXO scans one VTXO's finalized checkpoint PSBTs for a
// preimage matching paymentHash.
func findMatchingPreimageInVTXO(vtxo *VTXOInfo,
	paymentHash lntypes.Hash) (*lntypes.Preimage, error) {

	if vtxo == nil {
		return nil, nil
	}

	return findMatchingPreimageInCheckpoints(&OORPackageInfo{
		CheckpointPSBTs: vtxo.FinalCheckpointPSBTs,
	}, paymentHash)
}
