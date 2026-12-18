package vtxo

import (
	"context"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/stretchr/testify/require"
)

// TestAssetVTXORejectsBitcoinOperations refuses direct admission and signing
// requests before the actor emits a reservation or a signature.
func TestAssetVTXORejectsBitcoinOperations(t *testing.T) {
	t.Parallel()
	for _, event := range []VTXOEvent{
		&SpendReserveEvent{},
		&PendingForfeitEvent{},
		&ForfeitRequestEvent{},
	} {
		h := newVTXOTestHarness(t)
		desc := h.newTestDescriptor()
		root := chainhash.Hash{1}
		desc.TaprootAssetRoot = &root
		h.withState(&LiveState{VTXO: desc})
		_, err := h.sendEvent(event)
		require.ErrorIs(t, err, ErrAssetVTXORequiresTransition)
		assertState[*LiveState](h)
		require.Empty(t, h.outboxMessages)
	}
}

// TestAssetVTXOSkipsAutomaticRefresh exercises threshold, cohort, critical
// fallback, and expired-reclaim triggers. None may request a Bitcoin round.
func TestAssetVTXOSkipsAutomaticRefresh(t *testing.T) {
	t.Parallel()
	for _, event := range []VTXOEvent{
		&BlockEpochEvent{
			Height: 850,
		},
		&CohortRefreshEvent{
			Height:      850,
			BatchExpiry: 1000,
		},
		&criticalRefreshEvent{
			Height: 990,
		},
	} {
		h := newVTXOTestHarness(t)
		desc := h.newTestDescriptor()
		root := chainhash.Hash{1}
		desc.TaprootAssetRoot = &root
		desc.BatchExpiry = 1000
		h.withExpiryConfig(&ExpiryConfig{
			RefreshThresholdBlocks:  200,
			CriticalThresholdBlocks: 50,
		})
		h.withState(&LiveState{VTXO: desc})
		_, err := h.sendEvent(event)
		require.NoError(t, err)
		assertState[*LiveState](h)
		require.Empty(t, h.outboxMessages)
	}
	h := newVTXOTestHarness(t)
	desc := h.newTestDescriptor()
	root := chainhash.Hash{1}
	desc.TaprootAssetRoot = &root
	desc.BatchExpiry = 1000
	h.withState(&ExpiredState{VTXO: desc, ObservedHeight: 1001})
	_, err := h.sendEvent(&BlockEpochEvent{Height: 1002})
	require.NoError(t, err)
	assertState[*ExpiredState](h)
	require.Empty(t, h.outboxMessages)
	_, err = h.sendEvent(&PendingForfeitEvent{})
	require.ErrorIs(t, err, ErrAssetVTXORequiresTransition)
}

// TestAssetRefSelectionCaseInsensitive verifies that asset selection matches
// asset references regardless of hex casing.
func TestAssetRefSelectionCaseInsensitive(t *testing.T) {
	t.Parallel()

	root := chainhash.Hash{2}
	descs := []*Descriptor{{
		Amount:                    1_000,
		Status:                    VTXOStatusLive,
		TaprootAssetRoot:          &root,
		TaprootAssetRef:           "AABBCC",
		TaprootAssetAmount:        500,
		TaprootAssetSealedPackage: []byte("sealed-pkg"),
	}}

	selected, total, err := SelectAssetVTXOCandidates(
		descs, "aabbcc", 250, 4, nil,
	)
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.EqualValues(t, 500, total)
}

// TestMaterializedNotificationSkipsTerminalStoredVTXO verifies that
// handleVTXOsMaterialized refuses to resurrect a VTXO whose stored row is
// already terminal (e.g. VTXOStatusSpent).
func TestMaterializedNotificationSkipsTerminalStoredVTXO(t *testing.T) {
	t.Parallel()

	desc := makeDescriptor(t, 1_000, 0)
	spentDesc := *desc
	spentDesc.Status = VTXOStatusSpent

	mgr, store := newTestManager(t, nil)
	store.On("GetVTXO", t.Context(), desc.Outpoint).Return(
		&spentDesc, nil,
	).Once()

	res := mgr.handleVTXOsMaterialized(
		t.Context(), &VTXOsMaterializedNotification{
			VTXOs: []*Descriptor{desc},
		},
	)
	require.NoError(t, res.Err())
	require.Empty(t, mgr.actors)
	store.AssertExpectations(t)
}

