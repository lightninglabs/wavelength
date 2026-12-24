package oor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/ledger"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	libtypes "github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/vtxo"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
)

var (
	// ErrIncomingRecipientNotOwned signals that a recipient output does not
	// belong to this wallet and should be ignored by incoming
	// materialization.
	ErrIncomingRecipientNotOwned = errors.New("incoming recipient not " +
		"owned by wallet")

	// ErrInvalidIncomingAssetPackage signals that an incoming asset OOR
	// package failed cryptographic or structural asset verification and
	// must fail the receive session terminally rather than retry.
	ErrInvalidIncomingAssetPackage = errors.New("invalid incoming asset " +
		"package")
)

// IsIncomingRecipientNotOwned reports whether an error means the recipient
// output is not owned by this wallet.
//
// Callers use this to safely skip non-owned recipients while continuing
// materialization for owned outputs in the same incoming transfer.
func IsIncomingRecipientNotOwned(err error) bool {
	return errors.Is(err, ErrIncomingRecipientNotOwned)
}

// IncomingClientKeyResolver resolves the local client key for a recipient
// output being materialized from an incoming transfer.
type IncomingClientKeyResolver func(ctx context.Context,
	recipient ArkRecipientOutput) (keychain.KeyDescriptor, error)

// IncomingMetadataResolver resolves authoritative lineage and expiry metadata
// for a recipient output being materialized from an incoming transfer.
type IncomingMetadataResolver func(ctx context.Context, sessionID SessionID,
	recipient ArkRecipientOutput, ark *psbt.Packet,
	finalCheckpoints []*psbt.Packet) (IncomingVTXOMetadata, error)

// IncomingExpiryAuthenticator derives a batch expiry and conservative
// commitment height from authenticated ancestry and local chain evidence.
type IncomingExpiryAuthenticator func(ctx context.Context,
	ancestry []vtxo.Ancestry) (vtxo.AuthenticatedBatchEvidence, error)

// IncomingAssetVerification carries all authenticated lineage, OOR packages,
// and sealed Taproot Asset transition data needed to verify one incoming
// asset-bearing OOR output before persisting it on the local VTXO descriptor.
type IncomingAssetVerification struct {
	// SessionID identifies the incoming OOR session (Ark txid).
	SessionID SessionID

	// Recipient is the matched asset-bearing Ark output being received.
	Recipient ArkRecipientOutput

	// ArkPSBT is the canonical Ark transaction PSBT.
	ArkPSBT *psbt.Packet

	// FinalCheckpointPSBTs are the finalized checkpoint PSBTs for this
	// transfer.
	FinalCheckpointPSBTs []*psbt.Packet

	// AncestorPackages are finalized prior OOR packages for this transfer.
	AncestorPackages []PackageArtifact

	// Metadata carries the authenticated commitment-tree ancestry for this
	// output.
	Metadata IncomingVTXOMetadata

	// TaprootAssetTransfer holds the sealed asset packages for this
	// transfer, including ArkPackage.
	TaprootAssetTransfer *oortx.TaprootAssetTransfer
}

// IncomingAssetVerifier validates one incoming asset-bearing OOR output
// against the local asset backend and authenticated Bitcoin lineage.
type IncomingAssetVerifier func(ctx context.Context,
	req IncomingAssetVerification) error

// IncomingMetadataRecipientFilter filters an incoming Ark package down to the
// recipient outputs controlled by the local wallet.
type IncomingMetadataRecipientFilter interface {
	// FilterIncomingMetadataRecipients returns only locally owned
	// recipients from the provided incoming Ark package recipients.
	FilterIncomingMetadataRecipients(ctx context.Context,
		recipients []ArkRecipientOutput) ([]ArkRecipientOutput, error)
}

// SpendCompleter enqueues OOR spend completion through the VTXO manager so
// each VTXO actor transitions to SpentState via its own FSM. Implementations
// must return only after the manager has either durably completed the spend or
// reported an error so the OOR actor does not checkpoint Completed ahead of
// local VTXO persistence.
type SpendCompleter func(ctx context.Context,
	outpoints []wire.OutPoint) error

// SpendReleaser releases the spend reservation on input VTXOs through
// the VTXO manager, returning each from SpendingState to LiveState.
// Invoked when an outgoing session fails terminally before the point of
// no return (the server never locked the inputs), so the funds become
// spendable again without waiting for a restart sweep.
type SpendReleaser func(ctx context.Context,
	outpoints []wire.OutPoint, reserveEpochs map[wire.OutPoint]uint64) error

