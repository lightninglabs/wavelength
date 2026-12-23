package arkchannel

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/baselib/protofsm"
	"github.com/lightningnetwork/lnd/lntypes"
)

// ErrHoldInvoiceExpired means the native unpaid invoice expired before the
// public invoice waiter observed its own deadline.
var ErrHoldInvoiceExpired = errors.New("private hold invoice expired")

// PaymentDirection identifies which side of the private channel holds value
// before the bridge dispatches the same payment hash on its other leg.
type PaymentDirection uint8

const (
	// PaymentOutgoing moves a held private-channel HTLC to public
	// Lightning.
	PaymentOutgoing PaymentDirection = iota + 1

	// PaymentIncoming moves a held public Lightning HTLC to the private
	// channel.
	PaymentIncoming
)

// String returns the durable payment direction name.
func (d PaymentDirection) String() string {
	switch d {
	case PaymentOutgoing:
		return "outgoing"

	case PaymentIncoming:
		return "incoming"

	default:
		return "unknown"
	}
}

// PaymentPhase is the small cross-system lifecycle around lnd's authoritative
// invoice and payment state machines.
type PaymentPhase uint8

const (
	// PaymentRegistered means immutable bridge terms are durable.
	PaymentRegistered PaymentPhase = iota + 1

	// PaymentSourceReady means the outgoing private hold invoice exists.
	PaymentSourceReady

	// PaymentSourceLocked means the source HTLC is irrevocably identified
	// and held while the destination is dispatched.
	PaymentSourceLocked

	// PaymentDestinationInFlight means the destination is durably selected
	// and lnd dispatch is pending or owns an attempt for the same hash.
	PaymentDestinationInFlight

	// PaymentPreimageKnown means the destination settled and the exact
	// preimage is durable before the source is released.
	PaymentPreimageKnown

	// PaymentCompleted means the source was released with that preimage.
	PaymentCompleted

	// PaymentSourceFailing means the destination failed before revealing a
	// preimage and the held source must be failed.
	PaymentSourceFailing

	// PaymentFailed means both legs ended without moving value.
	PaymentFailed

	retiredPaymentFallback // Never reuse this durable phase.

	// PaymentNeedsIntervention means a known preimage could not be applied
	// automatically and value safety requires operator attention.
	PaymentNeedsIntervention
)

// String returns the durable payment phase name.
func (p PaymentPhase) String() string {
	switch p {
	case PaymentRegistered:
		return "registered"

	case PaymentSourceReady:
		return "source_ready"

	case PaymentSourceLocked:
		return "source_locked"

	case PaymentDestinationInFlight:
		return "destination_in_flight"

	case PaymentPreimageKnown:
		return "preimage_known"

	case PaymentCompleted:
		return "completed"

	case PaymentSourceFailing:
		return "source_failing"

	case PaymentFailed:
		return "failed"

	case PaymentNeedsIntervention:
		return "needs_intervention"

	default:
		return "unknown"
	}
}

// IsTerminal reports whether the direct bridge has no pending side effect.
func (p PaymentPhase) IsTerminal() bool {
	return p == PaymentCompleted || p == PaymentFailed ||
		p == PaymentNeedsIntervention
}

// PaymentCircuit identifies the public HTLC held by the operator interceptor.
type PaymentCircuit struct {
	IncomingChannelID uint64
	IncomingHTLCID    uint64
	OutgoingSCID      uint64
	IncomingExpiry    uint32
}

// PaymentBridgeSnapshot is the durable boundary between the private lnd
// runtime and the operator's public Lightning node.
type PaymentBridgeSnapshot struct {
	Direction         PaymentDirection
	Phase             PaymentPhase
	PaymentHash       lntypes.Hash
	ClientNodeKey     [33]byte
	ChannelID         ID
	ReservedSCID      uint64
	DestinationSCID   uint64
	SourceAmount      btcutil.Amount
	DestinationAmount btcutil.Amount
	// PrivateCLTVDeltaBlocks freezes the block-denominated channel policy
	// advertised in an incoming invoice. Missing persisted policy fails
	// validation instead of being re-derived from mutable runtime config.
	PrivateCLTVDeltaBlocks uint32
	ServerFee              btcutil.Amount
	RoutingFeeBudget       btcutil.Amount
	PublicInvoice          string
	// Parts and PaymentAddr are immutable for a split outgoing hold.
	// Older rows and single-channel payments leave both unset.
	Parts       []PaymentPart `json:"parts,omitempty"`
	PaymentAddr [32]byte      `json:"payment_addr,omitzero"`
	Circuit     *PaymentCircuit
	Preimage    *lntypes.Preimage
	Failure     string
}

