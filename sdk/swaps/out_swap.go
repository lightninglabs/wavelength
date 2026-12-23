package swaps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btclog/v2"
	loopfsm "github.com/lightninglabs/loop/fsm"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/swaprecovery"
	"github.com/lightninglabs/wavelength/swaprpc"
	"github.com/lightninglabs/wavelength/waverpc"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/htlcswitch/hop"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// defaultReceiveExpirySeconds is the default lifetime for the route
	// hint and matching invoice generated for a Lightning-to-Ark receive
	// flow.
	defaultReceiveExpirySeconds = 3600

	// defaultFundingResumeGracePeriod bounds how long a resumed pay
	// session waits for an accepted-but-not-yet-persisted funding
	// attempt to surface in the indexer before retrying the send.
	defaultFundingResumeGracePeriod = 15 * time.Second

	// defaultClaimResumeGracePeriod bounds how long a resumed receive
	// session waits for an accepted-but-not-yet-persisted claim attempt
	// to surface in the indexer before retrying the spend.
	defaultClaimResumeGracePeriod = 15 * time.Second

	// defaultOverdueReceiveMailboxPollWindow is the grace window used when
	// a daemon resumes an unpaid receive after its invoice deadline. It
	// gives an already-delivered mailbox event time to arrive locally
	// before the receive is expired.
	defaultOverdueReceiveMailboxPollWindow = 10 * time.Second

	// defaultClaimPreimageLookupAttempts bounds the short local retry loop
	// used after a vHTLC spend is indexed before its preimage metadata is
	// visible through the daemon.
	defaultClaimPreimageLookupAttempts = 5

	// defaultClaimPreimageLookupInterval is the delay between indexed-spend
	// preimage lookup attempts.
	defaultClaimPreimageLookupInterval = 200 * time.Millisecond

	// defaultFundingExpiryBuffer refuses to start a pay-side funding
	// attempt when the server-provided funding deadline is already too
	// close to allow meaningful progress.
	defaultFundingExpiryBuffer = 5 * time.Second

	// defaultRefundLocktimeBuffer reserves one block of safety before the
	// negotiated refund locktime so the client does not start or continue a
	// swap when the refund path is already imminent.
	defaultRefundLocktimeBuffer = uint32(1)

	// swapReceiveClaimScriptLabel identifies single-use receive scripts
	// allocated for claiming funded receive-swap vHTLCs.
	swapReceiveClaimScriptLabel = "swap-receive-claim"

	// channelDiscoveryTimeout limits how long an explicit channel request
	// can spend waiting for the swap server to reconnect and answer.
	channelDiscoveryTimeout = 5 * time.Second

	// defaultArkChannelReceiveSetupTimeout bounds active-channel
	// registration.
	defaultArkChannelReceiveSetupTimeout = 5 * time.Second

	// defaultArkChannelReceiveResolutionTimeout bounds detached settlement
	// or cancellation after the caller's request context has ended.
	defaultArkChannelReceiveResolutionTimeout = 30 * time.Second

	arkChannelReceiveSetupFailureReason = "Ark channel receive setup failed"
	arkChannelReceiveExpiryReason       = "receive invoice expired"
	arkChannelReceiveTerminalReason     = "receive swap terminated"
)

type outSwapOnionDecoder func(ReceiveAuthKey, lntypes.Hash,
	[]byte) (*decodedOutSwapOnion, error)

type decodedOutSwapOnion struct {
	amountToForward lnwire.MilliSatoshi
	totalAmount     lnwire.MilliSatoshi
	paymentAddr     [32]byte
	hasMPP          bool
}

// ReceiveState identifies the client-side lifecycle state of a
// Lightning-to-Ark receive flow.
type ReceiveState uint8

const (
	// ReceiveStateCreated means the local SDK session exists but has not
	// yet requested a route hint or created the invoice.
	ReceiveStateCreated ReceiveState = iota

	// ReceiveStateInvoiceCreated means the route hint, invoice, preimage,
	// and mailbox metadata are all available to the caller.
	ReceiveStateInvoiceCreated

	// ReceiveStateHTLCEventAccepted means the server's mailbox event has
	// been validated and durably accepted, so the client can resume funding
	// detection without requiring mailbox redelivery.
	ReceiveStateHTLCEventAccepted

	// ReceiveStateVHTLCFunded means the swap server funded the expected
	// vHTLC and the client has recorded the live outpoint and amount.
	ReceiveStateVHTLCFunded

	// ReceiveStateClaimInitiated means the client is attempting to sweep
	// the funded vHTLC with the invoice preimage.
	ReceiveStateClaimInitiated

	// ReceiveStateCompleted means the client submitted or observed the
	// vHTLC claim using the expected preimage.
	ReceiveStateCompleted

	// ReceiveStateExpired means the route/invoice lifetime elapsed before
	// the expected vHTLC could be funded or claimed.
	ReceiveStateExpired

	// ReceiveStateNeedsIntervention means the client observed
	// anomalous swap data that should be preserved for operator
	// inspection instead of being collapsed into a generic failure.
	ReceiveStateNeedsIntervention

	// ReceiveStateFailed means the local client flow hit an unrecoverable
	// error.
	ReceiveStateFailed
)

// String returns a human-readable receive state name.
func (s ReceiveState) String() string {
	switch s {
	case ReceiveStateCreated:
		return "Created"

	case ReceiveStateInvoiceCreated:
		return "InvoiceCreated"

	case ReceiveStateHTLCEventAccepted:
		return "HTLCEventAccepted"

	case ReceiveStateVHTLCFunded:
		return "VHTLCFunded"

	case ReceiveStateClaimInitiated:
		return "ClaimInitiated"

	case ReceiveStateCompleted:
		return "Completed"

	case ReceiveStateExpired:
		return "Expired"

	case ReceiveStateNeedsIntervention:
		return "NeedsIntervention"

	case ReceiveStateFailed:
		return "Failed"

	default:
		return fmt.Sprintf("Unknown(%d)", s)
	}
}

// IsTerminal returns true if no more receive lifecycle work should run.
func (s ReceiveState) IsTerminal() bool {
	return s == ReceiveStateCompleted ||
		s == ReceiveStateExpired ||
		s == ReceiveStateNeedsIntervention ||
		s == ReceiveStateFailed
}

// receiveEvent identifies a transition edge in the receive FSM.
type receiveEvent = loopfsm.EventType

const (
	// receiveEventAdvance asks the current Loop FSM state to reconcile the
	// receive session against local daemon and swap-server state.
	receiveEventAdvance = loopfsm.EventType("OnAdvance")

	// receiveEventInvoiceCreated records that the client has prepared the
	// invoice and mailbox metadata.
	receiveEventInvoiceCreated = loopfsm.EventType("OnInvoiceCreated")

	// receiveEventHTLCEventAccepted records that the server's mailbox event
	// has been validated and durably accepted.
	receiveEventHTLCEventAccepted = loopfsm.EventType(
		"OnHTLCEventAccepted",
	)

	// receiveEventVHTLCFunded records that the expected vHTLC has been
	// observed on Ark.
	receiveEventVHTLCFunded = loopfsm.EventType("OnVHTLCFunded")

	// receiveEventClaimInitiated records claim intent before the custom
	// input OOR is sent.
	receiveEventClaimInitiated = loopfsm.EventType("OnClaimInitiated")

	// receiveEventCompleted records terminal success.
	receiveEventCompleted = loopfsm.EventType("OnCompleted")

	// receiveEventExpired records terminal expiry.
	receiveEventExpired = loopfsm.EventType("OnExpired")

	// receiveEventNeedsIntervention records a terminal anomalous state that
	// requires operator inspection.
	receiveEventNeedsIntervention = loopfsm.EventType(
		"OnNeedsIntervention",
	)

	// receiveEventFailed records terminal local failure.
	receiveEventFailed = loopfsm.EventType("OnFailed")
)

// receiveTransitions is the complete transition descriptor for client-side
// Lightning-to-Ark receives.
var receiveTransitions = map[ReceiveState]map[receiveEvent]ReceiveState{
	ReceiveStateCreated: {
		receiveEventInvoiceCreated:    ReceiveStateInvoiceCreated,
		receiveEventExpired:           ReceiveStateExpired,
		receiveEventNeedsIntervention: ReceiveStateNeedsIntervention,
		receiveEventFailed:            ReceiveStateFailed,
	},
	ReceiveStateInvoiceCreated: {
		receiveEventHTLCEventAccepted: ReceiveStateHTLCEventAccepted,
		receiveEventCompleted:         ReceiveStateCompleted,
		receiveEventExpired:           ReceiveStateExpired,
		receiveEventNeedsIntervention: ReceiveStateNeedsIntervention,
		receiveEventFailed:            ReceiveStateFailed,
	},
	ReceiveStateHTLCEventAccepted: {
		receiveEventVHTLCFunded:       ReceiveStateVHTLCFunded,
		receiveEventExpired:           ReceiveStateExpired,
		receiveEventNeedsIntervention: ReceiveStateNeedsIntervention,
		receiveEventFailed:            ReceiveStateFailed,
	},
	ReceiveStateVHTLCFunded: {
		receiveEventClaimInitiated:    ReceiveStateClaimInitiated,
		receiveEventExpired:           ReceiveStateExpired,
		receiveEventNeedsIntervention: ReceiveStateNeedsIntervention,
		receiveEventFailed:            ReceiveStateFailed,
	},
	ReceiveStateClaimInitiated: {
		receiveEventCompleted:         ReceiveStateCompleted,
		receiveEventExpired:           ReceiveStateExpired,
		receiveEventNeedsIntervention: ReceiveStateNeedsIntervention,
		receiveEventFailed:            ReceiveStateFailed,
	},
}

// ReceiveSession holds one prepared Lightning->Ark swap receive flow. A
// session is not safe for concurrent method calls; callers should not call
// Wait, Claim, State, or other methods from multiple goroutines at the same
// time.
type ReceiveSession struct {
	// Invoice is the BOLT-11 payment request the payer must pay.
	Invoice string

	// Preimage is the fixed preimage committed into both the invoice and
	// the expected vHTLC claim path.
	Preimage lntypes.Preimage

	// PaymentHash is the Lightning payment hash for this receive flow.
	PaymentHash lntypes.Hash

	client                *SwapClient
	amountSat             btcutil.Amount
	assetRef              string
	assetAmount           uint64
	expiry                time.Duration
	taprootAssetRoot      []byte
	assetSealedPackage    []byte
	vhtlcBatchExpiry      int32
	claimAttempt          uint32
	memo                  string
	requestID             string
	payerFeeMsat          uint64
	requestedAmountSat    uint64
	availableCreditSat    uint64
	attachedCreditSat     uint64
	expectedVHTLCSat      uint64
	dustLimitSat          uint64
	reservedSCID          uint64
	requestActiveChannel  bool // Only used before durable admission.
	channelReceiveEnabled bool
	channelID             [32]byte
	state                 ReceiveState
	deadline              time.Time
	createdAt             time.Time
	updatedAt             time.Time
	clientPubKey          *btcec.PublicKey
	operatorPubKey        *btcec.PublicKey
	// swapServerPubKey is the remote sender in the accepted vHTLC policy.
	// For Lightning-backed receives this is the swap server key; for
	// direct same-Ark receives this is the paying client's sender key.
	swapServerPubKey       *btcec.PublicKey
	settlementType         SettlementType
	vhtlcConfig            VHTLCConfig
	vhtlcPolicy            *arkscript.VHTLCPolicy
	vhtlcPolicyTemplate    []byte
	vhtlcPkScript          []byte
	vhtlcOutpoint          string
	vhtlcAmount            int64
	paymentAddr            [32]byte
	pendingHTLCAckCursor   uint64
	claimReceivePubKey     []byte
	claimReceiveScript     []byte
	claimSessionID         string
	claimRecoveryID        string
	claimRecoveryFailureAt time.Time
	// claimIntentRecordedInProcess distinguishes freshly-recorded claim
	// intent from a restored ClaimInitiated row whose accepted spend may
	// still be missing from the indexer.
	claimIntentRecordedInProcess bool
	interventionReason           string
	forfeitBindingGate           *receiveForfeitBindingGate
}

// State returns the current client-side receive lifecycle state.
func (s *ReceiveSession) State() ReceiveState {
	if s == nil {
		return ReceiveStateFailed
	}

	return s.state
}

// AssetRef returns the canonical Taproot Asset reference for an in-Ark asset
// receive session, or an empty string for plain Bitcoin receives.
func (s *ReceiveSession) AssetRef() string {
	if s == nil {
		return ""
	}

	return s.assetRef
}

// AssetAmount returns the requested Taproot Asset unit count for an in-Ark
// asset receive session, or zero for plain Bitcoin receives.
func (s *ReceiveSession) AssetAmount() uint64 {
	if s == nil {
		return 0
	}

	return s.assetAmount
}

// isAsset reports whether this receive session settles a Taproot Asset inside
// Ark rather than plain Bitcoin.
func (s *ReceiveSession) isAsset() bool {
	return s != nil && (s.assetRef != "" || s.assetAmount > 0)
}

// composedVHTLCPolicy composes the session's vHTLC policy with its accepted
// 32-byte Taproot Asset commitment sibling root.
func (s *ReceiveSession) composedVHTLCPolicy() (*arkscript.ComposedVHTLCPolicy,
	error) {

	if s == nil || s.vhtlcPolicy == nil {
		return nil, fmt.Errorf("receive vHTLC policy is not " +
			"initialized")
	}
	if !isNonZeroAssetRoot(s.taprootAssetRoot) {
		return nil, fmt.Errorf("receive taproot asset root must be " +
			"32 non-zero bytes")
	}

	var root chainhash.Hash
	copy(root[:], s.taprootAssetRoot)

	return s.vhtlcPolicy.ComposeWithSiblingRoot(root)
}

// InterventionReason returns the durable operator-facing reason for a
// NeedsIntervention receive session.
func (s *ReceiveSession) InterventionReason() string {
	if s == nil || s.state != ReceiveStateNeedsIntervention {
		return ""
	}

	return s.interventionReason
}

// TerminalReason returns the durable explanation for a terminal receive
// session.
func (s *ReceiveSession) TerminalReason() string {
	if s == nil {
		return ""
	}

	return s.interventionReason
}

// terminalErr converts one terminal receive state into the public blocking API
// error returned by runUntil.
func (s *ReceiveSession) terminalErr() error {
	if s == nil {
		return fmt.Errorf("receive session must be provided")
	}

	switch s.state {
	case ReceiveStateExpired:
		return errSwapExpired

	case ReceiveStateNeedsIntervention:
		return newInterventionError(s.interventionReason, nil)

	case ReceiveStateFailed:
		return newFailureError(s.interventionReason, nil)

	default:
		return fmt.Errorf("receive session stopped in terminal "+
			"state %s", s.state)
	}
}

// failTerminal persists one safely-classified receive-side terminal failure and
// returns the canonical failure error for the blocking API surface.
func (s *ReceiveSession) failTerminal(ctx context.Context, reason string,
	cause error, mutate func()) error {

	if s == nil {
		return newFailureError(reason, cause)
	}
	if err := s.cancelPendingArkChannelReceive(
		ctx, arkChannelReceiveTerminalReason,
	); err != nil {
		return newRetryableActionError(errors.Join(cause, err))
	}

	s.client.log.WarnS(ctx, "Receive swap failed",
		cause,
		btclog.Hex("hash", s.PaymentHash[:]),
		slog.String("reason", reason),
		slog.String("outpoint", s.vhtlcOutpoint),
		slog.Int64("amount_sat", s.vhtlcAmount),
	)

	err := s.mutateAndPersist(ctx, func() error {
		if mutate != nil {
			mutate()
		}

		s.channelReceiveEnabled = false
		s.interventionReason = reason
		if s.state == ReceiveStateFailed {
			return nil
		}

		return s.transition(receiveEventFailed)
	})
	if err != nil {
		return err
	}

	return newFailureError(reason, cause)
}

