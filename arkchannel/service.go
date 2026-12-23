package arkchannel

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// ChannelEventSink records trusted local subsystem completion back into the
// durable channel state machine.
type ChannelEventSink interface {
	ApplyLocalEvent(context.Context, ID, Event) (Record, error)
}

// ActionHandlers holds the local subsystem callbacks that execute durable FSM
// actions. Callers construct Service first, pass it directly to subsystems that
// emit channel events, and register handlers with SetHandlers (or NewService).
type ActionHandlers struct {
	ConfirmBacking            func(chainhash.Hash) error
	FinishActivation          func(context.Context, ID, Terms, VTXOBinding, Backing) error          //nolint:ll
	CheckChannelActive        func(context.Context, ID, Terms, Backing) error                       //nolint:ll
	CancelChannel             func(context.Context, ID, Terms, VTXOBinding, *Backing, string) error //nolint:ll
	NegotiateChannel          func(context.Context, ID, Terms, VTXOBinding) error                   //nolint:ll
	PrepareChannelRecovery    func(context.Context, ID, Terms, VTXOBinding) error                   //nolint:ll
	ValidatePreparedOOR       func(context.Context, Terms, VTXOBinding) error                       //nolint:ll
	CommitPreparedOOR         func(context.Context, ID, Terms, VTXOBinding) error                   //nolint:ll
	AbortPreparedOOR          func(context.Context, ID, Terms, VTXOBinding, string) error           //nolint:ll
	HandoffChannel            func(wire.OutPoint) error
	MaterializeChannel        func(context.Context, ID, Terms, VTXOBinding, Backing) error //nolint:ll
	EnsureForceCloseChannel   func(wire.OutPoint) error
	NegotiateCooperativeClose func(context.Context, ID, Terms, VTXOBinding, Backing, CooperativeCloseRequest) error                   //nolint:ll
	PublishCooperativeClose   func(context.Context, ID, Terms, VTXOBinding, CooperativeClose) error                                   //nolint:ll
	FinalizeCooperativeClose  func(context.Context, ID, Terms, Backing, VTXOBinding, CooperativeCloseRequest, CooperativeClose) error //nolint:ll

	// Execute overrides per-action dispatch when set (used by tests that
	// intercept raw FSM actions directly).
	Execute func(context.Context, ID, Action) error
}

// FundingFinalizationSource reports whether lnd durably stores both initial
// commitments for an exact channel point.
type FundingFinalizationSource interface {
	FundingFinalized(context.Context, Terms, Backing) (bool, error)
}

// Service coordinates channel promotion and lifecycle events and dispatches
// durable actions directly to registered local subsystem handlers.
type Service struct {
	localParty  Party
	coordinator *Coordinator

	mu         sync.RWMutex
	hasHandler bool
	handlers   ActionHandlers
}

// eventOrigin identifies whether a fact came from this endpoint or its
// authenticated channel peer.
type eventOrigin uint8

const (
	eventOriginLocal eventOrigin = iota + 1
	eventOriginPeer
)

// ResumeFailure identifies one channel whose already-durable action could not
// be replayed during process startup.
type ResumeFailure struct {
	ChannelID ID
	Err       error
}

// ResumeFailures reports isolated per-channel replay failures after every
// resumable channel has been attempted.
type ResumeFailures struct {
	Failures []ResumeFailure
}

// Error summarizes the channels that could not resume.
func (e *ResumeFailures) Error() string {
	if e == nil || len(e.Failures) == 0 {
		return "Ark channel resume failed"
	}
	if len(e.Failures) == 1 {
		failure := e.Failures[0]

		return fmt.Sprintf("resume Ark channel %x: %v",
			failure.ChannelID[:4], failure.Err)
	}

	return fmt.Sprintf("%d Ark channels failed to resume", len(e.Failures))
}

// Unwrap exposes each underlying action failure to errors.Is and errors.As.
func (e *ResumeFailures) Unwrap() []error {
	if e == nil {
		return nil
	}

	errs := make([]error, 0, len(e.Failures))
	for _, failure := range e.Failures {
		errs = append(errs, failure.Err)
	}

	return errs
}