// IncomingVTXONotifier is called after incoming VTXOs are durably
// materialized, allowing callers to spawn/manage VTXO actors for expiry and
// spend monitoring.
type IncomingVTXONotifier func(ctx context.Context,
	vtxos []*vtxo.Descriptor) error

// LocalPersistenceOutboxHandler implements the persistence-related outbox
// requests emitted by the OOR FSM.
//
// This exists as a small convenience for callers: an application can wrap its
// transport/signing outbox implementation with this handler to get consistent,
// restart-safe local VTXO state updates.
//
// Incoming transfer materialization requires wallet-specific key and lineage
// resolution. Those remain explicit callouts via resolver callbacks on this
// handler.
type LocalPersistenceOutboxHandler struct {
	// Next is the delegate handler that executes non-persistence outbox
	// requests.
	Next OutboxHandler

	// Store is the VTXO store to update.
	Store vtxo.VTXOStore

	// PackageStore persists finalized OOR package artifacts and local
	// outpoint bindings.
	PackageStore PackagePersistence

	// OperatorKey is the fallback operator key used to reconstruct incoming
	// VTXO tapscripts when older indexer metadata omits the per-VTXO key.
	OperatorKey *btcec.PublicKey

	// ExitDelay is the unilateral CSV delay for incoming VTXO descriptors.
	ExitDelay uint32

	// ResolveIncomingClientKey resolves the local client key for each
	// incoming recipient output.
	ResolveIncomingClientKey IncomingClientKeyResolver

	// ResolveIncomingMetadata resolves authoritative lineage/expiry
	// metadata for each incoming recipient output.
	ResolveIncomingMetadata IncomingMetadataResolver

	// AuthenticateIncomingExpiry replaces the indexer's expiry and
	// creation-height hints with locally derived values before
	// materialization starts its DB transaction.
	AuthenticateIncomingExpiry IncomingExpiryAuthenticator

	// VerifyIncomingAssetPackage validates an incoming asset OOR output's
	// sealed Ark transition package before materialization persists it on
	// the received VTXO descriptor. When nil, incoming asset outputs fail
	// closed.
	VerifyIncomingAssetPackage IncomingAssetVerifier

	// NotifyIncomingVTXOs is invoked after incoming VTXOs are persisted.
	// Production wiring should use this to notify the VTXO manager so newly
	// received OOR VTXOs are actively monitored when the handler is used
	// outside the OOR durable actor.
	NotifyIncomingVTXOs IncomingVTXONotifier

	// LedgerSink books the receives this handler materializes outside the
	// OOR durable actor -- wallet recovery is the one such caller in
	// production. Inside the actor the session behaviour stages its own
	// VTXOReceivedMsg per descriptor, so this sink is used only on the
	// path that does not go through it. Without it a recovered daemon
	// carries VTXOs its ledger never saw arrive, and vtxo_balance
	// understates the wallet by their value for good.
	LedgerSink fn.Option[ledger.Sink]
}

// Handle executes one outbox request and emits follow-up FSM events.
//
// Persistence-related requests are handled locally, while unknown requests are
// delegated to Next when configured.
func (h *LocalPersistenceOutboxHandler) Handle(ctx context.Context,
	sessionID SessionID, outbox OutboxEvent) ([]Event, error) {

	_ = sessionID

	if h == nil {
		return nil, fmt.Errorf("handler must be provided")
	}

	switch msg := outbox.(type) {
	case *QueryIncomingMetadataRequest:
		return h.handleQueryIncomingMetadata(ctx, msg)

	case *AuthenticateIncomingMetadataRequest:
		return h.handleAuthenticateIncomingMetadata(ctx, msg)

	case *MaterializeIncomingVTXOsRequest:
		return h.handleMaterializeIncoming(ctx, msg)

	case *SendIncomingAckRequest:
		return h.handleIncomingAck(ctx, sessionID, msg)

	default:
		if h.Next == nil {
			return nil, nil
		}

		return h.Next.Handle(ctx, sessionID, outbox)
	}
}

