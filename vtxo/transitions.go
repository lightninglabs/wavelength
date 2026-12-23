package vtxo

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/build"
	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/tx"
	"github.com/lightninglabs/wavelength/lib/types"
	fn "github.com/lightningnetwork/lnd/fn/v2"
)

// stateAfterForfeitRelease picks the state a VTXO returns to when a round
// releases its forfeit reservation before the point of no return.
//
// The naive answer, LiveState, is wrong for a reclaim. A reclaim commits an
// already-expired VTXO to a round; if that round fails, restoring the VTXO to
// live puts value the operator may already have swept back into spendable
// balance and coin selection. A payment funded from it would build on a dead
// lineage and the recipient would receive nothing.
//
// lastHeight is the most recent chain height the releasing state observed.
// Zero means "unknown" and resolves to live: without a height there is no
// evidence of expiry, and wrongly quarantining an ordinary refresh would drop
// live value out of the wallet's balance. That case only arises after a
// restart, before the first block epoch reaches the reservation.
func stateAfterForfeitRelease(cfg *ExpiryConfig, vtxo *Descriptor,
	lastHeight int32) VTXOState {

	expired := lastHeight > 0 &&
		cfg.CheckExpiry(vtxo, lastHeight) == ExpiryStatusExpired

	if !expired {
		return &LiveState{
			VTXO:              vtxo,
			LastCheckedHeight: lastHeight,
		}
	}

	return &ExpiredState{
		VTXO:           vtxo,
		ObservedHeight: lastHeight,
	}
}

// forfeitReleaseTransition builds the release transition for the state
// returned by stateAfterForfeitRelease, persisting the matching status so the
// durable row agrees with the in-memory state across a restart.
func forfeitReleaseTransition(next VTXOState,
	outpoint wire.OutPoint) *VTXOStateTransition {

	status := VTXOStatusLive
	if _, expired := next.(*ExpiredState); expired {
		status = VTXOStatusExpired
	}

	return &VTXOStateTransition{
		NextState: next,
		NewEvents: fn.Some(VTXOEmittedEvent{
			Outbox: []VTXOOutMsg{
				&VTXOStatusUpdate{
					Outpoint:  outpoint,
					NewStatus: status,
				},
			},
		}),
	}
}

// ProcessEvent handles events in LiveState. The VTXO monitors block epochs for
// expiry and can receive forfeit requests from the round actor.
func (s *LiveState) ProcessEvent(ctx context.Context, event VTXOEvent,
	env *VTXOEnvironment) (*VTXOStateTransition, error) {

	switch evt := event.(type) {
	case *BlockEpochEvent:
		return s.handleBlockEpoch(ctx, evt, env)

	case *criticalRefreshEvent:
		s.LastCheckedHeight = evt.Height
		if s.VTXO.TaprootAssetRoot != nil {
			return &VTXOStateTransition{NextState: s}, nil
		}

		return s.autoRefreshTransition(evt.Height, false, env), nil

	case *CohortRefreshEvent:
		return s.handleCohortRefresh(evt, env)

	case *SpendReserveEvent:
		return s.handleSpendReserve(ctx, evt, env)

	case *PendingForfeitEvent:
		return s.handlePendingForfeit(ctx, evt, env)

	case *ForfeitRequestEvent:
		return s.handleForfeitRequest(ctx, evt, env)

	case *ResumeVTXOEvent:
		// On resume, stay in LiveState and re-check expiry on next
		// block.
		return &VTXOStateTransition{
			NextState: s,
		}, nil

	case *ForceUnrollEvent:
		return s.handleForceUnroll(ctx, evt)

	case *ExitFailedEvent, *ExitConfirmedEvent, *ExitConflictedEvent:
		// A duplicate or stale exit-outcome event for a VTXO that is
		// already live (e.g. boot reconciliation re-delivering a
		// recovery that already landed). Idempotent no-op: the VTXO is
		// live, which is the recovered state. ExitConfirmedEvent and
		// ExitConflictedEvent should never reach a live VTXO, but
		// ignoring them is safer than retiring a live coin on a stray
		// signal.
		return &VTXOStateTransition{
			NextState: s,
		}, nil

	case *VTXOFailedEvent:
		return &VTXOStateTransition{
			NextState: &FailedState{
				VTXO:        s.VTXO,
				Reason:      evt.Reason,
				Error:       evt.Error,
				Recoverable: evt.Recoverable,
			},
		}, nil

	default:
		return nil, fmt.Errorf("live: unexpected event: %T", event)
	}
}

// handleCohortRefresh joins an expiry-driven sibling cohort while preserving
// the VTXO's own critical-exit decision. A stale/mismatched request is a
// no-op; critical or expired coins remain on their normal block-epoch path.
func (s *LiveState) handleCohortRefresh(evt *CohortRefreshEvent,
	env *VTXOEnvironment) (*VTXOStateTransition, error) {

	if evt.BatchExpiry <= 0 || s.VTXO.BatchExpiry != evt.BatchExpiry {
		return &VTXOStateTransition{NextState: s}, nil
	}

	status := env.ExpiryConfig.CheckExpiry(s.VTXO, evt.Height)
	if status != ExpiryStatusSafe && status != ExpiryStatusNeedsRefresh {
		return &VTXOStateTransition{NextState: s}, nil
	}

	s.LastCheckedHeight = evt.Height

	return s.autoRefreshTransition(evt.Height, true, env), nil
}

// autoRefreshTransition reserves this VTXO for expiry-driven cooperative
// maintenance and emits the round request. Both threshold-triggered and
// manager-cohort paths use it so their persistence and provenance cannot
// drift.
func (s *LiveState) autoRefreshTransition(height int32, cohortMember bool,
	env *VTXOEnvironment) *VTXOStateTransition {

	// Refuse impossible replacement outputs before reserving the input.
	// The coin remains live for manual aggregation or unilateral exit.
	if !env.ExpiryConfig.canAutoRefresh(s.VTXO, height) {
		return &VTXOStateTransition{NextState: s}
	}

	outbox := []VTXOOutMsg{
		&ForfeitRequest{
			VTXOOutpoint:      s.VTXO.Outpoint,
			LastCheckedHeight: height,
			ExpandCohort:      !cohortMember,
			CohortMember:      cohortMember,
		},
		&VTXOStatusUpdate{
			Outpoint:  s.VTXO.Outpoint,
			NewStatus: VTXOStatusPendingForfeit,
		},
	}

	return &VTXOStateTransition{
		NextState: &PendingForfeitState{
			VTXO:              s.VTXO,
			RequestedAtHeight: height,
		},
		NewEvents: fn.Some(VTXOEmittedEvent{Outbox: outbox}),
	}
}

// handlePendingForfeit commits this VTXO to cooperative consumption before the
// round has concrete connector details. The VTXO becomes unavailable for other
// operations while awaiting the later ForfeitRequestEvent.
func (s *LiveState) handlePendingForfeit(_ context.Context,
	evt *PendingForfeitEvent, _ *VTXOEnvironment) (*VTXOStateTransition,
	error) {

	if s.VTXO.TaprootAssetRoot != nil && !evt.AllowAssetTransition {
		return nil, ErrAssetVTXORequiresTransition
	}

	return &VTXOStateTransition{
		NextState: &PendingForfeitState{
			VTXO:              s.VTXO,
			RequestedAtHeight: 0,
			LastCheckedHeight: s.LastCheckedHeight,
		},
		NewEvents: fn.Some(VTXOEmittedEvent{
			Outbox: []VTXOOutMsg{
				&VTXOStatusUpdate{
					Outpoint:  s.VTXO.Outpoint,
					NewStatus: VTXOStatusPendingForfeit,
				},
			},
		}),
	}, nil
}

// handleSpendReserve claims this VTXO for an out-of-round (OOR) spend. The
// VTXO enters SpendingState and becomes unavailable for cooperative forfeit
// until the spend completes or is released.
func (s *LiveState) handleSpendReserve(_ context.Context,
	evt *SpendReserveEvent, _ *VTXOEnvironment) (*VTXOStateTransition,
	error) {

	if s.VTXO.TaprootAssetRoot != nil && !evt.AllowAssetTransition {
		return nil, ErrAssetVTXORequiresTransition
	}

	return &VTXOStateTransition{
		NextState: &SpendingState{
			VTXO:              s.VTXO,
			LastCheckedHeight: s.LastCheckedHeight,
		},
		NewEvents: fn.Some(VTXOEmittedEvent{
			Outbox: []VTXOOutMsg{
				&VTXOStatusUpdate{
					Outpoint:  s.VTXO.Outpoint,
					NewStatus: VTXOStatusSpending,
				},
			},
		}),
	}, nil
}