// NewService constructs an Ark channel coordination service. Optional handlers
// may be supplied immediately or installed later via SetHandlers once local
// subsystems have been constructed with a reference to this service.
func NewService(localParty Party, coordinator *Coordinator,
	handlers ...ActionHandlers) (*Service, error) {

	if localParty != PartyClient && localParty != PartyHub {
		return nil, fmt.Errorf("local channel party is required")
	}
	if coordinator == nil {
		return nil, fmt.Errorf("channel coordinator is required")
	}
	if len(handlers) > 1 {
		return nil, fmt.Errorf("at most one ActionHandlers may be " +
			"supplied")
	}

	service := &Service{
		localParty:  localParty,
		coordinator: coordinator,
	}
	if len(handlers) == 1 {
		if err := service.SetHandlers(handlers[0]); err != nil {
			return nil, err
		}
	}

	return service, nil
}

// Coordinator returns the underlying durable FSM coordinator.
func (s *Service) Coordinator() *Coordinator {
	return s.coordinator
}

// SetHandlers validates and installs the local subsystem action callbacks.
func (s *Service) SetHandlers(h ActionHandlers) error {
	if h.Execute == nil {
		if err := validateActionHandlers(s.localParty, h); err != nil {
			return err
		}
	}

	s.mu.Lock()
	s.handlers = h
	s.hasHandler = true
	s.mu.Unlock()

	return nil
}

func validateActionHandlers(party Party, h ActionHandlers) error {
	switch {
	case h.ConfirmBacking == nil:
		return fmt.Errorf("virtual funding activator is required")

	case h.CancelChannel == nil:
		return fmt.Errorf("funding canceler is required")

	case party == PartyClient &&
		(h.NegotiateChannel == nil || h.PrepareChannelRecovery == nil):
		return fmt.Errorf("client funding negotiator is required")

	case h.NegotiateCooperativeClose == nil ||
		h.PublishCooperativeClose == nil ||
		h.FinalizeCooperativeClose == nil:
		return fmt.Errorf("channel cooperative closer is required")

	case h.HandoffChannel == nil:
		return fmt.Errorf("channel on-chain handoff is required")

	case h.EnsureForceCloseChannel == nil:
		return fmt.Errorf("channel force closer is required")

	default:
		return nil
	}
}

func (s *Service) currentHandlers() (ActionHandlers, error) {
	s.mu.RLock()
	h, ok := s.handlers, s.hasHandler
	s.mu.RUnlock()
	if !ok {
		return ActionHandlers{}, fmt.Errorf("channel action handlers " +
			"are not configured")
	}

	return h, nil
}

// RegisterPromotion durably records an existing-VTXO channel before either
// endpoint starts native lnd funding.
func (s *Service) RegisterPromotion(ctx context.Context, terms Terms) (Record,
	error) {

	return s.coordinator.Request(ctx, terms)
}

// StartOORPreparation durably arms wallet selection before the funder asks the
// OOR actor to construct the channel-policy output.
func (s *Service) StartOORPreparation(ctx context.Context, id ID) (Record,
	error) {

	return s.ApplyLocalEvent(ctx, id, &OORPreparationStarted{})
}

// RecordPreparedOOR validates and durably attaches the exact prepared OOR
// output without executing the resulting native funding action.
func (s *Service) RecordPreparedOOR(ctx context.Context, id ID,
	binding VTXOBinding) (Record, error) {

	record, err := s.coordinator.Get(ctx, id)
	if err != nil {
		return Record{}, err
	}
	if err := s.validatePreparedOOR(
		ctx, record.Snapshot.Terms, binding,
	); err != nil {
		return Record{}, fmt.Errorf("validate prepared OOR: %w", err)
	}

	record, err = s.recordEvent(ctx, id, &BindVTXO{
		Binding: binding,
	}, eventOriginLocal)

	return record, err
}

