package lnruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	// ErrFundingNegotiationAmbiguous means a remote negotiation step may
	// have completed even though its caller did not receive a result. The
	// durable channel action must remain replayable.
	ErrFundingNegotiationAmbiguous = errors.New("funding negotiation " +
		"outcome is ambiguous")
)

const defaultFundingPollInterval = 25 * time.Millisecond

// NativeFundingBackend is the narrow native lnd surface required by channel
// negotiation. It keeps the coordinator independent of lnd's internal wallet
// and funding-manager types.
type NativeFundingBackend interface {
	OpenChannel(FundingOpenRequest) (*FundingFlow, error)

	PendingFundingFlow(lndfunding.PendingChanID) *FundingFlow

	ExpectedFundingOutput(lndfunding.PendingChanID) (*wire.TxOut, error)

	RegisterBacking(VirtualFunding) error

	FinalizeBacking(lndfunding.PendingChanID, *psbt.Packet,
		VirtualFunding) error

	FundingFinalized(context.Context, arkchannel.Terms,
		arkchannel.Backing) (bool, error)

	ChannelActive(context.Context, arkchannel.Terms,
		arkchannel.Backing) (bool, error)

	CancelBacking(lndfunding.PendingChanID, *wire.OutPoint,
		*btcec.PublicKey) error
}

// FundingCounterparty is the application transport boundary used for the
// small amount of Ark-specific coordination outside the ordinary BOLT stream.
type FundingCounterparty interface {
	SignBacking(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.VTXOBinding, *psbt.Packet) (input.Signature, error)

	InstallBacking(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.VTXOBinding, arkchannel.Backing) error

	FundingFinalized(context.Context, arkchannel.Terms,
		arkchannel.Backing) (bool, error)

	ChannelActive(context.Context, arkchannel.Terms,
		arkchannel.Backing) (bool, error)

	ApplyChannelEvent(context.Context, arkchannel.ID,
		arkchannel.Event) (arkchannel.Record, error)
}

// RecoveryCounterparty extends the funding transport with installation of the
// endpoint-neutral source package. Local lnd funding endpoints deliberately do
// not implement this application-level archive operation.
type RecoveryCounterparty interface {
	FundingCounterparty

	InstallRecoveryPackage(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.VTXOBinding, arkchannel.RecoveryPackage) error
}

// ChannelRecoveryManager exports a finalized funder package and installs the
// endpoint-local recovery-only descriptor, OOR artifacts, and ancestry
// watches. Installation must be idempotent for an identical package.
type ChannelRecoveryManager interface {
	ExportRecoveryPackage(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.VTXOBinding) (arkchannel.RecoveryPackage, error)

	InstallRecoveryPackage(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.VTXOBinding, arkchannel.RecoveryPackage) error
}

// NativeFundingEndpoint validates and signs one endpoint's view using its own
// lnd reservation and materialization key.
type NativeFundingEndpoint struct {
	party   arkchannel.Party
	funding NativeFundingBackend
	signer  input.Signer
	keyDesc keychain.KeyDescriptor
	sink    FundingEventSink

	// negotiating serializes one pending ID across callbacks and startup
	// replay, including the handoff from a live flow to a durable channel.
	negotiating sync.Map
}

// FundingEventSink records local lnd observations, authenticated peer events,
// and atomic funding-signature authorizations in the durable channel FSM.
type FundingEventSink interface {
	arkchannel.ChannelEventSink

	GetChannel(context.Context, arkchannel.ID) (arkchannel.Record, error)

	ApplyPeerEvent(context.Context, arkchannel.ID,
		arkchannel.Event) (arkchannel.Record, error)

	RecordLocalEvent(context.Context, arkchannel.ID,
		arkchannel.Event) (arkchannel.Record, error)

	AuthorizeFundingBacking(context.Context, arkchannel.Terms,
		arkchannel.VTXOBinding, wire.OutPoint, func() error) error

	SignAuthorizedBacking(context.Context, arkchannel.Terms, chainhash.Hash,
		func() ([]byte, error)) ([]byte, error)
}

