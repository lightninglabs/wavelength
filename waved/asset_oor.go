package waved

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/customanchor"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/lib/types"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
	"github.com/lightninglabs/wavelength/metrics"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/tapassets"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/keychain"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// incomingAssetVerifier returns the daemon's incoming asset OOR verifier when
// Taproot Assets support is enabled, and nil when assets are disabled so
// default Bitcoin-only daemons skip asset overlays without breaking sibling
// Bitcoin outputs.
func (s *Server) incomingAssetVerifier() oor.IncomingAssetVerifier {
	if s == nil {
		return nil
	}
	if s.incomingAssetVerifierOverride != nil {
		return s.incomingAssetVerifierOverride
	}
	if s.assetClient == nil || s.embeddedAssets == nil {
		return nil
	}

	return s.verifyIncomingAssetOOR
}

// verifyIncomingAssetOOR verifies one incoming Taproot Asset OOR output
// against the daemon's embedded asset engine and the output's authenticated
// Bitcoin lineage and OOR package chain before materialization stores its
// sealed Ark package.
func (s *Server) verifyIncomingAssetOOR(ctx context.Context,
	req oor.IncomingAssetVerification) error {

	if s == nil || s.assetClient == nil || s.embeddedAssets == nil {
		return fmt.Errorf("%w: Taproot Assets engine is not enabled",
			oor.ErrInvalidIncomingAssetPackage)
	}
	if req.Recipient.Asset == nil {
		return fmt.Errorf("%w: missing incoming recipient asset",
			oor.ErrInvalidIncomingAssetPackage)
	}
	if req.ArkPSBT == nil || req.ArkPSBT.UnsignedTx == nil {
		return fmt.Errorf("%w: missing incoming ark psbt",
			oor.ErrInvalidIncomingAssetPackage)
	}
	if req.TaprootAssetTransfer == nil ||
		len(req.TaprootAssetTransfer.ArkPackage) == 0 {
		return fmt.Errorf("%w: missing incoming sealed ark "+
			"asset package", oor.ErrInvalidIncomingAssetPackage)
	}

	if err := validateAssetRefFilter(req.Recipient.Asset.Ref); err != nil {
		return fmt.Errorf("%w: %w", oor.ErrInvalidIncomingAssetPackage,
			err)
	}

	if err := trustAssetGroup(
		s.embeddedAssets, req.Recipient.Asset.Ref,
	); err != nil {
		return fmt.Errorf("%w: trust asset group: %w",
			oor.ErrInvalidIncomingAssetPackage, err)
	}

	chainVerifier, err := tapassets.NewLocalProofChainVerifier(
		s.assetClient,
	)
	if err != nil {
		return fmt.Errorf("create proof chain verifier: %w", err)
	}
	vtxoVerifier, err := tapassets.NewVTXOVerifier(chainVerifier)
	if err != nil {
		return fmt.Errorf("create asset VTXO verifier: %w", err)
	}

	lineage := lineageAnchorsFromAncestry(req.Metadata.Ancestry)
	checkpointTxs, err := unsignedTxsFromPSBTs(req.FinalCheckpointPSBTs)
	if err != nil {
		return fmt.Errorf("%w: %w", oor.ErrInvalidIncomingAssetPackage,
			err)
	}

	ancestors := make(
		[]tapassets.OORPackageTxs, 0, len(req.AncestorPackages),
	)
	for idx, pkg := range req.AncestorPackages {
		if pkg.ArkPSBT == nil || pkg.ArkPSBT.UnsignedTx == nil {
			return fmt.Errorf("%w: ancestor package %d "+
				"missing ark tx",
				oor.ErrInvalidIncomingAssetPackage, idx)
		}
		ancCPs, err := unsignedTxsFromPSBTs(pkg.FinalCheckpointPSBTs)
		if err != nil {
			return fmt.Errorf("%w: ancestor package %d: %w",
				oor.ErrInvalidIncomingAssetPackage, idx, err)
		}
		ancestors = append(ancestors, tapassets.OORPackageTxs{
			ArkTx:         pkg.ArkPSBT.UnsignedTx,
			CheckpointTxs: ancCPs,
		})
	}

	arkTx := req.ArkPSBT.UnsignedTx
	err = vtxoVerifier.VerifyOORAssetVTXO(
		ctx, tapassets.VerifyOORAssetVTXORequest{
			AssetRef:    req.Recipient.Asset.Ref,
			AssetAmount: req.Recipient.Asset.Amount,
			AssetRoot:   req.Recipient.Asset.Root,
			Outpoint: wire.OutPoint{
				Hash:  arkTx.TxHash(),
				Index: req.Recipient.OutputIndex,
			},
			ArkTx:            arkTx,
			CheckpointTxs:    checkpointTxs,
			AncestorPackages: ancestors,
			Lineage:          lineage,
			SealedArkPackage: req.TaprootAssetTransfer.ArkPackage,
		},
	)
	if err != nil {
		// Classify deterministic package, binding, and proof-structure
		// failures as terminal so per-output isolation drops bad asset
		// outputs immediately without stalling sibling Bitcoin outputs,
		// while leaving chain/proof-backend errors unwrapped for
		// ReceiveNotified's bounded exponential backoff.
		if errors.Is(err, tapassets.ErrInvalidOORAssetPackage) {
			return fmt.Errorf("%w: %w",
				oor.ErrInvalidIncomingAssetPackage, err)
		}

		return err
	}

	return nil
}