// ReceiveViaLightning performs a complete Lightning-to-Ark swap in a single
// blocking call. It generates a preimage, requests a route hint and vHTLC
// config from the swap server, creates a signed invoice, waits for the server
// to fund the vHTLC, and claims the funds into the client's wallet.
func (c *SwapClient) ReceiveViaLightning(ctx context.Context,
	amountSat btcutil.Amount) (*ReceiveResult, error) {

	session, err := c.StartReceiveViaLightning(ctx, amountSat)
	if err != nil {
		return nil, err
	}

	return session.Wait(ctx)
}

// StartReceiveViaLightning prepares a Lightning->Ark receive flow and returns
// the invoice plus claim context needed to complete it after payment begins.
func (c *SwapClient) StartReceiveViaLightning(ctx context.Context,
	amountSat btcutil.Amount, memo ...string) (*ReceiveSession, error) {

	return c.StartReceiveWithRequestID(
		ctx, "", amountSat, receiveInvoiceMemo(memo),
	)
}

// StartReceiveWithRequestID creates a receive like StartReceiveViaLightning
// and stores requestID on the same row that first records the invoice. The
// store keeps request IDs unique, so a second admission under the same ID
// fails instead of creating another invoice. An empty requestID stores none.
// Callers find an earlier result with ReceiveSummaryByRequestID.
func (c *SwapClient) StartReceiveWithRequestID(ctx context.Context,
	requestID string, amountSat btcutil.Amount, memo string) (
	*ReceiveSession, error) {

	return c.startReceive(ctx, amountSat, false, memo, requestID)
}

// CheckArkChannels verifies server support before a new open, payment or
// receive. Ordinary swaps and recovery never depend on feature discovery.
func (c *SwapClient) CheckArkChannels(ctx context.Context) error {
	server, ok := c.server.(interface {
		GetInfo(context.Context) (*swaprpc.GetInfoResponse, error)
	})
	if !ok {
		return status.Error(
			codes.FailedPrecondition,
			"Ark channels require a swap transport with GetInfo",
		)
	}

	ctx, cancel := context.WithTimeout(ctx, channelDiscoveryTimeout)
	defer cancel()

	info, err := server.GetInfo(ctx)
	if status.Code(err) == codes.Unimplemented {
		return status.Error(
			codes.FailedPrecondition, "Ark channels require a "+
				"swap server that supports GetInfo",
		)
	}
	if err != nil {
		return fmt.Errorf("query swap server GetInfo: %w", err)
	}
	if !info.GetArkChannelsEnabled() {
		return status.Error(
			codes.FailedPrecondition, "Ark channels are "+
				"disabled on the swap server. Ask the "+
				"server operator to enable them",
		)
	}

	// Both peers use canonical chain parameter names, even when the
	// wallet was configured with an alias such as "testnet".
	network := info.GetNetwork()
	if c.chainParams != nil && network != "" &&
		network != c.chainParams.Name {
		return status.Errorf(codes.FailedPrecondition, "swap server "+
			"network %q differs from wallet network %q", network,
			c.chainParams.Name)
	}

	return nil
}

// StartReceiveViaArkChannel creates an invoice payable only through an already
// active channel. Failure does not publish an invoice for another rail.
func (c *SwapClient) StartReceiveViaArkChannel(ctx context.Context,
	amountSat btcutil.Amount, memo ...string) (*ReceiveSession, error) {

	if !c.channelAdmission || c.channelBridge == nil {
		return nil, status.Error(
			codes.FailedPrecondition,
			"active-channel receive is not enabled",
		)
	}
	if err := c.CheckArkChannels(ctx); err != nil {
		return nil, err
	}

	return c.startReceive(
		ctx, amountSat, true, receiveInvoiceMemo(memo), "",
	)
}

// ReceiveAssetInArk performs a complete same-Ark Taproot Asset BOLT-11 receive
// in a single blocking call.
func (c *SwapClient) ReceiveAssetInArk(ctx context.Context, assetRef string,
	assetAmount uint64, memo string, expiry time.Duration) (*ReceiveResult,
	error) {

	session, err := c.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, memo, expiry,
	)
	if err != nil {
		return nil, err
	}

	return session.Wait(ctx)
}

// StartReceiveAssetInArk registers an in-Ark-only Taproot Asset receive intent
// on the swap server and creates an amountless, route-hint-free BOLT-11
// invoice payable by a same-Ark sender via a composed asset vHTLC.
func (c *SwapClient) StartReceiveAssetInArk(ctx context.Context,
	assetRef string, assetAmount uint64, memo string,
	expiry time.Duration) (*ReceiveSession, error) {

	if c == nil || c.server == nil {
		return nil, fmt.Errorf("swap server is required")
	}
	if _, ok := c.server.(AssetSwapServerConn); !ok {
		return nil, fmt.Errorf("swap server transport does not " +
			"support in-Ark asset receives")
	}
	if c.daemon == nil {
		return nil, fmt.Errorf("daemon connection is required")
	}
	assetDaemon, ok := c.daemon.(AssetDaemonConn)
	if !ok {
		return nil, fmt.Errorf("daemon connection does not support " +
			"Taproot Asset swaps")
	}
	if _, ok := c.invoiceGen.(InArkAssetInvoiceCreator); !ok {
		return nil, fmt.Errorf("invoice creator does not support " +
			"in-Ark asset invoices")
	}

	parsedRef, err := tapsdk.ParseAssetRef(assetRef)
	if err != nil {
		return nil, fmt.Errorf("invalid asset ref: %w", err)
	}
	if assetAmount == 0 || assetAmount > math.MaxInt64 {
		return nil, fmt.Errorf("asset amount must be a positive int64")
	}
	if expiry < 0 {
		return nil, fmt.Errorf("receive expiry must be non-negative")
	}
	if expiry == 0 {
		expiry = time.Duration(defaultReceiveExpirySeconds) *
			time.Second
	}
	if expiry < time.Second || uint64(expiry.Seconds()) > math.MaxUint32 {
		return nil, fmt.Errorf("receive expiry %s is out of range",
			expiry)
	}

	// Preflight daemon support (assets enabled, modern RPCs, and a valid
	// assets.defaultexitaddress for this asset ref) before registering a
	// receive intent or issuing a payable invoice.
	if err := assetDaemon.CheckInArkAssetSwapReadiness(
		ctx, parsedRef.String(),
	); err != nil {
		return nil, fmt.Errorf("in-Ark asset swap readiness check "+
			"failed: %w", err)
	}

	session := &ReceiveSession{
		client:             c,
		assetRef:           parsedRef.String(),
		assetAmount:        assetAmount,
		memo:               memo,
		expiry:             expiry,
		settlementType:     SettlementTypeInArk,
		state:              ReceiveStateCreated,
		forfeitBindingGate: newReceiveForfeitBindingGate(),
	}

	if err := session.runUntil(
		ctx, ReceiveStateInvoiceCreated,
	); err != nil {

		existing, err := c.resumeReceiveAdmission(ctx, err)
		if err != nil {
			return nil, err
		}
		if !existing.isAsset() ||
			existing.assetRef != parsedRef.String() ||
			existing.assetAmount != assetAmount {
			return nil, fmt.Errorf("existing receive uses a " +
				"different rail or asset terms")
		}

		return existing, nil
	}

	return session, nil
}

// startReceive fixes the rail before allocating the invoice hash.
func (c *SwapClient) startReceive(ctx context.Context, amountSat btcutil.Amount,
	activeChannel bool, memo, requestID string) (*ReceiveSession, error) {

	if err := validateSatoshiAmount(
		amountSat, "receive amount",
	); err != nil {
		return nil, err
	}

	session := &ReceiveSession{
		client:               c,
		amountSat:            amountSat,
		memo:                 memo,
		requestID:            requestID,
		requestActiveChannel: activeChannel,
		state:                ReceiveStateCreated,
		forfeitBindingGate:   newReceiveForfeitBindingGate(),
	}

	if err := session.runUntil(
		ctx, ReceiveStateInvoiceCreated,
	); err != nil {

		existing, err := c.resumeReceiveAdmission(ctx, err)
		if err != nil {
			return nil, err
		}
		if activeChannel != existing.usesArkChannel() {
			return nil, fmt.Errorf("existing receive uses a " +
				"different rail")
		}

		return existing, nil
	}

	return session, nil
}

// receiveInvoiceMemo returns the optional invoice memo passed by the caller.
func receiveInvoiceMemo(memo []string) string {
	if len(memo) == 0 {
		return ""
	}

	return memo[0]
}

// usesArkChannel reports whether admission selected the channel rail.
func (s *ReceiveSession) usesArkChannel() bool {
	return s.channelReceiveEnabled || s.channelID != (arkchannel.ID{})
}

// Wait blocks until the receive settles on the rail selected at admission.
func (s *ReceiveSession) Wait(ctx context.Context) (*ReceiveResult, error) {
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("receive session must be provided")
	}

	if err := s.runUntil(ctx, ReceiveStateCompleted); err != nil {
		return nil, err
	}

	amount := s.vhtlcAmount
	if s.settlementType == SettlementTypeArkChannel {
		amount = int64(s.amountSat)
	}

	return &ReceiveResult{
		Invoice:        s.Invoice,
		Preimage:       s.Preimage,
		PaymentHash:    s.PaymentHash,
		VTXOOutpoint:   s.vhtlcOutpoint,
		AmountSat:      amount,
		ChannelID:      s.channelID,
		SettlementType: s.settlementType,
		AssetRef:       s.assetRef,
		AssetAmount:    s.assetAmount,
	}, nil
}

// WaitForFunding blocks until the swap server funds the expected vHTLC and
// returns the outpoint plus amount of the live vHTLC.
func (s *ReceiveSession) WaitForFunding(ctx context.Context) (string, int64,
	error) {

	if s == nil || s.client == nil {
		return "", 0, fmt.Errorf("receive session must be provided")
	}

	if s.usesArkChannel() {
		return "", 0, fmt.Errorf("channel invoice has no vHTLC funding")
	}

	if err := s.runUntil(ctx, ReceiveStateVHTLCFunded); err != nil {
		return "", 0, err
	}

	return s.vhtlcOutpoint, s.vhtlcAmount, nil
}

// Claim submits the vHTLC claim for a funded out-swap into a fresh
// wallet-owned receive script.
func (s *ReceiveSession) Claim(ctx context.Context, outpoint string,
	amount int64) (*ReceiveResult, error) {

	if s == nil || s.client == nil {
		return nil, fmt.Errorf("receive session must be provided")
	}

	if s.usesArkChannel() {
		return nil, fmt.Errorf("channel invoice cannot be claimed as " +
			"a vHTLC")
	}
	if s.state == ReceiveStateInvoiceCreated {
		return nil, fmt.Errorf("cannot claim receive session before " +
			"out-swap HTLC event is accepted")
	}

	if s.state == ReceiveStateHTLCEventAccepted {
		if s.isAsset() {
			return nil, fmt.Errorf("asset receive funding must " +
				"be verified via Wait or WaitForFunding")
		}
		err := s.validateReceiveFunding(ctx, &VTXOInfo{
			Outpoint:  outpoint,
			AmountSat: amount,
		})
		if err != nil {
			return nil, err
		}

		if err := s.mutateAndPersist(ctx, func() error {
			s.vhtlcOutpoint = outpoint
			s.vhtlcAmount = amount

			return s.transition(receiveEventVHTLCFunded)
		}); err != nil {
			return nil, err
		}
		if err := s.ensureReceiveClaimRecoveryArmed(ctx); err != nil {
			return nil, err
		}
	}

	if s.state != ReceiveStateVHTLCFunded &&
		s.state != ReceiveStateClaimInitiated &&
		s.state != ReceiveStateCompleted {
		return nil, fmt.Errorf("cannot claim receive session in "+
			"state %s", s.state)
	}

	rememberedOutpoint := s.vhtlcOutpoint
	if rememberedOutpoint == "" {
		rememberedOutpoint = outpoint
	}

	rememberedAmount := s.vhtlcAmount
	if rememberedAmount == 0 {
		rememberedAmount = amount
	}

	if s.vhtlcOutpoint == "" || s.vhtlcAmount == 0 {
		if err := s.rememberReceiveFunding(
			ctx, rememberedOutpoint, rememberedAmount,
		); err != nil {
			return nil, err
		}
	}

	if err := s.runUntil(ctx, ReceiveStateCompleted); err != nil {
		return nil, err
	}

	return &ReceiveResult{
		Invoice:        s.Invoice,
		Preimage:       s.Preimage,
		PaymentHash:    s.PaymentHash,
		VTXOOutpoint:   s.vhtlcOutpoint,
		AmountSat:      s.vhtlcAmount,
		ChannelID:      s.channelID,
		SettlementType: s.settlementType,
		AssetRef:       s.assetRef,
		AssetAmount:    s.assetAmount,
	}, nil
}

// VHTLCInfo returns the scripts for the expected incoming vHTLC and its
// preimage sweep path.
func (s *ReceiveSession) VHTLCInfo() (*ReceiveVHTLCInfo, error) {
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("receive session must be provided")
	}
	if s.vhtlcPolicy == nil || len(s.vhtlcPkScript) == 0 {
		return nil, fmt.Errorf("out-swap HTLC event has not been " +
			"accepted yet")
	}

	var (
		claimPath *arkscript.SpendPath
		err       error
	)
	if s.isAsset() {
		var composed *arkscript.ComposedVHTLCPolicy
		composed, err = s.composedVHTLCPolicy()
		if err != nil {
			return nil, fmt.Errorf("compose vHTLC policy: %w", err)
		}
		claimPath, err = composed.ClaimPath(s.Preimage)
	} else {
		claimPath, err = s.vhtlcPolicy.ClaimPath(s.Preimage)
	}
	if err != nil {
		return nil, fmt.Errorf("build claim path: %w", err)
	}

	return &ReceiveVHTLCInfo{
		PkScript: append([]byte(nil), s.vhtlcPkScript...),
		ClaimScript: append(
			[]byte(nil), claimPath.WitnessScript...,
		),
	}, nil
}

// runUntil advances the receive FSM until the target or a terminal state is
// reached.
func (s *ReceiveSession) runUntil(ctx context.Context,
	target ReceiveState) error {

	responderCtx, stopResponder := context.WithCancel(ctx)
	defer stopResponder()

	if s.client != nil && !s.usesArkChannel() &&
		receiveTargetNeedsForfeitResponder(target) {

		receiver, _ :=
			s.client.outEvents.(OutSwapForfeitSignatureReceiver)
		paymentHash := s.PaymentHash
		clientPubKey := s.clientPubKey
		if receiver != nil && clientPubKey != nil {
			responder := &receiveForfeitResponder{
				client:      s.client,
				bindingGate: s.forfeitBindingGate,
			}
			go responder.respondToOutSwapForfeitSignatureRequests(
				responderCtx, receiver, paymentHash,
				clientPubKey,
			)
		}
	}

	machine := newReceiveLoopFSM(s, target)

	for s.state != target {
		if s.state.IsTerminal() {
			return s.terminalErr()
		}

		if err := machine.advance(ctx); err != nil {
			return err
		}
	}

	return nil
}

// receiveTargetNeedsForfeitResponder reports whether advancing to target can
// overlap a server request to refresh the accepted vHTLC.
func receiveTargetNeedsForfeitResponder(target ReceiveState) bool {
	return target == ReceiveStateVHTLCFunded ||
		target == ReceiveStateClaimInitiated ||
		target == ReceiveStateCompleted
}

// transition applies one receive FSM event to the current state.
func (s *ReceiveSession) transition(event receiveEvent) error {
	next, ok := receiveTransitions[s.state][event]
	if !ok {
		return fmt.Errorf("invalid receive transition %s -> %s",
			s.state, event)
	}

	s.state = next

	return nil
}

// receiveRouteChannel checks that every route reaches the same registered
// virtual channel, regardless of which backend the sender enters through.
func receiveRouteChannel(paths [][]*RouteHint) (uint64, error) {
	if len(paths) == 0 {
		return 0, fmt.Errorf("route quote must be provided")
	}
	var channelID uint64
	for i, path := range paths {
		if len(path) == 0 {
			return 0, fmt.Errorf("route hint path %d is empty", i)
		}
		hop := path[len(path)-1]
		if hop == nil {
			return 0, fmt.Errorf("route hint path %d has no "+
				"final hop", i)
		}
		if i == 0 {
			channelID = hop.ChannelID
		} else if hop.ChannelID != channelID {
			return 0, fmt.Errorf("route hint path %d terminates "+
				"at channel %d, want %d", i, hop.ChannelID,
				channelID)
		}
	}

	return channelID, nil
}