func (s *Service) validatePreparedOOR(ctx context.Context, terms Terms,
	source VTXOBinding) error {

	if err := source.Validate(terms); err != nil {
		return err
	}
	if terms.Funder != s.localParty {
		return nil
	}
	h, err := s.currentHandlers()
	if err != nil {
		return err
	}
	if h.ValidatePreparedOOR == nil {
		return fmt.Errorf("local OOR transfer controller is " +
			"unavailable")
	}

	return h.ValidatePreparedOOR(ctx, terms, source)
}

// BindPreparedOOR records the exact prepared output before resuming native
// funding. A crash between these calls leaves the funding action replayable.
func (s *Service) BindPreparedOOR(ctx context.Context, id ID,
	binding VTXOBinding) (Record, error) {

	if _, err := s.RecordPreparedOOR(ctx, id, binding); err != nil {
		return Record{}, err
	}

	return s.ResumeChannelAction(ctx, id)
}

// PromoteVTXO registers and negotiates a channel backed by a prepared OOR
// transfer from an existing client-funded VTXO.
func (s *Service) PromoteVTXO(ctx context.Context, terms Terms,
	binding VTXOBinding) (Record, error) {

	if _, err := s.RegisterPromotion(ctx, terms); err != nil {
		return Record{}, err
	}
	if _, err := s.BindPreparedOOR(ctx, terms.ID, binding); err != nil {
		return Record{}, err
	}

	return s.coordinator.Get(ctx, terms.ID)
}

// ApplyLocalEvent records a trusted local callback before executing any
// resulting action.
func (s *Service) ApplyLocalEvent(ctx context.Context, id ID, event Event) (
	Record, error) {

	return s.applyEvent(ctx, id, event, eventOriginLocal)
}

// ApplyPeerEvent records a fact received from the authenticated channel peer
// before executing any resulting action.
func (s *Service) ApplyPeerEvent(ctx context.Context, id ID, event Event) (
	Record, error) {

	return s.applyEvent(ctx, id, event, eventOriginPeer)
}

// applyEvent validates event authority, persists the fact, and executes the
// action derived from the resulting durable state.
func (s *Service) applyEvent(ctx context.Context, id ID, event Event,
	origin eventOrigin) (Record, error) {

	if err := s.authorizeEvent(ctx, id, event, origin); err != nil {
		return Record{}, err
	}

	record, actions, err := s.coordinator.apply(
		ctx, id, event, origin == eventOriginLocal,
	)
	if err != nil {
		return Record{}, err
	}
	err = s.execute(ctx, id, actions)
	if err != nil && !errors.Is(err, ErrActionNotReady) {
		return Record{}, err
	}
	if len(actions) > 0 {
		return s.coordinator.Get(ctx, id)
	}

	return record, nil
}

// RecordLocalEvent persists a local fact without executing its resulting
// action. Paired endpoint protocols use this as a durable barrier.
func (s *Service) RecordLocalEvent(ctx context.Context, id ID, event Event) (
	Record, error) {

	return s.recordEvent(ctx, id, event, eventOriginLocal)
}

// RecordPeerEvent persists an authenticated peer fact without executing its
// resulting action. Paired protocols use this only after binding the mailbox
// identity to the channel peer.
func (s *Service) RecordPeerEvent(ctx context.Context, id ID, event Event) (
	Record, error) {

	return s.recordEvent(ctx, id, event, eventOriginPeer)
}

// recordEvent validates event authority and stores the fact without executing
// the resulting action.
func (s *Service) recordEvent(ctx context.Context, id ID, event Event,
	origin eventOrigin) (Record, error) {

	if err := s.authorizeEvent(ctx, id, event, origin); err != nil {
		return Record{}, err
	}

	record, _, err := s.coordinator.Apply(ctx, id, event)

	return record, err
}

// ResumeChannelAction executes the action implied by one already durable
// channel record.
func (s *Service) ResumeChannelAction(ctx context.Context, id ID) (Record,
	error) {

	record, actions, err := s.coordinator.Resume(ctx, id)
	if err != nil {
		return Record{}, err
	}
	if err := s.execute(ctx, id, actions); err != nil {
		return Record{}, err
	}
	if len(actions) == 0 {
		return record, nil
	}

	return s.coordinator.Get(ctx, id)
}