// SendAssetOOR initiates an out-of-round Taproot Asset transfer directly
// between the client and operator. It merges up to eight live asset VTXOs of
// the requested asset, leases an operator carrier float to fund the new asset
// leaves, reclaims spent asset carriers into the operator's carrier pool, and
// submits the pre-committed transfer to the durable OOR actor.
//
//nolint:funlen // Keep the asset OOR orchestration linear and auditable.
func (r *RPCServer) SendAssetOOR(ctx context.Context,
	req *waverpc.SendAssetOORRequest) (*waverpc.SendAssetOORResponse,
	error) {

	startTime := time.Now()

	if err := r.requireWalletReady(); err != nil {
		return nil, err
	}
	if r.server.assetClient == nil || r.server.embeddedAssets == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "Taproot "+
			"Assets are not enabled on this daemon")
	}

	parsedRef, err := tapsdk.ParseAssetRef(req.GetAssetRef())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid "+
			"asset_ref: %v", err)
	}
	assetRef := parsedRef.String()

	if req.GetAmount() == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "amount "+
			"must be positive")
	}
	if req.GetAdmissionDeadlineUnixNanos() < 0 {
		return nil, status.Errorf(codes.InvalidArgument,
			"admission_deadline_unix_nanos must not be negative")
	}
	if req.GetExistingOnly() && req.GetIdempotencyKey() == "" {
		return nil, status.Errorf(codes.InvalidArgument,
			"existing_only requires idempotency_key")
	}
	if req.GetExistingOnly() && req.GetDryRun() {
		return nil, status.Errorf(codes.InvalidArgument,
			"existing_only cannot be combined with dry_run")
	}

	terms, err := r.server.fetchOperatorTerms(ctx)
	if err != nil {
		return nil, operatorTermsError(
			"unable to fetch operator terms", err,
		)
	}
	if terms.OORCarrierPubKey == nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"operator does not advertise an OOR carrier float key")
	}
	if !operatorAdmitsAsset(terms, assetRef) {
		return nil, status.Errorf(codes.FailedPrecondition, "operator "+
			"does not admit asset %s", assetRef)
	}

	outputFloor := terms.EffectiveAssetCarrierFloor()
	if outputFloor <= 0 {
		return nil, status.Errorf(codes.FailedPrecondition,
			"operator asset carrier floor must be positive")
	}

	recipientPolicy, err := resolveAssetOORRecipientPolicy(req, terms)
	if err != nil {
		return nil, err
	}

	if req.GetIdempotencyKey() != "" && !req.GetDryRun() {
		replay, handled, err := r.replaySendAssetOORByIdempotencyKey(
			ctx, req.GetIdempotencyKey(), assetRef, req.GetAmount(),
			recipientPolicy,
		)
		if err != nil {
			return nil, err
		}
		if handled {
			return replay, nil
		}
	}
	if req.GetExistingOnly() {
		return nil, status.Errorf(codes.NotFound, "no active asset "+
			"OOR transfer for idempotency key")
	}

	if deadline := req.GetAdmissionDeadlineUnixNanos(); deadline > 0 &&
		!time.Now().Before(time.Unix(0, deadline)) {
		return nil, status.Errorf(codes.FailedPrecondition, "OOR "+
			"admission deadline reached")
	}

	customInputs := req.GetCustomInputs()
	var customOutpoints []wire.OutPoint
	if len(customInputs) > 0 {
		if len(customInputs) > tapassets.MaxOORAssetInputs {
			return nil, status.Errorf(codes.InvalidArgument, "at "+
				"most %d custom asset inputs are "+
				"supported, got %d",
				tapassets.MaxOORAssetInputs, len(customInputs))
		}

		var exactManagedInputs bool
		customOutpoints, exactManagedInputs, err =
			classifyCustomOORInputs(customInputs)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v",
				err)
		}
		if exactManagedInputs {
			msg := "custom_inputs require explicit policy and " +
				"spend_path; outpoint-only selection is " +
				"unsupported"

			return nil, status.Error(codes.InvalidArgument, msg)
		}
	}

	if req.GetDryRun() {
		if len(customInputs) > 0 {
			return r.previewCustomAssetOOR(
				ctx, assetRef, req.GetAmount(), terms.PubKey,
				terms.VTXOExitDelay, customInputs,
			)
		}

		return r.previewSendAssetOOR(ctx, assetRef, req.GetAmount())
	}

	if r.server.actorSystem == nil {
		return nil, status.Errorf(codes.Internal, "actor system not "+
			"initialized")
	}
	if r.server.vtxoStore == nil {
		return nil, status.Errorf(codes.Internal, "VTXO store not "+
			"initialized")
	}

	policy := arkscript.CheckpointPolicy{
		OperatorKey: terms.PubKey,
		CSVDelay:    terms.VTXOExitDelay,
	}

	var (
		lockedCompat        *wallet.SelectAndLockVTXOsResponse
		handoffDone         bool
		customInputsRelease func()
		releaseCustomInputs bool
		builtInputs         *assetOORInputs
		totalAssetSelected  uint64
	)

	if len(customInputs) > 0 {
		// Explicit custom inputs bypass wallet VTXO selection and use
		// the same in-memory outpoint reservation guard as SendOOR so
		// concurrent callers cannot double-sign the same custom input.
		release, err := r.reserveCustomInputs(customOutpoints)
		if err != nil {
			return nil, status.Errorf(codes.Aborted, "custom "+
				"input double-use: %v", err)
		}
		customInputsRelease = release
		releaseCustomInputs = true
		defer func() {
			if releaseCustomInputs && customInputsRelease != nil {
				customInputsRelease()
			}
		}()

		builtInputs, totalAssetSelected, err =
			r.prepareCustomAssetOORInputs(
				ctx, assetRef, req.GetAmount(), terms.PubKey,
				terms.VTXOExitDelay, customInputs,
			)
		if err != nil {
			return nil, err
		}
	} else {
		defer func() {
			if handoffDone || lockedCompat == nil {
				return
			}
			unlockCtx, cancel := context.WithTimeout(
				context.WithoutCancel(ctx), 5*time.Second,
			)
			defer cancel()

			r.unlockSelectedVTXOsBestEffort(unlockCtx, lockedCompat)
		}()

		builtInputs, lockedCompat, totalAssetSelected, err =
			r.selectWalletAssetOORInputs(
				ctx, assetRef, req.GetAmount(), terms.PubKey,
			)
		if err != nil {
			return nil, err
		}
	}

	assetChange := totalAssetSelected - req.GetAmount()
	newAssetLeafCount := 1
	if assetChange > 0 {
		newAssetLeafCount = 2
	}

	requiredLeaseSat, err := requiredAssetOORLeaseSat(
		builtInputs.carriers, newAssetLeafCount, outputFloor,
	)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "required "+
			"carrier lease: %v", err)
	}

	lease, err := r.leaseOORCarrier(
		ctx, requiredLeaseSat, req.GetIdempotencyKey(),
	)
	if err != nil {
		return nil, err
	}

	floatInput, err := lease.ToTransferInput(
		terms.PubKey, terms.OORCarrierPubKey,
	)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "invalid "+
			"operator carrier lease: %v", err)
	}

	carrierPlan, err := oortx.PlanAssetCarriers(oortx.CarrierPlanRequest{
		Inputs:            builtInputs.carriers,
		NewAssetLeafCount: newAssetLeafCount,
		OutputFloor:       outputFloor,
		LeaseValue:        lease.Value,
	})
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "plan "+
			"asset carriers: %v", err)
	}

	floatCPArtifact, err := oortx.BuildCheckpointPSBT(
		policy, oortx.CheckpointInput{
			SpentVTXO: oortx.SpentVTXORef{
				Outpoint: floatInput.VTXO.Outpoint,
				Output: wire.NewTxOut(
					int64(floatInput.VTXO.Amount),
					floatInput.VTXO.PkScript,
				),
			},
			OwnerLeafScript: floatInput.OwnerLeafScript,
			OwnerLeafPolicy: floatInput.OwnerLeafPolicy,
		},
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "build carrier "+
			"float checkpoint: %v", err)
	}
	floatCPOut, err := floatCPArtifact.ToCheckpointOutput()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "build carrier "+
			"float checkpoint output: %v", err)
	}

	assetOutputs := []tapassets.OORAssetOutput{{
		PolicyTemplate: recipientPolicy,
		Amount:         req.GetAmount(),
		Value:          carrierPlan.NewAssetLeafCarrier,
	}}
	if assetChange > 0 {
		assetChangeRecip, err := r.buildOORChangeRecipient(
			ctx, terms.PubKey, terms.VTXOExitDelay,
			carrierPlan.NewAssetLeafCarrier,
		)
		if err != nil {
			return nil, err
		}
		assetOutputs = append(assetOutputs, tapassets.OORAssetOutput{
			PolicyTemplate: assetChangeRecip.VTXOPolicyTemplate,
			Amount:         assetChange,
			Value:          carrierPlan.NewAssetLeafCarrier,
		})
	}

	plainOutputs := []oortx.RecipientOutput{{
		PkScript:           bytes.Clone(lease.PkScript),
		Value:              carrierPlan.OperatorChange,
		VTXOPolicyTemplate: bytes.Clone(lease.PolicyTemplate),
	}}

	digest, err := deriveAssetOORTransferDigest(
		assetRef, req.GetAmount(), recipientPolicy,
		builtInputs.transferInputs, floatInput.VTXO.Outpoint,
		req.GetIdempotencyKey(),
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "derive asset "+
			"transfer digest: %v", err)
	}

	builtTransfer, err := r.buildAssetOORTransfer(
		ctx, tapassets.OORTransferRequest{
			AssetRef:         parsedRef,
			Digest:           digest,
			CheckpointPolicy: policy,
			Inputs:           builtInputs.assetInputs,
			Checkpoints:      []oortx.CheckpointOutput{floatCPOut},
			AssetOutputs:     assetOutputs,
			Outputs:          plainOutputs,
		},
	)
	if err != nil {
		code := codes.Internal
		if errors.Is(err, tapassets.ErrOORProofLimit) ||
			errors.Is(err, tapassets.ErrOOROrderingUnresolved) {

			code = codes.FailedPrecondition
		}

		return nil, status.Errorf(code, "build asset OOR transfer: %v",
			err)
	}

	allInputs := append(
		append(
			[]oor.TransferInput(nil), builtInputs.transferInputs...,
		),
		floatInput,
	)
	cpPSBTs := make([]*psbt.Packet, 0, len(builtTransfer.Checkpoints)+1)
	cpRoots := make(
		[]*chainhash.Hash, 0, len(builtTransfer.CheckpointAssetRoots)+1,
	)
	cpPkgs := make([][]byte, 0, len(builtTransfer.CheckpointPackages)+1)
	for i := range builtTransfer.Checkpoints {
		cpPSBTs = append(cpPSBTs, builtTransfer.Checkpoints[i].PSBT)
		root := builtTransfer.CheckpointAssetRoots[i]
		cpRoots = append(cpRoots, &root)
		cpPkgs = append(cpPkgs, builtTransfer.CheckpointPackages[i])
	}
	cpPSBTs = append(cpPSBTs, floatCPArtifact.PSBT)
	cpRoots = append(cpRoots, nil)
	cpPkgs = append(cpPkgs, nil)

	prepared := &oor.PreparedSubmitPackage{
		ArkPSBT:              builtTransfer.Ark,
		CheckpointPSBTs:      cpPSBTs,
		CheckpointAssetRoots: cpRoots,
		TaprootAssetTransfer: &oortx.TaprootAssetTransfer{
			Version:            oortx.TaprootAssetTransferVersion,
			ArkPackage:         builtTransfer.ArkPackage,
			CheckpointPackages: cpPkgs,
		},
	}
	if err := prepared.AttachTapLeafScripts(allInputs); err != nil {
		return nil, status.Errorf(codes.Internal, "attach asset OOR "+
			"tapleaf scripts: %v", err)
	}
	if err := prepared.Validate(
		policy, allInputs, builtTransfer.Recipients,
	); err != nil {
		return nil, status.Errorf(codes.Internal, "validate prepared "+
			"asset OOR submit: %v", err)
	}

	matchedRecipient, err := findAssetOORRecipientOutput(
		builtTransfer.Recipients, recipientPolicy, assetRef,
		req.GetAmount(),
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "locate asset OOR "+
			"recipient output: %v", err)
	}

	recipientOP, err := oortx.RecipientOutPoint(
		prepared.ArkPSBT.UnsignedTx.TxHash(), builtTransfer.Recipients,
		matchedRecipient,
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "derive asset OOR "+
			"recipient outpoint: %v", err)
	}

	var dispatchRequestData []byte
	if req.GetIdempotencyKey() != "" {
		recipientAssetRoot := matchedRecipient.Asset.Root
		dispatchRequestData, err = oor.NewOutgoingAssetReplayData(
			oor.OutgoingAssetReplay{
				OutputIndex: recipientOP.Index,
				SelectedInputCount: uint32(
					len(builtInputs.assetInputs),
				),
				AssetRef:          assetRef,
				AssetAmount:       req.GetAmount(),
				AssetChangeAmount: assetChange,
				RecipientPolicy:   recipientPolicy,
				TaprootAssetRoot:  &recipientAssetRoot,
			},
		)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "build "+
				"asset OOR dispatch identity: %v", err)
		}
	}

	oorKey := oor.NewServiceKey()
	oorRef := oorKey.Ref(r.server.actorSystem)

	oorReq := &oor.StartTransferRequest{
		Policy:              policy,
		Inputs:              allInputs,
		Recipients:          builtTransfer.Recipients,
		PreparedSubmit:      prepared,
		IdempotencyKey:      req.GetIdempotencyKey(),
		DispatchRequestData: dispatchRequestData,
		AdmissionDeadlineUnixNanos: req.
			GetAdmissionDeadlineUnixNanos(),
	}

	oorCtx := actor.WithoutTx(context.WithoutCancel(ctx))
	future := oorRef.Ask(oorCtx, oorReq)
	oorResp, err := future.Await(ctx).Unpack()
	if err != nil {
		if errors.Is(err, oor.ErrOutgoingAdmissionExpired) {
			return nil, status.Errorf(codes.FailedPrecondition,
				"OOR admission deadline reached")
		}
		if errors.Is(err, oor.ErrIdempotencyKeyConflict) {
			return nil, status.Errorf(codes.AlreadyExists, "OOR "+
				"session already uses a different "+
				"idempotency key")
		}
		if isAwaitContextError(ctx, err) {
			handoffDone = true
			releaseCustomInputs = false
			r.cleanupSubmittedOORStart(
				ctx, future, lockedCompat, customInputsRelease,
			)

			code := codes.Canceled
			if errors.Is(err, context.DeadlineExceeded) {
				code = codes.DeadlineExceeded
			}

			return nil, status.Errorf(code, "asset OOR transfer "+
				"response wait: %v", err)
		}

		r.server.emitMetric(ctx, &metrics.OORTransferSentMsg{
			Status:   "failed",
			Duration: time.Since(startTime),
		})

		return nil, status.Errorf(codes.Internal, "asset OOR transfer "+
			"failed: %v", err)
	}

	resp, ok := oorResp.(*oor.StartTransferResponse)
	if !ok {
		return nil, status.Errorf(codes.Internal, "unexpected "+
			"response type: %T", oorResp)
	}

	if resp.Existing {
		// Leave handoffDone false so the deferred cleanup releases the
		// discarded selection, do not emit a second submitted metric,
		// and return the stored attempt's identity and summary.
		if req.GetIdempotencyKey() != "" {
			replay, handled, replayErr := r.
				replaySendAssetOORByIdempotencyKey(
					ctx, req.GetIdempotencyKey(), assetRef,
					req.GetAmount(), recipientPolicy,
				)
			if replayErr != nil {
				return nil, replayErr
			}
			if handled {
				return replay, nil
			}
		}

		return &waverpc.SendAssetOORResponse{
			Status:    "submitted",
			SessionId: resp.SessionID.String(),
		}, nil
	}

	handoffDone = true

	r.server.log.InfoS(ctx, "Asset OOR transfer submitted",
		slog.String("session_id", resp.SessionID.String()),
		slog.Bool("existing_session", false),
		slog.String("asset_ref", assetRef),
		slog.Uint64("asset_amount", req.GetAmount()),
		slog.Uint64("asset_change_amount", assetChange),
		slog.Int("selected_input_count", len(builtInputs.assetInputs)),
		slog.Int64(
			"reclaimed_carriers_sat",
			int64(carrierPlan.ReclaimedCarriers),
		),
		slog.Int64(
			"operator_float_change_sat",
			int64(carrierPlan.OperatorChange),
		),
		slog.Duration("duration", time.Since(startTime)),
	)

	r.server.emitMetric(ctx, &metrics.OORTransferSentMsg{
		SessionID: resp.SessionID.String(),
		Status:    "submitted",
		Duration:  time.Since(startTime),
	})

	return buildSendAssetOORSubmittedResponse(
		resp.SessionID, recipientOP,
		uint32(
			len(builtInputs.assetInputs),
		),
		assetChange,
		matchedRecipient,
	), nil
}