// Clone returns a snapshot without pointer aliases.
func (s PaymentBridgeSnapshot) Clone() PaymentBridgeSnapshot {
	s.Parts = slices.Clone(s.Parts)
	if s.Circuit != nil {
		circuit := *s.Circuit
		s.Circuit = &circuit
	}
	if s.Preimage != nil {
		preimage := *s.Preimage
		s.Preimage = &preimage
	}

	return s
}

// Validate checks the same-hash and value-conservation bridge invariants.
func (s PaymentBridgeSnapshot) Validate() error {
	if s.PaymentHash == (lntypes.Hash{}) {
		return fmt.Errorf("payment hash is required")
	}
	if err := validateNodeKey("client", s.ClientNodeKey); err != nil {
		return err
	}
	if s.SourceAmount <= 0 || s.DestinationAmount <= 0 {
		return fmt.Errorf("bridge amounts must be positive")
	}
	if s.SourceAmount < s.DestinationAmount {
		return fmt.Errorf("source amount cannot be below destination " +
			"amount")
	}
	if s.Phase < PaymentRegistered || s.Phase > PaymentNeedsIntervention ||
		s.Phase == retiredPaymentFallback {
		return fmt.Errorf("unknown payment phase %d", s.Phase)
	}

	if len(s.Parts) > 0 || s.PaymentAddr != ([32]byte{}) {
		if s.Direction != PaymentOutgoing ||
			s.PaymentAddr == ([32]byte{}) {
			return fmt.Errorf("invalid multipart hold terms")
		}
		if err := ValidatePaymentParts(
			s.Parts, s.SourceAmount,
		); err != nil {
			return err
		}
		if s.ChannelID != s.Parts[0].ChannelID ||
			s.ReservedSCID != s.Parts[0].ReservedSCID {
			return fmt.Errorf("first payment channel changed")
		}
	}

	switch s.Direction {
	case PaymentOutgoing:
		if s.PrivateCLTVDeltaBlocks != 0 {
			return fmt.Errorf("outgoing bridge cannot reserve a " +
				"private CLTV delta")
		}
		if s.PublicInvoice == "" {
			return fmt.Errorf("outgoing bridge requires public " +
				"invoice")
		}
		if s.ChannelID == (ID{}) || s.ReservedSCID == 0 {
			return fmt.Errorf("outgoing bridge requires active " +
				"channel")
		}
		if s.Circuit != nil {
			return fmt.Errorf("outgoing bridge cannot bind " +
				"public circuit")
		}
		if s.ServerFee < 0 || s.RoutingFeeBudget < 0 ||
			s.ServerFee > btcutil.MaxSatoshi-s.RoutingFeeBudget ||
			s.DestinationAmount > btcutil.MaxSatoshi-
				s.ServerFee-s.RoutingFeeBudget ||
			s.SourceAmount != s.DestinationAmount+s.ServerFee+
				s.RoutingFeeBudget {
			return fmt.Errorf("outgoing bridge fee accounting is " +
				"invalid")
		}

	case PaymentIncoming:
		if s.PublicInvoice != "" {
			return fmt.Errorf("incoming bridge cannot store " +
				"public invoice")
		}
		if s.ReservedSCID == 0 {
			return fmt.Errorf("incoming bridge requires reserved " +
				"SCID")
		}
		if s.PrivateCLTVDeltaBlocks == 0 {
			return fmt.Errorf("incoming bridge requires a " +
				"private CLTV delta")
		}
		if s.ServerFee != 0 || s.RoutingFeeBudget != 0 ||
			s.SourceAmount != s.DestinationAmount {
			return fmt.Errorf("incoming bridge amounts must match")
		}
		if s.ChannelID == (ID{}) {
			return fmt.Errorf("incoming bridge requires an " +
				"active channel")
		}

	default:
		return fmt.Errorf("unknown payment direction %d", s.Direction)
	}

	if c := s.Circuit; c != nil {
		if c.IncomingChannelID == 0 || c.IncomingExpiry == 0 ||
			c.OutgoingSCID != s.ReservedSCID {
			return fmt.Errorf("invalid incoming payment circuit")
		}
	} else if s.Direction == PaymentIncoming {
		switch s.Phase {
		case PaymentSourceLocked, PaymentDestinationInFlight,
			PaymentPreimageKnown, PaymentCompleted,
			PaymentNeedsIntervention:
			return fmt.Errorf("missing incoming payment circuit")

		default:
			// A registration can fail before the first HTLC.
		}
	}
	if s.Preimage != nil && s.Preimage.Hash() != s.PaymentHash {
		return fmt.Errorf("bridge preimage does not match payment hash")
	}
	if (s.Phase == PaymentPreimageKnown ||
		s.Phase == PaymentCompleted ||
		s.Phase == PaymentNeedsIntervention) && s.Preimage == nil {
		return fmt.Errorf("phase %s requires preimage", s.Phase)
	}
	if (s.Phase == PaymentSourceFailing || s.Phase == PaymentFailed ||
		s.Phase == PaymentNeedsIntervention) && s.Failure == "" {
		return fmt.Errorf("phase %s requires reason", s.Phase)
	}
	if s.Preimage != nil && (s.Phase == PaymentSourceFailing ||
		s.Phase == PaymentFailed) {
		return fmt.Errorf("known preimage cannot enter failure path")
	}

	return nil
}