// prepareInvoice requests route metadata from the swap server and constructs
// the invoice plus expected vHTLC policy.
func (s *ReceiveSession) prepareInvoice(ctx context.Context) error {
	if s.isAsset() {
		return s.prepareAssetInvoice(ctx)
	}

	return s.prepareBitcoinInvoice(ctx)
}

// prepareBitcoinInvoice requests Lightning/Ark route metadata from the swap
// server and constructs a plain Bitcoin receive invoice.
func (s *ReceiveSession) prepareBitcoinInvoice(ctx context.Context) error {
	if s.client.invoiceGen == nil {
		return fmt.Errorf("invoice generator required for " +
			"ReceiveViaLightning")
	}

	clientKey, err := s.client.daemon.IdentityPubKey(ctx)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("get client pubkey: %w", err),
		)
	}

	operatorKey, err := s.client.daemon.OperatorPubKey(ctx)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("get operator pubkey: %w", err),
		)
	}

	preimage, preimageRecoveryParams, err := newOutSwapPreimage(
		ctx, s.client.daemon,
	)
	if err != nil {
		return fmt.Errorf("derive preimage: %w", err)
	}
	paymentHash := preimage.Hash()

	authKey, err := s.client.receiveAuthKey(ctx, paymentHash)
	if err != nil {
		return fmt.Errorf("get receive auth key: %w", err)
	}

	// Receive setup is the one session edge that prepares external
	// metadata before the first durable row exists. The server's route hint
	// allocation is lease-like, and the SDK invoice generator only encodes
	// a signed payment request instead of registering it with an LN invoice
	// database. The session is persisted before the invoice is returned to
	// the caller.
	expiry := time.Duration(defaultReceiveExpirySeconds) * time.Second

	// Only advertise the in-ark credit capability when the wired event
	// receiver can actually pull in-ark events: this session validates
	// credit-shaped events, but a receiver limited to the out-swap
	// interface would never surface one, and an advertised-but-unservable
	// capability would leave a same-Ark credit receive waiting out the
	// invoice deadline.
	_, supportsInArkCredit :=
		s.client.outEvents.(IncomingVHTLCEventReceiver)
	paramsHash := sha256.Sum256(preimageRecoveryParams)
	ownerProof, err := newSwapOwnerProof(
		ctx, s.client.daemon, clientKey, swapRecoveryAuthRequestChannel,
		s.client.currentTime().Unix(), clientKey.SerializeCompressed(),
		paymentHash[:],
		recoveryUint64Field(
			uint64(s.amountSat),
		),
		recoveryUint64Field(defaultReceiveExpirySeconds),
		paramsHash[:],
	)
	if err != nil {
		return fmt.Errorf("create owner proof: %w", err)
	}
	// The route reservation and native hold start before publication.
	// Charge setup against the advertised lifetime, not the other way
	// around. This also keeps restored waits within the original quote.
	var channelDeadline time.Time
	if s.requestActiveChannel {
		channelDeadline = s.client.currentTime().Add(expiry)
	}
	quote, routingKey, err := s.requestReceiveRoute(
		ctx, clientKey, paymentHash,
		supportsInArkCredit && !s.requestActiveChannel, ownerProof,
		preimageRecoveryParams,
	)
	if err != nil {
		return fmt.Errorf("request channel ID: %w", err)
	}
	if quote == nil {
		return fmt.Errorf("route quote must be provided")
	}
	if routingKey != nil {
		authKey = routingKey
	}
	hintPaths := quote.RouteHintPaths

	routeChannel, err := receiveRouteChannel(hintPaths)
	if err != nil {
		return err
	}

	requestedAmountSat := quote.RequestedAmountSat
	if requestedAmountSat == 0 {
		requestedAmountSat = uint64(s.amountSat)
	}
	if requestedAmountSat != uint64(s.amountSat) {
		return fmt.Errorf("route quote amount %d does not match "+
			"requested receive amount %d", requestedAmountSat,
			s.amountSat)
	}
	expectedVHTLCSat := quote.VHTLCAmountSat
	if expectedVHTLCSat == 0 {
		expectedVHTLCSat = requestedAmountSat
	}
	if quote.AttachedCreditSat > ^uint64(0)-requestedAmountSat {
		return fmt.Errorf("route quote attached credit overflows " +
			"vHTLC amount")
	}
	// Bind the amount the server promises to fund before publishing the
	// invoice. The payer commits to requestedAmountSat while an attached
	// credit increases the receiver's vHTLC by the agreed credit amount.
	// Persisted sessions reconstruct this same sum after a restart.
	if expectedVHTLCSat != requestedAmountSat+quote.AttachedCreditSat {
		return fmt.Errorf("route quote vHTLC amount %d does not equal "+
			"requested amount %d plus attached credit %d",
			expectedVHTLCSat, requestedAmountSat,
			quote.AttachedCreditSat)
	}
	var channelID arkchannel.ID
	if quote.SettlementType == SettlementTypeArkChannel {
		return fmt.Errorf("swap quote cannot authorize channel " +
			"settlement")
	}
	if s.requestActiveChannel {
		if quote.AttachedCreditSat != 0 {
			return fmt.Errorf("active-channel receive cannot " +
				"settle attached credit")
		}
		channelID, err = s.prepareArkChannelReceive(
			ctx, preimage, paymentHash, routeChannel, hintPaths,
		)
		if err != nil {
			return err
		}
	}

	s.client.log.InfoS(ctx, "Received route hint from swap server",
		slog.Uint64("channel_id", routeChannel),
		slog.Int("path_count", len(hintPaths)),
		slog.Int("path_hops", len(hintPaths[0])),
		slog.Uint64("payer_fee_msat", quote.PayerFeeMsat),
		slog.Uint64("attached_credit_sat", quote.AttachedCreditSat),
		slog.Uint64("vhtlc_amount_sat", expectedVHTLCSat),
	)

	if !channelDeadline.IsZero() {
		remaining := channelDeadline.Sub(s.client.currentTime())
		expiry = remaining.Truncate(time.Second)
		if expiry < time.Second {
			return s.abortPreparedArkChannelReceive(
				ctx, paymentHash, true, errSwapExpired,
			)
		}
	}
	inv, hash, err := s.client.invoiceGen.
		CreateInvoiceWithKeyRouteHintPaths(
			ctx, s.amountSat, s.memo, hintPaths, expiry, authKey,
			&preimage,
		)
	if err != nil {
		return s.abortPreparedArkChannelReceive(
			ctx, paymentHash, s.requestActiveChannel,
			fmt.Errorf("create invoice: %w", err),
		)
	}
	if hash != paymentHash {
		return s.abortPreparedArkChannelReceive(
			ctx, paymentHash, s.requestActiveChannel,
			fmt.Errorf("invoice hash does not match route hash"),
		)
	}

	deadline := s.client.currentTime().Add(expiry)
	if !channelDeadline.IsZero() {
		deadline = channelDeadline
	}
	s.client.log.InfoS(ctx, "Invoice created for out-swap",
		btclog.Hex("hash", hash[:]),
		slog.Int64("amount_sat", int64(s.amountSat)),
		slog.Time("deadline", deadline),
	)

	err = s.mutateAndPersist(ctx, func() error {
		s.Invoice = string(inv.PaymentRequest)
		s.Preimage = preimage
		s.PaymentHash = hash
		s.payerFeeMsat = quote.PayerFeeMsat
		s.requestedAmountSat = requestedAmountSat
		s.availableCreditSat = quote.AvailableCreditSat
		s.attachedCreditSat = quote.AttachedCreditSat
		s.expectedVHTLCSat = expectedVHTLCSat
		s.dustLimitSat = quote.DustLimitSat
		s.reservedSCID = routeChannel
		s.channelReceiveEnabled = s.requestActiveChannel
		s.channelID = channelID
		s.settlementType = quote.SettlementType
		s.deadline = deadline
		if s.createdAt.IsZero() {
			s.createdAt = s.client.currentTime()
		}
		s.clientPubKey = clientKey
		s.operatorPubKey = operatorKey
		s.paymentAddr = inv.Terms.PaymentAddr

		return s.transition(receiveEventInvoiceCreated)
	})
	if err != nil {
		// A concurrent admission owns any idempotent registration for
		// this hash; do not cancel its published invoice.
		var conflict *swapAdmissionConflict
		if errors.As(err, &conflict) {
			return err
		}

		return s.abortPreparedArkChannelReceive(
			ctx, paymentHash, s.requestActiveChannel, err,
		)
	}

	return nil
}

// prepareAssetInvoice registers an in-Ark Taproot Asset receive intent on the
// swap server and builds an amountless, route-hint-free BOLT-11 invoice.
func (s *ReceiveSession) prepareAssetInvoice(ctx context.Context) error {
	assetCreator, ok := s.client.invoiceGen.(InArkAssetInvoiceCreator)
	if !ok {
		return fmt.Errorf("invoice creator does not support in-Ark " +
			"asset invoices")
	}
	assetServer, ok := s.client.server.(AssetSwapServerConn)
	if !ok {
		return fmt.Errorf("swap server transport does not support " +
			"in-Ark asset receives")
	}

	clientKey, err := s.client.daemon.IdentityPubKey(ctx)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("get client pubkey: %w", err),
		)
	}

	operatorKey, err := s.client.daemon.OperatorPubKey(ctx)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("get operator pubkey: %w", err),
		)
	}

	preimage, preimageRecoveryParams, err := newOutSwapPreimage(
		ctx, s.client.daemon,
	)
	if err != nil {
		return fmt.Errorf("derive preimage: %w", err)
	}
	paymentHash := preimage.Hash()

	authKey, err := s.client.receiveAuthKey(ctx, paymentHash)
	if err != nil {
		return fmt.Errorf("get receive auth key: %w", err)
	}

	expiry := s.expiry
	if expiry == 0 {
		expiry = time.Duration(defaultReceiveExpirySeconds) *
			time.Second
	}
	expirySeconds := uint32(expiry.Seconds())

	paramsHash := sha256.Sum256(preimageRecoveryParams)
	ownerProof, err := newSwapOwnerProof(
		ctx, s.client.daemon, clientKey, swapRecoveryAuthRequestChannel,
		s.client.currentTime().Unix(), clientKey.SerializeCompressed(),
		paymentHash[:], recoveryUint64Field(0),
		recoveryUint64Field(
			uint64(expirySeconds),
		),
		paramsHash[:],
	)
	if err != nil {
		return fmt.Errorf("create owner proof: %w", err)
	}

	if s.client.chainParams == nil ||
		s.client.chainParams.GenesisHash == nil {
		return fmt.Errorf("chain parameters genesis hash is required")
	}
	termsMsg, err := swaprecovery.AssetTermsMessage(
		*s.client.chainParams.GenesisHash, paymentHash, s.assetRef,
		s.assetAmount, clientKey.SerializeCompressed(),
	)
	if err != nil {
		return fmt.Errorf("build asset terms message: %w", err)
	}
	assetTermsSig, err := authKey.SignMessageCompact(termsMsg, false)
	if err != nil {
		return fmt.Errorf("sign asset terms: %w", err)
	}

	quote, err := assetServer.RequestAssetChannelID(
		ctx, clientKey, paymentHash, s.assetRef, s.assetAmount,
		expirySeconds, ownerProof, preimageRecoveryParams,
		assetTermsSig,
	)
	if err != nil {
		return fmt.Errorf("request asset channel ID: %w", err)
	}
	if quote == nil {
		return fmt.Errorf("asset route quote must be provided")
	}
	if quote.SettlementType != SettlementTypeInArk {
		return fmt.Errorf("asset receive intent must settle "+
			"in_ark, got %q", quote.SettlementType)
	}
	parsedRespRef, err := tapsdk.ParseAssetRef(quote.AssetRef)
	if err != nil || parsedRespRef.String() != s.assetRef {
		return fmt.Errorf("asset route quote ref %q does not match "+
			"requested %q", quote.AssetRef, s.assetRef)
	}
	if quote.AssetAmount != s.assetAmount {
		return fmt.Errorf("asset route quote amount %d does not match "+
			"requested %d", quote.AssetAmount, s.assetAmount)
	}
	if quote.AttachedCreditSat != 0 {
		return fmt.Errorf("in-Ark asset receive cannot attach credits")
	}

	inv, hash, err := assetCreator.CreateInArkAssetInvoiceWithKey(
		ctx, s.memo, expiry, authKey, &preimage,
	)
	if err != nil {
		return fmt.Errorf("create in-Ark asset invoice: %w", err)
	}
	if hash != paymentHash {
		return fmt.Errorf("invoice hash does not match route hash")
	}

	deadline := s.client.currentTime().Add(expiry)
	s.client.log.InfoS(ctx, "In-Ark asset invoice created",
		btclog.Hex("hash", hash[:]),
		slog.String("asset_ref", s.assetRef),
		slog.Uint64("asset_amount", s.assetAmount),
		slog.Time("deadline", deadline),
	)

	return s.mutateAndPersist(ctx, func() error {
		s.Invoice = string(inv.PaymentRequest)
		s.Preimage = preimage
		s.PaymentHash = hash
		s.settlementType = SettlementTypeInArk
		s.deadline = deadline
		if s.createdAt.IsZero() {
			s.createdAt = s.client.currentTime()
		}
		s.clientPubKey = clientKey
		s.operatorPubKey = operatorKey
		s.paymentAddr = inv.Terms.PaymentAddr

		return s.transition(receiveEventInvoiceCreated)
	})
}

// prepareArkChannelReceive binds this invoice to an existing channel.
func (s *ReceiveSession) prepareArkChannelReceive(ctx context.Context,
	preimage lntypes.Preimage, hash lntypes.Hash, reservedSCID uint64,
	hintPaths [][]*RouteHint) (arkchannel.ID, error) {

	bridge := s.client.channelBridge
	var id arkchannel.ID
	setupCtx, cancel := context.WithTimeout(
		ctx, defaultArkChannelReceiveSetupTimeout,
	)
	err := bridge.PrepareIncomingPayment(setupCtx, preimage, s.amountSat)
	if err == nil {
		var minimumCLTVDelta uint32
		id, minimumCLTVDelta, err = bridge.RegisterIncomingPayment(
			setupCtx, hash, s.amountSat, reservedSCID,
		)
		if err == nil && id == (arkchannel.ID{}) {
			err = fmt.Errorf("no active channel registered for " +
				"receive")
		}
		if err == nil {
			err = raiseFinalRouteHintCLTV(
				hintPaths, minimumCLTVDelta,
			)
		}
	}
	cancel()
	if err == nil {
		return id, nil
	}

	return arkchannel.ID{}, s.abortPreparedArkChannelReceive(
		ctx, hash, true, err,
	)
}

// raiseFinalRouteHintCLTV makes every alternative route reserve enough public
// lifetime for the private Ark-channel HTLC. Validate all paths before changing
// any. Only the final virtual hop changes; ingress prefixes retain their
// policy.
func raiseFinalRouteHintCLTV(hintPaths [][]*RouteHint,
	minimumDelta uint32) error {

	if minimumDelta == 0 {
		return fmt.Errorf("private payment CLTV delta is required")
	}
	if minimumDelta > uint32(^uint16(0)) {
		return fmt.Errorf("private payment CLTV delta %d "+
			"exceeds BOLT 11", minimumDelta)
	}
	for i, hintPath := range hintPaths {
		if len(hintPath) == 0 {
			return fmt.Errorf("route hint path %d is empty", i)
		}
		finalHop := hintPath[len(hintPath)-1]
		if finalHop == nil {
			return fmt.Errorf("route hint path %d has no final hop",
				i)
		}
	}

	for _, hintPath := range hintPaths {
		finalHop := hintPath[len(hintPath)-1]
		if finalHop.CltvExpiryDelta < minimumDelta {
			finalHop.CltvExpiryDelta = minimumDelta
		}
	}

	return nil
}