// handleAuthenticateIncomingMetadata performs chain I/O before the durable
// materialization transaction begins.
func (h *LocalPersistenceOutboxHandler) handleAuthenticateIncomingMetadata(
	ctx context.Context, msg *AuthenticateIncomingMetadataRequest) ([]Event,
	error) {

	if msg == nil {
		return nil, fmt.Errorf("incoming metadata authentication " +
			"request must be provided")
	}
	if h.AuthenticateIncomingExpiry == nil {
		return nil, fmt.Errorf("incoming expiry authenticator must " +
			"be provided")
	}

	recipientsByIndex := make(
		map[uint32]ArkRecipientOutput, len(msg.Recipients),
	)
	for i := range msg.Recipients {
		recipientsByIndex[msg.Recipients[i].OutputIndex] = msg.
			Recipients[i]
	}

	verifiedMatches := make([]IncomingMetadataMatch, 0, len(msg.Matches))
	var lastAssetTermErr error
	for _, match := range msg.Matches {
		evidence, err := h.AuthenticateIncomingExpiry(
			ctx, match.Metadata.Ancestry,
		)
		if err != nil {
			if errors.Is(err, vtxo.ErrInvalidBatchExpiryEvidence) {
				return nil, &terminalOutboxError{cause: err}
			}

			return nil, err
		}

		if err := vtxo.ValidateIncomingBatchExpiry(
			evidence.BatchExpiry, evidence.EarliestCommitmentHeight,
		); err != nil {
			return nil, &terminalOutboxError{cause: err}
		}

		match.Metadata.BatchExpiry = evidence.BatchExpiry
		match.Metadata.CreatedHeight =
			evidence.EarliestCommitmentHeight
		match.Metadata.ExpiryAuthenticated = true

		recipient, hasRecipient := recipientsByIndex[match.OutputIndex]
		if !hasRecipient || recipient.Asset == nil {
			verifiedMatches = append(verifiedMatches, match)

			continue
		}

		termErr, retryErr := h.verifyAuthenticatedAssetMatch(
			ctx, msg, recipient, &match.Metadata,
		)
		if retryErr != nil {
			return nil, retryErr
		}
		if termErr != nil {
			// Isolate per-output asset verification failures so a
			// disabled asset engine or one bad asset output cannot
			// drop valid sibling Bitcoin outputs in the same tx.
			logger(ctx).InfoS(ctx, "Skipping unverifiable "+
				"incoming asset output",
				slog.String(
					"session_id", msg.SessionID.String(),
				),
				slog.Uint64(
					"output_index",
					uint64(recipient.OutputIndex),
				),
				slog.String("reason", termErr.Error()),
			)
			lastAssetTermErr = termErr

			continue
		}

		verifiedMatches = append(verifiedMatches, match)
	}

	if len(verifiedMatches) == 0 && lastAssetTermErr != nil {
		return nil, &terminalOutboxError{cause: lastAssetTermErr}
	}

	return []Event{&IncomingMetadataResolvedEvent{
		Matches:             verifiedMatches,
		ExpiryAuthenticated: true,
	}}, nil
}

// verifyAuthenticatedAssetMatch validates one asset-bearing incoming match.
// Deterministic failures are returned as termErr (so sibling outputs can still
// materialize); transient backend errors are returned as retryErr.
func (h *LocalPersistenceOutboxHandler) verifyAuthenticatedAssetMatch(
	ctx context.Context, msg *AuthenticateIncomingMetadataRequest,
	recipient ArkRecipientOutput, metadata *IncomingVTXOMetadata) (error,
	error) {

	if h.VerifyIncomingAssetPackage == nil {
		return fmt.Errorf("incoming asset output %d requires an "+
			"asset package verifier", recipient.OutputIndex), nil
	}
	if msg.TaprootAssetTransfer == nil ||
		len(msg.TaprootAssetTransfer.ArkPackage) == 0 {
		return fmt.Errorf("incoming asset output %d missing "+
			"sealed ark asset package", recipient.OutputIndex), nil
	}

	err := h.VerifyIncomingAssetPackage(
		ctx, IncomingAssetVerification{
			SessionID:            msg.SessionID,
			Recipient:            recipient,
			ArkPSBT:              msg.ArkPSBT,
			FinalCheckpointPSBTs: msg.FinalCheckpointPSBTs,
			AncestorPackages:     msg.AncestorPackages,
			Metadata:             *metadata,
			TaprootAssetTransfer: msg.TaprootAssetTransfer,
		},
	)
	if err != nil {
		if errors.Is(err, ErrInvalidIncomingAssetPackage) {
			return err, nil
		}

		return nil, err
	}

	metadata.AssetVerified = true

	return nil, nil
}

// handleMaterializeIncoming persists recipient VTXOs for an incoming transfer
// before the receive FSM acknowledges the transfer to the server.
func (h *LocalPersistenceOutboxHandler) handleMaterializeIncoming(
	ctx context.Context, msg *MaterializeIncomingVTXOsRequest) ([]Event,
	error) {

	err := h.validateMaterializeIncoming(ctx, msg)
	if err != nil {
		return nil, err
	}

	return h.materializeIncoming(ctx, msg, !hasActorDBTx(ctx))
}