// buildSendAssetOORSubmittedResponse constructs the SendAssetOORResponse for a
// newly submitted transfer, including the recipient's Taproot Asset commitment
// root and composed P2TR output script.
func buildSendAssetOORSubmittedResponse(sessionID oor.SessionID,
	recipientOP wire.OutPoint, selectedInputCount uint32,
	assetChange uint64,
	recipient oortx.RecipientOutput) *waverpc.SendAssetOORResponse {

	resp := &waverpc.SendAssetOORResponse{
		Status:             "submitted",
		SessionId:          sessionID.String(),
		RecipientOutpoint:  recipientOP.String(),
		SelectedInputCount: selectedInputCount,
		AssetChangeAmount:  assetChange,
		RecipientPkScript:  bytes.Clone(recipient.PkScript),
	}
	if recipient.Asset != nil {
		resp.TaprootAssetRoot = bytes.Clone(recipient.Asset.Root[:])
	}

	return resp
}

// buildAssetOORTransfer constructs the sealed Taproot Asset OOR transfer using
// the daemon's embedded asset client, or the test override when configured.
func (r *RPCServer) buildAssetOORTransfer(ctx context.Context,
	req tapassets.OORTransferRequest) (*tapassets.OORTransfer, error) {

	if r.assetOORTransferBuilderOverride != nil {
		return r.assetOORTransferBuilderOverride(ctx, req)
	}

	tapWallet := tapsdk.NewWallet(
		r.server.assetClient, tapsdk.Network(r.server.cfg.Network),
	)

	return tapassets.BuildOORTransfer(ctx, tapWallet, req)
}

// decodeAssetVTXOPieces decodes a VTXO's sealed Ark asset package and verifies
// that its piece amounts sum cleanly to expectedAmount.
func (r *RPCServer) decodeAssetVTXOPieces(sealedPackage []byte,
	outpoint wire.OutPoint, expectedAmount uint64) (
	[]tapassets.AssetVTXOClaimInput, error) {

	decode := tapassets.DecodeAssetVTXOClaimInputs
	if r.assetVTXOPieceDecoderOverride != nil {
		decode = r.assetVTXOPieceDecoderOverride
	}

	pieces, err := decode(sealedPackage, outpoint)
	if err != nil {
		return nil, fmt.Errorf("decode asset VTXO %s package: %w",
			outpoint, err)
	}

	var pieceTotal uint64
	for _, piece := range pieces {
		if piece.Amount > math.MaxUint64-pieceTotal {
			return nil, fmt.Errorf("asset VTXO %s piece amount "+
				"overflow", outpoint)
		}
		pieceTotal += piece.Amount
	}
	if pieceTotal != expectedAmount {
		return nil, fmt.Errorf("asset VTXO %s package has %d "+
			"units, want %d", outpoint, pieceTotal, expectedAmount)
	}

	return pieces, nil
}

// defaultCollabOwnerLeaf derives the standard 2-of-2 collaborative tapleaf
// script and encoded semantic policy for clientKey and operatorKey.
func defaultCollabOwnerLeaf(clientKey, operatorKey *btcec.PublicKey) ([]byte,
	[]byte, error) {

	collabLeaf, err := arkscript.MultiSigCollabTapLeaf(
		clientKey, operatorKey,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("derive collab leaf: %w", err)
	}
	ownerLeafPolicy, err := arkscript.LeafTemplate{
		Node: &arkscript.Multisig{
			Keys: []*btcec.PublicKey{
				clientKey,
				operatorKey,
			},
		},
	}.Encode()
	if err != nil {
		return nil, nil, fmt.Errorf("encode collab leaf policy: %w",
			err)
	}

	return collabLeaf.Script, ownerLeafPolicy, nil
}

// resolvedCustomAssetInput holds a validated custom asset OOR input prior to
// sealed-package decoding and proof-verifier construction.
type resolvedCustomAssetInput struct {
	desc          *vtxo.Descriptor
	transferInput oor.TransferInput
	inlinePackage bool
}

// previewCustomAssetOOR validates explicit custom asset inputs without taking
// reservations, decoding sealed packages, leasing a carrier float, or
// submitting a transfer.
func (r *RPCServer) previewCustomAssetOOR(ctx context.Context, assetRef string,
	amount uint64, currentOperatorKey *btcec.PublicKey, exitDelay uint32,
	customInputs []*waverpc.CustomOORInput) (*waverpc.SendAssetOORResponse,
	error) {

	resolved, totalSelected, err := r.resolveCustomAssetOORInputs(
		ctx, assetRef, currentOperatorKey, exitDelay, customInputs,
	)
	if err != nil {
		return nil, err
	}
	if totalSelected < amount {
		return nil, status.Errorf(codes.InvalidArgument, "custom "+
			"inputs hold %d asset units, need %d", totalSelected,
			amount)
	}

	return &waverpc.SendAssetOORResponse{
		Status:             "preview",
		SelectedInputCount: uint32(len(resolved)),
		AssetChangeAmount:  totalSelected - amount,
	}, nil
}