// abortPreparedArkChannelReceive cancels external channel state when invoice
// construction cannot durably publish the prepared receive session.
func (s *ReceiveSession) abortPreparedArkChannelReceive(ctx context.Context,
	hash lntypes.Hash, enabled bool, cause error) error {

	if !enabled {
		return cause
	}
	err := s.cancelIncomingChannelPayment(
		ctx, hash, arkChannelReceiveSetupFailureReason,
		defaultArkChannelReceiveSetupTimeout,
	)
	if err != nil {
		return errors.Join(cause, err)
	}

	return cause
}

// requestReceiveRoute negotiates routing-key delegation with capable services.
// Legacy service and transport implementations retain wallet-owned invoices.
func (s *ReceiveSession) requestReceiveRoute(ctx context.Context,
	receiver *btcec.PublicKey, hash lntypes.Hash, supportsInArkCredit bool,
	proof *swaprpc.SwapOwnerProof, recoveryParams []byte) (*OutSwapQuote,
	*invoiceRoutingKey, error) {

	conn, ok := s.client.server.(*GRPCSwapServerConn)
	if !ok || s.client.chainParams == nil {
		quote, err := s.client.server.RequestChannelID(
			ctx, receiver, hash, s.amountSat,
			defaultReceiveExpirySeconds, supportsInArkCredit, proof,
			recoveryParams,
		)

		return quote, nil, err
	}

	info, err := conn.GetSwapRecoveryInfo(ctx)
	var key *invoiceRoutingKey
	switch {
	case status.Code(err) == codes.Unimplemented:
		if conn.isREST {
			proof, recoveryParams = nil, nil
		}

	case err != nil:
		// A REST gateway must confirm recovery metadata support before
		// a request can be signed with those fields.
		if conn.isREST && (proof != nil || len(recoveryParams) != 0) {
			return nil, nil, err
		}
		s.client.log.DebugS(ctx, "Invoice routing key discovery failed",
			btclog.Fmt("err", "%v", err),
		)

	case info.GetSupportsInvoiceRoutingKey():
		key, err = s.client.deriveInvoiceRoutingKey(ctx, hash)
		if err != nil {
			return nil, nil, err
		}
	}

	// Only include the field when both peers support it. An older
	// REST endpoint can drop unknown fields before verifying the
	// signed request, which would change the request digest.
	var minFinalDelta uint32
	if err == nil && info.GetSupportsMinFinalCltvDelta() {
		minFinalDelta = InvoiceMinFinalCLTVDelta(s.client.invoiceGen)
	}

	quote, err := conn.requestChannelID(
		ctx, receiver, hash, s.amountSat, defaultReceiveExpirySeconds,
		supportsInArkCredit, proof, recoveryParams, key, minFinalDelta,
		false,
	)

	return quote, key, err
}

// waitForHTLCEvent waits until the swap server delivers the HTLC event,
// validates it, then persists the accepted event before acking the mailbox.
func (s *ReceiveSession) waitForHTLCEvent(ctx context.Context) error {
	if s.usesArkChannel() {
		return s.waitForArkChannel(ctx)
	}
	if s.client.outEvents == nil {
		return fmt.Errorf("out-swap event receiver is not configured")
	}

	var authKey ReceiveAuthKey
	if !s.isAsset() {
		var err error
		authKey, err = s.receiveOnionKey(ctx)
		if err != nil {
			return fmt.Errorf("get receive auth key: %w", err)
		}
	}

	waitCtx, cancel := s.invoiceDeadlineContext(ctx)
	defer cancel()

	notification, err := s.waitIncomingVHTLCNotification(waitCtx)
	if err != nil {
		if invoiceDeadlineExceeded(ctx, waitCtx, err) {
			return fmt.Errorf("receive invoice deadline "+
				"elapsed: %w", errSwapExpired)
		}

		return err
	}
	// The deadline bounds delivery; validate and durably accept using ctx.
	if notification == nil {
		return fmt.Errorf("incoming vHTLC notification must be " +
			"provided")
	}
	if err := validateIncomingVHTLCAck(notification); err != nil {
		return err
	}
	if _, err := s.acceptIncomingVHTLCNotification(
		ctx, notification, authKey,
	); err != nil {
		return err
	}

	return s.ackAcceptedHTLCEvent(ctx, notification.Ack)
}

// waitForArkChannel accepts only the HTLC delivered on the registered channel.
// The settlement decision is durable before the hold invoice releases funds.
func (s *ReceiveSession) waitForArkChannel(ctx context.Context) error {
	if s.client.channelBridge == nil {
		return newRetryableActionError(
			fmt.Errorf("Ark channel payment bridge is unavailable"),
		)
	}
	if s.channelID == (arkchannel.ID{}) {
		return newInterventionError(
			"channel receive has no registered channel", nil,
		)
	}
	if s.settlementType != SettlementTypeArkChannel {
		waitCtx, cancel := s.invoiceDeadlineContext(ctx)
		defer cancel()
		id, err := s.client.channelBridge.WaitIncomingPayment(
			waitCtx, s.PaymentHash,
		)
		if err != nil {
			expired := invoiceDeadlineExceeded(ctx, waitCtx, err)
			if expired || errors.Is(
				err, arkchannel.ErrHoldInvoiceExpired,
			) {
				return errSwapExpired
			}

			return newRetryableActionError(err)
		}
		if id != s.channelID {
			return newInterventionError(
				"invoice arrived on a different channel", nil,
			)
		}
	}
	resolutionCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		defaultArkChannelReceiveResolutionTimeout,
	)
	defer cancel()
	if s.settlementType != SettlementTypeArkChannel {
		err := s.mutateAndPersist(resolutionCtx, func() error {
			s.settlementType = SettlementTypeArkChannel

			return nil
		})
		if err != nil {
			return newRetryableActionError(err)
		}
	}
	if err := s.client.channelBridge.SettleIncomingPayment(
		resolutionCtx, s.Preimage,
	); err != nil {
		return newRetryableActionError(
			fmt.Errorf("settle incoming Ark channel payment: %w",
				err),
		)
	}

	err := s.mutateAndPersist(resolutionCtx, func() error {
		s.channelReceiveEnabled = false

		return s.transition(receiveEventCompleted)
	})
	if err != nil {
		return newRetryableActionError(err)
	}

	return nil
}

// cancelPendingArkChannelReceive cancels a pending channel-only invoice before
// expiry or failure.
func (s *ReceiveSession) cancelPendingArkChannelReceive(ctx context.Context,
	reason string) error {

	if !s.channelReceiveEnabled {
		return nil
	}

	return s.cancelIncomingChannelPayment(
		ctx, s.PaymentHash, reason,
		defaultArkChannelReceiveResolutionTimeout,
	)
}

// cancelIncomingChannelPayment uses a detached bounded context so an RPC
// cancellation cannot strand the hold invoice or its route registration.
func (s *ReceiveSession) cancelIncomingChannelPayment(ctx context.Context,
	hash lntypes.Hash, reason string, timeout time.Duration) error {

	if s.client == nil || s.client.channelBridge == nil {
		return fmt.Errorf("Ark channel payment bridge is unavailable")
	}
	resolutionCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), timeout,
	)
	defer cancel()

	if err := s.client.channelBridge.CancelIncomingPayment(
		resolutionCtx, hash, reason,
	); err != nil {
		return fmt.Errorf("cancel incoming Ark channel payment: %w",
			err)
	}

	return nil
}

// invoiceDeadlineContext bounds only the unpaid-invoice mailbox wait. When a
// daemon resumes after the invoice deadline, it still gives mailbox delivery a
// short grace window to surface an already-delivered HTLC event before the
// receive is expired.
func (s *ReceiveSession) invoiceDeadlineContext(ctx context.Context) (
	context.Context, context.CancelFunc) {

	if s.client == nil || s.deadline.IsZero() {
		return context.WithCancel(ctx)
	}

	now := s.client.currentTime()
	if now.Before(s.deadline) {
		return context.WithDeadline(ctx, s.deadline)
	}

	return context.WithTimeout(ctx, s.client.overdueReceivePollWindow)
}

// invoiceDeadlineExceeded reports whether the receive invoice's own deadline
// context expired, rather than the caller/root context interrupting the wait.
func invoiceDeadlineExceeded(parent, waitCtx context.Context, err error) bool {
	if err == nil || waitCtx.Err() == nil || parent.Err() != nil {
		return false
	}

	return isDeadlineExceededErr(err) || errors.Is(
		waitCtx.Err(), context.DeadlineExceeded,
	)
}

// waitForFunding waits until the expected accepted vHTLC is indexed as live.
func (s *ReceiveSession) waitForFunding(ctx context.Context) error {
	if s.usesArkChannel() {
		return newInterventionError(
			"channel invoice cannot fund a vHTLC", nil,
		)
	}
	if err := s.ackAcceptedHTLCEvent(ctx, nil); err != nil {
		return err
	}

	if s.vhtlcPolicy == nil || len(s.vhtlcPkScript) == 0 {
		return fmt.Errorf("out-swap HTLC event has not been accepted " +
			"yet")
	}

	if s.isAsset() {
		return s.waitForAssetFunding(ctx)
	}

	// Once the HTLC event is accepted, the server may already have funded
	// the vHTLC. Do not add a wall-clock deadline here: the refund-locktime
	// guard below is the durable boundary, and backend/indexer outages
	// should keep retrying until the caller shuts the worker down.
	funding, err := s.client.waitForVHTLC(
		ctx, s.vhtlcPkScript, s.vhtlcPolicyTemplate, time.Time{},
		s.ensureReceiveFundingStillPossible,
	)
	if err != nil {
		if errors.Is(err, errSwapExpired) {
			return err
		}

		return fmt.Errorf("wait for vHTLC: %w", err)
	}

	if err := s.validateReceiveFunding(ctx, funding); err != nil {
		return err
	}

	err = s.mutateAndPersist(ctx, func() error {
		s.vhtlcOutpoint = funding.Outpoint
		s.vhtlcAmount = funding.AmountSat

		return s.transition(receiveEventVHTLCFunded)
	})
	if err != nil {
		return err
	}

	return s.ensureReceiveClaimRecoveryArmed(ctx)
}

// waitIncomingVHTLCNotification waits for the server notification that tells
// this receiver which vHTLC script should be funded. The caller validates and
// accepts a delivered notification outside the polling deadline.
func (s *ReceiveSession) waitIncomingVHTLCNotification(ctx context.Context) (
	*IncomingVHTLCNotification, error) {

	if receiver, ok := s.client.outEvents.(IncomingVHTLCEventReceiver); ok {
		notification, err := receiver.WaitIncomingVHTLC(
			ctx, s.PaymentHash, s.clientPubKey,
		)
		if err != nil {
			return nil, fmt.Errorf("wait for incoming vHTLC "+
				"event: %w", err)
		}

		return notification, nil
	}

	notification, err := s.client.outEvents.WaitOutSwapHtlc(
		ctx, s.PaymentHash, s.clientPubKey,
	)
	if err != nil {
		return nil, fmt.Errorf("wait for out-swap HTLC event: %w", err)
	}
	if notification == nil {
		return nil, nil
	}

	incoming := &IncomingVHTLCNotification{
		OutSwap:   notification.Event,
		AckCursor: notification.AckCursor,
		Ack:       notification.Ack,
	}

	return incoming, nil
}

// validateIncomingVHTLCAck checks mailbox ack metadata before the notification
// is durably accepted.
func validateIncomingVHTLCAck(notification *IncomingVHTLCNotification) error {
	if notification == nil {
		return fmt.Errorf("incoming vHTLC notification must be " +
			"provided")
	}
	if notification.Ack != nil && notification.AckCursor == 0 {
		return fmt.Errorf("incoming vHTLC ack cursor must be provided")
	}

	return nil
}

// acceptIncomingVHTLCNotification validates and persists either incoming vHTLC
// event shape.
func (s *ReceiveSession) acceptIncomingVHTLCNotification(ctx context.Context,
	notification *IncomingVHTLCNotification, authKey ReceiveAuthKey) (
	*IncomingVHTLCNotification, error) {

	if notification == nil {
		return nil, fmt.Errorf("incoming vHTLC notification must be " +
			"provided")
	}

	switch {
	case notification.OutSwap != nil:
		if err := s.acceptOutSwapHtlcEvent(
			ctx, notification.OutSwap, authKey,
			notification.AckCursor,
		); err != nil {
			return nil, err
		}

	case notification.InArk != nil:
		if err := s.acceptInArkHtlcEvent(
			ctx, notification.InArk, notification.AckCursor,
		); err != nil {
			return nil, err
		}

	default:
		return nil, fmt.Errorf("incoming vHTLC event missing payload")
	}

	return notification, nil
}

// acceptOutSwapHtlcEvent validates the server's funded HTLC notification and
// builds the vHTLC policy that the client will later claim.
func (s *ReceiveSession) acceptOutSwapHtlcEvent(ctx context.Context,
	event *OutSwapHtlcEvent, authKey ReceiveAuthKey,
	ackCursor uint64) error {

	if event == nil {
		return fmt.Errorf("out-swap HTLC event must be provided")
	}
	if s.isAsset() {
		return s.failTerminal(
			ctx, "asset receive session rejected Lightning "+
				"out-swap HTLC event", nil, nil,
		)
	}
	if authKey == nil {
		return fmt.Errorf("receive auth key must be provided")
	}
	if event.PaymentHash != s.PaymentHash {
		return s.failTerminal(
			ctx, "out-swap HTLC event payment hash mismatch", nil,
			nil,
		)
	}
	requestedAmountSat := event.RequestedAmountSat
	if requestedAmountSat == 0 {
		requestedAmountSat = uint64(s.amountSat)
	}
	if requestedAmountSat != uint64(s.amountSat) {
		return s.failTerminal(
			ctx, fmt.Sprintf("out-swap HTLC requested amount %d "+
				"does not match invoice amount %d",
				requestedAmountSat, s.amountSat),
			nil,
			nil,
		)
	}
	if event.AttachedCreditSat != s.attachedCreditSat {
		return s.failTerminal(
			ctx, fmt.Sprintf("out-swap HTLC attached credit %d "+
				"does not match expected credit %d",
				event.AttachedCreditSat, s.attachedCreditSat),
			nil,
			nil,
		)
	}
	expectedVHTLCSat := s.expectedVHTLCSat
	if expectedVHTLCSat == 0 {
		expectedVHTLCSat = uint64(s.amountSat)
	}
	if event.AmountSat != int64(expectedVHTLCSat) {
		return s.failTerminal(
			ctx, fmt.Sprintf("out-swap HTLC amount %d does not "+
				"match expected vHTLC amount %d",
				event.AmountSat, expectedVHTLCSat),
			nil,
			nil,
		)
	}
	if err := s.validateOnionPayload(event, authKey); err != nil {
		return s.failTerminal(
			ctx, "out-swap HTLC onion validation failed", err, nil,
		)
	}
	if err := s.validateReceiveClaimWindow(
		ctx, event.VHTLCConfig,
	); err != nil {
		return s.failReceiveTimingAdmission(
			ctx, "out-swap HTLC timing window is invalid", err,
		)
	}

	serverKey, err := btcec.ParsePubKey(
		event.VHTLCConfig.SwapServerPubkey,
	)
	if err != nil {
		return fmt.Errorf("parse server pubkey: %w", err)
	}

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:       serverKey,
		Receiver:     s.clientPubKey,
		Server:       s.operatorPubKey,
		PreimageHash: s.PaymentHash,
		RefundLocktime: event.VHTLCConfig.
			RefundLocktime,
		UnilateralClaimDelay: event.VHTLCConfig.
			UnilateralClaimDelay,
		UnilateralRefundDelay: event.VHTLCConfig.
			UnilateralRefundDelay,
		UnilateralRefundWithoutReceiverDelay: event.VHTLCConfig.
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

	return s.mutateAndPersist(ctx, func() error {
		s.swapServerPubKey = serverKey
		if s.settlementType == "" {
			s.settlementType = SettlementTypeLightning
		}
		s.vhtlcConfig = event.VHTLCConfig
		s.vhtlcPolicy = policy
		s.vhtlcPolicyTemplate = policyTemplate
		s.vhtlcPkScript = pkScript
		s.pendingHTLCAckCursor = ackCursor

		return s.transition(receiveEventHTLCEventAccepted)
	})
}

