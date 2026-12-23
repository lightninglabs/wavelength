package lnruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwire"
)

const (
	// unsignedCloseDrainTimeout bounds preparation during daemon-owned
	// replay as well as RPCs without a deadline. It is not a lease on a
	// signed payout.
	unsignedCloseDrainTimeout = time.Minute

	// unsignedCloseAbortTimeout limits cleanup independently of an expired
	// caller.
	unsignedCloseAbortTimeout = 10 * time.Second
)

// ErrCooperativeCloseRejected marks a hub refusal to sign that a retry of the
// same proposal cannot change. The peer RPC reports it as FailedPrecondition
// so the client aborts the close instead of keeping both links quiesced.
var ErrCooperativeCloseRejected = errors.New("hub rejected cooperative close")

// rejectCooperativeClose marks err as a definitive hub refusal.
func rejectCooperativeClose(err error) error {
	return fmt.Errorf("%w: %w", ErrCooperativeCloseRejected, err)
}

// CooperativeCloseStateSink is the durable barrier surface needed to store an
// irreversible artifact at both endpoints before either executes the action it
// implies.
type CooperativeCloseStateSink interface {
	arkchannel.ChannelEventSink

	ApplyPeerEvent(context.Context, arkchannel.ID,
		arkchannel.Event) (arkchannel.Record, error)

	RequestCooperativeClose(context.Context, arkchannel.ID,
		arkchannel.CooperativeCloseRequest) (arkchannel.Record, error)

	RecordLocalEvent(context.Context, arkchannel.ID,
		arkchannel.Event) (arkchannel.Record, error)

	RecordPeerEvent(context.Context, arkchannel.ID,
		arkchannel.Event) (arkchannel.Record, error)

	ResumeChannelAction(context.Context,
		arkchannel.ID) (arkchannel.Record, error)

	GetChannel(context.Context, arkchannel.ID) (arkchannel.Record, error)
}

// ProcessCooperativeClosePeer is the one-way authenticated session driven by
// the client. The hub never calls back into the client's mailbox while a
// request is in flight.
type ProcessCooperativeClosePeer interface {
	GetCooperativeCloseTerms(context.Context, arkchannel.ID,
		[]byte) (arkchannel.CooperativeCloseRequest, error)

	CompleteCooperativeClose(context.Context, arkchannel.ID,
		arkchannel.Terms, arkchannel.VTXOBinding,
		arkchannel.CooperativeCloseRequest,
		arkchannel.CooperativeCloseProposal) (
		arkchannel.CooperativeClose, error)

	ConfirmCooperativeClose(context.Context, arkchannel.ID,
		chainhash.Hash) error

	PublishCooperativeClose(context.Context, arkchannel.ID,
		chainhash.Hash) (chainhash.Hash, error)

	AbortCooperativeClose(context.Context, arkchannel.ID) error
}

// cooperativeCloseOperationLock serializes public and peer operations per
// channel while allowing unrelated channels to make progress concurrently.
type cooperativeCloseOperationLock struct {
	mu    sync.Mutex
	locks map[arkchannel.ID]*cooperativeCloseOperation
}

// cooperativeCloseOperation is one channel's close lock. sem holds a token
// while an action runs; it is a channel rather than a mutex so a waiter can
// give up when its context ends. A close action can hold the lock across a wait
// on the operator, and a caller queued behind it must not hang past its own
// deadline.
type cooperativeCloseOperation struct {
	sem  chan struct{}
	refs uint32
}

// lockAction takes the channel's close lock for one durable action and returns
// the row read under it. The unlock function is nil when the row is no longer
// in a phase that derives the action. A resume worker and a user call can both
// derive the same action; the one that waited behind the other must not act
// on a phase that has since moved on, for example quiesce a link the first
// one already restored by aborting the close.
func (l *cooperativeCloseOperationLock) lockAction(ctx context.Context,
	sink CooperativeCloseStateSink, id arkchannel.ID,
	phases ...arkchannel.Phase) (arkchannel.Record, func(), error) {

	unlock, err := l.lock(ctx, id)
	if err != nil {
		return arkchannel.Record{}, nil, err
	}
	record, err := sink.GetChannel(ctx, id)
	if err != nil {
		unlock()

		return arkchannel.Record{}, nil, err
	}
	if !slices.Contains(phases, record.Snapshot.Phase) {
		unlock()

		return record, nil, nil
	}

	return record, unlock, nil
}

// lock takes the channel's close lock, or returns the context's error if ctx
// ends first. The returned function releases it.
func (l *cooperativeCloseOperationLock) lock(ctx context.Context,
	id arkchannel.ID) (func(), error) {

	l.mu.Lock()
	if l.locks == nil {
		l.locks = make(map[arkchannel.ID]*cooperativeCloseOperation)
	}
	op := l.locks[id]
	if op == nil {
		op = &cooperativeCloseOperation{sem: make(chan struct{}, 1)}
		l.locks[id] = op
	}
	op.refs++
	l.mu.Unlock()

	select {
	case op.sem <- struct{}{}:
		return func() {
			<-op.sem
			l.release(id, op)
		}, nil

	case <-ctx.Done():
		l.release(id, op)

		return nil, fmt.Errorf("wait for cooperative close lock: %w",
			ctx.Err())
	}
}

// release drops one reference to a channel's lock entry and forgets the entry
// once nothing holds or waits for it.
func (l *cooperativeCloseOperationLock) release(id arkchannel.ID,
	op *cooperativeCloseOperation) {

	l.mu.Lock()
	defer l.mu.Unlock()

	op.refs--
	if op.refs == 0 {
		delete(l.locks, id)
	}
}