// selectWalletAssetOORInputs selects and locks live wallet asset VTXOs, trusts
// the asset group, and loads the selected descriptors for SendAssetOOR. When an
// error occurs after selection, the returned SelectAndLockVTXOsResponse is
// populated so the caller's deferred cleanup releases the reserved outpoints.
func (r *RPCServer) selectWalletAssetOORInputs(ctx context.Context,
	assetRef string, amount uint64, operatorKey *btcec.PublicKey) (
	*assetOORInputs, *wallet.SelectAndLockVTXOsResponse, uint64, error) {

	wRef, err := r.walletActor()
	if err != nil {
		return nil, nil, 0, err
	}

	selectFuture := wRef.Ask(ctx, &wallet.SelectAndLockAssetVTXOsRequest{
		AssetRef:     assetRef,
		TargetAmount: amount,
		MaxInputs:    tapassets.MaxOORAssetInputs,
	})
	selectResp, err := selectFuture.Await(ctx).Unpack()
	if err != nil {
		if isAwaitContextError(ctx, err) {
			r.cleanupCanceledAssetSelection(ctx, selectFuture)
		}

		return nil, nil, 0, status.Errorf(vtxoAdmissionCode(err),
			"asset VTXO selection failed: %v", err)
	}

	lockedAsset, ok := selectResp.(*wallet.SelectAndLockAssetVTXOsResponse)
	if !ok {
		return nil, nil, 0, status.Errorf(codes.Internal, "unexpected "+
			"response type: %T", selectResp)
	}

	lockedCompat := toCompatLockedVTXOs(lockedAsset)
	if err := trustAssetGroup(
		r.server.embeddedAssets, assetRef,
	); err != nil {

		statusErr := status.Errorf(codes.InvalidArgument, "trust "+
			"asset group: %v", err)

		return nil, lockedCompat, 0, statusErr
	}

	builtInputs, err := r.loadAssetOORInputs(
		ctx, assetRef, operatorKey, lockedAsset.SelectedVTXOs,
	)
	if err != nil {
		return nil, lockedCompat, 0, err
	}

	return builtInputs, lockedCompat, lockedAsset.TotalAssetSelected, nil
}

// prepareCustomAssetOORInputs validates explicit custom inputs, enforces amount
// coverage and CLTV maturity, loads sealed packages and proof verifiers, and
// registers the asset group with the embedded engine.
func (r *RPCServer) prepareCustomAssetOORInputs(ctx context.Context,
	assetRef string, amount uint64, operatorKey *btcec.PublicKey,
	exitDelay uint32, customInputs []*waverpc.CustomOORInput) (
	*assetOORInputs, uint64, error) {

	resolved, totalSelected, err := r.resolveCustomAssetOORInputs(
		ctx, assetRef, operatorKey, exitDelay, customInputs,
	)
	if err != nil {
		return nil, 0, err
	}
	if totalSelected < amount {
		return nil, 0, status.Errorf(codes.InvalidArgument, "custom "+
			"inputs hold %d asset units, need %d", totalSelected,
			amount)
	}

	transfers := make([]oor.TransferInput, 0, len(resolved))
	for i := range resolved {
		transfers = append(transfers, resolved[i].transferInput)
	}
	if err := r.requireCustomSpendsMature(ctx, transfers); err != nil {
		return nil, 0, err
	}

	built, err := r.loadCustomAssetOORInputs(ctx, resolved)
	if err != nil {
		return nil, 0, err
	}
	if err := trustAssetGroup(
		r.server.embeddedAssets, assetRef,
	); err != nil {
		return nil, 0, status.Errorf(codes.InvalidArgument, "trust "+
			"asset group: %v", err)
	}

	return built, totalSelected, nil
}

// loadCustomAssetOORInputs decodes each resolved custom asset input's sealed
// Ark asset package and builds its lineage-scoped proof verifier.
func (r *RPCServer) loadCustomAssetOORInputs(ctx context.Context,
	resolved []resolvedCustomAssetInput) (*assetOORInputs, error) {

	out := &assetOORInputs{
		assetInputs: make(
			[]tapassets.OORAssetInput, 0, len(resolved),
		),
		transferInputs: make([]oor.TransferInput, 0, len(resolved)),
		carriers:       make([]oortx.CarrierInput, 0, len(resolved)),
	}

	for i, item := range resolved {
		pieces, err := r.decodeAssetVTXOPieces(
			item.desc.TaprootAssetSealedPackage, item.desc.Outpoint,
			item.desc.TaprootAssetAmount,
		)
		if err != nil {
			code := codes.FailedPrecondition
			if item.inlinePackage {
				code = codes.InvalidArgument
			}

			return nil, status.Errorf(code, "custom input %d: %v",
				i, err)
		}

		verifier, err := r.buildCustomAssetInputProofVerifier(
			ctx, item.desc,
		)
		if err != nil {
			return nil, err
		}

		out.assetInputs = append(
			out.assetInputs, tapassets.OORAssetInput{
				Checkpoint: oortx.CheckpointInput{
					SpentVTXO: oortx.SpentVTXORef{
						Outpoint: item.desc.Outpoint,
						Output: wire.NewTxOut(
							int64(item.desc.Amount),
							item.desc.PkScript,
						),
					},
					OwnerLeafScript: item.transferInput.
						OwnerLeafScript,
					OwnerLeafPolicy: item.transferInput.
						OwnerLeafPolicy,
				},
				Pieces:      pieces,
				Verifier:    verifier,
				CustomSpend: item.transferInput.CustomSpend,
			},
		)
		out.transferInputs = append(
			out.transferInputs, item.transferInput,
		)
		out.carriers = append(out.carriers, oortx.CarrierInput{
			Amount: item.desc.Amount,
		})
	}

	return out, nil
}

// resolveCustomAssetOORInputs validates all explicit custom asset OOR inputs
// and returns the resolved entries plus their total asset unit amount.
func (r *RPCServer) resolveCustomAssetOORInputs(ctx context.Context,
	assetRef string, currentOperatorKey *btcec.PublicKey, exitDelay uint32,
	customInputs []*waverpc.CustomOORInput) ([]resolvedCustomAssetInput,
	uint64, error) {

	clientKey := r.server.loadClientKeyDesc()
	resolved := make([]resolvedCustomAssetInput, 0, len(customInputs))
	var totalSelected uint64

	for i, ci := range customInputs {
		item, err := r.resolveCustomAssetOORInput(
			ctx, i, assetRef, clientKey, currentOperatorKey,
			exitDelay, ci,
		)
		if err != nil {
			return nil, 0, err
		}
		if item.desc.TaprootAssetAmount > math.MaxUint64-totalSelected {
			return nil, 0, status.Errorf(codes.InvalidArgument,
				"custom input %d asset amount overflow", i)
		}
		totalSelected += item.desc.TaprootAssetAmount
		resolved = append(resolved, item)
	}

	return resolved, totalSelected, nil
}