// handleForceUnroll processes a manual unroll request. It produces the same
// transition as critical expiry, converging both manual and automatic paths
// on the same chain resolver seam.
func (s *LiveState) handleForceUnroll(_ context.Context,
	evt *ForceUnrollEvent) (*VTXOStateTransition, error) {

	reason := evt.Reason
	if reason == "" {
		reason = "manual unroll"
	}

	// Hand the VTXO to the chain resolver and mark it exiting, but do NOT
	// emit a VTXOTerminatedNotification: UnilateralExitState is
	// non-terminal now, so the actor stays alive to observe the exit
	// outcome and recover the VTXO if the unroll fails without an on-chain
	// footprint (wavelength#602).
	outbox := []VTXOOutMsg{
		&ExpiringNotification{
			VTXO:            s.VTXO,
			BlocksRemaining: 0,
			Reason:          reason,
			Trigger:         evt.Trigger,
			ExitPolicy:      evt.ExitPolicy,
		},
		&VTXOStatusUpdate{
			Outpoint:          s.VTXO.Outpoint,
			NewStatus:         VTXOStatusUnilateralExit,
			ManualExitOptions: evt.ManualOptions,
		},
	}

	return &VTXOStateTransition{
		NextState: &UnilateralExitState{
			VTXO:              s.VTXO,
			Reason:            reason,
			LastCheckedHeight: s.LastCheckedHeight,
		},
		NewEvents: fn.Some(VTXOEmittedEvent{Outbox: outbox}),
	}, nil
}

// handleBlockEpoch processes a new block notification and checks if the VTXO
// needs to be forfeited cooperatively or escalated to unilateral exit.
func (s *LiveState) handleBlockEpoch(ctx context.Context, evt *BlockEpochEvent,
	env *VTXOEnvironment) (*VTXOStateTransition, error) {

	s.LastCheckedHeight = evt.Height

	expiryStatus := env.ExpiryConfig.CheckExpiry(s.VTXO, evt.Height)

	switch expiryStatus {
	case ExpiryStatusSafe:
		// Nothing to do, stay in LiveState.
		return &VTXOStateTransition{
			NextState: s,
		}, nil

	case ExpiryStatusUnknown:
		// The descriptor carries no expiry we can reason about, so
		// hold the VTXO live rather than guessing. Failing the
		// transition instead would wedge the actor on every block, and
		// treating it as expired would surrender funds that may well
		// be live. The actor retries confirmed creation-height repair
		// before this check. Missing or conflicting evidence keeps the
		// row unchanged and manual recovery available.
		build.LoggerFromContext(ctx).WithPrefix(Subsystem).WarnS(
			ctx, "VTXO has no usable batch expiry; holding live "+
				"without expiry monitoring", nil,
			slog.String("outpoint", s.VTXO.Outpoint.String()),
			slog.Int("batch_expiry", int(s.VTXO.BatchExpiry)),
			slog.Int("created_height", int(s.VTXO.CreatedHeight)),
		)

		return &VTXOStateTransition{
			NextState: s,
		}, nil

	case ExpiryStatusNeedsRefresh:
		// Request cooperative forfeit before expiry becomes critical.
		// LastCheckedHeight carries the current block height into
		// the outbox so the actor's operator-fee quoter can compute
		// remaining-blocks without reading its own state (which the
		// Receive loop has already advanced to PendingForfeitState
		// by the time the outbox is dispatched).
		return s.autoRefreshTransition(evt.Height, false, env), nil

	case ExpiryStatusCritical:
		// Escalate to chain resolver for unilateral exit.
		blocksRemaining := BlocksUntilExpiry(s.VTXO, evt.Height)
		reason := fmt.Sprintf("critical expiry: %d blocks remaining",
			blocksRemaining)

		// Keep the actor alive in the non-terminal exit state (no
		// VTXOTerminatedNotification) so a failed unroll can be rolled
		// back to live; see wavelength#602.
		outbox := []VTXOOutMsg{
			&ExpiringNotification{
				VTXO:            s.VTXO,
				BlocksRemaining: blocksRemaining,
				Reason:          "batch expiry imminent",
			},
			&VTXOStatusUpdate{
				Outpoint:  s.VTXO.Outpoint,
				NewStatus: VTXOStatusUnilateralExit,
			},
		}

		return &VTXOStateTransition{
			NextState: &UnilateralExitState{
				VTXO:              s.VTXO,
				Reason:            reason,
				LastCheckedHeight: evt.Height,
			},
			NewEvents: fn.Some(VTXOEmittedEvent{Outbox: outbox}),
		}, nil

	case ExpiryStatusExpired:
		// The batch expired while we were not watching — the wallet
		// was offline through both the refresh and critical-exit
		// windows.
		//
		// Persist the expiry rather than only recording it in memory.
		// Without the status update the row stays Live, so the VTXO
		// keeps counting toward spendable balance, keeps being offered
		// to coin selection, and is recovered as Live on every restart
		// only to re-fail on the next block.
		//
		// No VTXOTerminatedNotification: ExpiredState is not terminal.
		// The value is still recoverable by forfeiting this VTXO in an
		// ordinary round, and the actor has to stay alive to hold the
		// descriptor and signing material that forfeit needs.
		return &VTXOStateTransition{
			NextState: &ExpiredState{
				VTXO:           s.VTXO,
				ObservedHeight: evt.Height,
			},
			NewEvents: fn.Some(VTXOEmittedEvent{
				Outbox: []VTXOOutMsg{
					&VTXOStatusUpdate{
						Outpoint:  s.VTXO.Outpoint,
						NewStatus: VTXOStatusExpired,
					},
				},
			}),
		}, nil

	default:
		return nil, fmt.Errorf("unknown expiry: %d", expiryStatus)
	}
}

// handleForfeitRequest builds and signs a forfeit transaction when the round
// actor requests this VTXO be forfeited as part of a batch swap. The forfeit
// atomically links the old VTXO to a new round via the connector output - if
// the new commitment tx confirms, the forfeit becomes valid and pays the VTXO
// value to the operator. This prevents double-spending by ensuring the client
// cannot claim both the old VTXO and a new one in the fresh round.
func (s *LiveState) handleForfeitRequest(ctx context.Context,
	evt *ForfeitRequestEvent, env *VTXOEnvironment) (*VTXOStateTransition,
	error) {

	forfeitSpend, err := resolveForfeitSpendPath(s.VTXO, evt)
	if err != nil {
		return nil, fmt.Errorf("resolve forfeit spend path: %w", err)
	}

	forfeitTx, err := tx.BuildForfeitTxWithContext(
		&s.VTXO.Outpoint, s.VTXO.Amount,
		&evt.ConnectorOutpoint,
		btcutil.Amount(evt.ConnectorAmount),
		evt.ServerForfeitPkScript,
		tx.ForfeitTxContext{
			VTXOSequence: forfeitSpend.RequiredSequence,
			LockTime:     forfeitSpend.RequiredLockTime,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to build custom forfeit tx: %w",
			err)
	}

	// Sign our portion of the collaborative 2-of-2 spend on the VTXO input.
	// The operator will complete the multisig witness with their signature.
	sig, err := signForfeitVTXOInput(
		s.VTXO, forfeitSpend, evt, forfeitTx, env,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to sign forfeit tx: %w", err)
	}
	externalSigs, err := externalForfeitParticipantSigs(
		ctx, s.VTXO, forfeitSpend, evt, forfeitTx, env,
	)
	if err != nil {
		return nil, fmt.Errorf("external participant signatures: %w",
			err)
	}
	participantSigs, err := participantForfeitSigs(
		s.VTXO.ClientKey.PubKey, sig, evt.ForfeitSpend != nil,
		externalSigs,
	)
	if err != nil {
		return nil, fmt.Errorf("participant forfeit signatures: %w",
			err)
	}

	forfeitTxID := forfeitTx.TxHash()
	submission := &ForfeitSignatureSubmission{
		VTXOOutpoint:        s.VTXO.Outpoint,
		RoundID:             evt.RoundID,
		ForfeitTx:           forfeitTx,
		Signature:           sig,
		ParticipantVTXOSigs: participantSigs,
		SpendPath:           forfeitSpend,
	}

	return &VTXOStateTransition{
		NextState: &ForfeitingState{
			VTXO:              s.VTXO,
			LastCheckedHeight: s.LastCheckedHeight,
			NewRoundID:        evt.RoundID,
			ConnectorOutpoint: evt.ConnectorOutpoint,
			ForfeitTxID:       forfeitTxID,
			ForfeitTx:         forfeitTx,
		},
		NewEvents: fn.Some(VTXOEmittedEvent{
			Outbox: []VTXOOutMsg{
				submission,
				&VTXOStatusUpdate{
					Outpoint:  s.VTXO.Outpoint,
					NewStatus: VTXOStatusForfeiting,
					RoundID:   evt.RoundID,
					ForfeitTx: forfeitTx,
				},
			},
		}),
	}, nil
}