// PaymentBridgeEvent is a closed set of durable bridge facts.
type PaymentBridgeEvent interface {
	paymentBridgeEventSealed()
}

// PaymentSourcePrepared records creation of the outgoing hold invoice.
type PaymentSourcePrepared struct{}

func (*PaymentSourcePrepared) paymentBridgeEventSealed() {}

// PaymentSourceUnavailable records a definitive refusal to install the hold
// or failure to lock the outgoing private HTLC after installation.
type PaymentSourceUnavailable struct {
	Reason string
}

func (*PaymentSourceUnavailable) paymentBridgeEventSealed() {}

// PaymentSourceHTLCLocked records the exact held source HTLC.
type PaymentSourceHTLCLocked struct {
	Circuit *PaymentCircuit
}

func (*PaymentSourceHTLCLocked) paymentBridgeEventSealed() {}

// PaymentDestinationStarted records that lnd owns the destination attempt.
type PaymentDestinationStarted struct {
	ChannelID       ID
	DestinationSCID uint64
}

func (*PaymentDestinationStarted) paymentBridgeEventSealed() {}

// PaymentDestinationSettled records the destination's revealed preimage.
type PaymentDestinationSettled struct {
	Preimage lntypes.Preimage
}

func (*PaymentDestinationSettled) paymentBridgeEventSealed() {}

// PaymentSourceSettled records release of the source with the preimage.
type PaymentSourceSettled struct{}

func (*PaymentSourceSettled) paymentBridgeEventSealed() {}

// PaymentDestinationFailed records definitive destination failure.
type PaymentDestinationFailed struct {
	Reason string
}

func (*PaymentDestinationFailed) paymentBridgeEventSealed() {}

// PaymentSourceFailed records definitive cancellation of the held source.
type PaymentSourceFailed struct{}

func (*PaymentSourceFailed) paymentBridgeEventSealed() {}

// PaymentInterventionRequired records a failure after a preimage was known.
type PaymentInterventionRequired struct {
	Reason string
}

func (*PaymentInterventionRequired) paymentBridgeEventSealed() {}

// PaymentBridgeEnvironment names one pure bridge machine.
type PaymentBridgeEnvironment struct {
	PaymentHash lntypes.Hash
}