// NewNativeFundingEndpoint constructs one local or remotely adapted endpoint.
func NewNativeFundingEndpoint(party arkchannel.Party,
	funding NativeFundingBackend, signer input.Signer,
	keyDesc keychain.KeyDescriptor,
	sink FundingEventSink) (*NativeFundingEndpoint, error) {

	if party != arkchannel.PartyClient && party != arkchannel.PartyHub {
		return nil, fmt.Errorf("channel funding party is required")
	}
	if funding == nil {
		return nil, fmt.Errorf("native funding backend is required")
	}
	if signer == nil {
		return nil, fmt.Errorf("channel backing signer is required")
	}
	if keyDesc.PubKey == nil {
		return nil, fmt.Errorf("channel backing key is required")
	}

	return &NativeFundingEndpoint{
		party:   party,
		funding: funding,
		signer:  signer,
		keyDesc: keyDesc,
		sink:    sink,
	}, nil
}

// SignBacking independently reconstructs the backing template and verifies
// that it pays this endpoint's exact native lnd reservation before signing.
func (e *NativeFundingEndpoint) SignBacking(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms, source arkchannel.VTXOBinding,
	packet *psbt.Packet) (input.Signature, error) {

	if err := validateFundingRequest(ctx, id, terms, source); err != nil {
		return nil, err
	}
	packetCopy, err := cloneFundingPSBT(packet)
	if err != nil {
		return nil, err
	}
	template, err := arkchannel.NewBackingTemplate(
		packetCopy, terms, source,
	)
	if err != nil {
		return nil, err
	}

	return e.signBackingTemplate(ctx, terms, source, template)
}

// signBackingTemplate authorizes the canonical transaction before signing.
func (e *NativeFundingEndpoint) signBackingTemplate(ctx context.Context,
	terms arkchannel.Terms, source arkchannel.VTXOBinding,
	template *arkchannel.BackingTemplate) (input.Signature, error) {

	verifyReservation := func() error {
		expected, err := e.funding.ExpectedFundingOutput(
			terms.PendingChannelID,
		)
		if err != nil {
			return err
		}

		if err := template.ValidateFundingOutput(expected); err != nil {
			return status.Error(
				codes.FailedPrecondition, err.Error(),
			)
		}

		return nil
	}
	if e.sink == nil {
		return nil, fmt.Errorf("durable funding authorizer is required")
	}
	if err := e.sink.AuthorizeFundingBacking(
		ctx, terms, source, template.ChannelPoint(), verifyReservation,
	); err != nil {
		return nil, err
	}
	raw, err := e.sink.SignAuthorizedBacking(ctx, terms,
		template.ChannelPoint().Hash, func() ([]byte, error) {
			desc, err := template.SignDescriptor(
				terms, e.party, e.keyDesc,
			)
			if err != nil {
				return nil, err
			}
			sig, err := e.signer.SignOutputRaw(
				template.Packet().UnsignedTx, desc,
			)
			if err != nil {
				return nil, err
			}
			if sig == nil {
				return nil, fmt.Errorf("missing funding " +
					"signature")
			}
			raw := sig.Serialize()
			if _, err := schnorr.ParseSignature(raw); err != nil {
				return nil, err
			}

			return raw, nil
		},
	)
	if err != nil {
		return nil, err
	}

	return schnorr.ParseSignature(raw)
}