// TestAssetVTXOCarrierBalance reports asset carriers in total holdings while
// excluding them from the Bitcoin spendable balance.
func TestAssetVTXOCarrierBalance(t *testing.T) {
	t.Parallel()
	root := chainhash.Hash{1}
	descs := []*Descriptor{
		{
			Amount:           1000,
			Status:           VTXOStatusLive,
			TaprootAssetRoot: &root,
		},
		{
			Amount: 2000,
			Status: VTXOStatusLive,
		},
		{
			Amount: 3000,
			Status: VTXOStatusSpending,
		},
	}
	require.EqualValues(t, 6000, SumBalance(descs))
	require.EqualValues(t, 2000, SumSpendableBalance(descs))
}

// TestAssetCriticalExpiryBypassesBitcoinFeeAssessment prevents a small
// carrier from being routed back into the unsupported Bitcoin refresh path.
func TestAssetCriticalExpiryBypassesBitcoinFeeAssessment(t *testing.T) {
	t.Parallel()
	h := newVTXOTestHarness(t)
	desc := h.newTestDescriptor()
	root := chainhash.Hash{1}
	desc.TaprootAssetRoot = &root
	manager := newMockManagerRef(t)
	a := newRefreshTestActor(h, desc, manager, nil)
	a.cfg.CriticalExitAssessor = func(context.Context, *Descriptor) (
		CriticalExitAssessment, error) {

		t.Fatal("asset exit must not assess a Bitcoin sweep")

		return CriticalExitAssessment{}, nil
	}
	event := &BlockEpochEvent{Height: desc.BatchExpiry - 1}
	require.Same(t, event, a.preflightCriticalExit(h.ctx, event))
}

// TestAssetVTXOAllowsExplicitAssetSpendReserve verifies that an asset-aware
// OOR spend reservation transitions a live asset VTXO into SpendingState, and
// that the resulting SpendingState can complete or release normally.
func TestAssetVTXOAllowsExplicitAssetSpendReserve(t *testing.T) {
	t.Parallel()

	h := newVTXOTestHarness(t)
	desc := h.newTestDescriptor()
	root := chainhash.Hash{1}
	desc.TaprootAssetRoot = &root
	h.withState(&LiveState{VTXO: desc})

	_, err := h.sendEvent(&SpendReserveEvent{AllowAssetTransition: true})
	require.NoError(t, err)
	assertState[*SpendingState](h)
	require.Len(t, h.outboxMessages, 1)
	statusUpdate, ok := h.outboxMessages[0].(*VTXOStatusUpdate)
	require.True(t, ok)
	require.Equal(t, VTXOStatusSpending, statusUpdate.NewStatus)

	_, err = h.sendEvent(&SpendReleasedEvent{})
	require.NoError(t, err)
	assertState[*LiveState](h)

	_, err = h.sendEvent(&SpendReserveEvent{AllowAssetTransition: true})
	require.NoError(t, err)
	assertState[*SpendingState](h)

	_, err = h.sendEvent(&SpendCompletedEvent{})
	require.NoError(t, err)
	assertState[*SpentState](h)
}

// TestPendingAssetVTXORejectsForfeit rejects non-asset forfeit requests on
// recovered pending descriptors even when their reservation predates the
// current process.
func TestPendingAssetVTXORejectsForfeit(t *testing.T) {
	t.Parallel()
	h := newVTXOTestHarness(t)
	desc := h.newTestDescriptor()
	root := chainhash.Hash{1}
	desc.TaprootAssetRoot = &root
	h.withState(&PendingForfeitState{VTXO: desc})
	_, err := h.sendEvent(&ForfeitRequestEvent{})
	require.ErrorIs(t, err, ErrAssetVTXORequiresTransition)
	require.Empty(t, h.outboxMessages)

	// Unreserved ExpiredState also rejects non-asset forfeit requests.
	hExp := newVTXOTestHarness(t)
	descExp := hExp.newTestDescriptor()
	descExp.TaprootAssetRoot = &root
	hExp.withState(&ExpiredState{VTXO: descExp, ObservedHeight: 1001})
	_, err = hExp.sendEvent(&ForfeitRequestEvent{})
	require.ErrorIs(t, err, ErrAssetVTXORequiresTransition)
	require.Empty(t, hExp.outboxMessages)
}