// ackAcceptedHTLCEvent retries any mailbox ack that is still pending after the
// HTLC event was durably accepted.
func (s *ReceiveSession) ackAcceptedHTLCEvent(ctx context.Context,
	ack func(context.Context) error) error {

	if s.pendingHTLCAckCursor == 0 {
		return nil
	}

	if ack == nil {
		if s.client.outEvents == nil {
			return fmt.Errorf("out-swap event receiver is not " +
				"configured")
		}

		ack = func(ctx context.Context) error {
			return s.client.outEvents.AckOutSwapHtlc(
				ctx, s.PaymentHash, s.clientPubKey,
				s.pendingHTLCAckCursor,
			)
		}
	}

	if err := ack(ctx); err != nil {
		return newRetryableActionError(
			fmt.Errorf("ack out-swap HTLC event: %w", err),
		)
	}

	if err := s.acknowledgeOutSwapHTLC(ctx); err != nil {
		return err
	}

	if err := s.clearPendingHTLCAck(ctx); err != nil {
		return newRetryableActionError(err)
	}

	return nil
}

// acknowledgeOutSwapHTLC records the receiver's durable event acceptance with
// the swap server before clearing the local pending ACK marker.
func (s *ReceiveSession) acknowledgeOutSwapHTLC(ctx context.Context) error {
	// The legacy direct p2p rail has no server-side funding gate: the
	// sender already funded the vHTLC before the event was published, so
	// there is nothing to acknowledge. The credit-shaped in-ark leg is
	// different: the swap server funds the padded vHTLC only after this
	// ACK proves the receiver durably accepted the event, exactly like
	// the Lightning out-swap rail.
	if s.settlementType == SettlementTypeInArk &&
		s.attachedCreditSat == 0 {
		return nil
	}
	if s.client == nil || s.client.server == nil {
		return fmt.Errorf("swap server connection is not configured")
	}
	if s.clientPubKey == nil {
		return fmt.Errorf("client vHTLC pubkey is not configured")
	}
	if s.client.daemon == nil {
		return fmt.Errorf("client daemon connection is not configured")
	}
	if len(s.vhtlcPkScript) == 0 {
		return fmt.Errorf("vHTLC pkScript is not configured")
	}

	amountSat := s.expectedVHTLCSat
	if amountSat == 0 {
		if s.amountSat <= 0 {
			return fmt.Errorf("vHTLC amount is not configured")
		}

		amountSat = uint64(s.amountSat)
	}
	ackSignature, err := s.client.daemon.SignOutSwapHTLCAck(
		ctx, s.PaymentHash, amountSat, s.vhtlcPkScript,
	)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("sign out-swap HTLC acknowledgement: %w",
				err),
		)
	}

	if err := s.client.server.AcknowledgeOutSwapHTLC(
		ctx, s.PaymentHash, s.clientPubKey, ackSignature,
	); err != nil {

		err = fmt.Errorf("acknowledge out-swap HTLC: %w", err)
		if isTerminalOutSwapHTLCAckError(err) {
			return newFailureError(
				"swap server rejected out-swap HTLC ack", err,
			)
		}

		return newRetryableActionError(err)
	}

	return nil
}

// isTerminalOutSwapHTLCAckError reports authoritative server ACK rejections
// that cannot be fixed by retrying the durable pending cursor. The server uses
// FailedPrecondition for the transient "not published yet" state, so that code
// deliberately remains retryable.
func isTerminalOutSwapHTLCAckError(err error) bool {
	switch status.Code(err) {
	case codes.InvalidArgument, codes.NotFound, codes.PermissionDenied:
		return true

	default:
		return false
	}
}

// clearPendingHTLCAck records that the accepted HTLC event's mailbox cursor
// was durably acknowledged.
func (s *ReceiveSession) clearPendingHTLCAck(ctx context.Context) error {
	return s.mutateAndPersist(ctx, func() error {
		s.pendingHTLCAckCursor = 0

		return nil
	})
}

// validateCreditShapedInArkEvent checks a swap-server-funded in-ark event
// against the session's credit-attach route quote. Every field of the
// (requested amount, attached credit, padded amount) triplet must match: the
// event commits this session to a claim of the padded vHTLC, and the server
// finalizes the receiver's attach reservation against that claim.
func (s *ReceiveSession) validateCreditShapedInArkEvent(
	event *InArkHtlcEvent) error {

	if s.attachedCreditSat == 0 {
		return fmt.Errorf("credit-shaped in-ark HTLC event with "+
			"attached credit %d sat for a session without a "+
			"credit-attach plan", event.AttachedCreditSat)
	}
	if event.RequestedAmountSat != uint64(s.amountSat) {
		return fmt.Errorf("in-ark HTLC requested amount %d does not "+
			"match invoice amount %d", event.RequestedAmountSat,
			s.amountSat)
	}
	if event.AttachedCreditSat != s.attachedCreditSat {
		return fmt.Errorf("in-ark HTLC attached credit %d does not "+
			"match expected credit %d", event.AttachedCreditSat,
			s.attachedCreditSat)
	}
	if event.AmountSat != int64(s.expectedVHTLCSat) {
		return fmt.Errorf("in-ark HTLC amount %d does not match "+
			"expected vHTLC amount %d", event.AmountSat,
			s.expectedVHTLCSat)
	}

	return nil
}

// acceptInArkHtlcEvent validates a direct same-Ark vHTLC notification and
// builds the policy that the receiver will later claim.
func (s *ReceiveSession) acceptInArkHtlcEvent(ctx context.Context,
	event *InArkHtlcEvent, ackCursor uint64) error {

	if event == nil {
		return fmt.Errorf("in-ark HTLC event must be provided")
	}
	if event.PaymentHash != s.PaymentHash {
		return s.failTerminal(
			ctx, "in-ark HTLC event payment hash mismatch", nil,
			nil,
		)
	}

	eventIsAsset := event.AssetRef != "" || event.AssetAmount > 0 ||
		len(event.TaprootAssetRoot) > 0
	if s.isAsset() && !eventIsAsset {
		return s.failTerminal(
			ctx, "asset receive session rejected plain Bitcoin "+
				"in-ark HTLC event", nil, nil,
		)
	}
	if !s.isAsset() && eventIsAsset {
		return s.failTerminal(
			ctx, "plain Bitcoin receive session rejected asset "+
				"in-ark HTLC event", nil, nil,
		)
	}
	if s.isAsset() {
		return s.acceptAssetInArkHtlcEvent(ctx, event, ackCursor)
	}

	creditShaped := event.RequestedAmountSat > 0 ||
		event.AttachedCreditSat > 0
	if creditShaped {
		// A credit-shaped event is the swap-server-funded in-ark leg
		// of a credit-attach receive: amount_sat carries the padded
		// vHTLC and the event must match the session's route quote
		// triplet exactly.
		if err := s.validateCreditShapedInArkEvent(event); err != nil {
			return s.failTerminal(ctx, err.Error(), nil, nil)
		}
	} else {
		// A legacy direct p2p event cannot settle a session whose
		// route quote attached credit (or padded the vHTLC above the
		// invoice amount): the sender funds the receiver's script
		// directly, so no output exists that could carry the server's
		// custodial credit top-up. Accepting such an event would
		// commit this session to the in-ark rail and leave it polling
		// a vHTLC that can never be funded, so fail fast instead.
		if s.attachedCreditSat > 0 {
			return s.failTerminal(
				ctx, fmt.Sprintf("in-ark HTLC event "+
					"conflicts with credit-attach "+
					"receive plan: attached credit %d "+
					"sat requires a credit-shaped event",
					s.attachedCreditSat),
				nil,
				nil,
			)
		}
		// Fresh quote admission and durable reload both bind the
		// expected vHTLC amount to requested principal plus attached
		// credit. With attached credit excluded above, an admitted
		// session therefore expects the invoice amount. Keep the guard
		// local so callers cannot route contradictory session state
		// through the legacy direct-p2p path.
		if s.expectedVHTLCSat != 0 &&
			s.expectedVHTLCSat != uint64(s.amountSat) {
			return s.failTerminal(
				ctx, fmt.Sprintf("in-ark HTLC event "+
					"conflicts with padded vHTLC receive "+
					"plan: expected vHTLC %d sat does "+
					"not match invoice amount %d sat",
					s.expectedVHTLCSat, s.amountSat),
				nil,
				nil,
			)
		}
		if event.AmountSat != int64(s.amountSat) {
			return s.failTerminal(
				ctx, fmt.Sprintf("in-ark HTLC amount %d does "+
					"not match invoice amount %d",
					event.AmountSat, s.amountSat),
				nil,
				nil,
			)
		}
	}
	if event.SenderPubkey == nil {
		return fmt.Errorf("in-ark HTLC sender pubkey is required")
	}
	cfg := event.VHTLCConfig
	cfgSenderKey, err := btcec.ParsePubKey(cfg.SwapServerPubkey)
	if err != nil {
		return fmt.Errorf("parse in-ark vHTLC sender pubkey: %w", err)
	}
	if !cfgSenderKey.IsEqual(event.SenderPubkey) {
		return s.failTerminal(
			ctx, "in-ark HTLC sender pubkey mismatch", nil, nil,
		)
	}
	// A legacy direct p2p event describes a vHTLC the sender already
	// funded, so a short unilateral-exit window cannot undo the exposure
	// and must not prevent the still-available cooperative claim. Retain a
	// warning for operators while keeping the credit-shaped path safe to
	// reject before its acknowledgement triggers server-side funding.
	timingErr := s.validateReceiveClaimWindow(ctx, cfg)
	if timingErr != nil {
		if creditShaped {
			return s.failReceiveTimingAdmission(
				ctx, "in-ark HTLC timing window is invalid",
				timingErr,
			)
		}

		var retryable *retryableActionError
		if errors.As(timingErr, &retryable) {
			s.client.log.DebugS(
				ctx,
				"Unable to evaluate receive vHTLC recovery "+
					"window",
				slog.String("err", timingErr.Error()),
				btclog.Hex("hash", s.PaymentHash[:]),
			)
		} else {
			s.client.log.WarnS(
				ctx,
				"Receive vHTLC has limited recovery window",
				timingErr,
				btclog.Hex("hash", s.PaymentHash[:]),
			)
		}
	}
	refundNoReceiverDelay := cfg.UnilateralRefundWithoutReceiverDelay

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:                               event.SenderPubkey,
		Receiver:                             s.clientPubKey,
		Server:                               s.operatorPubKey,
		PreimageHash:                         s.PaymentHash,
		RefundLocktime:                       cfg.RefundLocktime,
		UnilateralClaimDelay:                 cfg.UnilateralClaimDelay,
		UnilateralRefundDelay:                cfg.UnilateralRefundDelay,
		UnilateralRefundWithoutReceiverDelay: refundNoReceiverDelay,
	})
	if err != nil {
		return fmt.Errorf("build in-ark vHTLC policy: %w", err)
	}

	pkScript, err := policy.PkScript()
	if err != nil {
		return fmt.Errorf("get in-ark vHTLC pkScript: %w", err)
	}

	policyTemplate, err := encodeVHTLCPolicyTemplate(policy)
	if err != nil {
		return fmt.Errorf("encode in-ark vHTLC policy: %w", err)
	}

	return s.mutateAndPersist(ctx, func() error {
		s.swapServerPubKey = event.SenderPubkey
		s.settlementType = SettlementTypeInArk
		s.vhtlcConfig = event.VHTLCConfig
		s.vhtlcPolicy = policy
		s.vhtlcPolicyTemplate = policyTemplate
		s.vhtlcPkScript = pkScript
		s.pendingHTLCAckCursor = ackCursor

		return s.transition(receiveEventHTLCEventAccepted)
	})
}

// acceptAssetInArkHtlcEvent validates a same-Ark Taproot Asset vHTLC
// notification, composes the vHTLC policy with the sender's Taproot Asset root,
// and persists the accepted composed output script.
func (s *ReceiveSession) acceptAssetInArkHtlcEvent(ctx context.Context,
	event *InArkHtlcEvent, ackCursor uint64) error {

	if event.AttachedCreditSat != 0 || event.RequestedAmountSat != 0 {
		return s.failTerminal(
			ctx, "in-ark asset HTLC event cannot attach credits",
			nil, nil,
		)
	}

	parsedRef, err := tapsdk.ParseAssetRef(event.AssetRef)
	if err != nil {
		return s.failTerminal(
			ctx, fmt.Sprintf("in-ark asset HTLC invalid "+
				"asset ref: %v", err),
			err,
			nil,
		)
	}
	if parsedRef.String() != s.assetRef {
		return s.failTerminal(
			ctx,
			fmt.Sprintf(
				"in-ark asset HTLC asset ref %q does not "+
					"match expected %q", parsedRef.String(),
				s.assetRef,
			),
			nil,
			nil,
		)
	}
	if event.AssetAmount != s.assetAmount {
		return s.failTerminal(
			ctx, fmt.Sprintf("in-ark asset HTLC amount %d does "+
				"not match expected %d", event.AssetAmount,
				s.assetAmount),
			nil,
			nil,
		)
	}
	if !isNonZeroAssetRoot(event.TaprootAssetRoot) {
		return s.failTerminal(
			ctx, "in-ark asset HTLC taproot asset root must be "+
				"32 non-zero bytes", nil, nil,
		)
	}
	if event.SenderPubkey == nil {
		return fmt.Errorf("in-ark HTLC sender pubkey is required")
	}

	cfg := event.VHTLCConfig
	cfgSenderKey, err := btcec.ParsePubKey(cfg.SwapServerPubkey)
	if err != nil {
		return fmt.Errorf("parse in-ark vHTLC sender pubkey: %w", err)
	}
	if !cfgSenderKey.IsEqual(event.SenderPubkey) {
		return s.failTerminal(
			ctx, "in-ark HTLC sender pubkey mismatch", nil, nil,
		)
	}

	// Reject unsafe recovery windows before revealing the preimage.
	if timingErr := s.validateReceiveClaimWindow(
		ctx, cfg,
	); timingErr != nil {

		var retryable *retryableActionError
		if errors.As(timingErr, &retryable) {
			return timingErr
		}

		return s.failTerminal(
			ctx, fmt.Sprintf("in-ark asset vHTLC recovery window "+
				"is unsafe: %v", timingErr),
			timingErr,
			nil,
		)
	}

	refundNoReceiverDelay := cfg.UnilateralRefundWithoutReceiverDelay
	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:                               event.SenderPubkey,
		Receiver:                             s.clientPubKey,
		Server:                               s.operatorPubKey,
		PreimageHash:                         s.PaymentHash,
		RefundLocktime:                       cfg.RefundLocktime,
		UnilateralClaimDelay:                 cfg.UnilateralClaimDelay,
		UnilateralRefundDelay:                cfg.UnilateralRefundDelay,
		UnilateralRefundWithoutReceiverDelay: refundNoReceiverDelay,
	})
	if err != nil {
		return fmt.Errorf("build in-ark asset vHTLC policy: %w", err)
	}

	var assetRoot chainhash.Hash
	copy(assetRoot[:], event.TaprootAssetRoot)

	composedPolicy, err := policy.ComposeWithSiblingRoot(assetRoot)
	if err != nil {
		return fmt.Errorf("compose in-ark asset vHTLC policy: %w", err)
	}

	composedPkScript, err := composedPolicy.PkScript()
	if err != nil {
		return fmt.Errorf("get composed in-ark asset vHTLC "+
			"pkScript: %w", err)
	}

	policyTemplate, err := encodeVHTLCPolicyTemplate(policy)
	if err != nil {
		return fmt.Errorf("encode in-ark asset vHTLC policy: %w", err)
	}

	return s.mutateAndPersist(ctx, func() error {
		s.swapServerPubKey = event.SenderPubkey
		s.settlementType = SettlementTypeInArk
		s.vhtlcConfig = event.VHTLCConfig
		s.vhtlcPolicy = policy
		s.vhtlcPolicyTemplate = policyTemplate
		s.vhtlcPkScript = composedPkScript
		s.taprootAssetRoot = append([]byte(nil), assetRoot[:]...)
		s.pendingHTLCAckCursor = ackCursor

		return s.transition(receiveEventHTLCEventAccepted)
	})
}