// InstallBacking registers the immutable signed transaction before lnd starts
// watching it, then records the same fact in the durable channel FSM.
func (e *NativeFundingEndpoint) InstallBacking(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms, source arkchannel.VTXOBinding,
	backing arkchannel.Backing) error {

	if err := validateFundingRequest(ctx, id, terms, source); err != nil {
		return err
	}
	if err := backing.Validate(terms, source); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if e.sink == nil {
		return fmt.Errorf("durable funding authorizer is required")
	}
	if err := e.sink.AuthorizeFundingBacking(
		ctx, terms, source, backing.ChannelPoint, nil,
	); err != nil {
		return err
	}
	funding, err := virtualFundingFromBacking(terms, backing)
	if err != nil {
		return err
	}
	if err := e.funding.RegisterBacking(funding); err != nil {
		return err
	}
	event := &arkchannel.BackingSigned{
		Backing: backing,
	}
	if terms.Funder == e.party {
		_, err = e.applyLocalEvent(ctx, id, event)
	} else {
		_, err = e.ApplyChannelEvent(ctx, id, event)
	}

	return err
}

// FundingFinalized reports the native lnd pending-open durability barrier.
func (e *NativeFundingEndpoint) FundingFinalized(ctx context.Context,
	terms arkchannel.Terms, backing arkchannel.Backing) (bool, error) {

	ready, err := e.funding.FundingFinalized(ctx, terms, backing)
	if err != nil || !ready {
		return ready, err
	}
	_, err = e.recordLocalEvent(ctx, terms.ID, &arkchannel.FundingFinalized{
		Party: e.party,
	})

	return err == nil, err
}

// ChannelActive reports whether native lnd moved the exact channel out of its
// pending state after virtual confirmation.
func (e *NativeFundingEndpoint) ChannelActive(ctx context.Context,
	terms arkchannel.Terms, backing arkchannel.Backing) (bool, error) {

	active, err := e.funding.ChannelActive(ctx, terms, backing)
	if err != nil || !active {
		return active, err
	}
	_, err = e.recordLocalEvent(ctx, terms.ID, &arkchannel.ChannelActive{
		ChannelPointHash:  backing.ChannelPoint.Hash,
		ChannelPointIndex: backing.ChannelPoint.Index,
	})

	return err == nil, err
}

// ApplyChannelEvent records a peer-observed fact in this endpoint's durable
// channel FSM.
func (e *NativeFundingEndpoint) ApplyChannelEvent(ctx context.Context,
	id arkchannel.ID, event arkchannel.Event) (arkchannel.Record, error) {

	if e.sink == nil {
		return arkchannel.Record{}, fmt.Errorf("channel event sink " +
			"is not bound")
	}

	return e.sink.ApplyPeerEvent(ctx, id, event)
}

// applyLocalEvent records evidence produced by this endpoint's native lnd
// subsystems.
func (e *NativeFundingEndpoint) applyLocalEvent(ctx context.Context,
	id arkchannel.ID, event arkchannel.Event) (arkchannel.Record, error) {

	if e.sink == nil {
		return arkchannel.Record{}, fmt.Errorf("channel event sink " +
			"is not bound")
	}

	return e.sink.ApplyLocalEvent(ctx, id, event)
}

// recordLocalEvent persists local native-lnd evidence without recursively
// dispatching an action already being executed by the channel service.
func (e *NativeFundingEndpoint) recordLocalEvent(ctx context.Context,
	id arkchannel.ID, event arkchannel.Event) (arkchannel.Record, error) {

	if e.sink == nil {
		return arkchannel.Record{}, fmt.Errorf("channel event sink " +
			"is not bound")
	}

	return e.sink.RecordLocalEvent(ctx, id, event)
}

// ChannelNegotiator coordinates only the cross-system funding barriers. lnd
// continues to own the BOLT funding exchange and both commitment states.
type ChannelNegotiator struct {
	local    *NativeFundingEndpoint
	remote   RecoveryCounterparty
	peer     *Peer
	recovery ChannelRecoveryManager

	pollInterval time.Duration
}