// resolveCustomAssetOORInput validates one explicit CustomOORInput against the
// requested asset, operator policy invariants, composed output script, spend
// path binding, and any locally stored VTXO record.
func (r *RPCServer) resolveCustomAssetOORInput(ctx context.Context, idx int,
	assetRef string, clientKey keychain.KeyDescriptor,
	currentOperatorKey *btcec.PublicKey, exitDelay uint32,
	ci *waverpc.CustomOORInput) (resolvedCustomAssetInput, error) {

	if ci == nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d is nil", idx)
	}
	if ci.GetPreserveSourceOwners() {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d: "+
				"preserve_source_owners is not supported for "+
				"SendAssetOOR", idx)
	}
	if len(ci.GetPayoutSignatures()) > 0 {
		msg := "custom input %d: payout_signatures require " +
			"preserve_source_owners"

		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, msg, idx)
	}

	outpoint, err := parseOutpointString(ci.GetOutpoint())
	if err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d: parse "+
				"outpoint %q: %v", idx, ci.GetOutpoint(), err)
	}

	template, compiled, err := parseCustomAssetPolicyTemplate(
		ci.GetVtxoPolicyTemplate(), currentOperatorKey,
	)
	if err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): %v", idx,
			outpoint, err)
	}

	if len(ci.GetSpendPath()) == 0 {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): "+
				"spend_path is required", idx, outpoint)
	}
	spendPath, err := arkscript.DecodeSpendPath(ci.GetSpendPath())
	if err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): decode "+
				"spend_path: %v", idx, outpoint, err)
	}
	if err := spendPath.Validate(); err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): invalid "+
				"spend_path: %v", idx, outpoint, err)
	}

	externalSigs, err := customTaprootScriptSignatures(
		ci.GetExternalSignatures(),
	)
	if err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): decode "+
				"external_signatures: %v", idx, outpoint, err)
	}

	desc, inlinePkg, err := r.mergeCustomAssetDescriptor(
		ctx, outpoint, assetRef, clientKey, currentOperatorKey,
		exitDelay, ci,
	)
	if err != nil {
		return resolvedCustomAssetInput{}, err
	}

	composed, err := arkscript.ComposeWithSiblingRoot(
		compiled, *desc.TaprootAssetRoot,
	)
	if err != nil {
		msg := "custom input %d (%s): compose policy with " +
			"taproot_asset_root: %v"

		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, msg, idx, outpoint, err)
	}
	expectedPkScript, err := composed.PkScript()
	if err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): derive "+
				"composed pk_script: %v", idx, outpoint, err)
	}
	if !bytes.Equal(expectedPkScript, desc.PkScript) {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): policy "+
				"template and taproot_asset_root do not match "+
				"pk_script", idx, outpoint)
	}
	if err := spendPath.VerifyBindsToPkScript(desc.PkScript); err != nil {
		msg := "custom input %d (%s): spend_path does not bind to " +
			"pk_script: %v"

		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, msg, idx, outpoint, err)
	}

	checkpointOperatorKey := currentOperatorKey
	if checkpointOperatorKey == nil {
		checkpointOperatorKey = desc.OperatorKey
	}
	participantKey := desc.ClientKey.PubKey
	if participantKey == nil {
		participantKey = clientKey.PubKey
	}
	if participantKey == nil {
		msg := "custom input %d (%s): wallet identity key is not " +
			"initialized"

		return resolvedCustomAssetInput{}, status.Errorf(
			codes.FailedPrecondition, msg, idx, outpoint)
	}

	ownerLeaf, ownerLeafPolicy, err := findSettlementOwnerLeaf(
		template, participantKey, checkpointOperatorKey,
		ci.GetSpendPath(),
	)
	if err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): derive "+
				"settlement owner leaf: %v", idx, outpoint, err)
	}
	if len(ownerLeaf) == 0 && len(ownerLeafPolicy) == 0 {
		ownerLeaf, ownerLeafPolicy, err = defaultCollabOwnerLeaf(
			participantKey, checkpointOperatorKey,
		)
		if err != nil {
			return resolvedCustomAssetInput{}, status.Errorf(
				codes.Internal, "custom input %d (%s): %v", idx,
				outpoint, err)
		}
	}

	transferInput := oor.TransferInput{
		VTXO:               desc,
		VTXOPolicyTemplate: bytes.Clone(ci.GetVtxoPolicyTemplate()),
		OwnerLeafScript:    ownerLeaf,
		OwnerLeafPolicy:    ownerLeafPolicy,
		CustomSpend:        spendPath,
		ExternalSignatures: externalSigs,
	}
	if err := transferInput.Validate(); err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): %v", idx,
			outpoint, err)
	}

	return resolvedCustomAssetInput{
		desc:          desc,
		transferInput: transferInput,
		inlinePackage: inlinePkg,
	}, nil
}

// parseCustomAssetPolicyTemplate decodes, compiles, and validates a custom
// input's uncomposed arkscript policy template against Ark invariants.
func parseCustomAssetPolicyTemplate(rawPolicy []byte,
	operatorKey *btcec.PublicKey) (*arkscript.PolicyTemplate,
	*arkscript.CompiledPolicy, error) {

	if len(rawPolicy) == 0 {
		return nil, nil, fmt.Errorf("vtxo_policy_template is required")
	}

	template, err := arkscript.DecodePolicyTemplate(rawPolicy)
	if err != nil {
		return nil, nil, fmt.Errorf("decode vtxo_policy_template: %w",
			err)
	}
	compiled, err := template.Compile()
	if err != nil {
		return nil, nil, fmt.Errorf("compile vtxo_policy_template: %w",
			err)
	}

	nodes := make([]arkscript.Node, len(template.Leaves))
	for i, leaf := range template.Leaves {
		nodes[i] = leaf.Node
	}
	if err := arkscript.ValidatePolicy(
		nodes, arkscript.PolicyValidationOpts{
			OperatorKey: operatorKey,
		},
	); err != nil {
		return nil, nil, fmt.Errorf("policy violates Ark "+
			"invariants: %w", err)
	}

	return template, compiled, nil
}

// mergeCustomAssetDescriptor merges inline CustomOORInput funding and Taproot
// Asset fields with any locally persisted VTXO descriptor, preserving lineage
// metadata while failing closed on any conflicting field.
func (r *RPCServer) mergeCustomAssetDescriptor(ctx context.Context,
	outpoint wire.OutPoint, assetRef string,
	clientKey keychain.KeyDescriptor, currentOperatorKey *btcec.PublicKey,
	exitDelay uint32, ci *waverpc.CustomOORInput) (*vtxo.Descriptor, bool,
	error) {

	if ci.GetAmountSat() < 0 {
		return nil, false, status.Errorf(codes.InvalidArgument,
			"custom input %s: amount_sat must not be negative",
			outpoint)
	}
	if (ci.GetAmountSat() > 0) != (len(ci.GetPkScript()) > 0) {
		return nil, false, status.Errorf(codes.InvalidArgument,
			"custom input %s: amount_sat and pk_script must be "+
				"set together", outpoint)
	}

	var stored *vtxo.Descriptor
	if r.server.vtxoStore != nil {
		var lookupErr error
		stored, lookupErr = r.server.vtxoStore.GetVTXO(ctx, outpoint)
		if lookupErr != nil &&
			!errors.Is(lookupErr, vtxo.ErrVTXONotFound) {
			return nil, false, status.Errorf(codes.Internal,
				"look up custom asset VTXO %s: %v", outpoint,
				lookupErr)
		}
	}

	var desc *vtxo.Descriptor
	if stored != nil {
		if ci.GetAmountSat() > 0 &&
			int64(stored.Amount) != ci.GetAmountSat() {
			return nil, false, status.Errorf(codes.InvalidArgument,
				"custom input %s: amount_sat differs from "+
					"stored VTXO", outpoint)
		}
		if len(ci.GetPkScript()) > 0 &&
			!bytes.Equal(stored.PkScript, ci.GetPkScript()) {
			return nil, false, status.Errorf(codes.InvalidArgument,
				"custom input %s: pk_script differs from "+
					"stored VTXO", outpoint)
		}
		if len(stored.PolicyTemplate) > 0 &&
			!bytes.Equal(
				stored.PolicyTemplate,
				ci.GetVtxoPolicyTemplate(),
			) {
			return nil, false, status.Errorf(codes.InvalidArgument,
				"custom input %s: vtxo_policy_template "+
					"differs from stored VTXO", outpoint)
		}

		copied := *stored
		copied.PkScript = bytes.Clone(stored.PkScript)
		copied.PolicyTemplate = bytes.Clone(ci.GetVtxoPolicyTemplate())
		if stored.TaprootAssetRoot != nil {
			rootCopy := *stored.TaprootAssetRoot
			copied.TaprootAssetRoot = &rootCopy
		}
		copied.TaprootAssetSealedPackage = bytes.Clone(
			stored.TaprootAssetSealedPackage,
		)
		if copied.ClientKey.PubKey == nil {
			copied.ClientKey = clientKey
		}
		if copied.OperatorKey == nil {
			copied.OperatorKey = currentOperatorKey
		}
		if copied.RelativeExpiry == 0 {
			copied.RelativeExpiry = exitDelay
		}
		desc = &copied
	} else {
		if ci.GetAmountSat() <= 0 || len(ci.GetPkScript()) == 0 {
			return nil, false, status.Errorf(codes.InvalidArgument,
				"custom input %s: amount_sat and pk_script "+
					"are required when VTXO is not in the "+
					"local store", outpoint)
		}

		desc = &vtxo.Descriptor{
			Outpoint: outpoint,
			Amount:   btcutil.Amount(ci.GetAmountSat()),
			PkScript: bytes.Clone(ci.GetPkScript()),
			PolicyTemplate: bytes.Clone(
				ci.GetVtxoPolicyTemplate(),
			),
			ClientKey:      clientKey,
			OperatorKey:    currentOperatorKey,
			RelativeExpiry: exitDelay,
		}
	}

	inlinePkg, err := reconcileCustomAssetMetadata(
		desc, stored, assetRef, ci,
	)
	if err != nil {
		return nil, false, err
	}

	return desc, inlinePkg, nil
}