// coopCloseEndpoint owns the local lnd runtime, signing key, and durable state
// sink shared by client and hub cooperative-close processes.
type coopCloseEndpoint struct {
	party            arkchannel.Party
	runtime          *Runtime
	signer           input.Signer
	keyDesc          keychain.KeyDescriptor
	validateDelivery func(context.Context, arkchannel.ID, []byte) error
	validateOutputs  func(arkchannel.CooperativeCloseProposal) error
	sink             CooperativeCloseStateSink
}

func (e *coopCloseEndpoint) stateSink() (CooperativeCloseStateSink, error) {
	if e.sink == nil {
		return nil, fmt.Errorf("cooperative close event sink is not " +
			"bound")
	}

	return e.sink, nil
}

// GetChannel returns this endpoint's latest durable close facts.
func (e *coopCloseEndpoint) GetChannel(ctx context.Context, id arkchannel.ID) (
	arkchannel.Record, error) {

	sink, err := e.stateSink()
	if err != nil {
		return arkchannel.Record{}, err
	}

	return sink.GetChannel(ctx, id)
}

func (e *coopCloseEndpoint) checkOutputs(
	proposal arkchannel.CooperativeCloseProposal) error {

	if e.validateOutputs == nil {
		return nil
	}

	return e.validateOutputs(proposal)
}

// quiesce returns this endpoint's authoritative clean lnd state after
// validating the channel identity, persisted close request, and delivery key.
func (e *coopCloseEndpoint) quiesce(ctx context.Context, id arkchannel.ID,
	terms arkchannel.Terms, source arkchannel.VTXOBinding,
	backing arkchannel.Backing,
	request arkchannel.CooperativeCloseRequest) (CleanChannelState, error) {

	if err := validateCooperativeCloseChannel(
		id, terms, source, backing,
	); err != nil {
		return CleanChannelState{}, err
	}
	record, err := e.GetChannel(ctx, id)
	if err != nil {
		return CleanChannelState{}, err
	}
	if err := validateLocalCooperativeClose(
		record, terms, source, backing, request,
	); err != nil {
		return CleanChannelState{}, err
	}
	if record.Snapshot.CooperativeClose == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(
			ctx, unsignedCloseDrainTimeout,
		)
		defer cancel()
	}
	script := request.ClientDeliveryScript
	if e.party == arkchannel.PartyHub {
		script = request.HubDeliveryScript
	}
	if err := e.validateDelivery(ctx, id, script); err != nil {
		return CleanChannelState{}, fmt.Errorf("validate %s "+
			"cooperative close payout: %w", e.party, err)
	}
	state, err := e.runtime.quiesceChannel(ctx, backing.ChannelPoint, true)
	if err != nil {
		return CleanChannelState{}, err
	}
	if err := validateCleanChannelState(
		e.party, terms, backing, state,
	); err != nil {
		return CleanChannelState{}, err
	}

	return state, nil
}

// resumeAbortedClose releases only the external hold after an unsigned abort.
func (e *coopCloseEndpoint) resumeAbortedClose(ctx context.Context,
	id arkchannel.ID, backing arkchannel.Backing) error {

	r := e.runtime
	r.linkMu.Lock()
	defer r.linkMu.Unlock()

	record, err := e.GetChannel(ctx, id)
	if err != nil {
		return err
	}
	s := record.Snapshot
	if s.Phase != arkchannel.PhaseActive || s.CooperativeClose != nil ||
		s.CooperativeCloseRequest != nil || s.Backing == nil ||
		s.Backing.ChannelPoint != backing.ChannelPoint {
		return fmt.Errorf("channel no longer has an unsigned abort")
	}
	link, err := r.switcher.GetLink(
		lnwire.NewChanIDFromOutPoint(backing.ChannelPoint),
	)
	if errors.Is(err, htlcswitch.ErrChannelLinkNotFound) {
		return nil
	}
	if err != nil {
		return err
	}

	_, err = setExternalCloseHold(link, false)

	return err
}

func (e *coopCloseEndpoint) finalize(terms arkchannel.Terms,
	backing arkchannel.Backing, source arkchannel.VTXOBinding,
	request arkchannel.CooperativeCloseRequest,
	settlement arkchannel.CooperativeClose) error {

	if err := settlement.Validate(terms, source, request); err != nil {
		return err
	}
	settled := settlement.Proposal.ClientBalance
	if e.party == arkchannel.PartyHub {
		settled = settlement.Proposal.HubBalance
	}

	return e.runtime.FinalizeExternalCooperativeClose(
		backing.ChannelPoint, settlement.TxID, settled,
		request.Initiator == e.party,
	)
}

// ClientCooperativeCloseConfig contains the client-owned dependencies for an
// in-Ark 3-of-3 OOR close.
type ClientCooperativeCloseConfig struct {
	Runtime          *Runtime
	Sink             CooperativeCloseStateSink
	Peer             ProcessCooperativeClosePeer
	Settle           func(context.Context, arkchannel.ID, arkchannel.Terms, arkchannel.VTXOBinding, arkchannel.CooperativeCloseRequest, arkchannel.CooperativeClose) error //nolint:ll
	Delivery         func(context.Context, arkchannel.ID) ([]byte, error)
	ValidateDelivery func(context.Context, arkchannel.ID, []byte) error
	ValidateOutputs  func(arkchannel.CooperativeCloseProposal) error

	// OutputFloor returns the smallest VTXO the operator accepts. The
	// client tops the hub's payout up to it.
	OutputFloor func() (btcutil.Amount, error)
}

// ClientCooperativeCloseProcess drives an in-Ark OOR close from the client.
type ClientCooperativeCloseProcess struct {
	coopCloseEndpoint

	peer     ProcessCooperativeClosePeer
	settle   func(context.Context, arkchannel.ID, arkchannel.Terms, arkchannel.VTXOBinding, arkchannel.CooperativeCloseRequest, arkchannel.CooperativeClose) error //nolint:ll
	delivery func(context.Context, arkchannel.ID) ([]byte, error)
	floor    func() (btcutil.Amount, error)

	locks cooperativeCloseOperationLock
}