// validateMaterializeIncoming verifies the dependencies needed to materialize
// an incoming transfer.
func (h *LocalPersistenceOutboxHandler) validateMaterializeIncoming(
	ctx context.Context, msg *MaterializeIncomingVTXOsRequest) error {

	if msg == nil {
		return fmt.Errorf("materialize request must be provided")
	}

	if h.Store == nil {
		return fmt.Errorf("vtxo store must be provided")
	}

	if h.ResolveIncomingClientKey == nil {
		return fmt.Errorf("incoming client key resolver must be " +
			"provided")
	}

	if h.NotifyIncomingVTXOs == nil && !hasActorDBTx(ctx) {
		return fmt.Errorf("incoming VTXO notifier must be provided")
	}

	if len(msg.Recipients) == 0 {
		return fmt.Errorf("incoming recipients must be provided")
	}

	for i := range msg.MetadataMatches {
		metadata := msg.MetadataMatches[i].Metadata
		if !metadata.ExpiryAuthenticated ||
			metadata.CreatedHeight <= 0 {
			return fmt.Errorf("incoming output %d batch heights "+
				"are not authenticated",
				msg.MetadataMatches[i].OutputIndex)
		}
		if err := vtxo.ValidateIncomingBatchExpiry(
			metadata.BatchExpiry, metadata.CreatedHeight,
		); err != nil {
			return &terminalOutboxError{cause: err}
		}
	}

	// Revalidate on every materialization attempt. A restored snapshot or
	// replayed actor message must not bypass the ingress check, even when
	// the optional OOR package store is disabled.
	root := packageArtifactForValidation(
		msg.SessionID, msg.ArkPSBT, msg.FinalCheckpointPSBTs,
	)
	err := validateIncomingPackageGraph(root, msg.AncestorPackages)
	if err != nil {
		return err
	}

	return nil
}

// handleQueryIncomingMetadata resolves authoritative metadata for owned
// recipients when the OOR actor is running without the durable serverconn
// request/response path.
func (h *LocalPersistenceOutboxHandler) handleQueryIncomingMetadata(
	ctx context.Context, msg *QueryIncomingMetadataRequest) ([]Event,
	error) {

	if msg == nil {
		return nil, fmt.Errorf("incoming metadata query must be " +
			"provided")
	}

	if h.ResolveIncomingClientKey == nil {
		return nil, fmt.Errorf("incoming client key resolver must be " +
			"provided")
	}

	if h.ResolveIncomingMetadata == nil {
		return nil, fmt.Errorf("incoming metadata resolver must be " +
			"provided")
	}

	matches := make([]IncomingMetadataMatch, 0, len(msg.Recipients))
	for i := range msg.Recipients {
		recipient := msg.Recipients[i]

		_, err := h.ResolveIncomingClientKey(ctx, recipient)
		if err != nil {
			if IsIncomingRecipientNotOwned(err) {
				continue
			}

			return nil, err
		}

		metadata, err := h.ResolveIncomingMetadata(
			ctx, msg.SessionID, recipient, msg.ArkPSBT,
			msg.FinalCheckpointPSBTs,
		)
		if err != nil {
			return nil, err
		}

		matches = append(matches, IncomingMetadataMatch{
			OutputIndex: recipient.OutputIndex,
			Metadata:    metadata,
		})
	}

	return []Event{&IncomingMetadataResolvedEvent{
		Matches: matches,
	}}, nil
}

// FilterIncomingMetadataRecipients returns only the incoming recipients owned
// by the local wallet. Durable metadata queries use this before asking the
// server/indexer to prove script ownership, because mixed OOR packages can
// contain recipient outputs belonging to other clients.
func (h *LocalPersistenceOutboxHandler) FilterIncomingMetadataRecipients(
	ctx context.Context, recipients []ArkRecipientOutput) (
	[]ArkRecipientOutput, error) {

	if h == nil {
		return nil, fmt.Errorf("handler must be provided")
	}

	if h.ResolveIncomingClientKey == nil {
		return nil, fmt.Errorf("incoming client key resolver must be " +
			"provided")
	}

	owned := make([]ArkRecipientOutput, 0, len(recipients))
	for i := range recipients {
		recipient := recipients[i]

		_, err := h.ResolveIncomingClientKey(ctx, recipient)
		if err != nil {
			if IsIncomingRecipientNotOwned(err) {
				continue
			}

			return nil, err
		}

		owned = append(owned, recipient)
	}

	return owned, nil
}