// RequestCooperativeClose starts a 3-of-3 OOR spend of an active channel-policy
// VTXO without materializing the unpublished lnd channel point.
func (s *Service) RequestCooperativeClose(ctx context.Context, id ID,
	request CooperativeCloseRequest) (Record, error) {

	return s.ApplyLocalEvent(
		ctx, id, &RequestCooperativeClose{
			Request: request,
		},
	)
}

// GetChannel returns the latest durable channel record without executing its
// pending action. Cross-endpoint coordinators use this after a paired barrier
// to avoid returning a stale pre-action acknowledgement.
func (s *Service) GetChannel(ctx context.Context, id ID) (Record, error) {
	return s.coordinator.Get(ctx, id)
}

// SubscribeChannelChanges wakes a caller after this channel's durable local
// progress. Subscribe before GetChannel and release the subscription on exit.
// Signals coalesce and do not replace authoritative reads or fallback replay.
func (s *Service) SubscribeChannelChanges(id ID) (<-chan struct{}, func()) {
	return s.coordinator.subscribeChannelChanges(id)
}

// ListChannels returns every channel with a remaining runtime or recovery
// obligation owned by this endpoint.
func (s *Service) ListChannels(ctx context.Context) ([]Record, error) {
	return s.coordinator.ListNonTerminal(ctx)
}

// Materialize enters the durable on-chain handoff and resumes that exact
// action on retry if a prior process stopped after persisting the transition.
func (s *Service) Materialize(ctx context.Context, id ID) (Record, error) {
	record, err := s.coordinator.Get(ctx, id)
	if err != nil {
		return Record{}, err
	}
	if record.Snapshot.Phase == PhaseMaterializing {
		return s.ResumeChannelAction(ctx, id)
	}

	return s.ApplyLocalEvent(ctx, id, &Materialize{})
}

// ObserveFundingFinalized records lnd's existing pending-open notification by
// its durable channel point. A missed notification can be recovered through
// ReconcileFunding.
func (s *Service) ObserveFundingFinalized(ctx context.Context,
	channelPoint wire.OutPoint) (Record, error) {

	record, err := s.coordinator.FindByChannelPoint(ctx, channelPoint)
	if err != nil {
		return Record{}, err
	}

	return s.ApplyLocalEvent(
		ctx, record.Snapshot.Terms.ID, &FundingFinalized{
			Party: s.localParty,
		},
	)
}

// ReconcileFunding repairs missed pending-open notifications from lnd's
// authoritative channel database.
func (s *Service) ReconcileFunding(ctx context.Context,
	source FundingFinalizationSource) error {

	if source == nil {
		return fmt.Errorf("funding finalization source is required")
	}
	records, err := s.coordinator.ListNonTerminal(ctx)
	if err != nil {
		return err
	}
	for _, record := range records {
		snapshot := record.Snapshot
		if snapshot.Backing == nil ||
			partyFinalized(snapshot, s.localParty) ||
			snapshot.Phase == PhaseCancelling ||
			snapshot.Phase == PhaseFailed {

			continue
		}
		finalized, err := source.FundingFinalized(
			ctx, snapshot.Terms, *snapshot.Backing,
		)
		if err != nil {
			return err
		}
		if !finalized {
			continue
		}
		if _, err := s.ApplyLocalEvent(
			ctx, snapshot.Terms.ID, &FundingFinalized{
				Party: s.localParty,
			},
		); err != nil {
			return err
		}
	}

	return nil
}