// NewClientCooperativeCloseProcess constructs the client-owned close process.
func NewClientCooperativeCloseProcess(cfg ClientCooperativeCloseConfig) (
	*ClientCooperativeCloseProcess, error) {

	if cfg.Runtime == nil {
		return nil, fmt.Errorf("native lnd runtime is required")
	}
	if cfg.Sink == nil {
		return nil, fmt.Errorf("cooperative close state sink is " +
			"required")
	}
	if cfg.Peer == nil {
		return nil, fmt.Errorf("cooperative close peer is required")
	}
	if cfg.Settle == nil {
		return nil, fmt.Errorf("client cooperative close publisher " +
			"is required")
	}
	if cfg.Delivery == nil || cfg.ValidateDelivery == nil {
		return nil, fmt.Errorf("client cooperative close delivery " +
			"callbacks are required")
	}
	if cfg.OutputFloor == nil {
		return nil, fmt.Errorf("client cooperative close output " +
			"floor is required")
	}

	return &ClientCooperativeCloseProcess{
		coopCloseEndpoint: coopCloseEndpoint{
			party:            arkchannel.PartyClient,
			runtime:          cfg.Runtime,
			validateDelivery: cfg.ValidateDelivery,
			validateOutputs:  cfg.ValidateOutputs,
			sink:             cfg.Sink,
		},
		peer:     cfg.Peer,
		settle:   cfg.Settle,
		delivery: cfg.Delivery,
		floor:    cfg.OutputFloor,
	}, nil
}

// RequestCooperativeClose quotes the payout destinations and stores them before
// either link quiesces. Repeating the request resumes the same OOR.
func (p *ClientCooperativeCloseProcess) RequestCooperativeClose(
	ctx context.Context, id arkchannel.ID) (arkchannel.Record, error) {

	service, err := p.stateSink()
	if err != nil {
		return arkchannel.Record{}, err
	}
	record, err := p.recordCloseRequest(ctx, service, id)
	if err != nil {
		return arkchannel.Record{}, err
	}
	if record.Snapshot.Phase == arkchannel.PhaseClosed &&
		record.Snapshot.CooperativeClose != nil {
		return record, nil
	}

	// Each close action takes the lock itself, as it does when a resume
	// worker runs it, so the request does not hold it here.
	return service.ResumeChannelAction(ctx, id)
}

// recordCloseRequest quotes and stores the payout destinations once under the
// channel's close lock.
func (p *ClientCooperativeCloseProcess) recordCloseRequest(ctx context.Context,
	service CooperativeCloseStateSink, id arkchannel.ID) (arkchannel.Record,
	error) {

	unlock, err := p.locks.lock(ctx, id)
	if err != nil {
		return arkchannel.Record{}, err
	}
	defer unlock()

	record, err := service.GetChannel(ctx, id)
	if err != nil {
		return arkchannel.Record{}, err
	}
	if record.Snapshot.CooperativeCloseRequest != nil {
		return record, nil
	}
	clientScript, err := p.delivery(ctx, id)
	if err != nil {
		return arkchannel.Record{}, fmt.Errorf("allocate client close "+
			"delivery: %w", err)
	}
	request, err := p.peer.GetCooperativeCloseTerms(ctx, id, clientScript)
	if err != nil {
		return arkchannel.Record{}, err
	}
	if !bytes.Equal(request.ClientDeliveryScript, clientScript) {
		return arkchannel.Record{}, fmt.Errorf("hub changed client " +
			"cooperative close terms")
	}

	// Store the floor with the request. Every replay must rebuild the same
	// payout, even if the operator's terms change in between.
	request.HubOutputFloor, err = p.floor()
	if err != nil {
		return arkchannel.Record{}, err
	}

	return service.RecordLocalEvent(
		ctx, id, &arkchannel.RequestCooperativeClose{
			Request: request,
		},
	)
}

// NegotiateCooperativeClose quiesces both endpoints, reconciles their native
// lnd state, and completes the two-database hub-authorization barrier.
func (p *ClientCooperativeCloseProcess) NegotiateCooperativeClose(
	ctx context.Context, id arkchannel.ID, terms arkchannel.Terms,
	source arkchannel.VTXOBinding, backing arkchannel.Backing,
	request arkchannel.CooperativeCloseRequest) error {

	service, err := p.stateSink()
	if err != nil {
		return err
	}
	localRecord, unlock, err := p.locks.lockAction(
		ctx, service, id, arkchannel.PhaseCoopClosing,
	)
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()

	settlement := localRecord.Snapshot.CooperativeClose
	if settlement == nil {
		localState, err := p.quiesce(
			ctx, id, terms, source, backing, request,
		)
		if err != nil {
			return p.abort(ctx, id, backing, err)
		}
		clientBalance, hubBalance := mapCleanBalances(
			arkchannel.PartyClient, localState,
		)
		template, err := arkchannel.NewCooperativeCloseTemplate(
			terms, source, request, clientBalance, hubBalance,
			localState.CommitmentHeight,
		)
		if err != nil {
			return p.abort(ctx, id, backing, err)
		}
		proposal := template.Proposal()
		if err := p.checkOutputs(proposal); err != nil {
			return p.abort(ctx, id, backing, err)
		}
		completed, err := p.peer.CompleteCooperativeClose(
			ctx, id, terms, source, request, proposal,
		)
		if fundingRPCErrorIsDefinitive(err) {

			// The hub refused this proposal, so a replay would
			// only repeat the refusal. The hub refuses the abort
			// if it ever stored a signature, so a signed close
			// stays signed.
			return p.abort(
				ctx, id, backing, fmt.Errorf("hub complete "+
					"cooperative close: %w", err),
			)
		}
		if err != nil {

			// The hub may have stored the signed transaction before
			// its response was lost. Keep both links quiesced for
			// replay.
			return fmt.Errorf("hub complete cooperative close: %w",
				err)
		}
		if !cooperativeCloseProposalsEqual(
			completed.Proposal, proposal,
		) {
			return fmt.Errorf("hub authorized a different close " +
				"proposal")
		}
		settlement = &completed
	}
	if err := settlement.Validate(terms, source, request); err != nil {
		return fmt.Errorf("validate hub cooperative close: %w", err)
	}
	if _, err := service.RecordLocalEvent(
		ctx, id, &arkchannel.CooperativeCloseSigned{
			Close: settlement.Clone(),
		},
	); err != nil {
		return err
	}
	receipt := settlement.AuthorizationReceipt()
	if err := p.peer.ConfirmCooperativeClose(ctx, id, receipt); err != nil {
		return err
	}
	if _, err := service.RecordLocalEvent(
		ctx, id, &arkchannel.CooperativeCloseReady{
			Receipt: receipt,
		},
	); err != nil {
		return err
	}

	return p.publishAndFinalize(
		ctx, id, terms, backing, source, request, settlement.Clone(),
	)
}