// materializeIncoming persists recipient VTXOs for an incoming transfer and
// optionally notifies the VTXO manager directly when the caller is not
// resuming the durable actor with a follow-up event.
//
//nolint:funlen // Keep the materialization transaction in one visible boundary.
func (h *LocalPersistenceOutboxHandler) materializeIncoming(ctx context.Context,
	msg *MaterializeIncomingVTXOsRequest, notifyIncoming bool) ([]Event,
	error) {

	logger(ctx).InfoS(ctx, "Materializing incoming VTXOs",
		slog.String("session_id", msg.SessionID.String()),
		slog.Int("num_recipients", len(msg.Recipients)),
	)

	ownedRecipients := 0
	materializedVTXOs := make([]*vtxo.Descriptor, 0, len(msg.Recipients))
	materializedOutpoints := make([]wire.OutPoint, 0, len(msg.Recipients))
	plainScripts := make([][sha256.Size]byte, 0, len(msg.Recipients))
	sessionIDHash := chainhash.Hash(msg.SessionID)
	metadataByOutput := make(
		map[uint32]IncomingVTXOMetadata, len(msg.MetadataMatches),
	)

	for i := range msg.MetadataMatches {
		match := msg.MetadataMatches[i]
		metadataByOutput[match.OutputIndex] = match.Metadata
	}

	for i := range msg.Recipients {
		recipient := msg.Recipients[i]
		clientKey, err := h.ResolveIncomingClientKey(ctx, recipient)
		if err != nil {
			if IsIncomingRecipientNotOwned(err) {
				continue
			}

			return nil, err
		}

		if recipient.Asset != nil &&
			h.VerifyIncomingAssetPackage == nil {

			continue
		}

		ownedRecipients++

		metadata, ok := metadataByOutput[recipient.OutputIndex]
		if !ok && recipient.Asset != nil && hasActorDBTx(ctx) {
			// This asset output failed per-output verification in
			// AuthenticateIncomingMetadata while sibling outputs
			// succeeded; skip it without failing the sibling
			// outputs.
			ownedRecipients--

			continue
		}

		// Legacy synchronous path for callers outside the durable
		// actor transaction (e.g. systest, non-actor consumers).
		// Production durable actors pre-resolve metadata via the
		// async QueryIncomingMetadataRequest path, so this branch
		// is never reached inside an actor DB tx.
		if !ok && h.ResolveIncomingMetadata != nil &&
			!hasActorDBTx(ctx) {

			metadata, err = h.ResolveIncomingMetadata(
				ctx, msg.SessionID, recipient, msg.ArkPSBT,
				msg.FinalCheckpointPSBTs,
			)
			if err != nil {
				return nil, err
			}

			ok = true
		}
		if !ok {
			return nil, NewRetryableOutboxError(
				fmt.Errorf("incoming metadata missing for "+
					"wallet-owned output %d",
					recipient.OutputIndex),
				defaultRetryDelay,
			)
		}
		if !metadata.ExpiryAuthenticated {
			if h.AuthenticateIncomingExpiry == nil {
				return nil, fmt.Errorf("incoming output %d "+
					"batch expiry authenticator must be "+
					"provided", recipient.OutputIndex)
			}

			evidence, err := h.AuthenticateIncomingExpiry(
				ctx, metadata.Ancestry,
			)
			if err != nil {
				return nil, err
			}
			metadata.BatchExpiry = evidence.BatchExpiry
			metadata.CreatedHeight =
				evidence.EarliestCommitmentHeight
			metadata.ExpiryAuthenticated = true
		}
		if err := vtxo.ValidateIncomingBatchExpiry(
			metadata.BatchExpiry, metadata.CreatedHeight,
		); err != nil {
			return nil, &terminalOutboxError{cause: err}
		}
		if metadata.CreatedHeight <= 0 {
			return nil, fmt.Errorf("incoming output %d "+
				"authenticated creation height must be "+
				"positive", recipient.OutputIndex)
		}

		logger(ctx).DebugS(ctx, "Resolved incoming metadata",
			slog.String("session_id", msg.SessionID.String()),
			slog.Int("output_index", int(recipient.OutputIndex)),
			slog.String("round_id", metadata.RoundID),
			slog.Int("ancestry_paths", len(metadata.Ancestry)),
			slog.Int("chain_depth", metadata.ChainDepth),
		)

		operatorKey := metadata.OperatorKey
		if operatorKey == nil {
			operatorKey = h.OperatorKey
		}
		if operatorKey == nil {
			return nil, fmt.Errorf("operator key missing for "+
				"incoming output %d", recipient.OutputIndex)
		}

		sealedAssetPackage, err := h.ensureIncomingAssetVerified(
			ctx, msg, recipient, &metadata,
		)
		if err != nil {
			return nil, err
		}

		desc, err := BuildIncomingVTXODescriptor(msg.ArkPSBT,
			IncomingVTXOConfig{
				OutputIndex: recipient.OutputIndex,
				ClientKey:   clientKey,
				OperatorKey: operatorKey,
				ExitDelay:   h.ExitDelay,
				PolicyTemplate: recipient.
					VTXOPolicyTemplate,
				Metadata:                  metadata,
				Asset:                     recipient.Asset,
				TaprootAssetSealedPackage: sealedAssetPackage,
			},
		)
		if err != nil {
			return nil, err
		}

		// All recipients share one package graph. Verify it against the
		// first owned output's authenticated ancestry before saving any
		// artifacts, including on redelivery and seed recovery.
		if len(materializedOutpoints) == 0 {
			err := validateCheckpointFunding(
				msg.FinalCheckpointPSBTs, msg.AncestorPackages,
				metadata.Ancestry,
			)
			if err != nil {
				return nil, &terminalOutboxError{cause: err}
			}
			if err := h.persistIncomingPackages(
				ctx, msg,
			); err != nil {
				return nil, err
			}
		}

		stored, shouldNotify, err := h.persistIncomingDescriptor(
			ctx, desc,
		)
		if err != nil {
			return nil, err
		}
		if shouldNotify {
			materializedVTXOs = append(materializedVTXOs, stored)
		}
		materializedOutpoints = append(
			materializedOutpoints, stored.Outpoint,
		)
		if stored.TaprootAssetRoot == nil && len(stored.PkScript) > 0 {
			plainScripts = appendUniqueScriptHash(
				plainScripts, sha256.Sum256(stored.PkScript),
			)
		}

		if h.PackageStore != nil {
			err := h.PackageStore.UpsertBinding(
				ctx, desc.Outpoint, sessionIDHash,
				recipient.OutputIndex,
				PackageLinkKindCreatedOutput,
			)
			if err != nil {
				return nil, err
			}
		}
	}

	if ownedRecipients == 0 {
		return nil, fmt.Errorf("incoming transfer contains no " +
			"wallet-owned recipients")
	}

	logger(ctx).InfoS(ctx, "Incoming VTXOs materialized",
		slog.String("session_id", msg.SessionID.String()),
		slog.Int("owned_recipients", ownedRecipients),
		slog.Int("materialized_vtxos", len(materializedVTXOs)),
	)

	// When the durable actor will receive an
	// IncomingHandledEvent follow-up, defer notification to
	// that actor path so the manager only sees the
	// materialization once.
	if notifyIncoming {
		// Notify the VTXO manager so newly received OOR VTXOs are
		// actively monitored for expiry and spend.
		err := h.NotifyIncomingVTXOs(
			ctx, materializedVTXOs,
		)
		if err != nil {
			return nil, err
		}

		// Book them, for the same reason and on the same condition:
		// this is the path the durable session actor did not take, so
		// nothing else will.
		err = h.emitVTXOsReceived(
			ctx, msg.SessionID, materializedVTXOs,
		)
		if err != nil {
			return nil, err
		}
	}

	return []Event{&IncomingHandledEvent{
		MaterializedVTXOs:        materializedVTXOs,
		MaterializedOutpoints:    materializedOutpoints,
		MaterializedPlainScripts: plainScripts,
	}}, nil
}