// Name returns the stable state machine name.
func (e *PaymentBridgeEnvironment) Name() string {
	return fmt.Sprintf("ark_channel_payment_%x", e.PaymentHash[:4])
}

// PaymentBridgeState is one protofsm state around native lnd lifecycles.
type PaymentBridgeState interface {
	protofsm.State[
		PaymentBridgeEvent, struct{},
		*PaymentBridgeEnvironment,
	]

	Snapshot() PaymentBridgeSnapshot
}

type paymentBridgeState struct {
	snapshot PaymentBridgeSnapshot
}

// NewPaymentBridgeState validates and creates one registered bridge state.
func NewPaymentBridgeState(snapshot PaymentBridgeSnapshot) (PaymentBridgeState,
	error) {

	if snapshot.DestinationSCID != 0 || snapshot.Circuit != nil ||
		snapshot.Preimage != nil || snapshot.Failure != "" {
		return nil, fmt.Errorf("new payment bridge contains " +
			"lifecycle state")
	}
	snapshot.Phase = PaymentRegistered
	if err := snapshot.Validate(); err != nil {
		return nil, err
	}

	return &paymentBridgeState{snapshot: snapshot.Clone()}, nil
}

// SamePaymentBridgeTerms reports whether two snapshots describe the same
// reservation while ignoring lifecycle state advanced by bridge workers.
func SamePaymentBridgeTerms(a, b PaymentBridgeSnapshot) bool {
	return a.Direction == b.Direction && a.PaymentHash == b.PaymentHash &&
		a.ClientNodeKey == b.ClientNodeKey &&
		a.ChannelID == b.ChannelID &&
		a.ReservedSCID == b.ReservedSCID &&
		a.SourceAmount == b.SourceAmount &&
		a.DestinationAmount == b.DestinationAmount &&
		a.PrivateCLTVDeltaBlocks == b.PrivateCLTVDeltaBlocks &&
		a.ServerFee == b.ServerFee &&
		a.RoutingFeeBudget == b.RoutingFeeBudget &&
		a.PublicInvoice == b.PublicInvoice &&
		a.PaymentAddr == b.PaymentAddr && slices.Equal(a.Parts, b.Parts)
}

// RestorePaymentBridgeState validates one durable bridge snapshot.
func RestorePaymentBridgeState(snapshot PaymentBridgeSnapshot) (
	PaymentBridgeState, error) {

	if err := snapshot.Validate(); err != nil {
		return nil, err
	}

	return &paymentBridgeState{snapshot: snapshot.Clone()}, nil
}

// Snapshot returns an isolated durable snapshot.
func (s *paymentBridgeState) Snapshot() PaymentBridgeSnapshot {
	return s.snapshot.Clone()
}

// String returns the durable bridge phase.
func (s *paymentBridgeState) String() string {
	return s.snapshot.Phase.String()
}

// IsTerminal reports whether the direct bridge owns more work.
func (s *paymentBridgeState) IsTerminal() bool {
	return s.snapshot.Phase.IsTerminal()
}

// ProcessEvent applies one bridge fact without executing I/O.
func (s *paymentBridgeState) ProcessEvent(_ context.Context,
	event PaymentBridgeEvent, _ *PaymentBridgeEnvironment) (
	*protofsm.StateTransition[
		PaymentBridgeEvent, struct{},
		*PaymentBridgeEnvironment,
	], error) {

	if event == nil {
		return nil, fmt.Errorf("payment bridge event is required")
	}

	next := s.snapshot.Clone()
	if err := applyPaymentBridgeEvent(&next, event); err != nil {
		return nil, err
	}
	if err := next.Validate(); err != nil {
		return nil, err
	}

	return &protofsm.StateTransition[
		PaymentBridgeEvent, struct{},
		*PaymentBridgeEnvironment,
	]{
		NextState: &paymentBridgeState{
			snapshot: next,
		},
	}, nil
}