// resolveForfeitSpendPath chooses the explicit arkscript spend path used for
// the VTXO input of a forfeit transaction.
func resolveForfeitSpendPath(vtxo *Descriptor,
	evt *ForfeitRequestEvent) (*arkscript.SpendPath, error) {

	if vtxo == nil {
		return nil, fmt.Errorf("vtxo descriptor is required")
	}

	if vtxo.TaprootAssetRoot != nil {
		if evt == nil || !evt.AllowAssetTransition {
			return nil, ErrAssetVTXORequiresTransition
		}
		if !txscript.IsPayToTaproot(evt.ServerForfeitPkScript) {
			return nil, fmt.Errorf("asset forfeit penalty script " +
				"must be P2TR")
		}
	}

	if evt != nil && evt.ForfeitSpend != nil {
		err := evt.ForfeitSpend.Validate()
		if err != nil {
			return nil, err
		}

		// The signer trusts the path's script and control block, so
		// they must commit to the output this VTXO actually locks. The
		// forfeit signature uses the stored pkScript as its prevout, so
		// it must also match the policy-derived script.
		pkScript, err := vtxo.EffectivePkScript()
		if err != nil {
			return nil, fmt.Errorf("derive VTXO pkScript: %w", err)
		}
		if !bytes.Equal(pkScript, vtxo.PkScript) {
			return nil, fmt.Errorf("stored VTXO pkScript does " +
				"not match its policy")
		}

		err = evt.ForfeitSpend.VerifyBindsToPkScript(pkScript)
		if err != nil {
			return nil, fmt.Errorf("forfeit spend path does not "+
				"bind to VTXO pkScript: %w", err)
		}

		return evt.ForfeitSpend, nil
	}

	policy, err := arkscript.NewVTXOPolicy(
		vtxo.ClientKey.PubKey, vtxo.OperatorKey, vtxo.RelativeExpiry,
	)
	if err != nil {
		return nil, err
	}

	if vtxo.TaprootAssetRoot != nil {
		composed, err := arkscript.ComposeWithSiblingRoot(
			policy.CompiledPolicy, *vtxo.TaprootAssetRoot,
		)
		if err != nil {
			return nil, fmt.Errorf("compose asset forfeit "+
				"policy: %w", err)
		}

		collabInfo, err := policy.CollabSpendInfo()
		if err != nil {
			return nil, err
		}

		idx := policy.ScriptIndex(collabInfo.WitnessScript)
		if idx < 0 {
			return nil, fmt.Errorf("collab script not found in " +
				"policy tree")
		}

		spendInfo, err := composed.SpendInfo(idx)
		if err != nil {
			return nil, err
		}

		spendPath := &arkscript.SpendPath{
			SpendInfo: spendInfo,
		}
		if err := spendPath.VerifyBindsToPkScript(
			vtxo.PkScript,
		); err != nil {
			return nil, fmt.Errorf("composed forfeit spend path "+
				"does not bind to VTXO pkScript: %w", err)
		}

		return spendPath, nil
	}

	spendInfo, err := policy.CollabSpendInfo()
	if err != nil {
		return nil, err
	}

	return &arkscript.SpendPath{
		SpendInfo: spendInfo,
	}, nil
}

// signForfeitVTXOInput produces the client's schnorr signature for the VTXO
// input of a forfeit transaction. The VTXO uses a tapscript with a 2-of-2
// collaborative spend path, so both client and operator signatures are needed.
// This function only produces the client's half; the operator adds theirs.
func signForfeitVTXOInput(vtxo *Descriptor, spendPath *arkscript.SpendPath,
	evt *ForfeitRequestEvent, forfeitTx *wire.MsgTx,
	env *VTXOEnvironment) (*schnorr.Signature, error) {

	if env.Wallet == nil {
		return nil, fmt.Errorf("wallet is required for signing")
	}

	// Reconstruct the VTXO output to build proper sighash. BIP-341 requires
	// all prevouts when computing taproot signature hashes.
	vtxoOutput := &wire.TxOut{
		Value: int64(vtxo.Amount), PkScript: vtxo.PkScript,
	}
	vtxoCtx := &tx.VTXOSpendContext{
		Outpoint:  vtxo.Outpoint,
		Output:    vtxoOutput,
		TapScript: vtxo.TapScript,
	}

	connectorOutput := &wire.TxOut{
		Value: evt.ConnectorAmount, PkScript: evt.ConnectorPkScript,
	}
	connectorCtx := &tx.ConnectorSpendContext{
		Outpoint: evt.ConnectorOutpoint,
		Output:   connectorOutput,
	}

	prevFetcher, err := tx.NewForfeitPrevOutFetcher(vtxoCtx, connectorCtx)
	if err != nil {
		return nil, fmt.Errorf("prevout fetcher: %w", err)
	}

	sigHashes := txscript.NewTxSigHashes(forfeitTx, prevFetcher)

	signDesc := spendPath.BuildSignDescriptor(
		vtxo.ClientKey, vtxoOutput, sigHashes, prevFetcher,
		tx.ForfeitVTXOInputIndex,
	)
	if signDesc == nil {
		return nil, fmt.Errorf("sign descriptor: missing spend path")
	}

	sig, err := env.Wallet.SignOutputRaw(forfeitTx, signDesc)
	if err != nil {
		return nil, fmt.Errorf("failed to sign: %w", err)
	}

	// Parse the serialized signature to get a typed schnorr.Signature.
	schnorrSig, err := schnorr.ParseSignature(sig.Serialize())
	if err != nil {
		return nil, fmt.Errorf("parse schnorr signature: %w", err)
	}

	return schnorrSig, nil
}