// NewChannelNegotiator constructs the funder-side coordinator.
func NewChannelNegotiator(local *NativeFundingEndpoint,
	remote RecoveryCounterparty, peer *Peer,
	recovery ChannelRecoveryManager) (*ChannelNegotiator, error) {

	if local == nil || local.party != arkchannel.PartyClient {
		return nil, fmt.Errorf("client funding endpoint is required")
	}
	if remote == nil {
		return nil, fmt.Errorf("remote funding endpoint is required")
	}
	if peer == nil {
		return nil, fmt.Errorf("native lnd peer is required")
	}
	if recovery == nil {
		return nil, fmt.Errorf("channel recovery manager is required")
	}

	return &ChannelNegotiator{
		local:        local,
		remote:       remote,
		peer:         peer,
		recovery:     recovery,
		pollInterval: defaultFundingPollInterval,
	}, nil
}

// NegotiateChannel runs only on lnd's funding initiator. The Ark funder is also
// the lnd opener, so every channel begins with its entire spendable balance on
// the endpoint that supplied the prepared OOR transfer.
func (n *ChannelNegotiator) NegotiateChannel(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms,
	source arkchannel.VTXOBinding) error {

	if err := validateFundingRequest(ctx, id, terms, source); err != nil {
		return err
	}

	if n.local.sink == nil {
		return fmt.Errorf("durable funding authorizer is required")
	}
	pendingID := terms.PendingChannelID
	if _, busy := n.local.negotiating.LoadOrStore(
		pendingID, struct{}{},
	); busy {
		return fmt.Errorf("funding negotiation already in progress")
	}
	defer n.local.negotiating.Delete(pendingID)

	record, err := n.local.sink.GetChannel(ctx, id)
	if err != nil {
		return err
	}
	snapshot := record.Snapshot
	if snapshot.Terms != terms || snapshot.Source == nil ||
		!sameFundingSource(*snapshot.Source, source) ||
		n.peer.IdentityKey() == nil ||
		n.peer.PubKey() != terms.HubNodeKey {
		return fmt.Errorf("funding request does not match channel " +
			"intent")
	}
	if snapshot.Phase != arkchannel.PhaseNegotiating {
		return fmt.Errorf("cannot negotiate funding in %s",
			snapshot.Phase)
	}

	// A persisted lnd channel supersedes the ephemeral reservation. Never
	// re-submit a PSBT just because a finalization notification was lost.
	flow := n.local.funding.PendingFundingFlow(pendingID)
	bound := record.AuthorizedBackingTxID
	if backing := snapshot.Backing; backing != nil {
		if bound == nil || *bound != backing.ChannelPoint.Hash ||
			len(record.FundingSignature) == 0 {
			return fmt.Errorf("missing matching backing " +
				"authorization")
		}
		if err := backing.Validate(terms, source); err != nil {
			return err
		}
		ready, err := n.local.funding.FundingFinalized(
			ctx, terms, *backing,
		)
		if err != nil {
			return err
		}
		if ready {
			return n.finishFunding(ctx, terms, source, *backing)
		}
		if snapshot.ClientFinalized {
			return fmt.Errorf("finalized lnd channel is missing")
		}
	}

	// lnd does not persist uncommitted PSBT reservations. A fresh
	// reservation would use new keys and cannot spend this authorization.
	// Let the FSM prove the OOR abort before either side cancels funding.
	if flow == nil && bound != nil {
		_, err := n.local.applyLocalEvent(ctx, id, &arkchannel.Fail{
			Reason: "lost native funding reservation before commit",
		})

		return err
	}
	if flow == nil {
		flow, err = n.local.funding.OpenChannel(FundingOpenRequest{
			Peer:             n.peer,
			PendingChannelID: pendingID,
			Capacity:         terms.Capacity,
			PushAmount:       terms.InitialPushAmount(),
		})
		if err != nil {
			return err
		}
	}
	if flow.PendingChannelID != pendingID {
		return fmt.Errorf("unexpected pending channel ID")
	}
	if !flow.mu.TryLock() {
		return fmt.Errorf("funding negotiation already in progress")
	}
	defer flow.mu.Unlock()

	if flow.submitted {
		if snapshot.Backing == nil || flow.backing == nil ||
			!sameFundingBacking(*snapshot.Backing, *flow.backing) {
			return fmt.Errorf("submitted backing does not match " +
				"channel intent")
		}
	} else {
		if err := n.submitFunding(ctx, flow, record); err != nil {
			return err
		}
	}

	return n.finishFunding(ctx, terms, source, *flow.backing)
}