// authorizeEvent enforces which authenticated side owns every event class.
// Cryptographically complete artifacts still need an origin because the
// origin controls when a local side effect becomes replayable.
func (s *Service) authorizeEvent(ctx context.Context, id ID, event Event,
	origin eventOrigin) error {

	if event == nil {
		return fmt.Errorf("channel event is required")
	}
	record, err := s.coordinator.Get(ctx, id)
	if err != nil {
		return err
	}
	terms := record.Snapshot.Terms

	switch event := event.(type) {
	case *OORPreparationStarted, *BindVTXO, *BackingSigned,
		*OORFinalized, *OORAborted, *OORUnresolved:
		return s.requireOriginParty(origin, terms.Funder, event)

	case *FundingFinalized:
		return s.requireOriginParty(origin, event.Party, event)

	case *RecoveryPackageInstalled:
		return s.requireOriginParty(origin, event.Party, event)

	case *CooperativeClosePublished:
		signed := record.Snapshot.CooperativeClose
		if origin == eventOriginLocal {
			if s.localParty == PartyHub && (signed == nil ||
				signed.Proposal.HubOutput <= 0) {
				return fmt.Errorf("no hub payout to observe")
			}

			return nil
		}
		if signed == nil || signed.Proposal.HubOutput != 0 {
			return fmt.Errorf("hub payout requires local evidence")
		}

		return s.requireOriginParty(origin, PartyClient, event)

	case *RequestCooperativeClose, *CooperativeCloseReady,
		*CooperativeCloseAborted:
		return s.requireOriginParty(origin, PartyClient, event)

	case *CooperativeCloseFailed:
		// Only the client runs the close OOR, so only its own session
		// can prove the failure. A peer's claim is not evidence.
		if origin != eventOriginLocal {
			return fmt.Errorf("%T requires local OOR evidence",
				event)
		}

		return s.requireOriginParty(origin, PartyClient, event)

	case *ExpirePrePONR, *FundingCanceled, *ChannelActive, *Materialize,
		*SourceExpiring, *CooperativeCloseSigned,
		*CooperativeCloseFinalized, *CooperativeCloseObserved,
		*SourceSpent, *BackingPublished, *BackingObserved,
		*ChannelClosed, *Fail:

		if origin != eventOriginLocal {
			return fmt.Errorf("%T requires local subsystem "+
				"evidence", event)
		}

		return nil

	default:
		return fmt.Errorf("unknown channel event %T", event)
	}
}

// requireOriginParty verifies that an event came from the side whose evidence
// it claims to carry.
func (s *Service) requireOriginParty(origin eventOrigin, expected Party,
	event Event) error {

	actual := s.localParty
	if origin == eventOriginPeer {
		actual = otherParty(s.localParty)
	}
	if actual != expected {
		return fmt.Errorf("%T from %s cannot assert %s evidence", event,
			actual, expected)
	}

	return nil
}

// otherParty returns the only authenticated counterparty for one endpoint.
func otherParty(local Party) Party {
	if local == PartyClient {
		return PartyHub
	}

	return PartyClient
}

// partyFinalized reports the local acknowledgement stored in one snapshot.
func partyFinalized(snapshot Snapshot, party Party) bool {
	switch party {
	case PartyClient:
		return snapshot.ClientFinalized

	case PartyHub:
		return snapshot.HubFinalized

	default:
		return false
	}
}

// Resume replays side effects implied by all resumable durable records.
func (s *Service) Resume(ctx context.Context) error {
	work, err := s.coordinator.ResumeAll(ctx)
	if err != nil {
		return err
	}
	failures := make([]ResumeFailure, 0)
	for _, item := range work {
		id := item.Record.Snapshot.Terms.ID
		if err := s.executeAction(ctx, id, item.Action); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failures = append(failures, ResumeFailure{
				ChannelID: id,
				Err:       err,
			})
		}
	}
	if len(failures) > 0 {
		return &ResumeFailures{Failures: failures}
	}

	return nil
}

// execute performs already-durable actions in order.
func (s *Service) execute(ctx context.Context, id ID, actions []Action) error {
	for _, action := range actions {
		if err := s.executeAction(ctx, id, action); err != nil {
			return err
		}
	}

	return nil
}