// persistIncomingDescriptor saves desc idempotently without resurrecting a
// previously persisted terminal (e.g. Spent) VTXO row. The boolean reports
// whether callers should notify the VTXO manager about the descriptor.
func (h *LocalPersistenceOutboxHandler) persistIncomingDescriptor(
	ctx context.Context, desc *vtxo.Descriptor) (*vtxo.Descriptor, bool,
	error) {

	existing, getErr := h.Store.GetVTXO(ctx, desc.Outpoint)
	if getErr == nil && existing != nil {
		if err := verifyStoredDescriptorMatch(
			existing, desc,
		); err != nil {
			return nil, false, err
		}

		return existing, !existing.Status.IsTerminal(), nil
	}

	if err := h.Store.SaveVTXO(ctx, desc); err != nil {
		// SaveVTXO may fail for concurrent duplicates on retry/restart
		// paths. Treat that case as idempotent only if the stored row
		// matches the materialized output.
		existing, getErr = h.Store.GetVTXO(ctx, desc.Outpoint)
		if getErr != nil || existing == nil {
			return nil, false, err
		}
		if matchErr := verifyStoredDescriptorMatch(
			existing, desc,
		); matchErr != nil {
			return nil, false, err
		}

		return existing, !existing.Status.IsTerminal(), nil
	}

	// An output the operator already reports as consumed is kept as history
	// only. Announcing it would start an actor for it and book it as funds.
	return desc, !desc.Status.IsTerminal(), nil
}