// sameFundingBacking compares the signed transaction, including its witness.
func sameFundingBacking(a, b arkchannel.Backing) bool {
	return a.ChannelPoint == b.ChannelPoint &&
		bytes.Equal(a.Transaction, b.Transaction)
}

// sameFundingSource includes witness bytes not covered by the OOR txid.
func sameFundingSource(a, b arkchannel.VTXOBinding) bool {
	return a.OORSessionID == b.OORSessionID && a.OutPoint == b.OutPoint &&
		a.Amount == b.Amount &&
		bytes.Equal(a.ArkTransaction, b.ArkTransaction) &&
		bytes.Equal(a.PolicyTemplate, b.PolicyTemplate) &&
		bytes.Equal(a.PkScript, b.PkScript)
}

// submitFunding resumes the original PSBT and reuses the exact signed
// transaction across an interrupted remote or local installation.
func (n *ChannelNegotiator) submitFunding(ctx context.Context,
	flow *FundingFlow, record arkchannel.Record) error {

	terms := record.Snapshot.Terms
	source := *record.Snapshot.Source
	id := terms.ID
	if flow.packet == nil {
		packet, err := awaitNegotiatedPSBT(ctx, flow)
		if err != nil {
			return err
		}
		flow.packet = packet
	}
	localPacket, err := cloneFundingPSBT(flow.packet)
	if err != nil {
		return err
	}
	template, err := arkchannel.NewBackingTemplate(
		localPacket, terms, source,
	)
	if err != nil {
		return err
	}
	expected, err := n.local.funding.ExpectedFundingOutput(
		terms.PendingChannelID,
	)
	if err != nil {
		return err
	}
	if err := template.ValidateFundingOutput(expected); err != nil {
		return err
	}
	point := template.ChannelPoint()
	if bound := record.AuthorizedBackingTxID; bound != nil &&
		*bound != point.Hash {
		return fmt.Errorf("reservation does not match authorized " +
			"backing")
	}

	if stored := record.Snapshot.Backing; stored != nil {
		flow.backing = stored
	}
	if flow.backing == nil {
		clientSig, err := n.local.signBackingTemplate(
			ctx, terms, source, template,
		)
		if err != nil {
			return err
		}
		hubSig, err := n.remote.SignBacking(
			ctx, id, terms, source, flow.packet,
		)
		if err != nil {
			return remoteFundingNegotiationError(
				"sign remote channel backing", err,
			)
		}
		backing, err := template.Complete(
			terms, source, clientSig, hubSig,
		)
		if err != nil {
			return err
		}
		flow.backing = &backing
	}
	backing := *flow.backing
	if backing.ChannelPoint != point {
		return fmt.Errorf("signed backing does not match reservation")
	}
	if record.Snapshot.Backing == nil {
		if err := n.remote.InstallBacking(
			ctx, id, terms, source, backing,
		); err != nil {
			return remoteFundingNegotiationError(
				"install remote channel backing", err,
			)
		}
		if err := n.local.InstallBacking(
			ctx, id, terms, source, backing,
		); err != nil {
			return err
		}
	}
	funding, err := virtualFundingFromBacking(terms, backing)
	if err != nil {
		return err
	}
	if err := n.local.funding.FinalizeBacking(
		terms.PendingChannelID, template.Packet(), funding,
	); err != nil {
		return err
	}
	flow.submitted = true

	return nil
}