func externalForfeitParticipantSigs(ctx context.Context, vtxo *Descriptor,
	spendPath *arkscript.SpendPath, evt *ForfeitRequestEvent,
	forfeitTx *wire.MsgTx,
	env *VTXOEnvironment) ([]*types.ForfeitParticipantSig, error) {

	if env == nil || env.ForfeitParticipantSigner == nil ||
		evt == nil || evt.ForfeitSpend == nil {
		return nil, nil
	}

	req := &ForfeitParticipantSignRequest{
		VTXO:                  vtxo,
		SpendPath:             spendPath,
		ForfeitTx:             forfeitTx,
		ConnectorOutpoint:     evt.ConnectorOutpoint,
		ConnectorPkScript:     evt.ConnectorPkScript,
		ConnectorAmount:       evt.ConnectorAmount,
		ServerForfeitPkScript: evt.ServerForfeitPkScript,
	}

	sigs, err := env.ForfeitParticipantSigner(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := verifyForfeitParticipantSignatures(req, sigs); err != nil {
		return nil, err
	}

	return sigs, nil
}

func verifyForfeitParticipantSignatures(req *ForfeitParticipantSignRequest,
	sigs []*types.ForfeitParticipantSig) error {

	if len(sigs) == 0 {
		return nil
	}

	sighash, err := forfeitParticipantSigHash(req)
	if err != nil {
		return err
	}

	for idx, sig := range sigs {
		if sig == nil {
			return fmt.Errorf("participant signature is required")
		}
		if sig.PubKey == nil {
			return fmt.Errorf("participant pubkey is required")
		}
		if sig.Signature == nil {
			return fmt.Errorf("participant schnorr signature is " +
				"required")
		}
		if !sig.Signature.Verify(sighash, sig.PubKey) {
			return fmt.Errorf("invalid participant signature %d",
				idx)
		}
	}

	return nil
}

func forfeitParticipantSigHash(req *ForfeitParticipantSignRequest) ([]byte,
	error) {

	if req == nil || req.VTXO == nil {
		return nil, fmt.Errorf("forfeit participant request is " +
			"required")
	}
	if req.SpendPath == nil {
		return nil, fmt.Errorf("forfeit participant spend path is " +
			"required")
	}
	if req.ForfeitTx == nil {
		return nil, fmt.Errorf("forfeit transaction is required")
	}

	vtxoOutput := &wire.TxOut{
		Value:    int64(req.VTXO.Amount),
		PkScript: req.VTXO.PkScript,
	}
	vtxoCtx := &tx.VTXOSpendContext{
		Outpoint:  req.VTXO.Outpoint,
		Output:    vtxoOutput,
		TapScript: req.VTXO.TapScript,
	}

	connectorOutput := &wire.TxOut{
		Value:    req.ConnectorAmount,
		PkScript: req.ConnectorPkScript,
	}
	connectorCtx := &tx.ConnectorSpendContext{
		Outpoint: req.ConnectorOutpoint,
		Output:   connectorOutput,
	}

	prevFetcher, err := tx.NewForfeitPrevOutFetcher(vtxoCtx, connectorCtx)
	if err != nil {
		return nil, fmt.Errorf("prevout fetcher: %w", err)
	}

	sigHashes := txscript.NewTxSigHashes(req.ForfeitTx, prevFetcher)
	leaf := txscript.NewBaseTapLeaf(req.SpendPath.WitnessScript)

	return txscript.CalcTapscriptSignaturehash(
		sigHashes, txscript.SigHashDefault, req.ForfeitTx,
		tx.ForfeitVTXOInputIndex, prevFetcher, leaf,
	)
}

func participantForfeitSigs(localPubKey *btcec.PublicKey,
	localSig *schnorr.Signature, customSpend bool,
	externalSigs []*types.ForfeitParticipantSig) (
	[]*types.ForfeitParticipantSig, error) {

	needsParticipantSigs := customSpend || len(externalSigs) > 0
	if !needsParticipantSigs {
		return nil, nil
	}
	if localPubKey == nil {
		return nil, fmt.Errorf("local participant pubkey is required")
	}
	if localSig == nil {
		return nil, fmt.Errorf("local participant signature is " +
			"required")
	}

	participantSigs := make(
		[]*types.ForfeitParticipantSig, 0, len(externalSigs)+1,
	)
	seen := make(map[string]struct{}, len(externalSigs)+1)

	for _, sig := range externalSigs {
		if sig == nil {
			return nil, fmt.Errorf("participant signature is " +
				"required")
		}
		if sig.PubKey == nil {
			return nil, fmt.Errorf("participant pubkey is required")
		}
		if sig.Signature == nil {
			return nil, fmt.Errorf("participant schnorr " +
				"signature is required")
		}

		keyID := participantForfeitKeyID(sig.PubKey)
		if _, ok := seen[keyID]; ok {
			return nil, fmt.Errorf("duplicate participant " +
				"signature")
		}
		if sameParticipantForfeitKey(sig.PubKey, localPubKey) {
			return nil, fmt.Errorf("external signature uses " +
				"local pubkey")
		}

		seen[keyID] = struct{}{}
		participantSigs = append(participantSigs, sig)
	}

	localKeyID := participantForfeitKeyID(localPubKey)
	if _, ok := seen[localKeyID]; ok {
		return nil, fmt.Errorf("duplicate local participant signature")
	}

	return append(participantSigs, &types.ForfeitParticipantSig{
		PubKey:    localPubKey,
		Signature: localSig,
	}), nil
}

func participantForfeitKeyID(key *btcec.PublicKey) string {
	if key == nil {
		return ""
	}

	return string(schnorr.SerializePubKey(key))
}

func sameParticipantForfeitKey(a, b *btcec.PublicKey) bool {
	return participantForfeitKeyID(a) == participantForfeitKeyID(b)
}

// ProcessEvent handles events in PendingForfeitState. The VTXO has been
// committed to cooperative consumption and is waiting for the round actor
// to supply forfeit details (connector outpoint, pkscript, etc.).
func (s *PendingForfeitState) ProcessEvent(ctx context.Context, event VTXOEvent,
	env *VTXOEnvironment) (*VTXOStateTransition, error) {

	switch evt := event.(type) {
	case *ForfeitConfirmedEvent:
		return recoveredForfeitConfirmation(ctx, s.VTXO, evt)

	case *CohortRefreshEvent:
		// Another same-block leader may have already moved this VTXO
		// into automatic PendingForfeit and queued its own manager
		// relay. Re-emit the request to the active coordinator without
		// another status write; RequestedAtHeight==0 is reserved for
		// manual/directed admissions and must never be adopted.
		if s.RequestedAtHeight <= 0 ||
			s.RequestedAtHeight != evt.Height ||
			evt.BatchExpiry <= 0 ||
			s.VTXO.BatchExpiry != evt.BatchExpiry {
			return nil, fmt.Errorf("pending_forfeit: %w",
				ErrCohortReservationNotOwned)
		}

		return &VTXOStateTransition{
			NextState: s,
			NewEvents: fn.Some(VTXOEmittedEvent{
				Outbox: []VTXOOutMsg{&ForfeitRequest{
					VTXOOutpoint:      s.VTXO.Outpoint,
					LastCheckedHeight: s.RequestedAtHeight,
					CohortMember:      true,
				}},
			}),
		}, nil

	case *BlockEpochEvent:
		return s.handleBlockEpoch(evt, env), nil

	case *criticalRefreshEvent:
		return s.handleCriticalRefresh(), nil

	case *ForceUnrollEvent:
		// Client requested unilateral exit while forfeit is
		// still pending. Transition to exit — the on-chain
		// recovery path doesn't depend on the forfeit.
		reason := evt.Reason
		if reason == "" {
			reason = "manual unroll (pending forfeit)"
		}

		// Non-terminal exit: no VTXOTerminatedNotification, so a failed
		// unroll can recover the VTXO (wavelength#602).
		outbox := []VTXOOutMsg{
			&ExpiringNotification{
				VTXO:            s.VTXO,
				BlocksRemaining: 0,
				Reason:          reason,
				Trigger:         evt.Trigger,
				ExitPolicy:      evt.ExitPolicy,
			},
			&VTXOStatusUpdate{
				Outpoint:          s.VTXO.Outpoint,
				NewStatus:         VTXOStatusUnilateralExit,
				ManualExitOptions: evt.ManualOptions,
			},
		}

		return &VTXOStateTransition{
			NextState: &UnilateralExitState{
				VTXO:              s.VTXO,
				Reason:            reason,
				LastCheckedHeight: s.observedHeight(),
			},
			NewEvents: fn.Some(VTXOEmittedEvent{
				Outbox: outbox,
			}),
		}, nil

	case *ForfeitRequestEvent:
		// Round actor is ready for forfeit. Build and sign the forfeit
		// tx to transfer this VTXO to the new round.
		forfeitSpend, err := resolveForfeitSpendPath(s.VTXO, evt)
		if err != nil {
			return nil, fmt.Errorf("resolve forfeit spend path: %w",
				err)
		}

		forfeitTx, err := tx.BuildForfeitTxWithContext(
			&s.VTXO.Outpoint, s.VTXO.Amount,
			&evt.ConnectorOutpoint,
			btcutil.Amount(evt.ConnectorAmount),
			evt.ServerForfeitPkScript,
			tx.ForfeitTxContext{
				VTXOSequence: forfeitSpend.RequiredSequence,
				LockTime:     forfeitSpend.RequiredLockTime,
			},
		)
		if err != nil {
			return nil, fmt.Errorf("build forfeit tx: %w", err)
		}

		sig, err := signForfeitVTXOInput(
			s.VTXO, forfeitSpend, evt, forfeitTx, env,
		)
		if err != nil {
			return nil, fmt.Errorf("sign forfeit tx: %w", err)
		}
		externalSigs, err := externalForfeitParticipantSigs(
			ctx, s.VTXO, forfeitSpend, evt, forfeitTx, env,
		)
		if err != nil {
			return nil, fmt.Errorf("external participant "+
				"signatures: %w", err)
		}
		participantSigs, err := participantForfeitSigs(
			s.VTXO.ClientKey.PubKey, sig, evt.ForfeitSpend != nil,
			externalSigs,
		)
		if err != nil {
			return nil, fmt.Errorf("participant forfeit "+
				"signatures: %w", err)
		}

		forfeitTxID := forfeitTx.TxHash()
		submission := &ForfeitSignatureSubmission{
			VTXOOutpoint:        s.VTXO.Outpoint,
			RoundID:             evt.RoundID,
			ForfeitTx:           forfeitTx,
			Signature:           sig,
			ParticipantVTXOSigs: participantSigs,
			SpendPath:           forfeitSpend,
		}

		return &VTXOStateTransition{
			NextState: &ForfeitingState{
				VTXO:              s.VTXO,
				LastCheckedHeight: s.observedHeight(),
				NewRoundID:        evt.RoundID,
				ConnectorOutpoint: evt.ConnectorOutpoint,
				ForfeitTxID:       forfeitTxID,
				ForfeitTx:         forfeitTx,
			},
			NewEvents: fn.Some(VTXOEmittedEvent{
				Outbox: []VTXOOutMsg{
					submission,
					&VTXOStatusUpdate{
						Outpoint:  s.VTXO.Outpoint,
						NewStatus: VTXOStatusForfeiting,
						RoundID:   evt.RoundID,
						ForfeitTx: forfeitTx,
					},
				},
			}),
		}, nil

	case *PendingForfeitEvent:
		// A second cooperative commitment for a coin already committed
		// to a round. This used to self-loop as a harmless duplicate,
		// which is what made the reservation path unsafe: the manager
		// validates only that an actor exists and that the outpoint is
		// not spend-reserved, then trusts this FSM, so a claim that
		// races the advisory pre-check was accepted here and the
		// caller was told its leave to a fresh destination was queued
		// while the first claim is what actually gets paid. Which of
		// the two behaviours the caller met was decided purely by how
		// far the round had progressed in the preceding seconds.
		//
		// Refusing closes the door ForfeitingState already closes.
		// Every producer of this event is a fresh claim — the manager
		// dedups within one request, largest-first selection is scoped
		// to Live descriptors, and the restart-time re-reserve in the
		// send-onchain intent replayer runs after the startup sweep
		// has released orphaned pending forfeits back to Live — so
		// nothing legitimate arrives here twice.
		//
		// The message names the outpoint and state for the same
		// reason ForfeitingState's does: this refusal lands in front
		// of a user who asked to leave or refresh the VTXO. The round
		// ID is not available yet, since it is only stamped once the
		// round has supplied forfeit details.
		return nil, fmt.Errorf("%w (outpoint %s, state %s)",
			ErrForfeitInFlight, s.VTXO.Outpoint,
			VTXOStatusPendingForfeit)

	case *ForfeitReleasedEvent:
		// Release this VTXO. This happens when cooperative round
		// registration fails after admission. Expiry checking resumes
		// from the most recent height this state observed, so a
		// released reclaim, or a manual reservation that outlived its
		// batch, returns to Expired rather than the spendable set.
		return forfeitReleaseTransition(
			stateAfterForfeitRelease(
				env.ExpiryConfig, s.VTXO, s.observedHeight(),
			),
			s.VTXO.Outpoint,
		), nil

	case *SpendReserveEvent:
		// Cannot claim for OOR spend while pending forfeit.
		return nil, fmt.Errorf("pending_forfeit: cannot reserve for " +
			"spend")

	case *ResumeVTXOEvent:
		// On resume, stay in this state. The round actor should
		// re-send forfeit details when it resumes.
		return &VTXOStateTransition{
			NextState: s,
		}, nil

	case *VTXOFailedEvent:
		return &VTXOStateTransition{
			NextState: &FailedState{
				VTXO:        s.VTXO,
				Reason:      evt.Reason,
				Error:       evt.Error,
				Recoverable: evt.Recoverable,
			},
		}, nil

	default:
		return nil, fmt.Errorf("pending_forfeit: unexpected event: %T",
			event)
	}
}

// handleBlockEpoch escalates a pending cooperative reservation only inside
// the critical window. Past expiry it keeps waiting because an exit can no
// longer complete its ancestry and CSV delay before an operator sweep, while
// the cooperative recovery can still finish.
func (s *PendingForfeitState) handleBlockEpoch(evt *BlockEpochEvent,
	env *VTXOEnvironment) *VTXOStateTransition {

	expiryStatus := env.ExpiryConfig.CheckExpiry(s.VTXO, evt.Height)
	if expiryStatus != ExpiryStatusCritical {
		next := *s
		next.LastCheckedHeight = evt.Height

		return &VTXOStateTransition{NextState: &next}
	}

	blocksRemaining := BlocksUntilExpiry(s.VTXO, evt.Height)
	outbox := []VTXOOutMsg{
		&ExpiringNotification{
			VTXO:            s.VTXO,
			BlocksRemaining: blocksRemaining,
			Reason:          "forfeit timeout",
		},
		&VTXOStatusUpdate{
			Outpoint:  s.VTXO.Outpoint,
			NewStatus: VTXOStatusUnilateralExit,
		},
	}

	return &VTXOStateTransition{
		NextState: &UnilateralExitState{
			VTXO: s.VTXO,
			Reason: "critical expiry pending " +
				"forfeit",
			LastCheckedHeight: evt.Height,
		},
		NewEvents: fn.Some(VTXOEmittedEvent{
			Outbox: outbox,
		}),
	}
}

// handleCriticalRefresh keeps the cooperative reservation alive while the
// backing wallet cannot execute the unilateral package. The actor reassesses
// on every critical block and restores the normal BlockEpochEvent as soon as
// the exit becomes viable.
func (s *PendingForfeitState) handleCriticalRefresh() *VTXOStateTransition {
	return &VTXOStateTransition{NextState: s}
}

// forfeitSignatureIssued reports whether this VTXO's forfeit signature has
// already left the client.
//
// This is the line between an exit that can still work and one that cannot.
// Before the signature goes out, the client is the only party able to spend
// the coin, so a unilateral exit is a real recovery. After it goes out, the
// operator holds a fully-signed transaction spending this coin into a
// connector of the new commitment and can broadcast it whenever it likes. An
// exit started past that point has to confirm the whole ancestry and then wait
// out the exit CSV, while the forfeit is spendable immediately -- so the exit
// races it and loses.
//
// Both fields are checked because either one alone is enough to mean the
// signature exists: ForfeitTxID is stamped by ForfeitSignedEvent, and ForfeitTx
// is the retained signed transaction restored on crash recovery.
func (s *ForfeitingState) forfeitSignatureIssued() bool {
	var zeroTxID chainhash.Hash

	return s.ForfeitTxID != zeroTxID || s.ForfeitTx != nil
}

// ProcessEvent handles events in ForfeitingState. The VTXO is being forfeited
// and waiting for the new commitment transaction to confirm.
func (s *ForfeitingState) ProcessEvent(ctx context.Context, event VTXOEvent,
	env *VTXOEnvironment) (*VTXOStateTransition, error) {

	switch evt := event.(type) {
	case *ForfeitRequestEvent:
		// Transfer directly to another reserved signing state. The coin
		// must never pass through Live while the replacement owns the
		// operation.
		if evt.RoundID == s.NewRoundID ||
			!slices.Contains(evt.ReplacedRoundIDs, s.NewRoundID) {
			return nil, fmt.Errorf("replacement does not own " +
				"forfeit reservation")
		}
		pending := &PendingForfeitState{VTXO: s.VTXO,
			RequestedAtHeight: s.LastCheckedHeight}

		return pending.ProcessEvent(ctx, evt, env)

	case *ForfeitSignedEvent:
		// Forfeit tx has been signed and submitted. Update the txid
		// and stay in this state. Preserve the ForfeitTx for crash
		// recovery.
		return &VTXOStateTransition{
			NextState: &ForfeitingState{
				VTXO:              s.VTXO,
				LastCheckedHeight: s.LastCheckedHeight,
				NewRoundID:        s.NewRoundID,
				ConnectorOutpoint: s.ConnectorOutpoint,
				ForfeitTxID:       evt.ForfeitTxID,
				ForfeitTx:         s.ForfeitTx,
			},
		}, nil

	case *ForfeitConfirmedEvent:
		// New commitment tx confirmed, forfeit is complete. Include
		// the ForfeitTx so the persistence layer can call MarkForfeited
		// with the txid for audit/recovery purposes.
		return &VTXOStateTransition{
			NextState: &ForfeitedState{
				VTXO:           s.VTXO,
				NewRoundID:     s.NewRoundID,
				CommitmentTxID: evt.CommitmentTxID,
			},
			NewEvents: fn.Some(VTXOEmittedEvent{
				Outbox: []VTXOOutMsg{
					&VTXOStatusUpdate{
						Outpoint:  s.VTXO.Outpoint,
						NewStatus: VTXOStatusForfeited,
						ForfeitTx: s.ForfeitTx,
					},
					&VTXOTerminatedNotification{
						VTXOOutpoint: s.VTXO.Outpoint,
						FinalState:   "Forfeited",
						Reason: fmt.Sprintf(
							"forfeited in round %s",
							s.NewRoundID,
						),
					},
				},
			}),
		}, nil

	case *BlockEpochEvent:
		// Check if we've hit expiry while forfeiting. If critical, we
		// must escalate to chain resolver for unilateral exit.
		expiryStatus := env.ExpiryConfig.CheckExpiry(s.VTXO, evt.Height)

		// Only critical expiry escalates. Past the deadline a
		// unilateral exit can no longer complete — it would have to
		// confirm the whole ancestry and then wait out the exit CSV
		// while racing an already-spendable operator sweep — and
		// escalating would abort the in-flight cooperative spend that
		// IS the recovery. Staying put lets it finish.
		// The same reasoning rules out escalating once the forfeit
		// signature has left, whatever the deadline says: the operator
		// can spend this coin into a connector immediately, so the
		// exit races a transaction that has already won
		// (wavelength#845). This is defence in depth against a coin
		// stranded in Forfeiting by the reconciliation gap in
		// wavelength#844 -- such a coin is not expiring at all, it is
		// already spent, so exiting it is pointless, and losing if the
		// exit ever funded its CPFP and confirmed.
		if expiryStatus == ExpiryStatusCritical &&
			!s.forfeitSignatureIssued() {

			blocksRemaining := BlocksUntilExpiry(s.VTXO, evt.Height)

			// Non-terminal exit: no VTXOTerminatedNotification, so
			// a failed unroll can recover the VTXO
			// (wavelength#602).
			outbox := []VTXOOutMsg{
				&ExpiringNotification{
					VTXO:            s.VTXO,
					BlocksRemaining: blocksRemaining,
					Reason:          "round stalled",
				},
				&VTXOStatusUpdate{
					Outpoint:  s.VTXO.Outpoint,
					NewStatus: VTXOStatusUnilateralExit,
				},
			}

			return &VTXOStateTransition{
				NextState: &UnilateralExitState{
					VTXO:              s.VTXO,
					Reason:            "critical expiry",
					LastCheckedHeight: evt.Height,
				},
				NewEvents: fn.Some(VTXOEmittedEvent{
					Outbox: outbox,
				}),
			}, nil
		}

		// Still waiting for forfeit confirmation.
		return &VTXOStateTransition{
			NextState: s,
		}, nil

	case *ResumeVTXOEvent:
		// On resume in ForfeitingState, we need to wait for the round
		// to complete and send ForfeitConfirmedEvent.
		return &VTXOStateTransition{
			NextState: s,
		}, nil

	case *ForceUnrollEvent:
		// A critical-expiry admission is refused once the forfeit
		// signature has left, for the same reason the block-epoch path
		// above declines to escalate: the operator can spend this coin
		// into a connector immediately, so the exit races a
		// transaction that has already won (wavelength#845). The
		// chain-resolver bridge admits expiry-driven exits through
		// this event too, so guarding only the block-epoch branch
		// would leave the same doomed exit reachable by another door.
		//
		// Manual and fraud-spend triggers are deliberately still
		// honoured. A fraud spend means the operator has already moved
		// against us and exiting is the correct response, and a manual
		// unroll is an explicit operator decision that should not be
		// silently dropped. Only the automatic path, which fires on a
		// coin nobody chose to exit, is suppressed.
		if evt.Trigger == actormsg.UnrollTriggerCriticalExpiry &&
			s.forfeitSignatureIssued() {
			return &VTXOStateTransition{
				NextState: s,
			}, nil
		}

		// Client requested unilateral exit while a forfeit is
		// mid-flight. The on-chain recovery path doesn't depend
		// on the forfeit signature landing, so we escalate to
		// UnilateralExitState immediately.
		reason := evt.Reason
		if reason == "" {
			reason = "manual unroll (forfeiting)"
		}

		// Non-terminal exit: no VTXOTerminatedNotification, so a failed
		// unroll can recover the VTXO (wavelength#602).
		// ForfeitingState tracks no block height, so LastCheckedHeight
		// stays zero and the next block epoch re-seeds it if the VTXO
		// is rolled back.
		outbox := []VTXOOutMsg{
			&ExpiringNotification{
				VTXO:            s.VTXO,
				BlocksRemaining: 0,
				Reason:          reason,
				Trigger:         evt.Trigger,
				ExitPolicy:      evt.ExitPolicy,
			},
			&VTXOStatusUpdate{
				Outpoint:          s.VTXO.Outpoint,
				NewStatus:         VTXOStatusUnilateralExit,
				ManualExitOptions: evt.ManualOptions,
			},
		}

		return &VTXOStateTransition{
			NextState: &UnilateralExitState{
				VTXO:   s.VTXO,
				Reason: reason,
			},
			NewEvents: fn.Some(VTXOEmittedEvent{Outbox: outbox}),
		}, nil

	case *ForfeitReleasedEvent:
		// Only the round this VTXO signed its forfeit for may release
		// it. A release naming any other round is stale (that round
		// failed and let go of the coin before the round recorded here
		// claimed it), and honoring it would return a coin the
		// operator is about to consume to LiveState.
		if evt.RoundID == "" || (evt.RoundID != s.NewRoundID &&
			!slices.Contains(evt.ReplacedRoundIDs, s.NewRoundID)) {
			return nil, fmt.Errorf("%w (outpoint %s, reserved by "+
				"round %q, release from round %q)",
				ErrForfeitReleaseRoundMismatch, s.VTXO.Outpoint,
				s.NewRoundID, evt.RoundID)
		}

		// A pre-signing round failure released this VTXO. We can land
		// here, not just in PendingForfeitState, when the round fails
		// during ForfeitSignaturesCollecting after this VTXO already
		// replied with its forfeit signature and advanced to
		// ForfeitingState. The release is still safe: no forfeit
		// signature reaches the server until the success edge out of
		// ForfeitSignaturesCollecting calls
		// SubmitVTXOForfeitSigsToServer, so a failure before then has
		// handed nothing to the operator. Return the VTXO to LiveState
		// rather than leaving it wedged in FORFEITING. ForfeitingState
		// tracks no block height, so LastCheckedHeight stays zero and
		// the next block epoch re-seeds expiry checking (mirroring the
		// ForceUnrollEvent recovery path above).
		//
		// LastCheckedHeight is carried in from PendingForfeitState so
		// a released reclaim returns to Expired rather than
		// re-entering the spendable set.
		return forfeitReleaseTransition(
			stateAfterForfeitRelease(
				env.ExpiryConfig, s.VTXO, s.LastCheckedHeight,
			),
			s.VTXO.Outpoint,
		), nil

	case *VTXOFailedEvent:
		return &VTXOStateTransition{
			NextState: &FailedState{
				VTXO:        s.VTXO,
				Reason:      evt.Reason,
				Error:       evt.Error,
				Recoverable: evt.Recoverable,
			},
		}, nil

	case *PendingForfeitEvent:
		// A second cooperative commitment for a coin whose forfeit
		// signature has already left the box. Refusing is correct —
		// the round holding it owns the coin until it resolves — but
		// this refusal lands in front of a user who asked to leave or
		// refresh the VTXO, so it must name what holds the coin
		// instead of reporting a Go event type (wavelength#577).
		//
		// Admission paths reject this case before it gets here; the
		// error still has to be actionable, because a claim that
		// races the pre-check arrives with nothing else to explain it.
		return nil, fmt.Errorf("%w (outpoint %s, state %s, round %s)",
			ErrForfeitInFlight, s.VTXO.Outpoint,
			VTXOStatusForfeiting, s.NewRoundID)

	default:
		return nil, fmt.Errorf("forfeiting: bad event: %T", event)
	}
}

// ProcessEvent handles events in SpendingState. The VTXO has been claimed for
// an OOR spend but must still monitor expiry. A spend can be completed,
// released, or escalated to unilateral exit on critical expiry.
func (s *SpendingState) ProcessEvent(_ context.Context, event VTXOEvent,
	env *VTXOEnvironment) (*VTXOStateTransition, error) {

	switch evt := event.(type) {
	case *SpendCompletedEvent:
		// OOR spend completed successfully. Transition to terminal
		// SpentState. The VTXO actor will be cleaned up.
		return &VTXOStateTransition{
			NextState: &SpentState{
				VTXO: s.VTXO,
			},
			NewEvents: fn.Some(VTXOEmittedEvent{
				Outbox: []VTXOOutMsg{
					&VTXOStatusUpdate{
						Outpoint:  s.VTXO.Outpoint,
						NewStatus: VTXOStatusSpent,

						ReleaseSpendReservation: true,
					},
					&VTXOTerminatedNotification{
						VTXOOutpoint: s.VTXO.Outpoint,
						FinalState:   "Spent",
						Reason: "OOR spend " +
							"completed",
					},
				},
			}),
		}, nil

	case *SpendReleasedEvent:
		// OOR operation failed or was cancelled. Return the VTXO so it
		// can be used again — but not to LiveState if its batch
		// expired while the spend was in flight, since that would put
		// value the operator may already have swept back into
		// spendable balance and coin selection.
		next := stateAfterForfeitRelease(
			env.ExpiryConfig, s.VTXO, s.LastCheckedHeight,
		)

		status := VTXOStatusLive
		if _, expired := next.(*ExpiredState); expired {
			status = VTXOStatusExpired
		}

		return &VTXOStateTransition{
			NextState: next,
			NewEvents: fn.Some(VTXOEmittedEvent{
				Outbox: []VTXOOutMsg{
					&VTXOStatusUpdate{
						Outpoint:  s.VTXO.Outpoint,
						NewStatus: status,

						ReleaseSpendReservation: true,
					},
				},
			}),
		}, nil

	case *BlockEpochEvent:
		// Expiry safety: even while spending, we must escalate to
		// unilateral exit if critical expiry is reached.
		//
		// Expiry itself does NOT escalate. An exit started past the
		// deadline cannot complete, so escalating would abandon an
		// in-flight OOR that may still settle. The spend terminates
		// either way: SpendCompletedEvent retires the VTXO to Spent,
		// and SpendReleasedEvent returns it above — to Expired rather
		// than Live, so an expired outgoing spend is not left
		// spendable once its session gives up.
		s.LastCheckedHeight = evt.Height

		expiryStatus := env.ExpiryConfig.CheckExpiry(
			s.VTXO, evt.Height,
		)

		// Only critical expiry escalates. Past the deadline a
		// unilateral exit can no longer complete — it would have to
		// confirm the whole ancestry and then wait out the exit CSV
		// while racing an already-spendable operator sweep — and
		// escalating would abort the in-flight cooperative spend that
		// IS the recovery. Staying put lets it finish.
		if expiryStatus == ExpiryStatusCritical {
			blocksRemaining := BlocksUntilExpiry(
				s.VTXO, evt.Height,
			)

			// Non-terminal exit: no VTXOTerminatedNotification, so
			// a failed unroll can recover the VTXO
			// (wavelength#602).
			outbox := []VTXOOutMsg{
				&ExpiringNotification{
					VTXO:            s.VTXO,
					BlocksRemaining: blocksRemaining,
					Reason:          "spend timeout",
				},
				&VTXOStatusUpdate{
					Outpoint:  s.VTXO.Outpoint,
					NewStatus: VTXOStatusUnilateralExit,

					ReleaseSpendReservation: true,
				},
			}

			return &VTXOStateTransition{
				NextState: &UnilateralExitState{
					VTXO: s.VTXO,
					Reason: "critical expiry while " +
						"spending",
					LastCheckedHeight: evt.Height,
				},
				NewEvents: fn.Some(VTXOEmittedEvent{
					Outbox: outbox,
				}),
			}, nil
		}

		// Refresh is intentionally blocked while spending. OOR
		// spends are short-lived; on completion the VTXO moves
		// to SpentState, on release it returns to LiveState
		// where refresh will be re-evaluated.
		return &VTXOStateTransition{
			NextState: s,
		}, nil

	case *PendingForfeitEvent:
		// Cannot claim for cooperative forfeit while spending.
		return nil, fmt.Errorf("spending: cannot accept pending " +
			"forfeit")

	case *SpendReserveEvent:
		// Already reserved for spend.
		return nil, fmt.Errorf("spending: already reserved for spend")

	case *ResumeVTXOEvent:
		// On resume, stay in SpendingState. The OOR session will
		// resume and later release or complete the claim.
		return &VTXOStateTransition{
			NextState: s,
		}, nil

	case *ForceUnrollEvent:
		// Client requested unilateral exit while an OOR spend is
		// in flight. The on-chain recovery path supersedes the
		// OOR claim, so we escalate to UnilateralExitState using
		// the same outbox shape as the critical-expiry branch
		// above to converge manual and automatic exits on a
		// single chain resolver seam.
		reason := evt.Reason
		if reason == "" {
			reason = "manual unroll (spending)"
		}

		// Non-terminal exit: no VTXOTerminatedNotification, so a failed
		// unroll can recover the VTXO (wavelength#602). Leaving
		// SpendingState drops the durable reservation row in the same
		// transaction as the status change (ReleaseSpendReservation),
		// matching the critical-expiry branch above; otherwise the
		// stale row outlives the spend and the startup reservation
		// sweep would re-reserve a recovered-to-Live VTXO that no
		// session owns.
		outbox := []VTXOOutMsg{
			&ExpiringNotification{
				VTXO:            s.VTXO,
				BlocksRemaining: 0,
				Reason:          reason,
				Trigger:         evt.Trigger,
				ExitPolicy:      evt.ExitPolicy,
			},
			&VTXOStatusUpdate{
				Outpoint:          s.VTXO.Outpoint,
				NewStatus:         VTXOStatusUnilateralExit,
				ManualExitOptions: evt.ManualOptions,

				ReleaseSpendReservation: true,
			},
		}

		return &VTXOStateTransition{
			NextState: &UnilateralExitState{
				VTXO:              s.VTXO,
				Reason:            reason,
				LastCheckedHeight: s.LastCheckedHeight,
			},
			NewEvents: fn.Some(VTXOEmittedEvent{Outbox: outbox}),
		}, nil

	case *VTXOFailedEvent:
		return &VTXOStateTransition{
			NextState: &FailedState{
				VTXO:        s.VTXO,
				Reason:      evt.Reason,
				Error:       evt.Error,
				Recoverable: evt.Recoverable,
			},
		}, nil

	default:
		return nil, fmt.Errorf("spending: unexpected event: %T", event)
	}
}

// ProcessEvent for SpentState. This is a terminal state, so all events result
// in staying in the same state.
func (s *SpentState) ProcessEvent(_ context.Context, _ VTXOEvent,
	_ *VTXOEnvironment) (*VTXOStateTransition, error) {

	// Terminal state: self-loop on all events.
	return &VTXOStateTransition{
		NextState: s,
	}, nil
}

// ProcessEvent for ForfeitedState. This is a terminal state, so all events
// result in staying in the same state.
func (s *ForfeitedState) ProcessEvent(_ context.Context, _ VTXOEvent,
	_ *VTXOEnvironment) (*VTXOStateTransition, error) {

	// Terminal state: self-loop on all events.
	return &VTXOStateTransition{
		NextState: s,
	}, nil
}

// ProcessEvent handles events in UnilateralExitState. The VTXO has been
// handed to the chain resolver for on-chain unroll, but the actor stays
// alive to observe the outcome: a clean failure rolls the VTXO back to
// LiveState, an on-chain confirmation retires it to the terminal
// SpentState, and everything else self-loops while the exit is in flight.
func (s *UnilateralExitState) ProcessEvent(ctx context.Context, event VTXOEvent,
	_ *VTXOEnvironment) (*VTXOStateTransition, error) {

	switch evt := event.(type) {
	case *ForfeitRequestEvent:
		// Critical expiry can take this input into exit after its
		// round joined. Refuse explicitly so the round can stop waiting
		// for a signature this actor cannot send.
		return nil, fmt.Errorf("%w: outpoint %s", ErrExitInFlight,
			s.VTXO.Outpoint)

	case *ForfeitConfirmedEvent:
		return recoveredForfeitConfirmation(ctx, s.VTXO, evt)

	case *ForceUnrollEvent:
		// A ForceUnrollEvent on an already-exiting VTXO is an
		// idempotent re-admission, not a no-op: the manager drives one
		// whenever an external trigger (vHTLC recovery restore, a
		// repeated fraud spend) re-asks for the exit, and the registry
		// record may not have been written yet (the first admission's
		// ExpiringNotification is a best-effort Tell that can be lost
		// to a crash before the registry's UpsertRecord). Re-emit the
		// notification so the chain resolver bridge re-admits under the
		// same trigger/policy; the registry dedups against a live
		// record, so a redundant re-admit is a benign no-op. Stay in
		// UnilateralExitState and do not re-persist the status (already
		// UnilateralExit).
		reason := evt.Reason
		if reason == "" {
			reason = s.Reason
		}

		return &VTXOStateTransition{
			NextState: s,
			NewEvents: fn.Some(VTXOEmittedEvent{
				Outbox: []VTXOOutMsg{
					&ExpiringNotification{
						VTXO:            s.VTXO,
						BlocksRemaining: 0,
						Reason:          reason,
						Trigger:         evt.Trigger,
						ExitPolicy:      evt.ExitPolicy,
					},
				},
			}),
		}, nil

	case *ExitFailedEvent:
		// The unroll job failed without any on-chain footprint, so the
		// VTXO is still live from the operator's perspective. Roll back
		// to LiveState and re-publish the live status so the wallet's
		// view re-converges. Resume expiry monitoring from the height
		// observed when we entered exit handling.
		return &VTXOStateTransition{
			NextState: &LiveState{
				VTXO:              s.VTXO,
				LastCheckedHeight: s.LastCheckedHeight,
			},
			NewEvents: fn.Some(VTXOEmittedEvent{
				Outbox: []VTXOOutMsg{
					&VTXOStatusUpdate{
						Outpoint:  s.VTXO.Outpoint,
						NewStatus: VTXOStatusLive,
					},
				},
			}),
		}, nil

	case *ExitConfirmedEvent:
		// The exit confirmed on-chain. Retire the VTXO to the terminal
		// SpentState and notify the manager so the actor is reaped —
		// now gated on a terminal on-chain event rather than the user's
		// intent to exit.
		return &VTXOStateTransition{
			NextState: &SpentState{
				VTXO: s.VTXO,
			},
			NewEvents: fn.Some(VTXOEmittedEvent{
				Outbox: []VTXOOutMsg{
					&VTXOStatusUpdate{
						Outpoint:  s.VTXO.Outpoint,
						NewStatus: VTXOStatusSpent,
					},
					&VTXOTerminatedNotification{
						VTXOOutpoint: s.VTXO.Outpoint,
						FinalState:   "Spent",
						Reason:       "exit confirmed",
					},
				},
			}),
		}, nil

	case *ExitConflictedEvent:
		// A confirmed foreign spend conflicts with the recovery tree
		// (the operator swept a source batch commitment output the exit
		// depends on): the unilateral exit is provably impossible. The
		// operator can only sweep that output past batch expiry, so the
		// coin is expired, not lost — its value is still recoverable
		// through the ordinary refresh path (wavelength#1000). Route it
		// to the non-terminal ExpiredState rather than the terminal
		// FailedState: this quarantines the value from coin selection
		// (its lineage is dead) while the next block epoch drives the
		// cooperative reclaim. Unlike ExitConfirmedEvent this did not
		// spend our coin, and unlike a terminal failure the value is
		// recoverable, so — like the recoverable ExitFailedEvent — the
		// actor stays alive and emits no terminated notification
		// (wavelength#1050).
		//
		// Soundness of the ExpiredState landing: ExpiredState's
		// block-epoch handler rolls a VTXO back to LiveState when
		// CheckExpiry reports it is NOT expired — a relive that must
		// never happen to a dead-lineage coin. It provably cannot fire
		// for a conflicted coin. The operator can only spend a batch
		// commitment output past that batch's expiry, and a VTXO's
		// BatchExpiry is the most-restrictive expiry across every
		// contributing commitment (the operator-supplied value the
		// client trusts here as everywhere: see
		// oor.IncomingVTXOMetadata.BatchExpiry, "most-restrictive
		// across all contributing rounds"). So the confirmed spend we
		// just observed proves currentHeight >= swept-source expiry >=
		// this VTXO's BatchExpiry, i.e. CheckExpiry reports Expired at
		// this height and every height after it. The rollback branch is
		// therefore unreachable for a conflicted coin and the only exit
		// from ExpiredState is the cooperative reclaim, across restarts
		// too (a respawn re-enters ExpiredState at a height that is
		// still past BatchExpiry). Pinned by
		// TestUnilateralExitConflictReclaimsWhenExpired.
		build.LoggerFromContext(ctx).WithPrefix(Subsystem).InfoS(
			ctx, "Source-batch conflict: routing exit to expired "+
				"reclaim",
			slog.String("outpoint", s.VTXO.Outpoint.String()),
			slog.String("reason", evt.Reason),
		)

		// The outcome carries no observation height. Leave it unknown
		// until a block epoch arrives instead of reusing exit
		// admission.
		return &VTXOStateTransition{
			NextState: &ExpiredState{
				VTXO: s.VTXO,
			},
			NewEvents: fn.Some(VTXOEmittedEvent{
				Outbox: []VTXOOutMsg{
					&VTXOStatusUpdate{
						Outpoint:  s.VTXO.Outpoint,
						NewStatus: VTXOStatusExpired,
					},
				},
			}),
		}, nil

	default:
		// Still exiting (block epochs, a duplicate ForceUnroll, resume,
		// stray admission requests): self-loop. The exit is already in
		// flight at the chain resolver; we wait for its terminal
		// outcome.
		return &VTXOStateTransition{
			NextState: s,
		}, nil
	}
}

// ProcessEvent for FailedState. This is a terminal state, so all events
// result in staying in the same state.
func (s *FailedState) ProcessEvent(_ context.Context, _ VTXOEvent,
	_ *VTXOEnvironment) (*VTXOStateTransition, error) {

	// Terminal state: self-loop on all events.
	return &VTXOStateTransition{
		NextState: s,
	}, nil
}

// ProcessEvent handles events in ExpiredState. The batch expiry has passed, so
// the VTXO has no cooperative spend or unilateral exit left of its own — but
// its value is still recoverable by forfeiting it in an ordinary round, so the
// state is not terminal and the actor keeps serving forfeit requests.
func (s *ExpiredState) ProcessEvent(ctx context.Context, event VTXOEvent,
	env *VTXOEnvironment) (*VTXOStateTransition, error) {

	switch evt := event.(type) {
	case *ForfeitConfirmedEvent:
		return recoveredForfeitConfirmation(ctx, s.VTXO, evt)

	case *BlockEpochEvent:
		s.ObservedHeight = evt.Height

		// Re-evaluate rather than assuming expiry is permanent. A real
		// deadline never moves, so the common case is a no-op, but a
		// VTXO can reach this state without the chain having been
		// consulted: a released or restart-orphaned reclaim rolls back
		// here deliberately, because quarantining value that might be
		// swept is safer than offering it for a payment that would
		// build on a dead lineage. This is the check that undoes that
		// caution once a real height proves the VTXO is still live.
		if env.ExpiryConfig.CheckExpiry(s.VTXO, evt.Height) !=
			ExpiryStatusExpired {

			build.LoggerFromContext(ctx).WithPrefix(Subsystem).
				InfoS(ctx, "VTXO is not expired after all; "+
					"returning it to the live set", nil,
					slog.String(
						"outpoint",
						s.VTXO.Outpoint.String(),
					),
					slog.Int("height", int(evt.Height)),
					slog.Int(
						"batch_expiry",
						int(s.VTXO.BatchExpiry),
					),
				)

			live := &LiveState{
				VTXO:              s.VTXO,
				LastCheckedHeight: evt.Height,
			}

			return forfeitReleaseTransition(
				live, s.VTXO.Outpoint,
			), nil
		}

		if s.VTXO.TaprootAssetRoot != nil ||
			!env.ExpiryConfig.canAutoRefresh(s.VTXO, evt.Height) {
			return &VTXOStateTransition{NextState: s}, nil
		}

		// The VTXO is still expired, so recover it through the ordinary
		// refresh path. The server admits the input from its effective
		// batch expiry and the normal connector-bound forfeit protects
		// the operator; no sweep-state handshake is needed.
		outbox := []VTXOOutMsg{
			&ForfeitRequest{
				VTXOOutpoint:      s.VTXO.Outpoint,
				LastCheckedHeight: evt.Height,
			},
			&VTXOStatusUpdate{
				Outpoint:  s.VTXO.Outpoint,
				NewStatus: VTXOStatusPendingForfeit,
			},
		}

		return &VTXOStateTransition{
			NextState: &PendingForfeitState{
				VTXO:              s.VTXO,
				RequestedAtHeight: evt.Height,
			},
			NewEvents: fn.Some(VTXOEmittedEvent{Outbox: outbox}),
		}, nil

	case *PendingForfeitEvent:
		if s.VTXO.TaprootAssetRoot != nil && !evt.AllowAssetTransition {
			return nil, ErrAssetVTXORequiresTransition
		}
		// The reclaim path: the wallet has committed this expired
		// VTXO to a round. From here it follows the ordinary forfeit
		// choreography, because a reclaim IS an ordinary refresh whose
		// input happens to be expired.
		update := &VTXOStatusUpdate{
			Outpoint:  s.VTXO.Outpoint,
			NewStatus: VTXOStatusPendingForfeit,
		}

		return &VTXOStateTransition{
			NextState: &PendingForfeitState{
				VTXO:              s.VTXO,
				RequestedAtHeight: s.ObservedHeight,
			},
			NewEvents: fn.Some(VTXOEmittedEvent{
				Outbox: []VTXOOutMsg{update},
			}),
		}, nil

	case *ForfeitRequestEvent:
		// The round supplied connector details directly. Reuse
		// LiveState's handler verbatim: the forfeit an expired VTXO
		// signs is byte-for-byte the one it would sign while live, and
		// duplicating the construction here would be a second place
		// for the two to drift apart.
		live := &LiveState{
			VTXO:              s.VTXO,
			LastCheckedHeight: s.ObservedHeight,
		}

		return live.handleForfeitRequest(ctx, evt, env)

	case *SpendReserveEvent:
		// Refuse ordinary spends. There is nothing left to spend
		// cooperatively until the VTXO has been reissued, so staying
		// put is what keeps the expired value out of coin selection.
		return &VTXOStateTransition{
			NextState: s,
		}, nil

	case *ResumeVTXOEvent:
		return &VTXOStateTransition{
			NextState: s,
		}, nil

	case *ForceUnrollEvent:
		// Deliberately refused. Completing an exit from here means
		// confirming the whole ancestry and then waiting out the exit
		// CSV while racing an operator whose sweep is already
		// spendable, so it burns fees on an exit that cannot land.
		// Recovery goes through the cooperative forfeit instead.
		build.LoggerFromContext(ctx).WithPrefix(Subsystem).WarnS(
			ctx, "Refusing unilateral exit for expired VTXO; "+
				"recover it by forfeiting in a round", nil,
			slog.String("outpoint", s.VTXO.Outpoint.String()),
			slog.Int("batch_expiry", int(s.VTXO.BatchExpiry)),
		)

		return &VTXOStateTransition{
			NextState: s,
		}, nil

	case *VTXOFailedEvent:
		return &VTXOStateTransition{
			NextState: &FailedState{
				VTXO:        s.VTXO,
				Reason:      evt.Reason,
				Error:       evt.Error,
				Recoverable: evt.Recoverable,
			},
		}, nil

	case *SpendReleasedEvent, *SpendCompletedEvent, *ForfeitReleasedEvent,
		*ExitFailedEvent, *ExitConfirmedEvent, *ExitConflictedEvent:
		// Stale events from a path that ran before this VTXO expired.
		// An expired VTXO is long-lived, so these can arrive well
		// after the fact; absorbing them keeps the actor alive without
		// acting on state that no longer applies.
		return &VTXOStateTransition{
			NextState: s,
		}, nil

	default:
		// Anything else is a genuine protocol surprise. Surfacing it
		// beats silently absorbing it: a blanket default would let a
		// real routing or lifecycle bug sit invisible for the whole
		// life of the VTXO. The FSM reports the error without
		// transitioning, so the actor survives.
		return nil, fmt.Errorf("expired: unexpected event: %T", event)
	}
}

// recoveredForfeitConfirmation accepts a late consuming-round confirmation
// after exit recovery moved the input out of Forfeiting. The input remains
// consumed even if an expired actor reserved another refresh before the
// confirmation arrived. Reuse ordinary terminal persistence and cleanup.
func recoveredForfeitConfirmation(ctx context.Context, desc *Descriptor,
	event *ForfeitConfirmedEvent) (*VTXOStateTransition, error) {

	forfeiting := &ForfeitingState{
		VTXO: desc, NewRoundID: desc.ForfeitRoundID,
	}

	return forfeiting.ProcessEvent(ctx, event, nil)
}