// applyPaymentBridgeEvent dispatches one immutable bridge fact to its narrow
// transition handler.
func applyPaymentBridgeEvent(next *PaymentBridgeSnapshot,
	event PaymentBridgeEvent) error {

	switch event := event.(type) {
	case *PaymentSourcePrepared:
		return applyPaymentSourcePrepared(next)

	case *PaymentSourceUnavailable:
		return applyPaymentSourceUnavailable(next, event)

	case *PaymentSourceHTLCLocked:
		return applyPaymentSourceLocked(next, event)

	case *PaymentDestinationStarted:
		return applyPaymentDestinationStarted(next, event)

	case *PaymentDestinationSettled:
		return applyPaymentDestinationSettled(next, event)

	case *PaymentSourceSettled:
		return applyPaymentSourceSettled(next)

	case *PaymentDestinationFailed:
		return applyPaymentDestinationFailed(next, event)

	case *PaymentSourceFailed:
		return applyPaymentSourceFailed(next)

	case *PaymentInterventionRequired:
		return applyPaymentInterventionRequired(next, event)

	default:
		return fmt.Errorf("unknown payment bridge event %T", event)
	}
}

// applyPaymentSourcePrepared records that the outgoing hold invoice exists.
func applyPaymentSourcePrepared(next *PaymentBridgeSnapshot) error {
	if next.Direction != PaymentOutgoing {
		return fmt.Errorf("incoming source needs no invoice")
	}
	if next.Phase == PaymentSourceReady {
		return nil
	}
	if next.Phase != PaymentRegistered {
		return fmt.Errorf("cannot prepare source from %s", next.Phase)
	}
	next.Phase = PaymentSourceReady

	return nil
}

// applyPaymentSourceUnavailable starts failure of an unavailable outgoing
// source before any destination payment exists.
func applyPaymentSourceUnavailable(next *PaymentBridgeSnapshot,
	event *PaymentSourceUnavailable) error {

	if next.Direction != PaymentOutgoing {
		return fmt.Errorf("incoming source cannot be unavailable")
	}
	if next.Phase == PaymentSourceFailing || next.Phase == PaymentFailed {
		if next.Failure == event.Reason {
			return nil
		}

		return fmt.Errorf("payment source already failed differently")
	}
	if next.Phase != PaymentSourceReady && next.Phase != PaymentRegistered {
		return fmt.Errorf("cannot fail source from %s", next.Phase)
	}
	if event.Reason == "" {
		return fmt.Errorf("source failure reason required")
	}
	next.Failure = event.Reason
	// A rejected registration has no invoice to cancel. A duplicate
	// invoice at the same hash may belong to another peer.
	if next.Phase == PaymentRegistered {
		next.Phase = PaymentFailed
	} else {
		next.Phase = PaymentSourceFailing
	}

	return nil
}

// applyPaymentSourceLocked binds the exact held source HTLC to the bridge.
func applyPaymentSourceLocked(next *PaymentBridgeSnapshot,
	event *PaymentSourceHTLCLocked) error {

	if next.Phase == PaymentSourceLocked ||
		next.Phase == PaymentDestinationInFlight ||
		next.Phase == PaymentPreimageKnown {

		if paymentCircuitsEqual(next.Circuit, event.Circuit) {
			return nil
		}

		return fmt.Errorf("payment source already bound")
	}
	if next.Direction == PaymentOutgoing {
		if next.Phase != PaymentSourceReady || event.Circuit != nil {
			return fmt.Errorf("invalid outgoing source lock")
		}
	} else if next.Phase != PaymentRegistered || event.Circuit == nil {
		return fmt.Errorf("invalid incoming source lock")
	}
	if event.Circuit != nil {
		circuit := *event.Circuit
		next.Circuit = &circuit
	}
	next.Phase = PaymentSourceLocked

	return nil
}

// applyPaymentDestinationStarted binds the selected active channel and alias.
func applyPaymentDestinationStarted(next *PaymentBridgeSnapshot,
	event *PaymentDestinationStarted) error {

	if next.Phase == PaymentDestinationInFlight {
		if next.ChannelID == event.ChannelID &&
			next.DestinationSCID == event.DestinationSCID {
			return nil
		}

		return fmt.Errorf("payment destination already bound")
	}
	if next.Phase != PaymentSourceLocked {
		return fmt.Errorf("cannot start destination from %s",
			next.Phase)
	}
	if event.ChannelID == (ID{}) || event.DestinationSCID == 0 {
		return fmt.Errorf("active destination channel required")
	}
	if next.ChannelID != event.ChannelID ||
		(next.Direction == PaymentOutgoing &&
			next.ReservedSCID != event.DestinationSCID) {
		return fmt.Errorf("payment destination changed channel")
	}
	next.DestinationSCID = event.DestinationSCID
	next.Phase = PaymentDestinationInFlight

	return nil
}