// finishFunding reconciles native barriers without reopening or signing.
func (n *ChannelNegotiator) finishFunding(ctx context.Context,
	terms arkchannel.Terms, source arkchannel.VTXOBinding,
	backing arkchannel.Backing) error {

	id := terms.ID
	if err := n.waitForFundingFinalized(ctx, terms, backing); err != nil {
		return err
	}

	if _, err := n.remote.ApplyChannelEvent(
		ctx, id, &arkchannel.FundingFinalized{
			Party: arkchannel.PartyClient,
		},
	); err != nil {
		return err
	}
	localRecord, err := n.local.ApplyChannelEvent(
		ctx, id, &arkchannel.FundingFinalized{
			Party: arkchannel.PartyHub,
		},
	)
	if err != nil {
		return err
	}
	if !localRecord.Snapshot.OORFinalized {
		return fmt.Errorf("funder OOR did not finalize after lnd " +
			"safety barrier")
	}

	return n.finishActivation(ctx, id, terms, source, backing, true)
}

// FinishActivation is the funder's ActivateChannel action. It tells the hub
// that the funding OOR finalized and checks both lnd links once, returning
// errChannelNotYetActive while either is down. A restart or an expired caller
// replays it; the hub only learns OORFinalized here, and both remote calls are
// idempotent. It does not wait, because the resume worker that runs it also
// serves any newer action on the row, such as the source-expiry handoff.
func (n *ChannelNegotiator) FinishActivation(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms, source arkchannel.VTXOBinding,
	backing arkchannel.Backing) error {

	return n.finishActivation(ctx, id, terms, source, backing, false)
}

// finishActivation sends OORFinalized to the hub, then either waits for both
// links, as the funding call does, or checks them once.
func (n *ChannelNegotiator) finishActivation(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms, source arkchannel.VTXOBinding,
	backing arkchannel.Backing, wait bool) error {

	if err := validateFundingRequest(ctx, id, terms, source); err != nil {
		return err
	}
	if _, err := n.remote.ApplyChannelEvent(
		ctx, id, &arkchannel.OORFinalized{
			SessionID: source.OORSessionID,
		},
	); err != nil {
		return err
	}
	if wait {
		return n.waitForChannelActive(ctx, terms, backing)
	}

	ready, err := n.channelActiveOnce(ctx, terms, backing)
	if err != nil {
		return err
	}
	if !ready {
		return errChannelNotYetActive
	}

	return nil
}

// PrepareChannelRecovery copies the finalized source package to both
// endpoints before recording the activation barrier. The funder drives it.
func (n *ChannelNegotiator) PrepareChannelRecovery(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms,
	source arkchannel.VTXOBinding) error {

	if err := validateFundingRequest(ctx, id, terms, source); err != nil {
		return err
	}
	recovery, err := n.recovery.ExportRecoveryPackage(
		ctx, id, terms, source,
	)
	if err != nil {
		return fmt.Errorf("export channel recovery package: %w", err)
	}
	if err := n.recovery.InstallRecoveryPackage(
		ctx, id, terms, source, recovery,
	); err != nil {
		return fmt.Errorf("install local channel recovery: %w", err)
	}
	localEvent := &arkchannel.RecoveryPackageInstalled{
		Party: arkchannel.PartyClient,
	}
	if _, err := n.local.recordLocalEvent(ctx, id, localEvent); err != nil {
		return err
	}
	if _, err := n.remote.ApplyChannelEvent(
		ctx, id, localEvent,
	); err != nil {
		return err
	}
	if err := n.remote.InstallRecoveryPackage(
		ctx, id, terms, source, recovery,
	); err != nil {
		return fmt.Errorf("install remote channel recovery: %w", err)
	}
	_, err = n.local.ApplyChannelEvent(
		ctx, id, &arkchannel.RecoveryPackageInstalled{
			Party: arkchannel.PartyHub,
		},
	)

	return err
}