// isAssetVerificationTerminalErr reports non-retryable asset verification
// errors returned by WaitIndexedAssetVTXO before funding is accepted.
// Wallet-not-ready errors and transient/precondition states stay retryable.
func isAssetVerificationTerminalErr(err error) bool {
	if isWalletNotReadyErr(err) {
		return false
	}

	switch status.Code(err) {
	case codes.DataLoss, codes.InvalidArgument:
		return true

	default:
		return false
	}
}

// waitForAssetFunding waits until the composed asset vHTLC is indexed as live
// and cryptographically verified by the daemon against (assetRef, assetAmount,
// taprootAssetRoot). It never accepts funding or releases the preimage without
// a verified sealed Ark asset package.
func (s *ReceiveSession) waitForAssetFunding(ctx context.Context) error {
	assetDaemon, ok := s.client.daemon.(AssetDaemonConn)
	if !ok {
		return fmt.Errorf("daemon connection does not support " +
			"Taproot Asset swaps")
	}
	if !isNonZeroAssetRoot(s.taprootAssetRoot) {
		return fmt.Errorf("receive taproot asset root must be 32 " +
			"non-zero bytes")
	}

	pkScriptHex := hex.EncodeToString(s.vhtlcPkScript)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		queryStart := time.Now()
		verified, waited, err := assetDaemon.WaitIndexedAssetVTXO(
			ctx, s.vhtlcPkScript, s.vhtlcPolicyTemplate,
			s.taprootAssetRoot, s.assetRef, s.assetAmount,
			waverpc.VTXOStatus_VTXO_STATUS_LIVE,
			s.client.waitPollInterval,
		)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if isAssetVerificationTerminalErr(err) {
				return s.failTerminal(
					ctx, fmt.Sprintf("indexed asset "+
						"vHTLC verification "+
						"failed: %v", err),
					err,
					nil,
				)
			}

			s.client.log.DebugS(
				ctx,
				"Unable to query indexed asset vHTLC",
				slog.String("err", err.Error()),
				slog.String("pk_script", pkScriptHex),
			)
		}
		if verified != nil && verified.VTXO != nil {
			if len(verified.SealedPackage) == 0 {
				return s.failTerminal(
					ctx, "verified indexed asset vHTLC "+
						"missing sealed package", nil,
					nil,
				)
			}
			if err := s.validateReceiveFunding(
				ctx, verified.VTXO,
			); err != nil {
				return err
			}

			err = s.mutateAndPersist(ctx, func() error {
				s.vhtlcOutpoint = verified.VTXO.Outpoint
				s.vhtlcAmount = verified.VTXO.AmountSat
				s.vhtlcBatchExpiry = verified.VTXO.BatchExpiry
				s.assetSealedPackage = append(
					[]byte(nil), verified.SealedPackage...,
				)

				return s.transition(receiveEventVHTLCFunded)
			})
			if err != nil {
				return err
			}

			return s.ensureReceiveClaimRecoveryArmed(ctx)
		}

		if err := s.ensureReceiveFundingStillPossible(ctx); err != nil {
			return err
		}

		if waited && err == nil {
			continue
		}

		wait := s.client.waitPollInterval
		if err != nil {
			wait = max(0, wait-time.Since(queryStart))
			if wait == 0 {
				continue
			}
		}
		if err := waitForFixedPoll(ctx, wait); err != nil {
			return err
		}
	}
}

// validateOnionPayload decodes the final-hop onion of every payment part with
// the invoice auth key and checks that each matches the prepared invoice
// fields. Events without parts carry one legacy single-part onion that must
// forward the full invoice amount on its own.
func (s *ReceiveSession) validateOnionPayload(event *OutSwapHtlcEvent,
	authKey ReceiveAuthKey) error {

	if authKey == nil {
		return fmt.Errorf("receive auth key must be provided")
	}

	expectedMsat := lnwire.NewMSatFromSatoshis(s.amountSat)

	// Legacy single-part events carry the lone onion in the event body and
	// the shard must forward the full invoice amount.
	parts := event.Parts
	if len(parts) == 0 {
		parts = []OutSwapHtlcPart{{
			AmountMsat: expectedMsat,
			OnionBlob:  event.OnionBlob,
		}}
	}

	// Every shard must commit to the invoice payment address and total,
	// while individual forwarded amounts only need to sum to the total.
	var sumMsat lnwire.MilliSatoshi
	for idx, part := range parts {
		payload, err := s.client.decodeOutSwapOnion(
			authKey, s.PaymentHash, part.OnionBlob,
		)
		if err != nil {
			return fmt.Errorf("part %d: %w", idx, err)
		}

		if payload.amountToForward == 0 {
			return fmt.Errorf("part %d: onion forwards zero amount",
				idx)
		}
		if payload.amountToForward > expectedMsat {
			return fmt.Errorf("part %d: onion amount %d msat "+
				"exceeds invoice amount %d msat", idx,
				payload.amountToForward, expectedMsat)
		}
		if payload.amountToForward != part.AmountMsat {
			return fmt.Errorf("part %d: onion amount %d msat does "+
				"not match part amount %d msat", idx,
				payload.amountToForward, part.AmountMsat)
		}
		if !payload.hasMPP {
			return fmt.Errorf("part %d: onion missing MPP "+
				"payment address", idx)
		}
		if payload.paymentAddr != s.paymentAddr {
			return fmt.Errorf("part %d: onion payment address "+
				"mismatch", idx)
		}
		if payload.totalAmount != expectedMsat {
			return fmt.Errorf("part %d: onion total amount %d "+
				"msat does not match invoice amount %d msat",
				idx, payload.totalAmount, expectedMsat)
		}

		sumMsat += payload.amountToForward
	}

	if sumMsat != expectedMsat {
		return fmt.Errorf("onion amounts sum to %d msat, invoice "+
			"amount is %d msat", sumMsat, expectedMsat)
	}

	return nil
}

// decodeOutSwapOnion decodes the final-hop onion with the invoice auth key.
func decodeOutSwapOnion(receiveAuthKey ReceiveAuthKey, paymentHash lntypes.Hash,
	onionBlob []byte) (*decodedOutSwapOnion, error) {

	router := sphinx.NewRouter(
		receiveAuthKey, sphinx.NewMemoryReplayLog(),
	)
	processor := hop.NewOnionProcessor(router)
	if err := processor.Start(); err != nil {
		return nil, fmt.Errorf("start onion processor: %w", err)
	}
	defer func() {
		_ = processor.Stop()
	}()

	iterator, err := processor.ReconstructHopIterator(
		bytes.NewReader(onionBlob), paymentHash[:],
		hop.ReconstructBlindingInfo{},
	)
	if err != nil {
		return nil, fmt.Errorf("decode onion: %w", err)
	}

	payload, _, err := iterator.HopPayload()
	if err != nil {
		return nil, fmt.Errorf("decode hop payload: %w", err)
	}

	result := &decodedOutSwapOnion{
		amountToForward: payload.ForwardingInfo().AmountToForward,
	}
	if payload.MPP != nil {
		result.hasMPP = true
		result.paymentAddr = payload.MPP.PaymentAddr()
		result.totalAmount = payload.MPP.TotalMsat()
	}

	return result, nil
}

// ensureReceiveFundingStillPossible stops an invoice-created receive session
// once the vHTLC refund path has matured and no live claimable vHTLC was found.
func (s *ReceiveSession) ensureReceiveFundingStillPossible(
	ctx context.Context) error {

	height, err := s.client.daemon.BlockHeight(ctx)
	if err != nil {
		s.client.log.DebugS(
			ctx,
			"Unable to query receive refund locktime height",
			slog.String("err", err.Error()),
			btclog.Hex("hash", s.PaymentHash[:]),
		)

		return nil
	}

	if height+s.client.refundLocktimeBuffer < s.vhtlcConfig.RefundLocktime {
		return nil
	}

	return fmt.Errorf("refund locktime %d is imminent or reached before "+
		"receive funding was observed at height %d: %w",
		s.vhtlcConfig.RefundLocktime, height, errSwapExpired)
}

// validateReceiveFunding checks manually or automatically observed funding
// details before the claim path can reveal the invoice preimage.
func (s *ReceiveSession) validateReceiveFunding(ctx context.Context,
	funding *VTXOInfo) error {

	if funding == nil {
		return fmt.Errorf("funded vHTLC metadata is required")
	}

	if s.isAsset() {
		if funding.AmountSat <= 0 {
			return s.failTerminal(ctx, fmt.Sprintf(
				"funded asset vHTLC carrier "+
					"amount %d must be positive",
				funding.AmountSat), nil, func() {
				s.vhtlcOutpoint = funding.Outpoint
				s.vhtlcAmount = funding.AmountSat
			})
		}
	} else {
		expectedAmountSat := s.expectedVHTLCSat
		if expectedAmountSat == 0 {
			expectedAmountSat = uint64(s.amountSat)
		}

		if funding.AmountSat != int64(expectedAmountSat) {
			return s.failTerminal(ctx, fmt.Sprintf("funded "+
				"vHTLC amount %d does not match "+
				"expected vHTLC amount %d",
				funding.AmountSat, expectedAmountSat), nil,
				func() {
					s.vhtlcOutpoint = funding.Outpoint
					s.vhtlcAmount = funding.AmountSat
				})
		}
	}

	height, err := s.client.daemon.BlockHeight(ctx)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("get block height: %w", err),
		)
	}
	if height+s.client.refundLocktimeBuffer >=
		s.vhtlcConfig.RefundLocktime {
		return s.failTerminal(ctx, fmt.Sprintf("funded "+
			"vHTLC observed too close to refund "+
			"locktime %d at height %d",
			s.vhtlcConfig.RefundLocktime, height), nil, func() {
			s.vhtlcOutpoint = funding.Outpoint
			s.vhtlcAmount = funding.AmountSat
		})
	}
	if s.isAsset() {
		if err := s.validateAssetBatchExpiry(
			height, funding.BatchExpiry,
		); err != nil {
			return s.failTerminal(
				ctx, err.Error(), nil, func() {
					s.vhtlcOutpoint = funding.Outpoint
					s.vhtlcAmount = funding.AmountSat
				},
			)
		}
	}

	return nil
}

// validateAssetBatchExpiry verifies that an asset vHTLC's confirmed batch
// expiry leaves enough blocks for the full unilateral claim recovery budget.
func (s *ReceiveSession) validateAssetBatchExpiry(height uint32,
	batchExpiry int32) error {

	if batchExpiry <= 0 {
		return fmt.Errorf("funded asset vHTLC batch expiry %d must be "+
			"positive", batchExpiry)
	}

	policy := s.client.recoveryPolicy.WithDefaults()
	minBatchExpiry := uint64(height) +
		uint64(policy.ExitAncestryDelayBlocks) +
		uint64(s.vhtlcConfig.UnilateralClaimDelay) +
		uint64(policy.MinRecoveryMarginBlocks)
	if uint64(batchExpiry) <= minBatchExpiry {
		return fmt.Errorf("funded asset vHTLC batch expiry %d is too "+
			"close at height %d (need > %d)", batchExpiry, height,
			minBatchExpiry)
	}

	return nil
}

// validateReceiveClaimWindow applies the shared semantic timing check when a
// server event first asks the receiver to accept a vHTLC policy.
func (s *ReceiveSession) validateReceiveClaimWindow(ctx context.Context,
	cfg VHTLCConfig) error {

	if s == nil || s.client == nil || s.client.daemon == nil {
		return newRetryableActionError(
			fmt.Errorf("daemon connection is required for vHTLC " +
				"timing validation"),
		)
	}

	height, err := s.client.daemon.BlockHeight(ctx)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("get block height: %w", err),
		)
	}

	policy := s.client.recoveryPolicy.WithDefaults()

	return vhtlcTiming(cfg).ValidateClaimWindow(arkscript.VHTLCClaimWindow{
		CurrentHeight:     height,
		ExitAncestryDelay: policy.ExitAncestryDelayBlocks,
		RecoveryMargin:    policy.MinRecoveryMarginBlocks,
	})
}

// vhtlcTiming projects the wire configuration into the shared timing model.
func vhtlcTiming(cfg VHTLCConfig) arkscript.VHTLCTiming {
	return arkscript.VHTLCTiming{
		RefundLocktime:        cfg.RefundLocktime,
		UnilateralClaimDelay:  cfg.UnilateralClaimDelay,
		UnilateralRefundDelay: cfg.UnilateralRefundDelay,
		UnilateralRefundWithoutReceiverDelay: cfg.
			UnilateralRefundWithoutReceiverDelay,
	}
}

// failReceiveTimingAdmission keeps backend availability failures retryable and
// durably rejects only a timing tuple that was evaluated against chain state.
func (s *ReceiveSession) failReceiveTimingAdmission(ctx context.Context,
	reason string, err error) error {

	var retryable *retryableActionError
	if errors.As(err, &retryable) {
		return err
	}

	return s.failTerminal(ctx, reason, err, nil)
}

// claimFundedVHTLC reconciles an already-spent vHTLC before sending the claim
// transaction, then submits the preimage claim if no spend is indexed yet.
func (s *ReceiveSession) claimFundedVHTLC(ctx context.Context) error {
	if s.claimSessionID != "" {

		// A persisted claim session ID means the daemon admitted the
		// custom-input claim spend before this attempt, which says
		// nothing about whether it finished. Resolve it from the
		// OOR's durable status instead of submitting another claim.
		return s.resolveClaimSession(ctx)
	}
	if s.state == ReceiveStateClaimInitiated &&
		!s.claimIntentRecordedInProcess {

		// A restored ClaimInitiated row without in-process intent
		// may have submitted before restart but failed to persist the
		// returned session ID, so reconcile fully before deciding to
		// retry.
		claimed, err := s.receiveClaimAlreadyIndexed(ctx)
		if err != nil {

			// The daemon and the indexer are the only sources for
			// this reconciliation, so a failed lookup is not a
			// claim outcome. Keep the row retryable, exactly like
			// the post-PONR path below.
			return newRetryableLookupError(err)
		}
		if claimed {
			return s.completeIndexedClaim(ctx)
		}
	}

	if s.claimIntentRecordedInProcess {
		// A fresh in-process claim only gets a bounded spend check. A
		// slow indexer must not consume the caller's context before the
		// claim submission below.
		claimed, err := s.receiveClaimAlreadyIndexedBounded(ctx)
		if err != nil {
			return newRetryableLookupError(err)
		}
		if claimed {
			return s.completeIndexedClaim(ctx)
		}
	}

	if err := s.waitForClaimResumeGrace(ctx); err != nil {
		return err
	}

	if err := s.ensureReceiveClaimRecoveryArmed(ctx); err != nil {
		return err
	}

	recoveryHandled, err := s.reconcileReceiveClaimRecovery(ctx)
	if err != nil {
		return newRetryableActionError(err)
	}
	if recoveryHandled {
		return nil
	}

	if err := s.reconcileLiveReceiveFunding(ctx); err != nil {
		return err
	}
	if err := s.ensureReceiveClaimStillPossible(ctx); err != nil {
		if !errors.Is(err, errReceiveCooperativeDeadline) {
			return err
		}

		// Do not expose the preimage in a competing cooperative claim.
		// Keep the live obligation pending. Automatic fallback still
		// requires a viable claim window, not another operator send.
		if escalateErr := s.maybeEscalateReceiveClaimRecovery(
			ctx, err,
		); escalateErr != nil {
			return newRetryableActionError(escalateErr)
		}

		return waitForFixedPoll(ctx, s.client.waitPollInterval)
	}

	if err := s.ensureClaimReceiveInfo(ctx); err != nil {
		if escalateErr := s.maybeEscalateReceiveClaimRecovery(
			ctx, err,
		); escalateErr != nil {
			return newRetryableActionError(escalateErr)
		}

		return err
	}

	var claimSessionID string
	if s.isAsset() {
		claimSessionID, err = s.claimAssetReceiveVHTLC(ctx)
	} else {
		claimSessionID, err = s.client.claimReceiveVHTLC(
			ctx, s.PaymentHash, s.Preimage, s.vhtlcPolicy,
			s.vhtlcPolicyTemplate, s.vhtlcPkScript, s.vhtlcOutpoint,
			s.vhtlcAmount, s.claimReceivePubKey,
		)
	}
	if errors.Is(err, errReceiveClaimAlreadyIndexed) {

		// Spent-without-preimage is terminal for retry purposes inside
		// claimReceiveVHTLC; this branch only handles a matching
		// preimage-backed spend observed during retry reconciliation.
		return s.completeIndexedClaim(ctx)
	}
	if err != nil {
		// A classification the error already carries, such as a vHTLC
		// spent without the claim preimage, has to reach the FSM so the
		// swap parks for operator attention instead of polling.
		if interventionReason(err) != "" || failureReason(err) != "" {
			return err
		}

		if escalateErr := s.maybeEscalateReceiveClaimRecovery(
			ctx, err,
		); escalateErr != nil {
			return newRetryableActionError(escalateErr)
		}

		return waitForFixedPoll(ctx, s.client.waitPollInterval)
	}
	if claimSessionID == "" {
		return fmt.Errorf("claim vHTLC returned empty session id")
	}

	if err := s.persistClaimSessionID(ctx, claimSessionID); err != nil {
		return newRetryableActionError(err)
	}
	s.claimIntentRecordedInProcess = false

	// The daemon returns as soon as it admits the detached OOR, which has
	// not finished at this point. Only its durable status can say whether
	// the claim landed.
	return s.resolveClaimSession(ctx)
}