// PublishCooperativeClose resumes a client that crashed after both databases
// stored the hub authorization but before ordinary OOR settlement completed.
func (p *ClientCooperativeCloseProcess) PublishCooperativeClose(
	ctx context.Context, id arkchannel.ID, terms arkchannel.Terms,
	source arkchannel.VTXOBinding,
	settlement arkchannel.CooperativeClose) error {

	service, err := p.stateSink()
	if err != nil {
		return err
	}
	record, unlock, err := p.locks.lockAction(
		ctx, service, id, arkchannel.PhaseCoopCloseSigned,
		arkchannel.PhaseClosed,
	)
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()

	snapshot := record.Snapshot
	if snapshot.Source == nil || snapshot.Backing == nil ||
		snapshot.CooperativeCloseRequest == nil {
		return fmt.Errorf("client cooperative close artifacts are " +
			"incomplete")
	}
	if snapshot.Phase == arkchannel.PhaseClosed {
		if snapshot.CooperativeClose == nil ||
			snapshot.CooperativeClose.TxID != settlement.TxID {
			return fmt.Errorf("client archived close does not " +
				"match finalized settlement")
		}
		request := *snapshot.CooperativeCloseRequest
		if err := settlement.Validate(
			snapshot.Terms, *snapshot.Source, request,
		); err != nil {
			return fmt.Errorf("validate client archived close: %w",
				err)
		}
		if settlement.Proposal.ClientOutput == 0 {
			return nil
		}

		return p.validateDelivery(ctx, id, request.ClientDeliveryScript)
	}

	return p.publishAndFinalize(
		ctx, id, terms, *record.Snapshot.Backing, source,
		*record.Snapshot.CooperativeCloseRequest, settlement,
	)
}

// FinalizeCooperativeClose resumes local archival after OOR finalization was
// already recorded by the durable channel FSM.
func (p *ClientCooperativeCloseProcess) FinalizeCooperativeClose(
	ctx context.Context, id arkchannel.ID, terms arkchannel.Terms,
	backing arkchannel.Backing, source arkchannel.VTXOBinding,
	request arkchannel.CooperativeCloseRequest,
	settlement arkchannel.CooperativeClose) error {

	service, err := p.stateSink()
	if err != nil {
		return err
	}
	_, unlock, err := p.locks.lockAction(
		ctx, service, id, arkchannel.PhaseCoopClosePublished,
	)
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()

	return p.finalizePublishedClose(
		ctx, id, terms, backing, source, request, settlement,
	)
}

func (p *ClientCooperativeCloseProcess) publishAndFinalize(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms, backing arkchannel.Backing,
	source arkchannel.VTXOBinding,
	request arkchannel.CooperativeCloseRequest,
	settlement arkchannel.CooperativeClose) error {

	state, err := p.quiesce(ctx, id, terms, source, backing, request)
	if err != nil {
		return fmt.Errorf("revalidate cooperative close state: %w", err)
	}
	if err := validateCooperativeCloseState(
		arkchannel.PartyClient, state, settlement.Proposal,
	); err != nil {
		return fmt.Errorf("revalidate signed cooperative close: %w",
			err)
	}
	service, err := p.stateSink()
	if err != nil {
		return err
	}
	err = p.settle(ctx, id, terms, source, request, settlement)
	if errors.Is(err, arkchannel.ErrCooperativeCloseFailedPrePONR) {
		// The fixed close session failed before its point of no
		// return, so it can never settle and the channel VTXO is
		// unspent. Fall back to force close now rather than wait for
		// the source batch to near expiry.
		_, err = service.ApplyLocalEvent(
			ctx, id, &arkchannel.CooperativeCloseFailed{
				TxID: settlement.TxID,
			},
		)

		return err
	}
	if err != nil {
		return err
	}
	record, err := service.RecordLocalEvent(
		ctx, id, &arkchannel.CooperativeClosePublished{
			TxID: settlement.TxID,
		},
	)
	if err != nil {
		return err
	}
	if record.Snapshot.Phase != arkchannel.PhaseCoopClosePublished {
		return fmt.Errorf("cannot archive cooperative close from %s",
			record.Snapshot.Phase)
	}

	return p.finalizePublishedClose(
		ctx, id, terms, backing, source, request, settlement,
	)
}