// applyPaymentDestinationSettled persists the preimage before source release.
func applyPaymentDestinationSettled(next *PaymentBridgeSnapshot,
	event *PaymentDestinationSettled) error {

	if event.Preimage.Hash() != next.PaymentHash {
		return fmt.Errorf("destination preimage mismatch")
	}
	if next.Phase == PaymentPreimageKnown ||
		next.Phase == PaymentCompleted ||
		next.Phase == PaymentNeedsIntervention {

		if next.Preimage != nil && *next.Preimage == event.Preimage {
			return nil
		}

		return fmt.Errorf("payment already has another preimage")
	}
	if next.Phase != PaymentDestinationInFlight {
		return fmt.Errorf("cannot settle destination from %s",
			next.Phase)
	}
	preimage := event.Preimage
	next.Preimage = &preimage
	next.Phase = PaymentPreimageKnown

	return nil
}

// applyPaymentSourceSettled records completion after applying the preimage.
func applyPaymentSourceSettled(next *PaymentBridgeSnapshot) error {
	if next.Phase == PaymentCompleted {
		return nil
	}
	if next.Phase != PaymentPreimageKnown {
		return fmt.Errorf("cannot settle source from %s", next.Phase)
	}
	next.Phase = PaymentCompleted

	return nil
}

// applyPaymentDestinationFailed starts source failure while no preimage exists.
func applyPaymentDestinationFailed(next *PaymentBridgeSnapshot,
	event *PaymentDestinationFailed) error {

	if next.Preimage != nil {
		return fmt.Errorf("cannot fail after preimage is known")
	}
	if next.Phase == PaymentSourceFailing || next.Phase == PaymentFailed {
		if next.Failure == event.Reason {
			return nil
		}

		return fmt.Errorf("payment already failed differently")
	}
	if next.Phase != PaymentSourceLocked &&
		next.Phase != PaymentDestinationInFlight &&
		!(next.Direction == PaymentIncoming &&
			next.Phase == PaymentRegistered) {
		return fmt.Errorf("cannot fail destination from %s", next.Phase)
	}
	if event.Reason == "" {
		return fmt.Errorf("destination failure reason required")
	}
	next.Failure = event.Reason
	next.Phase = PaymentSourceFailing

	return nil
}

// applyPaymentSourceFailed records that both payment legs failed safely.
func applyPaymentSourceFailed(next *PaymentBridgeSnapshot) error {
	if next.Phase == PaymentFailed {
		return nil
	}
	if next.Phase != PaymentSourceFailing {
		return fmt.Errorf("cannot fail source from %s", next.Phase)
	}
	next.Phase = PaymentFailed

	return nil
}

// applyPaymentInterventionRequired preserves a known preimage for recovery.
func applyPaymentInterventionRequired(next *PaymentBridgeSnapshot,
	event *PaymentInterventionRequired) error {

	if next.Preimage == nil {
		return fmt.Errorf("intervention requires known preimage")
	}
	if event.Reason == "" {
		return fmt.Errorf("intervention reason required")
	}
	if next.Phase == PaymentNeedsIntervention {
		if next.Failure == event.Reason {
			return nil
		}

		return fmt.Errorf("intervention reason changed")
	}
	if next.Phase != PaymentPreimageKnown {
		return fmt.Errorf("cannot require intervention from %s",
			next.Phase)
	}
	next.Failure = event.Reason
	next.Phase = PaymentNeedsIntervention

	return nil
}

func paymentCircuitsEqual(a, b *PaymentCircuit) bool {
	if a == nil || b == nil {
		return a == b
	}

	return *a == *b
}