// completeIndexedClaim completes a receive swap whose vHTLC is already spent
// with the receive preimage on the indexer, cancelling the claim recovery
// first.
func (s *ReceiveSession) completeIndexedClaim(ctx context.Context) error {
	if err := cancelVHTLCRecovery(
		ctx, s.client.daemon, s.claimRecoveryID,
		recoveryReasonClaimIndexed, "",
	); err != nil {
		return newRetryableActionError(err)
	}

	return s.mutateAndPersist(ctx, func() error {
		return s.transition(receiveEventCompleted)
	})
}

// resolveClaimSession settles a receive session whose claim OOR was admitted by
// the daemon, using the OOR's durable status. Admission is not completion: the
// claim recovery is cancelled and the swap completed only once the OOR reports
// completed. While it is still in flight the recovery stays armed and nothing
// new is persisted. A missing session or a failed status query is never read as
// a result, so both keep waiting or retrying.
//
// A failed claim OOR never completes the swap. The armed recovery row is
// dormant, so nothing else retries the claim. When the daemon proves the OOR
// failed before the point of no return, the operator never co-signed a spend
// and the vHTLC input is free, so the session forgets the dead session id and
// the normal claim path submits a fresh claim, with the usual recovery
// escalation applying if claims keep failing. Any other failure may have left
// a co-signed spend of the vHTLC behind, so a second claim could conflict with
// it. That case stops for intervention with the recovery still armed.
func (s *ReceiveSession) resolveClaimSession(ctx context.Context) error {
	var (
		session *waverpc.OORSessionInfo
		waited  bool
		err     error
	)
	if waiter, ok := s.client.daemon.(OORSessionWaiter); ok {
		session, waited, err = waiter.WaitOORSession(
			ctx, s.claimSessionID, s.client.waitPollInterval,
		)
	} else {
		session, err = s.client.daemon.GetOORSession(
			ctx, s.claimSessionID,
		)
	}
	if err != nil {
		// gRPC cancellation statuses do not unwrap to context errors.
		// Preserve caller cancellation rather than reporting a
		// retryable failure when the worker stops during the long poll.
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return newRetryableActionError(
			fmt.Errorf("get claim OOR session: %w", err),
		)
	}

	// The production client turns a daemon NotFound into an error above, so
	// a nil session can only be a test double and reads as in flight.
	switch session.GetStatus() {
	case waverpc.OORSessionStatus_OOR_SESSION_STATUS_COMPLETED:
		if err := cancelVHTLCRecovery(
			ctx, s.client.daemon, s.claimRecoveryID,
			recoveryReasonClaimAccepted, "",
		); err != nil {
			return newRetryableActionError(err)
		}

		if err := s.mutateAndPersist(ctx, func() error {
			return s.transition(receiveEventCompleted)
		}); err != nil {
			return newRetryableActionError(err)
		}

		return nil

	case waverpc.OORSessionStatus_OOR_SESSION_STATUS_FAILED:
		return s.handleFailedClaimSession(ctx, session)

	default:
		// An in-flight claim waits here without the claim-possible
		// check or escalation. A claim that stalls before the point of
		// no return is bounded by waved's MaxTransientSubmitRetry (one
		// hour), after which the OOR fails and is routed above. One
		// stuck in flight past the point of no return has no bound
		// here, and only the armed recovery's owner can escalate it.
		s.client.log.DebugS(ctx, "Receive claim OOR session pending",
			btclog.Hex("hash", s.PaymentHash[:]),
			slog.String("claim_session_id", s.claimSessionID),
			slog.String("phase", session.GetPhase()),
			slog.String("status", session.GetStatus().String()),
		)

		if waited {
			return nil
		}

		return waitForFixedPoll(ctx, s.client.waitPollInterval)
	}
}

// handleFailedClaimSession routes a claim OOR the daemon reports as failed.
// See resolveClaimSession for why the two outcomes differ.
func (s *ReceiveSession) handleFailedClaimSession(ctx context.Context,
	session *waverpc.OORSessionInfo) error {

	reason := session.GetFailureReason()
	if !session.GetFailedBeforePonr() {

		// The operator may already have finalized the claim with only
		// the local mark-spent step failing, so the indexer decides
		// whether the vHTLC was in fact claimed.
		claimed, err := s.receiveClaimAlreadyIndexed(ctx)
		if err != nil {
			return newRetryableLookupError(err)
		}
		if claimed {
			return s.completeIndexedClaim(ctx)
		}

		msg := fmt.Sprintf("claim OOR %s failed after the point of no "+
			"return, so the vHTLC may be spent", s.claimSessionID)
		if reason != "" {
			msg = fmt.Sprintf("%s: %s", msg, reason)
		}

		// The receiver races the sender's refund locktime with the
		// preimage revealed, so let the escalation policy unroll
		// before parking the swap for intervention.
		escalateErr := s.maybeEscalateReceiveClaimRecovery(
			ctx, errors.New(msg),
		)
		if escalateErr != nil {
			return newRetryableActionError(escalateErr)
		}

		// An escalation that started an unroll must stay observable,
		// and this branch bypasses the recovery reconciliation in the
		// claim path, so fold the recovery state in here the way a
		// failed send does. Only a recovery that is still dormant or
		// missing leaves the swap parked for intervention.
		handled, err := s.reconcileReceiveClaimRecovery(ctx)
		if err != nil {
			return newRetryableActionError(err)
		}
		if handled {
			return nil
		}

		return newInterventionError(msg, nil)
	}

	s.client.log.WarnS(ctx, "Receive claim OOR failed before the point "+
		"of no return, resubmitting", nil,
		btclog.Hex("hash", s.PaymentHash[:]),
		slog.String("claim_session_id", s.claimSessionID),
		slog.String("reason", reason),
	)

	if err := s.mutateAndPersist(ctx, func() error {
		s.claimSessionID = ""
		if s.isAsset() {
			s.claimAttempt++
		}

		return nil
	}); err != nil {
		return newRetryableActionError(err)
	}
	if s.isAsset() {
		// The previous attempt was proven failed before PONR, so
		// there is no crash-ambiguity window before submitting the
		// fresh retry under the rotated attempt key.
		s.claimIntentRecordedInProcess = true
	}

	cause := fmt.Errorf("claim OOR failed before the point of no "+
		"return: %s", reason)
	if err := s.maybeEscalateReceiveClaimRecovery(ctx, cause); err != nil {
		return newRetryableActionError(err)
	}

	return waitForFixedPoll(ctx, s.client.waitPollInterval)
}

// ensureClaimReceiveInfo activates the saved destination before a cooperative
// claim. A legacy session can already have an active destination.
func (s *ReceiveSession) ensureClaimReceiveInfo(ctx context.Context) error {
	if len(s.claimReceivePubKey) != 0 && len(s.claimReceiveScript) != 0 {
		return nil
	}

	receiveInfo, err := s.allocateClaimReceiveInfo(ctx, false)
	if err != nil {
		return err
	}
	if receiveInfo.RegistrationDeferred {
		return newRetryableActionError(
			fmt.Errorf("claim receive script was not registered"),
		)
	}

	return s.persistClaimReceiveInfo(ctx, receiveInfo)
}

// allocateClaimReceiveInfo uses one key for local recovery setup and later
// indexer registration so both paths name the same output through crashes.
func (s *ReceiveSession) allocateClaimReceiveInfo(ctx context.Context,
	deferRegistration bool) (*ReceiveInfo, error) {

	idempotencyKey := fmt.Sprintf("%s:%x", swapReceiveClaimScriptLabel,
		s.PaymentHash[:])
	receiveInfo, err := allocateSingleUseReceiveScript(
		ctx, s.client.daemon, swapReceiveClaimScriptLabel,
		idempotencyKey, deferRegistration,
	)
	if err != nil {
		return nil, newRetryableActionError(
			fmt.Errorf("allocate claim receive script: %w", err),
		)
	}

	if receiveInfo == nil {
		return nil, fmt.Errorf("claim receive script is required")
	}
	if len(receiveInfo.PubKeyXOnly) == 0 {
		return nil, fmt.Errorf("claim receive pubkey is required")
	}
	if len(receiveInfo.PkScript) == 0 {
		return nil, fmt.Errorf("claim receive script is required")
	}

	return receiveInfo, nil
}

// persistClaimReceiveInfo records a destination only after registration, so a
// restored session knows whether it still needs to activate its allocation.
func (s *ReceiveSession) persistClaimReceiveInfo(ctx context.Context,
	receiveInfo *ReceiveInfo) error {

	err := s.mutateAndPersist(ctx, func() error {
		s.claimReceivePubKey = append(
			[]byte(nil), receiveInfo.PubKeyXOnly...,
		)
		s.claimReceiveScript = append(
			[]byte(nil), receiveInfo.PkScript...,
		)

		return nil
	})
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("persist claim receive destination: %w",
				err),
		)
	}

	return nil
}

// ensureReceiveClaimStillPossible prevents a cooperative send from exposing the
// preimage while a competing refund can win. It does not expire the durable
// obligation: a live hashlock may still use policy-gated unilateral recovery.
func (s *ReceiveSession) ensureReceiveClaimStillPossible(
	ctx context.Context) error {

	if s.vhtlcConfig.RefundLocktime >= txscript.LockTimeThreshold {
		return fmt.Errorf("%w: refund locktime is not a block height",
			errReceiveCooperativeDeadline)
	}

	height, err := s.client.daemon.BlockHeight(ctx)
	if err != nil {
		return newRetryableActionError(
			fmt.Errorf("get block height: %w", err),
		)
	}

	if uint64(height)+uint64(s.client.refundLocktimeBuffer) <
		uint64(s.vhtlcConfig.RefundLocktime) {
		return nil
	}

	return fmt.Errorf("%w: height %d, refund locktime %d",
		errReceiveCooperativeDeadline, height,
		s.vhtlcConfig.RefundLocktime)
}