func (p *ClientCooperativeCloseProcess) finalizePublishedClose(
	ctx context.Context, id arkchannel.ID, terms arkchannel.Terms,
	backing arkchannel.Backing, source arkchannel.VTXOBinding,
	request arkchannel.CooperativeCloseRequest,
	settlement arkchannel.CooperativeClose) error {

	txID, err := p.peer.PublishCooperativeClose(ctx, id, settlement.TxID)
	if err != nil {
		return err
	}
	if txID != settlement.TxID {
		return fmt.Errorf("hub observed another cooperative close")
	}
	if err := p.finalize(
		terms, backing, source, request, settlement,
	); err != nil {
		return err
	}
	service, err := p.stateSink()
	if err != nil {
		return err
	}
	_, err = service.RecordLocalEvent(
		ctx, id, &arkchannel.CooperativeCloseFinalized{},
	)

	return err
}

func (p *ClientCooperativeCloseProcess) abort(ctx context.Context,
	id arkchannel.ID, backing arkchannel.Backing, cause error) error {

	ctx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), unsignedCloseAbortTimeout,
	)
	defer cancel()

	remoteErr := p.peer.AbortCooperativeClose(ctx, id)
	if remoteErr != nil {
		return errors.Join(cause, remoteErr)
	}
	service, serviceErr := p.stateSink()
	if serviceErr == nil {
		_, serviceErr = service.RecordLocalEvent(
			ctx, id, &arkchannel.CooperativeCloseAborted{},
		)
	}
	if serviceErr == nil {
		serviceErr = p.resumeAbortedClose(ctx, id, backing)
	}

	return errors.Join(cause, remoteErr, serviceErr)
}

// HubCooperativeCloseConfig contains the hub-owned dependencies for an in-Ark
// 3-of-3 OOR close.
type HubCooperativeCloseConfig struct {
	Runtime          *Runtime
	Sink             CooperativeCloseStateSink
	Signer           input.Signer
	KeyDesc          keychain.KeyDescriptor
	Delivery         func(context.Context, arkchannel.ID) ([]byte, error)
	ValidateDelivery func(context.Context, arkchannel.ID, []byte) error
	ValidateOutputs  func(arkchannel.CooperativeCloseProposal) error
	ObserveOOR       func(context.Context, wire.OutPoint) (bool, error)
	DefendOOR        func(context.Context, wire.OutPoint) error

	// Settled runs once the hub has its payout and before the channel is
	// recorded as closed. An error keeps the close pending, and a retry or
	// a restart then runs it again, so it must be idempotent. It is
	// optional.
	Settled func(context.Context, arkchannel.ID,
		arkchannel.CooperativeClose) error
}

// HubCooperativeCloseProcess owns the operator endpoint's local close actions.
type HubCooperativeCloseProcess struct {
	coopCloseEndpoint

	delivery   func(context.Context, arkchannel.ID) ([]byte, error)
	observeOOR func(context.Context, wire.OutPoint) (bool, error)
	defendOOR  func(context.Context, wire.OutPoint) error
	settled    func(context.Context, arkchannel.ID,
		arkchannel.CooperativeClose) error

	locks cooperativeCloseOperationLock
}

// NewHubCooperativeCloseProcess constructs the hub-owned close process.
func NewHubCooperativeCloseProcess(cfg HubCooperativeCloseConfig) (
	*HubCooperativeCloseProcess, error) {

	if cfg.Runtime == nil {
		return nil, fmt.Errorf("native lnd runtime is required")
	}
	if cfg.Sink == nil {
		return nil, fmt.Errorf("cooperative close state sink is " +
			"required")
	}
	if cfg.Signer == nil || cfg.KeyDesc.PubKey == nil {
		return nil, fmt.Errorf("hub cooperative close signer and Ark " +
			"key are required")
	}
	if cfg.Delivery == nil || cfg.ValidateDelivery == nil {
		return nil, fmt.Errorf("hub cooperative close delivery " +
			"callbacks are required")
	}
	if cfg.ObserveOOR == nil || cfg.DefendOOR == nil {
		return nil, fmt.Errorf("hub cooperative close observer and " +
			"defender are required")
	}

	return &HubCooperativeCloseProcess{
		coopCloseEndpoint: coopCloseEndpoint{
			party:            arkchannel.PartyHub,
			runtime:          cfg.Runtime,
			signer:           cfg.Signer,
			keyDesc:          cfg.KeyDesc,
			validateDelivery: cfg.ValidateDelivery,
			validateOutputs:  cfg.ValidateOutputs,
			sink:             cfg.Sink,
		},
		delivery:   cfg.Delivery,
		observeOOR: cfg.ObserveOOR,
		defendOOR:  cfg.DefendOOR,
		settled:    cfg.Settled,
	}, nil
}

// GetCooperativeCloseTerms quotes payout destinations without quiescing.
func (p *HubCooperativeCloseProcess) GetCooperativeCloseTerms(
	ctx context.Context, id arkchannel.ID, clientScript []byte) (
	arkchannel.CooperativeCloseRequest, error) {

	hubScript, err := p.delivery(ctx, id)
	if err != nil {
		return arkchannel.CooperativeCloseRequest{}, err
	}
	request := arkchannel.CooperativeCloseRequest{
		Initiator:            arkchannel.PartyClient,
		ClientDeliveryScript: bytes.Clone(clientScript),
		HubDeliveryScript:    bytes.Clone(hubScript),
	}

	return request, request.Validate()
}