// CancelChannel removes this endpoint's native lnd reservation after its
// funder's prepared OOR session has durably aborted.
func (n *ChannelNegotiator) CancelChannel(ctx context.Context, id arkchannel.ID,
	terms arkchannel.Terms, source arkchannel.VTXOBinding,
	backing *arkchannel.Backing, reason string) error {

	if err := n.local.cancelBacking(terms, backing); err != nil {
		return err
	}
	if _, err := n.remote.ApplyChannelEvent(
		ctx, id, &arkchannel.OORAborted{
			SessionID: source.OORSessionID,
			Reason:    reason,
		},
	); err != nil {
		return fmt.Errorf("confirm remote OOR abort: %w", err)
	}

	return n.local.recordFundingCanceled(ctx, id, terms)
}

// CancelChannel releases the hub's local reservation after an authenticated
// abort. No return request to the client is needed.
func (e *NativeFundingEndpoint) CancelChannel(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms, _ arkchannel.VTXOBinding,
	backing *arkchannel.Backing, _ string) error {

	if err := e.cancelBacking(terms, backing); err != nil {
		return err
	}

	return e.recordFundingCanceled(ctx, id, terms)
}

// recordFundingCanceled retires native retry evidence only after both the
// cancellation and its durable acknowledgement have succeeded.
func (e *NativeFundingEndpoint) recordFundingCanceled(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms) error {

	_, err := e.applyLocalEvent(ctx, id, &arkchannel.FundingCanceled{})
	if err != nil {
		return err
	}
	if runtime, ok := e.funding.(*FundingRuntime); ok {
		runtime.forgetReservation(terms.PendingChannelID)
	}

	return nil
}

// cancelBacking removes the native reservation and any installed backing.
func (e *NativeFundingEndpoint) cancelBacking(terms arkchannel.Terms,
	backing *arkchannel.Backing) error {

	var channelPoint *wire.OutPoint
	if backing != nil {
		channelPoint = &backing.ChannelPoint
	}

	// The reservation is negotiated with the other party's node.
	remoteKey := terms.ClientNodeKey
	if e.party == arkchannel.PartyClient {
		remoteKey = terms.HubNodeKey
	}
	remote, err := btcec.ParsePubKey(remoteKey[:])
	if err != nil {
		return fmt.Errorf("parse remote node key: %w", err)
	}

	return e.funding.CancelBacking(
		terms.PendingChannelID, channelPoint, remote,
	)
}

// waitForFundingFinalized polls the authoritative lnd databases rather than
// relying on an edge-triggered callback from either endpoint.
func (n *ChannelNegotiator) waitForFundingFinalized(ctx context.Context,
	terms arkchannel.Terms, backing arkchannel.Backing) error {

	return n.waitForBoth(ctx, func(ctx context.Context,
		endpoint FundingCounterparty) (bool, error) {

		return endpoint.FundingFinalized(ctx, terms, backing)
	}, func(ctx context.Context) (bool, error) {
		return n.local.FundingFinalized(ctx, terms, backing)
	})
}

// waitForChannelActive waits until virtual confirmation moved both native lnd
// channel records out of pending state.
func (n *ChannelNegotiator) waitForChannelActive(ctx context.Context,
	terms arkchannel.Terms, backing arkchannel.Backing) error {

	return n.waitForBoth(ctx, func(ctx context.Context,
		endpoint FundingCounterparty) (bool, error) {

		return endpoint.ChannelActive(ctx, terms, backing)
	}, func(ctx context.Context) (bool, error) {
		return n.local.ChannelActive(ctx, terms, backing)
	})
}

// channelActiveOnce evaluates both endpoints' activation once, local first as
// waitForBoth does.
func (n *ChannelNegotiator) channelActiveOnce(ctx context.Context,
	terms arkchannel.Terms, backing arkchannel.Backing) (bool, error) {

	localReady, err := n.local.ChannelActive(ctx, terms, backing)
	if err != nil {
		return false, err
	}
	remoteReady, err := n.remote.ChannelActive(ctx, terms, backing)
	if err != nil {
		return false, err
	}

	return localReady && remoteReady, nil
}