// reconcileCustomAssetMetadata validates and applies optional inline Taproot
// Asset metadata and sealed package bytes onto desc, falling back to stored
// values when omitted and rejecting partial or conflicting fields.
func reconcileCustomAssetMetadata(desc, stored *vtxo.Descriptor,
	assetRef string, ci *waverpc.CustomOORInput) (bool, error) {

	inlineRoot, err := parseOptionalTaprootAssetRoot(
		ci.GetTaprootAssetRoot(),
	)
	if err != nil {
		return false, err
	}
	inlineRefRaw := ci.GetTaprootAssetRef()
	inlineAmt := ci.GetTaprootAssetAmount()
	hasRoot := inlineRoot != nil
	hasRef := inlineRefRaw != ""
	hasAmt := inlineAmt != 0
	if (hasRoot || hasRef || hasAmt) && !(hasRoot && hasRef && hasAmt) {
		return false, status.Errorf(codes.InvalidArgument, "custom "+
			"input %s: taproot_asset_root, taproot_asset_ref, and "+
			"taproot_asset_amount must all be set together or "+
			"all omitted", desc.Outpoint)
	}

	if hasRoot {
		parsedInlineRef, err := tapsdk.ParseAssetRef(inlineRefRaw)
		if err != nil {
			msg := "custom input %s: invalid taproot_asset_ref: %v"

			return false, status.Errorf(codes.InvalidArgument, msg,
				desc.Outpoint, err)
		}
		inlineRef := parsedInlineRef.String()
		if !strings.EqualFold(inlineRef, assetRef) {
			msg := "custom input %s: taproot_asset_ref %s does " +
				"not match request asset_ref %s"

			return false, status.Errorf(codes.InvalidArgument, msg,
				desc.Outpoint, inlineRef, assetRef)
		}
		if stored != nil && stored.TaprootAssetRoot != nil &&
			*stored.TaprootAssetRoot != *inlineRoot {
			return false, status.Errorf(codes.InvalidArgument,
				"custom input %s: taproot_asset_root differs "+
					"from stored VTXO", desc.Outpoint)
		}
		if stored != nil && stored.TaprootAssetRef != "" &&
			!strings.EqualFold(stored.TaprootAssetRef, inlineRef) {
			return false, status.Errorf(codes.InvalidArgument,
				"custom input %s: taproot_asset_ref differs "+
					"from stored VTXO", desc.Outpoint)
		}
		if stored != nil && stored.TaprootAssetAmount != 0 &&
			stored.TaprootAssetAmount != inlineAmt {

			msg := "custom input %s: taproot_asset_amount " +
				"differs from stored VTXO"

			return false, status.Errorf(codes.InvalidArgument, msg,
				desc.Outpoint)
		}

		desc.TaprootAssetRoot = inlineRoot
		desc.TaprootAssetRef = inlineRef
		desc.TaprootAssetAmount = inlineAmt
	} else {
		if desc.TaprootAssetRoot == nil || desc.TaprootAssetRef == "" ||
			desc.TaprootAssetAmount == 0 {

			msg := "custom input %s: missing Taproot Asset " +
				"metadata (taproot_asset_root, " +
				"taproot_asset_ref, taproot_asset_amount)"

			return false, status.Errorf(codes.InvalidArgument, msg,
				desc.Outpoint)
		}
		if !strings.EqualFold(desc.TaprootAssetRef, assetRef) {
			return false, status.Errorf(codes.InvalidArgument,
				"custom input %s: stored taproot_asset_ref %s "+
					"does not match request asset_ref %s",
				desc.Outpoint, desc.TaprootAssetRef, assetRef)
		}
	}

	inlinePkgBytes := ci.GetTaprootAssetSealedPackage()
	if len(inlinePkgBytes) > 0 {
		if stored != nil && len(stored.TaprootAssetSealedPackage) > 0 &&
			!bytes.Equal(
				stored.TaprootAssetSealedPackage,
				inlinePkgBytes,
			) {

			msg := "custom input %s: " +
				"taproot_asset_sealed_package differs from " +
				"stored VTXO"

			return false, status.Errorf(codes.InvalidArgument, msg,
				desc.Outpoint)
		}
		desc.TaprootAssetSealedPackage = bytes.Clone(inlinePkgBytes)

		return true, nil
	}

	if len(desc.TaprootAssetSealedPackage) == 0 {
		return false, status.Errorf(codes.InvalidArgument, "custom "+
			"input %s: missing taproot_asset_sealed_package",
			desc.Outpoint)
	}

	return false, nil
}

// assetOORInputs bundles the per-input representations built from selected
// asset VTXOs for tapassets.BuildOORTransfer, carrier planning, and the OOR
// session actor.
type assetOORInputs struct {
	assetInputs    []tapassets.OORAssetInput
	transferInputs []oor.TransferInput
	carriers       []oortx.CarrierInput
}

// loadAssetOORInputs loads the full descriptors, asset pieces, proof
// verifiers, and collaborative leaves for the selected asset VTXOs.
// Checkpoint owner leaves are built under currentOperatorKey so asset VTXOs
// created before an operator key rotation remain spendable OOR.
func (r *RPCServer) loadAssetOORInputs(ctx context.Context, assetRef string,
	currentOperatorKey *btcec.PublicKey,
	selected []wallet.SelectedAssetVTXO) (*assetOORInputs, error) {

	out := &assetOORInputs{
		assetInputs: make(
			[]tapassets.OORAssetInput, 0, len(selected),
		),
		transferInputs: make([]oor.TransferInput, 0, len(selected)),
		carriers:       make([]oortx.CarrierInput, 0, len(selected)),
	}

	for _, sv := range selected {
		desc, err := r.server.vtxoStore.GetVTXO(ctx, sv.Outpoint)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "load "+
				"selected asset VTXO %s: %v", sv.Outpoint, err)
		}
		if desc == nil || desc.TaprootAssetRoot == nil ||
			!strings.EqualFold(desc.TaprootAssetRef, assetRef) ||
			desc.TaprootAssetAmount == 0 ||
			len(desc.TaprootAssetSealedPackage) == 0 {
			return nil, status.Errorf(codes.FailedPrecondition,
				"selected VTXO %s has incomplete asset state",
				sv.Outpoint)
		}
		if desc.ClientKey.PubKey == nil || desc.OperatorKey == nil {
			return nil, status.Errorf(codes.FailedPrecondition,
				"selected asset VTXO %s has no signing keys",
				sv.Outpoint)
		}

		pieces, err := r.decodeAssetVTXOPieces(
			desc.TaprootAssetSealedPackage, desc.Outpoint,
			desc.TaprootAssetAmount,
		)
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition,
				"%v", err)
		}

		vtxoPolicy := bytes.Clone(desc.PolicyTemplate)
		if len(vtxoPolicy) == 0 {
			vtxoPolicy, err = arkscript.EncodeStandardVTXOTemplate(
				desc.ClientKey.PubKey, desc.OperatorKey,
				desc.RelativeExpiry,
			)
			if err != nil {
				return nil, status.Errorf(codes.Internal,
					"encode standard policy for asset "+
						"VTXO %s: %v", sv.Outpoint, err)
			}
		}

		checkpointOperatorKey := currentOperatorKey
		if checkpointOperatorKey == nil {
			checkpointOperatorKey = desc.OperatorKey
		}

		ownerLeafScript, ownerLeafPolicy, err := defaultCollabOwnerLeaf(
			desc.ClientKey.PubKey, checkpointOperatorKey,
		)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "asset VTXO "+
				"%s: %v", sv.Outpoint, err)
		}

		verifier, err := r.buildAssetInputProofVerifier(ctx, desc)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "build "+
				"proof verifier for asset VTXO %s: %v",
				sv.Outpoint, err)
		}

		out.assetInputs = append(
			out.assetInputs, tapassets.OORAssetInput{
				Checkpoint: oortx.CheckpointInput{
					SpentVTXO: oortx.SpentVTXORef{
						Outpoint: desc.Outpoint,
						Output: wire.NewTxOut(
							int64(desc.Amount),
							desc.PkScript,
						),
					},
					OwnerLeafScript: ownerLeafScript,
					OwnerLeafPolicy: ownerLeafPolicy,
				},
				Pieces:   pieces,
				Verifier: verifier,
			},
		)
		out.transferInputs = append(
			out.transferInputs, oor.TransferInput{
				VTXO:               desc,
				OwnerLeafScript:    ownerLeafScript,
				OwnerLeafPolicy:    ownerLeafPolicy,
				VTXOPolicyTemplate: vtxoPolicy,
				ReserveEpoch:       sv.ReserveEpoch,
			},
		)
		out.carriers = append(out.carriers, oortx.CarrierInput{
			Amount: desc.Amount,
		})
	}

	return out, nil
}

// buildCustomAssetInputProofVerifier constructs a ConfirmedProofVerifier for a
// custom asset VTXO. When the descriptor carries no commitment-tree lineage and
// ChainDepth is 0 (for example, an inline OOR-created input not yet persisted
// in vtxoStore), it falls back to locally persisted OOR artifact packages and
// returns FailedPrecondition when neither lineage nor a local package exists.
func (r *RPCServer) buildCustomAssetInputProofVerifier(ctx context.Context,
	desc *vtxo.Descriptor) (customanchor.ConfirmedProofVerifier, error) {

	if len(lineageAnchorsFromAncestry(desc.Ancestry)) > 0 ||
		desc.ChainDepth > 0 {

		verifier, err := r.buildAssetInputProofVerifier(ctx, desc)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "build "+
				"proof verifier for custom asset VTXO %s: %v",
				desc.Outpoint, err)
		}

		return verifier, nil
	}

	missingErr := status.Errorf(codes.FailedPrecondition, "custom asset "+
		"VTXO %s has no local commitment lineage or OOR package",
		desc.Outpoint)

	pkgStore := r.newLocalOORArtifactStore()
	if pkgStore == nil {
		return nil, missingErr
	}

	resolved, err := pkgStore.ResolveUnrollPackages(ctx, desc.Outpoint)
	if errors.Is(err, types.ErrOORBindingOutpointNotFound) {
		return nil, missingErr
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "resolve OOR "+
			"packages for custom asset VTXO %s: %v", desc.Outpoint,
			err)
	}
	if resolved == nil || len(resolved.Packages) == 0 {
		return nil, missingErr
	}

	packages, err := oorPackageTxsFromBundles(resolved.Packages)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if len(packages) == 0 {
		return nil, missingErr
	}

	chainVerifier, err := tapassets.NewLocalProofChainVerifier(
		r.server.assetClient,
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "create proof chain "+
			"verifier: %v", err)
	}

	verifier, err := tapassets.NewOORProofVerifier(
		chainVerifier, nil, packages,
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "build proof "+
			"verifier for custom asset VTXO %s: %v", desc.Outpoint,
			err)
	}

	return verifier, nil
}