// CompleteCooperativeClose verifies clean lnd state, signs both the source
// checkpoint and final payout once, and persists the hub authorization.
func (p *HubCooperativeCloseProcess) CompleteCooperativeClose(
	ctx context.Context, id arkchannel.ID,
	request arkchannel.CooperativeCloseRequest,
	proposal arkchannel.CooperativeCloseProposal) (
	arkchannel.CooperativeClose, error) {

	unlock, err := p.locks.lock(ctx, id)
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	defer unlock()

	service, err := p.stateSink()
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	record, err := service.GetChannel(ctx, id)
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	if record.Snapshot.Source == nil || record.Snapshot.Backing == nil {
		return arkchannel.CooperativeClose{}, fmt.Errorf("hub close " +
			"backing missing")
	}
	// Once the hub stored a signature, a delivery failure cannot be
	// definitive: the client must keep the signed close, not abort it.
	err = p.validateDelivery(ctx, id, request.HubDeliveryScript)
	if err != nil && record.Snapshot.CooperativeClose == nil {
		return arkchannel.CooperativeClose{}, rejectCooperativeClose(
			err,
		)
	}
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	if record.Snapshot.CooperativeClose == nil {
		registered, err := p.delivery(ctx, id)
		if err != nil {
			return arkchannel.CooperativeClose{}, err
		}
		if !bytes.Equal(registered, request.HubDeliveryScript) {
			return arkchannel.CooperativeClose{},
				rejectCooperativeClose(
					fmt.Errorf("hub refresh policy " +
						"changed since quote"),
				)
		}
	}
	terms := record.Snapshot.Terms
	source := *record.Snapshot.Source
	backing := *record.Snapshot.Backing
	if err := proposal.Validate(terms, source, request); err != nil {
		return arkchannel.CooperativeClose{}, rejectCooperativeClose(
			err,
		)
	}
	// Persist immutable destinations before quiescing or releasing
	// signatures.
	record, err = service.RecordPeerEvent(
		ctx, id, &arkchannel.RequestCooperativeClose{
			Request: request,
		},
	)
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	if err := validateLocalCooperativeClose(
		record, terms, source, backing, request,
	); err != nil {
		return arkchannel.CooperativeClose{}, rejectCooperativeClose(
			err,
		)
	}
	if record.Snapshot.CooperativeClose != nil {
		settlement := record.Snapshot.CooperativeClose.Clone()
		if !cooperativeCloseProposalsEqual(
			settlement.Proposal, proposal,
		) {
			return arkchannel.CooperativeClose{}, fmt.Errorf(
				"hub stored another cooperative close proposal")
		}
		if err := settlement.Validate(
			terms, source, request,
		); err != nil {
			return arkchannel.CooperativeClose{}, err
		}

		return settlement, nil
	}
	if err := p.checkOutputs(proposal); err != nil {
		return arkchannel.CooperativeClose{}, rejectCooperativeClose(
			err,
		)
	}

	// A quiesce failure, such as an HTLC that has not drained yet, can
	// clear on a retry, so it stays an ordinary error.
	state, err := p.quiesce(ctx, id, terms, source, backing, request)
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	if err := validateCooperativeCloseState(
		arkchannel.PartyHub, state, proposal,
	); err != nil {
		return arkchannel.CooperativeClose{}, rejectCooperativeClose(
			err,
		)
	}
	template, err := arkchannel.NewCooperativeCloseTemplate(
		terms, source, request, proposal.ClientBalance,
		proposal.HubBalance, proposal.CommitmentHeight,
	)
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	cpDesc, err := template.SignDescriptor(
		terms, arkchannel.PartyHub, p.keyDesc,
	)
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	hubSig, err := p.signer.SignOutputRaw(
		template.CheckpointTransaction(), cpDesc,
	)
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	if err := template.VerifySignature(
		terms, arkchannel.PartyHub, hubSig,
	); err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	arkDesc, err := template.ArkSignDescriptor(
		terms, arkchannel.PartyHub, p.keyDesc,
	)
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	hubArkSig, err := p.signer.SignOutputRaw(
		template.ArkTransaction(), arkDesc,
	)
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	settlement, err := template.Complete(
		terms, source, request, hubSig, hubArkSig,
	)
	if err != nil {
		return arkchannel.CooperativeClose{}, fmt.Errorf("complete "+
			"cooperative close: %w", err)
	}
	if _, err := service.RecordLocalEvent(
		ctx, id, &arkchannel.CooperativeCloseSigned{
			Close: settlement,
		},
	); err != nil {
		return arkchannel.CooperativeClose{}, fmt.Errorf("store "+
			"complete cooperative close at hub: %w", err)
	}

	return settlement, nil
}

// ConfirmCooperativeClose records durable client receipt of hub signatures.
func (p *HubCooperativeCloseProcess) ConfirmCooperativeClose(
	ctx context.Context, id arkchannel.ID, receipt chainhash.Hash) error {

	unlock, err := p.locks.lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()

	service, err := p.stateSink()
	if err != nil {
		return err
	}
	_, err = service.RecordPeerEvent(
		ctx, id, &arkchannel.CooperativeCloseReady{
			Receipt: receipt,
		},
	)

	return err
}

// HandlePublishCooperativeClose serves the peer RPC reporting a finalized OOR
// session and waits for the hub to observe its payout and archive lnd.
func (p *HubCooperativeCloseProcess) HandlePublishCooperativeClose(
	ctx context.Context, id arkchannel.ID, txID chainhash.Hash) (
	chainhash.Hash, error) {

	for {
		done, err := p.resumeSettlement(ctx, id, txID, true)
		if err != nil {
			return chainhash.Hash{}, err
		}
		if done {
			return txID, nil
		}
		select {
		case <-ctx.Done():
			return chainhash.Hash{}, ctx.Err()

		case <-time.After(100 * time.Millisecond):
		}
	}
}

// PublishCooperativeClose implements arkchannel.ChannelCooperativeCloser on
// hub restarts and source-conflict defense.
func (p *HubCooperativeCloseProcess) PublishCooperativeClose(
	ctx context.Context, id arkchannel.ID, terms arkchannel.Terms,
	source arkchannel.VTXOBinding,
	settlement arkchannel.CooperativeClose) error {

	record, err := p.GetChannel(ctx, id)
	if err != nil {
		return err
	}
	if record.Snapshot.Phase == arkchannel.PhaseClosed {
		return p.DefendCooperativeClose(
			ctx, id, terms, source, settlement,
		)
	}
	_, err = p.resumeSettlement(ctx, id, settlement.TxID, false)

	return err
}