// verifyStoredDescriptorMatch checks immutable amount, script, and Taproot
// Asset equality between an already-stored VTXO row and a newly materialized
// descriptor for the same outpoint.
func verifyStoredDescriptorMatch(existing, desc *vtxo.Descriptor) error {
	if existing.Amount != desc.Amount {
		return fmt.Errorf("existing VTXO %s amount mismatch: %d != %d",
			desc.Outpoint, existing.Amount, desc.Amount)
	}
	if !bytes.Equal(existing.PkScript, desc.PkScript) {
		return fmt.Errorf("existing VTXO %s pkScript mismatch",
			desc.Outpoint)
	}
	if !descriptorsMatchAssetState(existing, desc) {
		return fmt.Errorf("existing VTXO %s asset state mismatch",
			desc.Outpoint)
	}

	return nil
}

// emitVTXOsReceived books one receive per materialized descriptor.
//
// It mirrors the session behaviour's own emission exactly, session id
// included, so a recovered receive is classified the same way a live one is:
// the ledger recognises an incoming session it already booked an outgoing
// send under as the sender's own change coming back, and that judgement is
// made from its own rows rather than from anything this caller supplies.
//
// A refused enqueue fails the materialization. The VTXO is durable by the
// time this runs and nothing re-derives the missing leg, so the recoverable
// outcome is to retry the whole request rather than to leave a VTXO the
// ledger never saw.
func (h *LocalPersistenceOutboxHandler) emitVTXOsReceived(ctx context.Context,
	sessionID SessionID, descs []*vtxo.Descriptor) error {

	if h.LedgerSink.IsNone() {
		return nil
	}
	sink := h.LedgerSink.UnsafeFromSome()

	for _, desc := range descs {
		if desc == nil {
			continue
		}

		err := sink.Tell(ctx, &ledger.VTXOReceivedMsg{
			OutpointHash:  desc.Outpoint.Hash,
			OutpointIndex: desc.Outpoint.Index,
			AmountSat:     int64(desc.Amount),
			Source:        ledger.SourceOOR,
			SessionID:     sessionID,
		})
		if err != nil {
			return fmt.Errorf("enqueue VTXOReceivedMsg for %v: %w",
				desc.Outpoint, err)
		}
	}

	return nil
}

// persistIncomingPackages saves the verified recovery graph before recording
// its first wallet output. A self-transfer can reuse the sender's package.
func (h *LocalPersistenceOutboxHandler) persistIncomingPackages(
	ctx context.Context, msg *MaterializeIncomingVTXOsRequest) error {

	if h.PackageStore == nil {
		return nil
	}
	err := h.persistIncomingAncestorPackages(ctx, msg.AncestorPackages)
	if err != nil {
		return err
	}
	err = h.PackageStore.UpsertPackage(
		ctx, PackageDirectionIncoming, chainhash.Hash(msg.SessionID),
		msg.ArkPSBT, msg.FinalCheckpointPSBTs,
	)
	if errors.Is(err, libtypes.ErrOORPackageDirectionConflict) {
		logger(ctx).DebugS(
			ctx,
			"Reusing outgoing package for incoming materialization",
			slog.String("session_id", msg.SessionID.String()),
		)

		return nil
	}

	return err
}

// persistIncomingAncestorPackages stores chained OOR artifacts before the
// target package so unroll resolution can walk from the recipient package into
// prior OOR hops even when the intermediate VTXOs are not wallet-owned.
func (h *LocalPersistenceOutboxHandler) persistIncomingAncestorPackages(
	ctx context.Context, ancestors []PackageArtifact) error {

	if h == nil || h.PackageStore == nil {
		return nil
	}

	for i := range ancestors {
		ancestor := ancestors[i]
		sessionHash := chainhash.Hash(ancestor.SessionID)

		err := h.PackageStore.UpsertPackage(
			ctx, PackageDirectionIncoming, sessionHash,
			ancestor.ArkPSBT, ancestor.FinalCheckpointPSBTs,
		)
		if err == nil {
			continue
		}

		if errors.Is(err, libtypes.ErrOORPackageDirectionConflict) {
			logger(ctx).DebugS(
				ctx, "Reusing existing ancestor package",
				slog.String(
					"session_id",
					ancestor.SessionID.String(),
				),
			)

			continue
		}

		return fmt.Errorf("persist ancestor package %s: %w",
			ancestor.SessionID.String(), err)
	}

	return nil
}