// waitForClaimResumeGrace gives an accepted-but-not-yet-indexed receive claim a
// bounded chance to surface after restart before submitting another spend.
func (s *ReceiveSession) waitForClaimResumeGrace(ctx context.Context) error {
	if s.state != ReceiveStateClaimInitiated || s.updatedAt.IsZero() ||
		s.claimIntentRecordedInProcess {
		return nil
	}

	wait := s.updatedAt.Add(s.client.claimResumeGracePeriod).
		Sub(s.client.currentTime())
	if wait <= 0 {
		return nil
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

// receiveClaimAlreadyIndexed checks whether this session's vHTLC has already
// been spent with its claim preimage, using composed-policy asset lookups for
// asset receives.
func (s *ReceiveSession) receiveClaimAlreadyIndexed(ctx context.Context) (bool,
	error) {

	if !s.isAsset() {
		return s.client.receiveClaimAlreadyIndexed(
			ctx, s.PaymentHash, s.vhtlcPkScript,
		)
	}

	assetDaemon, ok := s.client.daemon.(AssetDaemonConn)
	if !ok {
		return false, fmt.Errorf("daemon connection does not support " +
			"Taproot Asset swaps")
	}

	vtxo, _, err := assetDaemon.WaitIndexedVTXOWithAssetRoot(
		ctx, s.vhtlcPkScript, s.vhtlcPolicyTemplate, s.taprootAssetRoot,
		waverpc.VTXOStatus_VTXO_STATUS_SPENT, 0,
	)
	if err != nil || vtxo == nil {
		return false, err
	}

	preimage, err := findMatchingPreimageInVTXO(vtxo, s.PaymentHash)
	if err != nil {
		return false, err
	}
	if preimageMatchesHash(preimage, s.PaymentHash) {
		return true, nil
	}
	if vtxo.SpentByTxID == "" {
		return false, nil
	}

	pkg, err := assetDaemon.GetIndexedOORSessionWithPolicy(
		ctx, s.vhtlcPkScript, s.vhtlcPolicyTemplate, s.taprootAssetRoot,
		vtxo.SpentByTxID,
	)
	if err != nil {
		return false, err
	}

	preimage, err = findMatchingPreimageInCheckpoints(pkg, s.PaymentHash)
	if err != nil {
		return false, err
	}
	if !preimageMatchesHash(preimage, s.PaymentHash) {
		return false, newInterventionError(
			interventionReasonVHTLCSpentWithoutPreimage,
			errReceiveVHTLCSpentWithoutPreimage,
		)
	}

	return true, nil
}

// receiveClaimAlreadyIndexedBounded performs best-effort reconciliation before
// a freshly initiated claim without letting an absent spent record consume the
// caller's whole claim context.
func (s *ReceiveSession) receiveClaimAlreadyIndexedBounded(
	ctx context.Context) (bool, error) {

	reconcileCtx, cancel := context.WithTimeout(
		ctx, s.client.waitPollInterval,
	)
	defer cancel()

	claimed, err := s.receiveClaimAlreadyIndexed(reconcileCtx)
	if err != nil {
		boundedTimedOut := reconcileCtx.Err() != nil &&
			ctx.Err() == nil
		if boundedTimedOut || isDeadlineExceededErr(err) {
			s.client.log.DebugS(
				ctx,
				"Timed out checking indexed receive claim",
				slog.String("err", err.Error()),
				btclog.Hex("hash", s.PaymentHash[:]),
			)

			return false, nil
		}

		return false, err
	}

	return claimed, nil
}

// ensureReceiveAssetSealedPackage ensures the verified sealed Ark asset
// package is available in memory before submitting an asset claim (re-fetching
// from the daemon after a restart).
func (s *ReceiveSession) ensureReceiveAssetSealedPackage(ctx context.Context) (
	[]byte, error) {

	if len(s.assetSealedPackage) > 0 {
		return s.assetSealedPackage, nil
	}

	assetDaemon, ok := s.client.daemon.(AssetDaemonConn)
	if !ok {
		return nil, fmt.Errorf("daemon connection does not support " +
			"Taproot Asset swaps")
	}

	verified, _, err := assetDaemon.WaitIndexedAssetVTXO(
		ctx, s.vhtlcPkScript, s.vhtlcPolicyTemplate, s.taprootAssetRoot,
		s.assetRef, s.assetAmount, waverpc.VTXOStatus_VTXO_STATUS_LIVE,
		0,
	)
	if err != nil {

		// Once funding has been verified and claim intent recorded, a
		// lookup error must never terminally fail the receive session.
		return nil, newRetryableActionError(
			fmt.Errorf("verify indexed asset vHTLC before "+
				"claim: %w", err),
		)
	}
	if verified == nil || verified.VTXO == nil ||
		len(verified.SealedPackage) == 0 {
		return nil, newRetryableActionError(
			fmt.Errorf("verified indexed asset vHTLC not yet " +
				"available for claim"),
		)
	}

	s.assetSealedPackage = append([]byte(nil), verified.SealedPackage...)
	s.vhtlcBatchExpiry = verified.VTXO.BatchExpiry
	if err := s.rememberReceiveFunding(
		ctx, verified.VTXO.Outpoint, verified.VTXO.AmountSat,
	); err != nil {
		return nil, newRetryableActionError(err)
	}

	return s.assetSealedPackage, nil
}

// claimAssetReceiveVHTLC claims one funded composed asset vHTLC using the
// composed ClaimPath(preimage) and verified sealed Ark asset package.
func (s *ReceiveSession) claimAssetReceiveVHTLC(ctx context.Context) (string,
	error) {

	assetDaemon, ok := s.client.daemon.(AssetDaemonConn)
	if !ok {
		return "", fmt.Errorf("daemon connection does not support " +
			"Taproot Asset swaps")
	}
	if len(s.claimReceivePubKey) == 0 {
		return "", fmt.Errorf("claim receive pubkey is required")
	}

	sealedPackage, err := s.ensureReceiveAssetSealedPackage(ctx)
	if err != nil {
		return "", err
	}

	// Before revealing the preimage for the first time, re-verify that
	// both the refund locktime and the batch expiry still leave the full
	// unilateral claim recovery budget.
	if s.claimSessionID == "" && s.claimAttempt == 0 {
		if err := s.validateReceiveClaimWindow(
			ctx, s.vhtlcConfig,
		); err != nil {

			var retryable *retryableActionError
			if errors.As(err, &retryable) {
				return "", err
			}

			return "", fmt.Errorf("%w: %w",
				errReceiveCooperativeDeadline, err)
		}
		height, err := s.client.daemon.BlockHeight(ctx)
		if err != nil {
			return "", newRetryableActionError(
				fmt.Errorf("get block height: %w", err),
			)
		}
		if err := s.validateAssetBatchExpiry(
			height, s.vhtlcBatchExpiry,
		); err != nil {
			return "", fmt.Errorf("%w: %w",
				errReceiveCooperativeDeadline, err)
		}

		// Attempt zero means no claim was ever sent. Leave it durably
		// before the first send, so a lost response is replayed under
		// its key instead of being held back by the checks above.
		if err := s.mutateAndPersist(ctx, func() error {
			s.claimAttempt = 1

			return nil
		}); err != nil {
			return "", newRetryableActionError(err)
		}
	}

	composedPolicy, err := s.composedVHTLCPolicy()
	if err != nil {
		return "", fmt.Errorf("compose asset claim vHTLC policy: %w",
			err)
	}

	claimPath, err := composedPolicy.ClaimPath(s.Preimage)
	if err != nil {
		return "", fmt.Errorf("build composed asset claim path: %w",
			err)
	}

	spendPath, err := claimPath.Encode()
	if err != nil {
		return "", fmt.Errorf("encode composed asset claim path: %w",
			err)
	}

	s.client.log.InfoS(ctx, "Asset vHTLC verified, claiming",
		btclog.Hex("hash", s.PaymentHash[:]),
		slog.String("asset_ref", s.assetRef),
		slog.Uint64("asset_amount", s.assetAmount),
		slog.String("outpoint", s.vhtlcOutpoint),
		slog.Int64("carrier_sat", s.vhtlcAmount),
	)

	var lastSendErr error
	for attempt := 1; attempt <= s.client.claimMaxAttempts; attempt++ {
		claimIdempotencyKey := fmt.Sprintf("in-ark-asset-claim:%s:%d",
			s.PaymentHash.String(), s.claimAttempt)

		res, err := assetDaemon.SendAssetOORWithCustomInputs(
			ctx, s.assetRef, s.assetAmount, s.claimReceivePubKey,
			[]CustomInput{{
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
					[]byte(nil), sealedPackage...,
				),
			}},
			claimIdempotencyKey,
		)
		if err == nil && res != nil && !res.Failed {
			s.client.log.InfoS(ctx, "Asset vHTLC claimed",
				btclog.Hex("hash", s.PaymentHash[:]),
			)

			return res.SessionID, nil
		}
		if err == nil && res != nil && res.Failed {
			if !res.FailedBeforePONR {
				return "", newInterventionError(
					fmt.Sprintf("asset claim OOR %s "+
						"failed after PONR",
						res.SessionID),
					nil,
				)
			}
			if pErr := s.mutateAndPersist(ctx, func() error {
				s.claimAttempt++

				return nil
			}); pErr != nil {
				return "", newRetryableActionError(pErr)
			}
			err = fmt.Errorf("asset claim OOR %s failed before "+
				"PONR; rotated idempotency key", res.SessionID)
		} else if err == nil {
			err = fmt.Errorf("asset claim OOR returned nil result")
		}
		lastSendErr = err

		claimed, reconcileErr := s.receiveClaimAlreadyIndexed(ctx)
		if reconcileErr != nil {
			return "", reconcileErr
		}
		if claimed {
			return "", errReceiveClaimAlreadyIndexed
		}

		if attempt == s.client.claimMaxAttempts {
			break
		}

		s.client.log.DebugS(ctx, "Asset vHTLC claim retry scheduled",
			btclog.Hex("hash", s.PaymentHash[:]),
			slog.Int("attempt", attempt),
			slog.String("reason", err.Error()),
		)

		select {
		case <-ctx.Done():
			return "", ctx.Err()

		case <-time.After(s.client.claimRetryDelay):
		}
	}

	if lastSendErr == nil {
		return "", fmt.Errorf("claim asset vHTLC: no send attempt made")
	}

	return "", fmt.Errorf("claim asset vHTLC: %w", lastSendErr)
}

// receiveClaimAlreadyIndexed reports whether the expected vHTLC has already
// been spent with the receive preimage.
func (c *SwapClient) receiveClaimAlreadyIndexed(ctx context.Context,
	paymentHash lntypes.Hash, pkScript []byte) (bool, error) {

	vtxo, err := c.daemon.FindSpentVTXOByPkScript(ctx, pkScript)
	if err != nil || vtxo == nil {
		return false, err
	}

	preimage, err := findMatchingPreimageInVTXO(vtxo, paymentHash)
	if err != nil {
		return false, err
	}
	if preimageMatchesHash(preimage, paymentHash) {
		return true, nil
	}

	if vtxo.SpentByTxID == "" {
		return false, nil
	}

	pkg, err := c.daemon.GetIndexedOORSession(
		ctx, pkScript, vtxo.SpentByTxID,
	)
	if err != nil {
		return false, err
	}

	preimage, err = findMatchingPreimageInCheckpoints(pkg, paymentHash)
	if err != nil {
		return false, err
	}
	if !preimageMatchesHash(preimage, paymentHash) {
		return false, newInterventionError(
			interventionReasonVHTLCSpentWithoutPreimage,
			errReceiveVHTLCSpentWithoutPreimage,
		)
	}

	return true, nil
}

// claimReceiveVHTLC claims one funded vHTLC with the session preimage into the
// wallet-owned receive pubkey prepared when the receive session was created.
func (c *SwapClient) claimReceiveVHTLC(ctx context.Context,
	paymentHash lntypes.Hash, preimage lntypes.Preimage,
	policy *arkscript.VHTLCPolicy, policyTemplate []byte, pkScript []byte,
	outpoint string, amount int64, claimReceivePubKey []byte) (string,
	error) {

	c.log.InfoS(ctx, "vHTLC found, claiming",
		btclog.Hex("hash", paymentHash[:]),
		slog.String("outpoint", outpoint),
		slog.Int64("amount", amount),
	)

	claimPath, err := policy.ClaimPath(preimage)
	if err != nil {
		return "", fmt.Errorf("build claim path: %w", err)
	}

	spendPath, err := claimPath.Encode()
	if err != nil {
		return "", fmt.Errorf("encode claim path: %w", err)
	}

	if len(claimReceivePubKey) == 0 {
		return "", fmt.Errorf("claim receive pubkey is required")
	}

	var lastSendErr error
	for attempt := 1; attempt <= c.claimMaxAttempts; attempt++ {
		claimSessionID, err := c.daemon.SendOORWithCustomInputs(
			ctx, claimReceivePubKey, amount, []CustomInput{{
				Outpoint:           outpoint,
				VTXOPolicyTemplate: policyTemplate,
				SpendPath:          spendPath,
				AmountSat:          amount,
				PkScript:           pkScript,
			}},
		)
		if err == nil {
			c.log.InfoS(ctx, "vHTLC claimed successfully",
				btclog.Hex("hash", paymentHash[:]),
			)

			return claimSessionID, nil
		}
		lastSendErr = err

		claimed, reconcileErr := c.receiveClaimAlreadyIndexed(
			ctx, paymentHash, pkScript,
		)
		if reconcileErr != nil {
			return "", reconcileErr
		}
		if claimed {
			return "", errReceiveClaimAlreadyIndexed
		}

		if attempt == c.claimMaxAttempts {
			break
		}

		c.log.DebugS(ctx, "vHTLC claim retry scheduled",
			btclog.Hex("hash", paymentHash[:]),
			slog.Int("attempt", attempt),
			slog.String("reason", err.Error()),
		)

		select {
		case <-ctx.Done():
			return "", ctx.Err()

		case <-time.After(c.claimRetryDelay):
		}
	}

	if lastSendErr == nil {
		return "", fmt.Errorf("claim vHTLC: no send attempt made")
	}

	return "", fmt.Errorf("claim vHTLC: %w", lastSendErr)
}

// reconcileLiveReceiveFunding refreshes the remembered vHTLC funding row before
// a claim. A cooperative vHTLC refresh preserves the policy script but moves
// the claimable output to a new outpoint, and the replacement amount may be
// reduced by refresh fees. A delayed or resumed receive session must follow the
// authoritative live indexer row before spending.
func (s *ReceiveSession) reconcileLiveReceiveFunding(
	ctx context.Context) error {

	if s == nil || s.client == nil || len(s.vhtlcPkScript) == 0 {
		return nil
	}

	if s.isAsset() {
		assetDaemon, ok := s.client.daemon.(AssetDaemonConn)
		if !ok {
			return fmt.Errorf("daemon connection does not " +
				"support Taproot Asset swaps")
		}
		verified, _, err := assetDaemon.WaitIndexedAssetVTXO(
			ctx, s.vhtlcPkScript, s.vhtlcPolicyTemplate,
			s.taprootAssetRoot, s.assetRef, s.assetAmount,
			waverpc.VTXOStatus_VTXO_STATUS_LIVE, 0,
		)
		if err != nil {
			// Funding has already been cryptographically verified;
			// keep the remembered outpoint and cached sealed
			// package rather than terminating on a refresh error.
			s.client.log.DebugS(
				ctx,
				"Unable to refresh receive asset vHTLC "+
					"outpoint",
				slog.String("err", err.Error()),
				btclog.Hex("hash", s.PaymentHash[:]),
				slog.String("outpoint", s.vhtlcOutpoint),
			)

			return nil
		}
		if verified == nil || verified.VTXO == nil ||
			verified.VTXO.Outpoint == "" {
			return nil
		}
		if len(verified.SealedPackage) > 0 {
			s.assetSealedPackage = append(
				[]byte(nil), verified.SealedPackage...,
			)
		}
		if verified.VTXO.BatchExpiry > 0 {
			s.vhtlcBatchExpiry = verified.VTXO.BatchExpiry
		}

		return s.rememberReceiveFunding(
			ctx, verified.VTXO.Outpoint, verified.VTXO.AmountSat,
		)
	}

	vtxo, err := s.client.daemon.FindLiveVTXOByPkScript(
		ctx, s.vhtlcPkScript,
	)
	if err != nil {
		s.client.log.DebugS(
			ctx,
			"Unable to refresh receive vHTLC outpoint",
			slog.String("err", err.Error()),
			btclog.Hex("hash", s.PaymentHash[:]),
			slog.String("outpoint", s.vhtlcOutpoint),
		)

		return nil
	}
	if vtxo == nil || vtxo.Outpoint == "" {
		return nil
	}
	if s.vhtlcAmount != 0 && vtxo.AmountSat != s.vhtlcAmount {
		s.client.log.WarnS(
			ctx,
			"Live receive vHTLC amount changed before claim",
			nil,
			btclog.Hex("hash", s.PaymentHash[:]),
			slog.String("remembered_outpoint", s.vhtlcOutpoint),
			slog.String("live_outpoint", vtxo.Outpoint),
			slog.Int64("remembered_amount_sat", s.vhtlcAmount),
			slog.Int64("live_amount_sat", vtxo.AmountSat),
		)
	}

	return s.rememberReceiveFunding(ctx, vtxo.Outpoint, vtxo.AmountSat)
}

// encodeVHTLCPolicyTemplate serializes the semantic vHTLC policy template in
// canonical leaf order.
func encodeVHTLCPolicyTemplate(policy *arkscript.VHTLCPolicy) ([]byte, error) {
	if policy == nil {
		return nil, fmt.Errorf("vHTLC policy is required")
	}

	if policy.Template == nil {
		return nil, fmt.Errorf("vHTLC policy template is required")
	}

	return policy.Template.Encode()
}

// waitForVHTLC polls the authoritative indexer until the expected vHTLC is
// live, then returns its outpoint and amount.
//
// The polled pkScript is derived locally from the vHTLC policy parameters
// supplied by the swap server. Some receive paths, such as same-Ark p2p OOR,
// can materialize the vHTLC in the local daemon before the proof-gated indexer
// lookup is registered for this principal. In that case the local live VTXO set
// is authoritative enough to proceed, while complete absence remains retryable
// until the refund-locktime guard expires.
func (c *SwapClient) waitForVHTLC(ctx context.Context, pkScript, policy []byte,
	deadline time.Time, keepWaiting func(context.Context) error) (*VTXOInfo,
	error) {

	pkScriptHex := hex.EncodeToString(pkScript)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		queryStart := time.Now()
		vtxo, waited, err := c.findVTXOWithWait(
			ctx, pkScript, policy,
			waverpc.VTXOStatus_VTXO_STATUS_LIVE,
			c.indexedWaitBudget(deadline),
		)
		if err != nil {
			c.log.DebugS(ctx, "Unable to query vHTLC state",
				slog.String("err", err.Error()),
				slog.String("pk_script", pkScriptHex),
			)
			if isUnregisteredScriptErr(err) {
				localVTXO, localErr :=
					c.localLiveVTXOByPkScript(
						ctx, pkScript,
					)
				if localErr != nil {
					c.log.DebugS(
						ctx,
						"Unable to query local vHTLC "+
							"state",
						slog.String(
							"err", localErr.Error(),
						),
						slog.String(
							"pk_script",
							pkScriptHex,
						),
					)
				}
				if localVTXO != nil {
					c.log.InfoS(ctx,
						"Found local funded vHTLC",
						slog.String(
							"pk_script",
							pkScriptHex,
						),
						slog.String(
							"outpoint",
							localVTXO.Outpoint,
						),
						slog.Int64(
							"amount_sat",
							localVTXO.AmountSat,
						),
					)

					return localVTXO, nil
				}
			}
		}
		if vtxo != nil {
			c.log.InfoS(ctx, "Found funded vHTLC",
				slog.String("pk_script", pkScriptHex),
				slog.String("outpoint", vtxo.Outpoint),
				slog.Int64("amount_sat", vtxo.AmountSat),
			)

			return vtxo, nil
		}

		if keepWaiting != nil {
			if err := keepWaiting(ctx); err != nil {
				return nil, err
			}
		}

		if !deadline.IsZero() && !c.currentTime().Before(deadline) {
			return nil, errSwapExpired
		}

		if waited && err == nil {
			continue
		}

		wait := c.waitPollInterval
		if err != nil {
			wait = max(0, wait-time.Since(queryStart))
			if wait == 0 {
				continue
			}
		}
		if until := deadline.Sub(c.currentTime()); !deadline.IsZero() &&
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

// localLiveVTXOByPkScript returns a daemon-local live VTXO matching pkScript.
// This is a fallback for OOR-delivered vHTLCs that are locally known before a
// proof-gated indexed lookup can be made under the receiver's principal.
func (c *SwapClient) localLiveVTXOByPkScript(ctx context.Context,
	pkScript []byte) (*VTXOInfo, error) {

	vtxos, err := c.daemon.ListLiveVTXOs(ctx)
	if err != nil {
		return nil, err
	}

	for i := range vtxos {
		if bytes.Equal(vtxos[i].PkScript, pkScript) {
			return &vtxos[i], nil
		}
	}

	return nil, nil
}