func (p *HubCooperativeCloseProcess) resumeSettlement(ctx context.Context,
	id arkchannel.ID, txID chainhash.Hash, notified bool) (bool, error) {

	unlock, err := p.locks.lock(ctx, id)
	if err != nil {
		return false, err
	}
	defer unlock()

	service, err := p.stateSink()
	if err != nil {
		return false, err
	}
	record, err := service.GetChannel(ctx, id)
	if err != nil {
		return false, err
	}
	if record.Snapshot.CooperativeClose == nil {
		return false, fmt.Errorf("hub has no signed cooperative close")
	}
	if record.Snapshot.CooperativeClose.TxID != txID {
		return false, fmt.Errorf("client finalized another " +
			"cooperative close")
	}
	if record.Snapshot.Phase == arkchannel.PhaseClosed {
		return true, nil
	}
	if record.Snapshot.Phase == arkchannel.PhaseCoopCloseSigned {
		settlement := record.Snapshot.CooperativeClose
		publish := service.RecordPeerEvent
		if settlement.Proposal.HubOutput > 0 {
			outpoint, err := settlement.ReplacementOutPoint(
				record.Snapshot.Terms, *record.Snapshot.Source,
				*record.Snapshot.CooperativeCloseRequest,
				arkchannel.PartyHub,
			)
			if err != nil {
				return false, err
			}
			observed, err := p.observeOOR(ctx, outpoint)
			if err != nil || !observed {
				return false, err
			}
			publish = service.RecordLocalEvent
		} else if !notified {
			return false, nil
		}
		record, err = publish(
			ctx, id, &arkchannel.CooperativeClosePublished{
				TxID: txID,
			},
		)
		if err != nil {
			return false, err
		}
	}
	if record.Snapshot.Phase != arkchannel.PhaseCoopClosePublished {
		return false, fmt.Errorf("cannot archive cooperative "+
			"close from %s", record.Snapshot.Phase)
	}
	snapshot := record.Snapshot
	err = p.finalizeCooperativeClose(
		ctx, id, snapshot.Terms, *snapshot.Backing, *snapshot.Source,
		*snapshot.CooperativeCloseRequest, *snapshot.CooperativeClose,
	)

	return err == nil, err
}

// AbortCooperativeClose restores the hub link before signatures exist.
func (p *HubCooperativeCloseProcess) AbortCooperativeClose(ctx context.Context,
	id arkchannel.ID) error {

	unlock, err := p.locks.lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()

	service, err := p.stateSink()
	if err != nil {
		return err
	}
	record, err := service.GetChannel(ctx, id)
	if err != nil {
		return err
	}
	if record.Snapshot.CooperativeClose != nil {
		return fmt.Errorf("cannot abort a signed cooperative close")
	}
	if record.Snapshot.Backing == nil {
		return fmt.Errorf("hub cooperative close backing is missing")
	}
	_, err = service.RecordPeerEvent(
		ctx, id, &arkchannel.CooperativeCloseAborted{},
	)
	if err == nil {
		err = p.resumeAbortedClose(ctx, id, *record.Snapshot.Backing)
	}

	return err
}

// NegotiateCooperativeClose performs only the hub-local quiescence action.
func (p *HubCooperativeCloseProcess) NegotiateCooperativeClose(
	ctx context.Context, id arkchannel.ID, terms arkchannel.Terms,
	source arkchannel.VTXOBinding, backing arkchannel.Backing,
	request arkchannel.CooperativeCloseRequest) error {

	service, err := p.stateSink()
	if err != nil {
		return err
	}
	_, unlock, err := p.locks.lockAction(
		ctx, service, id, arkchannel.PhaseCoopClosing,
	)
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()

	_, err = p.quiesce(ctx, id, terms, source, backing, request)

	return err
}

// FinalizeCooperativeClose archives the hub's lnd record and closes its FSM.
func (p *HubCooperativeCloseProcess) FinalizeCooperativeClose(
	ctx context.Context, id arkchannel.ID, terms arkchannel.Terms,
	backing arkchannel.Backing, source arkchannel.VTXOBinding,
	request arkchannel.CooperativeCloseRequest,
	settlement arkchannel.CooperativeClose) error {

	service, err := p.stateSink()
	if err != nil {
		return err
	}
	_, unlock, err := p.locks.lockAction(
		ctx, service, id, arkchannel.PhaseCoopClosePublished,
	)
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()

	return p.finalizeCooperativeClose(
		ctx, id, terms, backing, source, request, settlement,
	)
}

// finalizeCooperativeClose archives the hub close under the caller's lock.
func (p *HubCooperativeCloseProcess) finalizeCooperativeClose(
	ctx context.Context, id arkchannel.ID, terms arkchannel.Terms,
	backing arkchannel.Backing, source arkchannel.VTXOBinding,
	request arkchannel.CooperativeCloseRequest,
	settlement arkchannel.CooperativeClose) error {

	if err := p.finalize(
		terms, backing, source, request, settlement,
	); err != nil {
		return err
	}
	if p.settled != nil {
		if err := p.settled(ctx, id, settlement); err != nil {
			return fmt.Errorf("settle closed channel: %w", err)
		}
	}
	service, err := p.stateSink()
	if err != nil {
		return err
	}
	_, err = service.RecordLocalEvent(
		ctx, id, &arkchannel.CooperativeCloseFinalized{},
	)

	return err
}