// hasActorDBTx reports whether the current context is already scoped to a
// durable actor database transaction.
func hasActorDBTx(ctx context.Context) bool {
	_, ok := actor.TxFromContext(ctx)

	return ok
}

// handleIncomingAck forwards the ack request to the transport boundary (if
// configured) and emits IncomingAckSentEvent on success.
func (h *LocalPersistenceOutboxHandler) handleIncomingAck(ctx context.Context,
	sessionID SessionID, msg *SendIncomingAckRequest) ([]Event, error) {

	if msg == nil {
		return nil, fmt.Errorf("incoming ack request must be provided")
	}

	if h.Next == nil {
		return []Event{&IncomingAckSentEvent{}}, nil
	}

	followUps, err := h.Next.Handle(ctx, sessionID, msg)
	if err != nil {
		return nil, err
	}

	followUps = append(followUps, &IncomingAckSentEvent{})

	return followUps, nil
}

// ensureIncomingAssetVerified verifies an asset-bearing incoming output's
// sealed Ark package before materialization and returns the sealed package
// bytes. Plain Bitcoin outputs return nil, nil.
func (h *LocalPersistenceOutboxHandler) ensureIncomingAssetVerified(
	ctx context.Context, msg *MaterializeIncomingVTXOsRequest,
	recipient ArkRecipientOutput, metadata *IncomingVTXOMetadata) ([]byte,
	error) {

	if recipient.Asset == nil {
		return nil, nil
	}

	if msg.TaprootAssetTransfer == nil ||
		len(msg.TaprootAssetTransfer.ArkPackage) == 0 {
		return nil, &terminalOutboxError{
			cause: fmt.Errorf("incoming asset output %d missing "+
				"sealed ark asset package",
				recipient.OutputIndex),
		}
	}

	if metadata.AssetVerified {
		return msg.TaprootAssetTransfer.ArkPackage, nil
	}

	if hasActorDBTx(ctx) {
		return nil, fmt.Errorf("incoming asset output %d package was "+
			"not verified before materialization",
			recipient.OutputIndex)
	}
	if h.VerifyIncomingAssetPackage == nil {
		return nil, &terminalOutboxError{
			cause: fmt.Errorf("incoming asset output %d requires "+
				"an asset package verifier",
				recipient.OutputIndex),
		}
	}

	verifyErr := h.VerifyIncomingAssetPackage(
		ctx, IncomingAssetVerification{
			SessionID:            msg.SessionID,
			Recipient:            recipient,
			ArkPSBT:              msg.ArkPSBT,
			FinalCheckpointPSBTs: msg.FinalCheckpointPSBTs,
			AncestorPackages:     msg.AncestorPackages,
			Metadata:             *metadata,
			TaprootAssetTransfer: msg.TaprootAssetTransfer,
		},
	)
	if verifyErr != nil {
		if errors.Is(verifyErr, ErrInvalidIncomingAssetPackage) {
			return nil, &terminalOutboxError{
				cause: verifyErr,
			}
		}

		return nil, verifyErr
	}
	metadata.AssetVerified = true

	return msg.TaprootAssetTransfer.ArkPackage, nil
}

// descriptorsMatchAssetState reports whether two descriptors carry identical
// Taproot Asset state so duplicate-save idempotency checks fail closed on any
// mismatch.
func descriptorsMatchAssetState(a, b *vtxo.Descriptor) bool {
	if (a.TaprootAssetRoot == nil) != (b.TaprootAssetRoot == nil) {
		return false
	}
	if a.TaprootAssetRoot != nil &&
		*a.TaprootAssetRoot != *b.TaprootAssetRoot {
		return false
	}

	return a.TaprootAssetRef == b.TaprootAssetRef &&
		a.TaprootAssetAmount == b.TaprootAssetAmount &&
		bytes.Equal(
			a.TaprootAssetSealedPackage,
			b.TaprootAssetSealedPackage,
		)
}

var _ OutboxHandler = (*LocalPersistenceOutboxHandler)(nil)
var _ IncomingMetadataRecipientFilter = (*LocalPersistenceOutboxHandler)(nil)