// executeAction dispatches one already-durable action without interpreting lnd
// channel or payment state.
func (s *Service) executeAction(ctx context.Context, id ID,
	action Action) error {

	h, err := s.currentHandlers()
	if err != nil {
		return err
	}
	if h.Execute != nil {
		return h.Execute(ctx, id, action)
	}

	switch action := action.(type) {
	case *NegotiateFunding:
		if h.NegotiateChannel == nil {
			return nil
		}

		return h.NegotiateChannel(ctx, id, action.Terms, action.Source)

	case *CommitOOR:
		if action.Terms.Funder != s.localParty {
			return nil
		}
		if h.CommitPreparedOOR == nil {
			return fmt.Errorf("local OOR transfer controller is " +
				"unavailable")
		}

		err := h.CommitPreparedOOR(ctx, id, action.Terms, action.Source)
		if !errors.Is(err, ErrOORPostPONRFailure) {
			return err
		}

		// The outcome is already recorded. A replay re-observes the
		// session and still fails, so the resume worker keeps retrying
		// at debug level until an incoming self-transfer resolves it.
		if action.Unresolved {
			return fmt.Errorf("funding OOR outcome awaiting "+
				"resolution: %w", err)
		}

		// Record the unknown outcome without executing the pending
		// action again, then report the failure this one time.
		_, recordErr := s.recordEvent(ctx, id, &OORUnresolved{
			SessionID: action.Source.OORSessionID,
		}, eventOriginLocal)

		return errors.Join(err, recordErr)

	case *PrepareRecovery:
		if h.PrepareChannelRecovery == nil {
			return nil
		}

		return h.PrepareChannelRecovery(
			ctx, id, action.Terms, action.Source,
		)

	case *AbortOOR:
		if action.Terms.Funder != s.localParty {
			return nil
		}
		if h.AbortPreparedOOR == nil {
			return fmt.Errorf("local OOR transfer controller is " +
				"unavailable")
		}

		return h.AbortPreparedOOR(
			ctx, id, action.Terms, action.Source, action.Reason,
		)

	case *ActivateChannel:
		err := h.ConfirmBacking(action.Backing.ChannelPoint.Hash)
		if err != nil {
			return err
		}

		// The endpoint that did not fund the channel has no barrier to
		// replay. It checks once whether its own link is active and
		// returns a retryable error otherwise, so a reply lost to the
		// funder cannot leave it Activating, and a link that stays
		// down cannot hold the row's worker from a newer action.
		if action.Terms.Funder != s.localParty {
			if h.CheckChannelActive == nil {
				return nil
			}

			return h.CheckChannelActive(
				ctx, id, action.Terms, action.Backing,
			)
		}
		if h.FinishActivation == nil {
			return nil
		}

		// The funder tells its peer that the OOR finalized and waits
		// for both links here rather than in the funding call, so a
		// restart or an expired caller resumes the same barrier.
		return h.FinishActivation(
			ctx, id, action.Terms, action.Source, action.Backing,
		)

	case *CancelFunding:
		return h.CancelChannel(
			ctx, id, action.Terms, action.Source, action.Backing,
			action.Reason,
		)

	case *PublishChannel:
		if err := h.ConfirmBacking(
			action.Backing.ChannelPoint.Hash,
		); err != nil {
			return err
		}
		if err := h.HandoffChannel(
			action.Backing.ChannelPoint,
		); err != nil {
			return err
		}
		if h.MaterializeChannel == nil {
			return fmt.Errorf("channel materializer is unavailable")
		}

		return h.MaterializeChannel(
			ctx, id, action.Terms, action.Source, action.Backing,
		)

	case *ForceCloseChannel:
		return h.EnsureForceCloseChannel(action.Backing.ChannelPoint)

	case *NegotiateCooperativeClose:
		return h.NegotiateCooperativeClose(
			ctx, id, action.Terms, action.Source, action.Backing,
			action.Request,
		)

	case *PublishCooperativeClose:
		return h.PublishCooperativeClose(
			ctx, id, action.Terms, action.Source, action.Close,
		)

	case *FinalizeCooperativeClose:
		return h.FinalizeCooperativeClose(
			ctx, id, action.Terms, action.Backing, action.Source,
			action.Request, action.Close,
		)

	default:
		return fmt.Errorf("unknown Ark channel action %T", action)
	}
}