// DefendCooperativeClose starts ordinary wallet recovery for the exact hub
// replacement VTXO after a closed channel's source ancestry is spent.
func (p *HubCooperativeCloseProcess) DefendCooperativeClose(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms, source arkchannel.VTXOBinding,
	settlement arkchannel.CooperativeClose) error {

	unlock, err := p.locks.lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()

	service, err := p.stateSink()
	if err != nil {
		return err
	}
	record, err := service.GetChannel(ctx, id)
	if err != nil {
		return err
	}
	snapshot := record.Snapshot
	if snapshot.SourceConflict == nil {
		return nil
	}
	if snapshot.Phase != arkchannel.PhaseClosed ||
		snapshot.CooperativeCloseRequest == nil ||
		snapshot.CooperativeClose == nil {
		return fmt.Errorf("cooperative close defense state is " +
			"incomplete")
	}
	if snapshot.CooperativeClose.TxID != settlement.TxID {
		return fmt.Errorf("cooperative close defense settlement " +
			"changed")
	}
	if settlement.Proposal.HubOutput == 0 {
		return nil
	}
	outpoint, err := settlement.ReplacementOutPoint(
		terms, source, *snapshot.CooperativeCloseRequest,
		arkchannel.PartyHub,
	)
	if err != nil {
		return fmt.Errorf("derive hub cooperative close "+
			"replacement: %w", err)
	}
	if err := p.defendOOR(ctx, outpoint); err != nil {
		return fmt.Errorf("defend hub cooperative close "+
			"replacement: %w", err)
	}

	return nil
}

func validateCleanChannelState(party arkchannel.Party, terms arkchannel.Terms,
	backing arkchannel.Backing, state CleanChannelState) error {

	if state.ChannelPoint != backing.ChannelPoint ||
		state.Capacity != terms.Capacity {
		return fmt.Errorf("clean lnd state does not match Ark channel")
	}
	if state.LocalInitiator != (terms.FundingInitiator() == party) {
		return fmt.Errorf("clean lnd state has unexpected channel " +
			"funder")
	}
	if state.LocalBalance < 0 || state.RemoteBalance < 0 ||
		state.LocalBalance+state.RemoteBalance != terms.Capacity {
		return fmt.Errorf("clean lnd balances do not match capacity")
	}

	return nil
}

func mapCleanBalances(party arkchannel.Party,
	state CleanChannelState) (btcutil.Amount, btcutil.Amount) {

	if party == arkchannel.PartyClient {
		return state.LocalBalance, state.RemoteBalance
	}

	return state.RemoteBalance, state.LocalBalance
}

func validateCooperativeCloseState(party arkchannel.Party,
	state CleanChannelState,
	proposal arkchannel.CooperativeCloseProposal) error {

	clientBalance, hubBalance := mapCleanBalances(party, state)
	if proposal.CommitmentHeight != state.CommitmentHeight ||
		proposal.ClientBalance != clientBalance ||
		proposal.HubBalance != hubBalance {
		return fmt.Errorf("cooperative close proposal does not match " +
			"local clean lnd state")
	}

	return nil
}

func validateCooperativeCloseChannel(id arkchannel.ID, terms arkchannel.Terms,
	source arkchannel.VTXOBinding, backing arkchannel.Backing) error {

	if id != terms.ID {
		return fmt.Errorf("cooperative close channel ID does not match")
	}
	if err := terms.Validate(); err != nil {
		return err
	}
	if err := source.Validate(terms); err != nil {
		return err
	}

	return backing.Validate(terms, source)
}

func validateLocalCooperativeClose(record arkchannel.Record,
	terms arkchannel.Terms, source arkchannel.VTXOBinding,
	backing arkchannel.Backing,
	request arkchannel.CooperativeCloseRequest) error {

	snapshot := record.Snapshot
	if snapshot.Terms != terms || snapshot.Source == nil ||
		snapshot.Backing == nil {
		return fmt.Errorf("local cooperative close channel facts do " +
			"not match")
	}
	localSource := snapshot.Source
	if localSource.OORSessionID != source.OORSessionID ||
		localSource.OutPoint != source.OutPoint ||
		localSource.Amount != source.Amount ||
		!bytes.Equal(
			localSource.ArkTransaction, source.ArkTransaction,
		) ||
		!bytes.Equal(
			localSource.PolicyTemplate, source.PolicyTemplate,
		) ||
		!bytes.Equal(localSource.PkScript, source.PkScript) {
		return fmt.Errorf("local cooperative close VTXO does not match")
	}
	localBacking := snapshot.Backing
	if localBacking.ChannelPoint != backing.ChannelPoint ||
		!bytes.Equal(localBacking.Transaction, backing.Transaction) {
		return fmt.Errorf("local cooperative close backing does not " +
			"match")
	}
	localRequest := snapshot.CooperativeCloseRequest
	if localRequest == nil || localRequest.Initiator != request.Initiator ||
		localRequest.HubOutputFloor != request.HubOutputFloor ||
		!bytes.Equal(
			localRequest.ClientDeliveryScript,
			request.ClientDeliveryScript,
		) || !bytes.Equal(
		localRequest.HubDeliveryScript,
		request.HubDeliveryScript,
	) {
		return fmt.Errorf("local cooperative close request does not " +
			"match")
	}
	switch snapshot.Phase {
	case arkchannel.PhaseCoopClosing,
		arkchannel.PhaseCoopCloseSigned,
		arkchannel.PhaseCoopClosePublished:
		return nil

	default:
		return fmt.Errorf("local channel cannot quiesce close from %s",
			snapshot.Phase)
	}
}

func cooperativeCloseProposalsEqual(
	a, b arkchannel.CooperativeCloseProposal) bool {

	return a.CommitmentHeight == b.CommitmentHeight &&
		a.ClientBalance == b.ClientBalance &&
		a.HubBalance == b.HubBalance &&
		a.ClientOutput == b.ClientOutput &&
		a.HubOutput == b.HubOutput &&
		bytes.Equal(a.Transaction, b.Transaction)
}