// TestAssetVTXOForfeitWithComposedSpendPath verifies that an asset-bearing VTXO
// accepts an explicit asset-preserving forfeit transition with a P2TR penalty
// script, signs using the composed collaborative spend path, and rejects a
// non-P2TR penalty script.
func TestAssetVTXOForfeitWithComposedSpendPath(t *testing.T) {
	t.Parallel()

	h := newRealVTXOSigningHarness(t)
	desc := h.newTestDescriptor()
	assetRoot := chainhash.HashH([]byte("taproot-asset-commitment"))
	desc.TaprootAssetRoot = &assetRoot

	policy, err := arkscript.NewVTXOPolicy(
		desc.ClientKey.PubKey, desc.OperatorKey, desc.RelativeExpiry,
	)
	require.NoError(t, err)
	plainScript, err := txscript.PayToTaprootScript(policy.OutputKey())
	require.NoError(t, err)
	composed, err := arkscript.ComposeWithSiblingRoot(
		policy.CompiledPolicy, assetRoot,
	)
	require.NoError(t, err)
	composedScript, err := txscript.PayToTaprootScript(composed.OutputKey())
	require.NoError(t, err)
	desc.PkScript = composedScript

	h.withState(&LiveState{VTXO: desc})

	_, err = h.sendEvent(&PendingForfeitEvent{AllowAssetTransition: true})
	require.NoError(t, err)
	assertStateReal[*PendingForfeitState](h)

	_, anchorKey := btcec.PrivKeyFromBytes([]byte{0x42})
	assetPenaltyScript, err := txscript.PayToTaprootScript(anchorKey)
	require.NoError(t, err)
	_, connKey := btcec.PrivKeyFromBytes([]byte{0x43})
	connectorScript, err := txscript.PayToTaprootScript(connKey)
	require.NoError(t, err)
	connectorOutpoint := wire.OutPoint{
		Hash:  chainhash.HashH([]byte("connector")),
		Index: 0,
	}

	// Non-P2TR penalty script must be rejected even with opt-in.
	_, err = h.sendEvent(&ForfeitRequestEvent{
		RoundID:               "round-asset-forfeit",
		ConnectorOutpoint:     connectorOutpoint,
		ConnectorPkScript:     connectorScript,
		ConnectorAmount:       330,
		ServerForfeitPkScript: []byte{0x00, 0x14, 0x01, 0x02},
		AllowAssetTransition:  true,
	})
	require.ErrorContains(
		t, err, "asset forfeit penalty script must be P2TR",
	)
	assertStateReal[*PendingForfeitState](h)

	h.outboxMessages = nil
	_, err = h.sendEvent(&ForfeitRequestEvent{
		RoundID:               "round-asset-forfeit",
		ConnectorOutpoint:     connectorOutpoint,
		ConnectorPkScript:     connectorScript,
		ConnectorAmount:       330,
		ServerForfeitPkScript: assetPenaltyScript,
		AllowAssetTransition:  true,
	})
	require.NoError(t, err)
	assertStateReal[*ForfeitingState](h)

	var submission *ForfeitSignatureSubmission
	for _, msg := range h.outboxMessages {
		if sub, ok := msg.(*ForfeitSignatureSubmission); ok {
			submission = sub
		}
	}
	require.NotNil(t, submission)
	require.Equal(
		t, assetPenaltyScript, submission.ForfeitTx.TxOut[0].PkScript,
	)
	require.NotNil(t, submission.Signature)
	require.NotNil(t, submission.SpendPath)
	require.NoError(
		t, submission.SpendPath.VerifyBindsToPkScript(composedScript),
	)
	require.Error(
		t, submission.SpendPath.VerifyBindsToPkScript(plainScript),
	)

	// Verify the produced Schnorr signature by assembling the full 2-of-2
	// collaborative witness with the operator's signature and executing
	// Bitcoin's tapscript engine against the composed output script.
	forfeitTx := submission.ForfeitTx.Copy()
	prevOuts := txscript.NewMultiPrevOutFetcher(
		map[wire.OutPoint]*wire.TxOut{
			desc.Outpoint: {
				Value:    int64(desc.Amount),
				PkScript: composedScript,
			},
			connectorOutpoint: {
				Value:    330,
				PkScript: connectorScript,
			},
		},
	)
	sigHashes := txscript.NewTxSigHashes(forfeitTx, prevOuts)
	tapLeaf := txscript.NewBaseTapLeaf(submission.SpendPath.WitnessScript)
	opSigBytes, err := txscript.RawTxInTapscriptSignature(
		forfeitTx, sigHashes, 0, int64(desc.Amount), composedScript,
		tapLeaf, txscript.SigHashDefault, h.operatorPrivKey,
	)
	require.NoError(t, err)
	forfeitTx.TxIn[0].Witness = wire.TxWitness{
		opSigBytes,
		submission.Signature.Serialize(),
		submission.SpendPath.WitnessScript,
		submission.SpendPath.ControlBlock,
	}
	vm, err := txscript.NewEngine(
		composedScript, forfeitTx, 0, txscript.StandardVerifyFlags, nil,
		sigHashes, int64(desc.Amount), prevOuts,
	)
	require.NoError(t, err)
	require.NoError(t, vm.Execute())
}