// buildAssetInputProofVerifier constructs a ConfirmedProofVerifier bound to
// the daemon's embedded engine and the VTXO's persisted commitment-tree
// ancestry and local OOR package chain.
func (r *RPCServer) buildAssetInputProofVerifier(ctx context.Context,
	desc *vtxo.Descriptor) (customanchor.ConfirmedProofVerifier, error) {

	chainVerifier, err := tapassets.NewLocalProofChainVerifier(
		r.server.assetClient,
	)
	if err != nil {
		return nil, err
	}

	lineage := lineageAnchorsFromAncestry(desc.Ancestry)

	var packages []tapassets.OORPackageTxs
	if desc.ChainDepth > 0 {
		pkgStore := r.newLocalOORArtifactStore()
		if pkgStore == nil {
			return nil, fmt.Errorf("OOR artifact store not " +
				"initialized for OOR asset VTXO")
		}
		resolved, err := pkgStore.ResolveUnrollPackages(
			ctx, desc.Outpoint,
		)
		if err != nil {
			return nil, fmt.Errorf("resolve OOR packages for "+
				"%s: %w", desc.Outpoint, err)
		}
		packages, err = oorPackageTxsFromBundles(resolved.Packages)
		if err != nil {
			return nil, err
		}
	}

	return tapassets.NewOORProofVerifier(chainVerifier, lineage, packages)
}

// oorPackageTxsFromBundles extracts unsigned Ark and checkpoint transactions
// from persisted OOR package bundles.
func oorPackageTxsFromBundles(bundles []*db.OORPackageBundle) (
	[]tapassets.OORPackageTxs, error) {

	packages := make([]tapassets.OORPackageTxs, 0, len(bundles))
	for _, bundle := range bundles {
		if bundle == nil || bundle.ArkPSBT == nil ||
			bundle.ArkPSBT.UnsignedTx == nil {

			continue
		}
		cpTxs, err := unsignedTxsFromPSBTs(
			bundle.FinalCheckpointPSBTs,
		)
		if err != nil {
			return nil, fmt.Errorf("decode checkpoint txs for "+
				"session %s: %w", bundle.SessionID, err)
		}
		packages = append(packages, tapassets.OORPackageTxs{
			ArkTx:         bundle.ArkPSBT.UnsignedTx,
			CheckpointTxs: cpTxs,
		})
	}

	return packages, nil
}

// requiredAssetOORLeaseSat computes the minimum operator carrier float lease
// value needed for newAssetLeafCount leaves at outputFloor while ensuring
// operator float change (LeaseValue - floors + sum(carriers)) is at least
// outputFloor even if the operator raised the floor above older input
// carriers.
func requiredAssetOORLeaseSat(carriers []oortx.CarrierInput,
	newAssetLeafCount int,
	outputFloor btcutil.Amount) (btcutil.Amount, error) {

	floors, err := oortx.RequiredCarrierLeaseSat(
		newAssetLeafCount, outputFloor,
	)
	if err != nil {
		return 0, err
	}

	var reclaimed btcutil.Amount
	for i, c := range carriers {
		if c.Amount <= 0 || c.Amount > btcutil.MaxSatoshi {
			return 0, fmt.Errorf("asset input %d carrier value %d "+
				"is invalid", i, c.Amount)
		}
		if c.Amount > btcutil.MaxSatoshi-reclaimed {
			return 0, fmt.Errorf("reclaimed carrier sum overflows")
		}
		reclaimed += c.Amount
	}

	if reclaimed >= outputFloor {
		return floors, nil
	}

	topUp := outputFloor - reclaimed
	if topUp > btcutil.MaxSatoshi-floors {
		return 0, fmt.Errorf("required carrier lease overflows")
	}

	return floors + topUp, nil
}

// leaseOORCarrier requests one operator carrier float VTXO lease covering
// requiredSat over the authenticated operator mailbox client.
func (r *RPCServer) leaseOORCarrier(ctx context.Context,
	requiredSat btcutil.Amount, idempotencyKey string) (
	*oor.OORCarrierLease, error) {

	if r.oorCarrierLeaseOverride != nil {
		return r.oorCarrierLeaseOverride(
			ctx, requiredSat, idempotencyKey,
		)
	}

	if r.server.ark == nil {
		return nil, status.Errorf(codes.Unavailable, "authenticated "+
			"operator client not initialized")
	}

	var opts []mailboxrpc.RPCOptions
	if idempotencyKey != "" {
		opts = append(opts, mailboxrpc.RPCOptions{
			IdempotencyKey: "asset-oor-lease:" + idempotencyKey,
		})
	}

	resp, err := r.server.ark.LeaseOORCarrier(
		ctx, &arkrpc.LeaseOORCarrierRequest{
			RequiredSat: int64(requiredSat),
		}, opts...,
	)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "lease OOR "+
			"carrier float: %v", err)
	}

	outpoint, err := wire.NewOutPointFromString(resp.GetOutpoint())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "parse leased "+
			"carrier outpoint %q: %v", resp.GetOutpoint(), err)
	}

	lease := &oor.OORCarrierLease{
		Outpoint:       *outpoint,
		Value:          btcutil.Amount(resp.GetValueSat()),
		PolicyTemplate: bytes.Clone(resp.GetVtxoPolicyTemplate()),
		PkScript:       bytes.Clone(resp.GetPkScript()),
		ExpiresAtUnix:  resp.GetExpiresAtUnix(),
	}
	if err := lease.Validate(); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "invalid "+
			"operator carrier lease: %v", err)
	}

	return lease, nil
}

// previewSendAssetOOR validates live asset VTXO availability without locking
// VTXOs, leasing a carrier float, or submitting a transfer.
func (r *RPCServer) previewSendAssetOOR(ctx context.Context, assetRef string,
	amount uint64) (*waverpc.SendAssetOORResponse, error) {

	if r.server.vtxoStore == nil {
		return nil, status.Errorf(codes.Internal, "VTXO store not "+
			"initialized")
	}

	liveDescs, err := r.server.vtxoStore.ListVTXOsByStatus(
		ctx, vtxo.VTXOStatusLive,
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list live VTXOs: %v",
			err)
	}

	selected, totalSelected, err := vtxo.SelectAssetVTXOCandidates(
		liveDescs, assetRef, amount, tapassets.MaxOORAssetInputs,
	)
	if err != nil {
		return nil, status.Errorf(vtxoAdmissionCode(err), "asset VTXO "+
			"preview failed: %v", err)
	}

	return &waverpc.SendAssetOORResponse{
		Status:             "preview",
		SelectedInputCount: uint32(len(selected)),
		AssetChangeAmount:  totalSelected - amount,
	}, nil
}

// replaySendAssetOORByIdempotencyKey returns an existing durable keyed session
// before selecting asset VTXOs or leasing an operator carrier float, verifying
// that the caller's asset, amount, and destination policy match the original
// attempt.
func (r *RPCServer) replaySendAssetOORByIdempotencyKey(ctx context.Context, key,
	assetRef string, amount uint64, recipientPolicy []byte) (
	*waverpc.SendAssetOORResponse, bool, error) {

	attempt, found, err := r.findOutgoingOORSessionByIdempotencyKey(
		ctx, key,
	)
	if err != nil {
		return nil, true, err
	}
	if !found {
		return nil, false, nil
	}

	sessionID := oor.SessionID(attempt.SessionID)
	var (
		hasReplay bool
		replay    oor.OutgoingAssetReplay
	)
	if len(attempt.RequestData) > 0 {
		if !oor.IsOutgoingAssetReplayData(attempt.RequestData) {
			return nil, true, status.Errorf(codes.AlreadyExists,
				"idempotency key already identifies a "+
					"different OOR request")
		}

		replay, err = oor.DecodeOutgoingAssetReplayData(
			attempt.RequestData,
		)
		if err != nil {
			return nil, true, status.Errorf(codes.DataLoss,
				"decode asset OOR dispatch request: %v", err)
		}
		if replay.AssetRef != assetRef ||
			replay.AssetAmount != amount ||
			!bytes.Equal(replay.RecipientPolicy, recipientPolicy) {
			return nil, true, status.Errorf(codes.AlreadyExists,
				"idempotency key already identifies a "+
					"different asset OOR request")
		}
		hasReplay = true
	}

	replayStatus, prePONR, err := r.outgoingOORReplayStatus(ctx, sessionID)
	if err != nil {
		return nil, true, err
	}
	if replayStatus == "failed" {
		return &waverpc.SendAssetOORResponse{
			Status:           replayStatus,
			SessionId:        sessionID.String(),
			FailedBeforePonr: prePONR,
		}, true, nil
	}

	resp := &waverpc.SendAssetOORResponse{
		Status:    "submitted",
		SessionId: sessionID.String(),
	}
	if hasReplay {
		op := wire.OutPoint{
			Hash:  chainhash.Hash(sessionID),
			Index: replay.OutputIndex,
		}
		resp.RecipientOutpoint = op.String()
		resp.SelectedInputCount = replay.SelectedInputCount
		resp.AssetChangeAmount = replay.AssetChangeAmount
		resp.SenderBtcChangeSat = replay.SenderBtcChangeSat
		if replay.TaprootAssetRoot != nil {
			resp.TaprootAssetRoot = bytes.Clone(
				replay.TaprootAssetRoot[:],
			)
			pkScript, err := composedPolicyPkScript(
				replay.RecipientPolicy,
				*replay.TaprootAssetRoot,
			)
			if err != nil {
				return nil, true, status.Errorf(codes.DataLoss,
					"derive asset OOR recipient script: %v",
					err)
			}
			resp.RecipientPkScript = pkScript
		}
	}

	return resp, true, nil
}