// waitForBoth evaluates local and remote durable facts until both hold.
func (n *ChannelNegotiator) waitForBoth(ctx context.Context,
	remoteCheck func(context.Context, FundingCounterparty) (bool, error),
	localCheck func(context.Context) (bool, error)) error {

	ticker := time.NewTicker(n.pollInterval)
	defer ticker.Stop()
	for {
		localReady, err := localCheck(ctx)
		if err != nil {
			return err
		}
		remoteReady, err := remoteCheck(ctx, n.remote)
		if err != nil {
			return err
		}
		if localReady && remoteReady {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-ticker.C:
		}
	}
}

// awaitNegotiatedPSBT waits for lnd to finish exchanging channel parameters.
func awaitNegotiatedPSBT(ctx context.Context,
	flow *FundingFlow) (*psbt.Packet, error) {

	for {
		select {
		case update, ok := <-flow.Updates:
			if !ok {
				return nil, fmt.Errorf("funding updates closed")
			}
			psbtUpdate := update.GetPsbtFund()
			if psbtUpdate == nil {
				continue
			}
			if !bytes.Equal(
				update.PendingChanId, flow.PendingChannelID[:],
			) {
				return nil, fmt.Errorf("unexpected pending " +
					"channel ID in funding update")
			}

			return psbt.NewFromRawBytes(
				bytes.NewReader(psbtUpdate.Psbt), false,
			)

		case err := <-flow.Errors:
			if err == nil {
				return nil, fmt.Errorf("funding errors closed")
			}

			return nil, err

		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// remoteFundingNegotiationError preserves explicit peer rejections while
// marking transport-shaped outcomes for durable replay. Plain remote errors
// are ambiguous because the mailbox may have admitted the request before its
// response was lost.
func remoteFundingNegotiationError(operation string, err error) error {
	if err == nil {
		return nil
	}
	if fundingRPCErrorIsDefinitive(err) {
		return fmt.Errorf("%s: %w", operation, err)
	}

	return ambiguousFundingNegotiationError(operation, err)
}

// fundingRPCErrorIsDefinitive recognizes only gRPC statuses that prove
// rejection. Retry and transport errors remain ambiguous.
func fundingRPCErrorIsDefinitive(err error) bool {
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	grpcStatus, ok := status.FromError(err)
	if !ok {
		return false
	}

	switch grpcStatus.Code() {
	case codes.InvalidArgument, codes.NotFound, codes.AlreadyExists,
		codes.PermissionDenied, codes.Unauthenticated,
		codes.FailedPrecondition, codes.OutOfRange,
		codes.Unimplemented:
		return true

	default:
		return false
	}
}

// ambiguousFundingNegotiationError marks an error whose side effects must be
// reconciled from durable state before cleanup.
func ambiguousFundingNegotiationError(operation string, err error) error {
	return fmt.Errorf("%w: %s: %w", ErrFundingNegotiationAmbiguous,
		operation, err)
}

// cloneFundingPSBT isolates endpoint validation from caller mutation.
func cloneFundingPSBT(packet *psbt.Packet) (*psbt.Packet, error) {
	if packet == nil {
		return nil, fmt.Errorf("lnd funding PSBT is required")
	}
	var encoded bytes.Buffer
	if err := packet.Serialize(&encoded); err != nil {
		return nil, fmt.Errorf("serialize lnd funding PSBT: %w", err)
	}

	return psbt.NewFromRawBytes(bytes.NewReader(encoded.Bytes()), false)
}

// validateFundingRequest checks immutable cross-system facts before invoking
// either lnd or a remote endpoint.
func validateFundingRequest(ctx context.Context, id arkchannel.ID,
	terms arkchannel.Terms, source arkchannel.VTXOBinding) error {

	select {
	case <-ctx.Done():
		return ctx.Err()

	default:
	}
	if id != terms.ID {
		return fmt.Errorf("channel ID does not match funding terms")
	}
	if err := terms.Validate(); err != nil {
		return err
	}

	return source.Validate(terms)
}

var _ FundingCounterparty = (*NativeFundingEndpoint)(nil)