// TestAssetVTXOForfeitCustomSpendPath verifies that an explicit custom
// ForfeitSpend on an asset-bearing VTXO must bind to the composed output
// script: an uncomposed path is rejected and a composed path is signed.
func TestAssetVTXOForfeitCustomSpendPath(t *testing.T) {
	t.Parallel()

	h := newRealVTXOSigningHarness(t)
	desc := h.newTestDescriptor()
	assetRoot := chainhash.HashH([]byte("custom-asset-commitment"))
	desc.TaprootAssetRoot = &assetRoot

	policy, err := arkscript.NewVTXOPolicy(
		desc.ClientKey.PubKey, desc.OperatorKey, desc.RelativeExpiry,
	)
	require.NoError(t, err)
	collabInfo, err := policy.CollabSpendInfo()
	require.NoError(t, err)
	uncomposedPath := &arkscript.SpendPath{SpendInfo: collabInfo}

	composed, err := arkscript.ComposeWithSiblingRoot(
		policy.CompiledPolicy, assetRoot,
	)
	require.NoError(t, err)
	idx := policy.ScriptIndex(collabInfo.WitnessScript)
	require.GreaterOrEqual(t, idx, 0)
	composedInfo, err := composed.SpendInfo(idx)
	require.NoError(t, err)
	composedPath := &arkscript.SpendPath{SpendInfo: composedInfo}

	composedScript, err := txscript.PayToTaprootScript(composed.OutputKey())
	require.NoError(t, err)
	desc.PkScript = composedScript

	_, anchorKey := btcec.PrivKeyFromBytes([]byte{0x44})
	assetPenaltyScript, err := txscript.PayToTaprootScript(anchorKey)
	require.NoError(t, err)
	_, connKey := btcec.PrivKeyFromBytes([]byte{0x45})
	connectorScript, err := txscript.PayToTaprootScript(connKey)
	require.NoError(t, err)
	connectorOutpoint := wire.OutPoint{
		Hash:  chainhash.HashH([]byte("connector-custom")),
		Index: 0,
	}

	h.withState(&PendingForfeitState{VTXO: desc})

	// Uncomposed custom ForfeitSpend must fail script binding.
	_, err = h.sendEvent(&ForfeitRequestEvent{
		RoundID:               "round-custom-asset",
		ConnectorOutpoint:     connectorOutpoint,
		ConnectorPkScript:     connectorScript,
		ConnectorAmount:       330,
		ServerForfeitPkScript: assetPenaltyScript,
		ForfeitSpend:          uncomposedPath,
		AllowAssetTransition:  true,
	})
	require.Error(t, err)
	assertStateReal[*PendingForfeitState](h)

	// Composed custom ForfeitSpend succeeds and signs against
	// composedScript.
	h.outboxMessages = nil
	_, err = h.sendEvent(&ForfeitRequestEvent{
		RoundID:               "round-custom-asset",
		ConnectorOutpoint:     connectorOutpoint,
		ConnectorPkScript:     connectorScript,
		ConnectorAmount:       330,
		ServerForfeitPkScript: assetPenaltyScript,
		ForfeitSpend:          composedPath,
		AllowAssetTransition:  true,
	})
	require.NoError(t, err)
	assertStateReal[*ForfeitingState](h)
}