// composedPolicyPkScript compiles a serialized uncomposed arkscript policy
// template, composes it with assetRoot, and returns the resulting P2TR script.
func composedPolicyPkScript(policyTemplate []byte,
	assetRoot chainhash.Hash) ([]byte, error) {

	template, err := arkscript.DecodePolicyTemplate(policyTemplate)
	if err != nil {
		return nil, err
	}
	compiled, err := template.Compile()
	if err != nil {
		return nil, err
	}
	composed, err := arkscript.ComposeWithSiblingRoot(compiled, assetRoot)
	if err != nil {
		return nil, err
	}

	return composed.PkScript()
}

// resolveAssetOORRecipientPolicy converts the SendAssetOOR destination oneof
// into a validated uncomposed Ark VTXO policy template.
func resolveAssetOORRecipientPolicy(req *waverpc.SendAssetOORRequest,
	terms *types.OperatorTerms) ([]byte, error) {

	switch d := req.Destination.(type) {
	case *waverpc.SendAssetOORRequest_Pubkey:
		if len(d.Pubkey) == 0 {
			return nil, status.Errorf(codes.InvalidArgument,
				"recipient pubkey must be provided")
		}
		recipientKey, err := schnorr.ParsePubKey(d.Pubkey)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"invalid recipient pubkey: %v", err)
		}

		policyBytes, err := arkscript.EncodeStandardVTXOTemplate(
			recipientKey, terms.PubKey, terms.VTXOExitDelay,
		)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "encode "+
				"recipient policy template: %v", err)
		}

		return policyBytes, nil

	case *waverpc.SendAssetOORRequest_PolicyTemplate:
		if len(d.PolicyTemplate) == 0 {
			return nil, status.Errorf(codes.InvalidArgument,
				"recipient policy_template must be provided")
		}
		template, err := arkscript.DecodePolicyTemplate(
			d.PolicyTemplate,
		)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"decode recipient policy_template: %v", err)
		}
		if _, err := template.Compile(); err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"compile recipient policy_template: %v", err)
		}

		nodes := make([]arkscript.Node, len(template.Leaves))
		for i, leaf := range template.Leaves {
			nodes[i] = leaf.Node
		}
		if err := arkscript.ValidatePolicy(
			nodes, arkscript.PolicyValidationOpts{
				OperatorKey: terms.PubKey,
			},
		); err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"policy violates Ark invariants: %v", err)
		}

		return bytes.Clone(d.PolicyTemplate), nil

	default:
		return nil, status.Errorf(codes.InvalidArgument, "recipient "+
			"destination (pubkey or policy_template) is required")
	}
}

// deriveAssetOORTransferDigest derives a non-zero 32-byte digest scoping the
// OP_TRUE script keys of this transfer's asset outputs.
func deriveAssetOORTransferDigest(assetRef string, amount uint64,
	recipientPolicy []byte, inputs []oor.TransferInput,
	floatOutpoint wire.OutPoint,
	idempotencyKey string) (tapsdk.Hash, error) {

	h := sha256.New()
	_, _ = h.Write([]byte("wavelength/asset-oor/v1"))
	_, _ = h.Write([]byte(assetRef))
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], amount)
	_, _ = h.Write(buf[:])
	_, _ = h.Write(recipientPolicy)
	for _, in := range inputs {
		_, _ = h.Write(in.VTXO.Outpoint.Hash[:])
		binary.BigEndian.PutUint32(buf[:4], in.VTXO.Outpoint.Index)
		_, _ = h.Write(buf[:4])
	}
	_, _ = h.Write(floatOutpoint.Hash[:])
	binary.BigEndian.PutUint32(buf[:4], floatOutpoint.Index)
	_, _ = h.Write(buf[:4])

	if idempotencyKey != "" {
		_, _ = h.Write([]byte(idempotencyKey))
	} else {
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return tapsdk.Hash{}, err
		}
		_, _ = h.Write(nonce[:])
	}

	var digest tapsdk.Hash
	copy(digest[:], h.Sum(nil))
	if digest == (tapsdk.Hash{}) {
		digest[0] = 1
	}

	return digest, nil
}

// findAssetOORRecipientOutput returns the canonical recipient output entry
// created for the requested recipient policy, asset reference, and amount.
func findAssetOORRecipientOutput(recipients []oortx.RecipientOutput,
	recipientPolicy []byte, assetRef string,
	amount uint64) (oortx.RecipientOutput, error) {

	for _, r := range recipients {
		if r.Asset == nil {
			continue
		}
		if r.Asset.Ref == assetRef && r.Asset.Amount == amount &&
			bytes.Equal(r.VTXOPolicyTemplate, recipientPolicy) {
			return r, nil
		}
	}

	return oortx.RecipientOutput{}, fmt.Errorf("recipient asset output " +
		"not found in built transfer")
}

// cleanupCanceledAssetSelection awaits an in-flight asset VTXO selection whose
// caller canceled before receiving the response, and unlocks any VTXOs that
// were reserved before the cancellation took effect.
func (r *RPCServer) cleanupCanceledAssetSelection(ctx context.Context,
	future actor.Future[wallet.WalletResp]) {

	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), submittedOORCleanupTimeout,
	)

	r.cleanupWorkers.Add(1)
	go func() {
		defer r.cleanupWorkers.Done()
		defer cancel()

		resp, err := future.Await(cleanupCtx).Unpack()
		if err != nil {
			return
		}
		locked, ok := resp.(*wallet.SelectAndLockAssetVTXOsResponse)
		if !ok || len(locked.SelectedVTXOs) == 0 {
			return
		}

		unlockCtx, unlockCancel := context.WithTimeout(
			context.WithoutCancel(ctx), submittedOORUnlockTimeout,
		)
		defer unlockCancel()

		r.unlockSelectedVTXOsBestEffort(
			unlockCtx, toCompatLockedVTXOs(locked),
		)
	}()
}

// toCompatLockedVTXOs adapts a SelectAndLockAssetVTXOsResponse into the
// SelectAndLockVTXOsResponse shape expected by unlockSelectedVTXOsBestEffort
// and cleanupSubmittedOORStart.
func toCompatLockedVTXOs(
	locked *wallet.SelectAndLockAssetVTXOsResponse,
) *wallet.SelectAndLockVTXOsResponse {

	if locked == nil {
		return nil
	}

	selected := make([]wallet.SelectedVTXO, 0, len(locked.SelectedVTXOs))
	var total btcutil.Amount
	for _, sv := range locked.SelectedVTXOs {
		selected = append(selected, wallet.SelectedVTXO{
			Outpoint:     sv.Outpoint,
			ReserveEpoch: sv.ReserveEpoch,
			Amount:       sv.Amount,
			PkScript:     sv.PkScript,
		})
		total += sv.Amount
	}

	return &wallet.SelectAndLockVTXOsResponse{
		SelectedVTXOs: selected,
		TotalSelected: total,
	}
}

// lineageAnchorsFromAncestry converts VTXO ancestry fragments into
// tapassets.OORLineageAnchor entries for OOR proof verification.
func lineageAnchorsFromAncestry(
	ancestry []vtxo.Ancestry) []tapassets.OORLineageAnchor {

	anchors := make([]tapassets.OORLineageAnchor, 0, len(ancestry))
	for _, anc := range ancestry {
		if anc.CommitmentTxID == (chainhash.Hash{}) ||
			anc.TreePath == nil {

			continue
		}
		anchors = append(anchors, tapassets.OORLineageAnchor{
			CommitmentTxID: anc.CommitmentTxID,
			TreePath:       anc.TreePath,
		})
	}

	return anchors
}

// unsignedTxsFromPSBTs extracts unsigned transactions from a slice of PSBTs.
func unsignedTxsFromPSBTs(packets []*psbt.Packet) ([]*wire.MsgTx, error) {
	txs := make([]*wire.MsgTx, 0, len(packets))
	for i, pkt := range packets {
		if pkt == nil || pkt.UnsignedTx == nil {
			return nil, fmt.Errorf("psbt %d has nil unsigned tx", i)
		}
		txs = append(txs, pkt.UnsignedTx)
	}

	return txs, nil
}
