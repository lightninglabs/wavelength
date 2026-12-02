package tapassets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/customanchor"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/tx/psbtutil"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/stretchr/testify/require"
)

// TestOnboarderResumesWithoutRebuilding checks commit/sign/publish ordering
// and reuse of persisted results after restart.
func TestOnboarderResumesWithoutRebuilding(t *testing.T) {
	t.Parallel()

	request, inventory, owner := testOnboardingRequest(t)
	driver := newFakeOnboardingDriver()
	funder := newFakeOnboardingFunder()
	store := newMemoryStore()

	var deriveCalls int
	newOnboarder := func() *Onboarder {
		return &Onboarder{
			driver:    driver,
			inventory: inventory,
			keys:      inventory,
			store:     store,
			funder:    funder,
			deriveOwnerKey: func(context.Context) (
				*keychain.KeyDescriptor, error) {

				deriveCalls++
				key := owner

				return &key, nil
			},
		}
	}

	result, err := newOnboarder().Onboard(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, 1, deriveCalls)
	require.Equal(t, 1, driver.commits)
	require.Equal(t, 1, driver.verifications)
	require.Equal(t, 1, driver.publishes)
	require.Equal(t, 1, funder.funds)
	require.Equal(t, 1, funder.signs)
	require.Equal(t, int64(4_000), result.ValueSat)
	require.Equal(t, uint64(250), result.ActualFeeSat)
	require.NotZero(t, result.TaprootAssetRoot)
	require.Equal(t, request.AssetRef, result.AssetRef)
	require.Equal(t, request.AssetAmount, result.AssetAmount)
	require.NotEmpty(t, result.PolicyTemplate)
	require.NotEmpty(t, result.PkScript)

	// A fully committed journal must not need the asset backend to resume.
	inventory.err = errors.New("backend unavailable")
	result, err = newOnboarder().Onboard(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, uint64(250), result.ActualFeeSat)
	require.Equal(t, 1, deriveCalls)
	require.Equal(t, 1, funder.signs)
	require.Equal(t, 1, driver.commits)
	require.Equal(t, 2, driver.verifications)
	require.Equal(t, 1, driver.publishes)

	// Another retry is a local read and validation only.
	result, err = newOnboarder().Onboard(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, uint64(250), result.ActualFeeSat)
	require.Equal(t, 1, deriveCalls)
	require.Equal(t, 1, driver.commits)
	require.Equal(t, 3, driver.verifications)
	require.Equal(t, 1, driver.publishes)
	require.Equal(t, 1, funder.funds)
	require.Equal(t, 1, funder.signs)

	// The daemon wallet funds the transaction at the requested rate, and
	// its input stays leased under the request's lock.
	dto := driver.requests[0]
	require.Equal(
		t, customanchor.FundingCallerFundedExact, dto.Funding.Mode,
	)
	require.Equal(
		t, chainfee.SatPerKWeight(request.FeeRateSatPerVByte*250),
		funder.lastFeeRate,
	)
	lockID := onboardingLockID(onboardingRequestDigest(request))
	require.Equal(
		t, lockID, funder.leases[fakeOnboardingWalletInput],
	)
	require.Len(t, dto.SigningPlans, 2)
	require.NotNil(t, dto.SigningPlans[0].BackendSigned)
	require.EqualValues(t, 1, dto.SigningPlans[1].InputIndex)
	require.NotNil(t, dto.SigningPlans[1].CallerSigned)
	require.Equal(
		t, customanchor.PassiveReject, dto.PassiveAssets.Policy,
	)
	require.Equal(t, customanchor.LossReject, dto.LossPolicy.Mode)
	require.Equal(
		t, customanchor.AssetWitnessBackendSigner,
		dto.Inputs[0].Witness.Mode,
	)
	// The boarding output is anyone-can-spend at the asset layer so the
	// round's operator can build the transition that consumes it.
	require.Equal(
		t, customanchor.AssetScriptOPTrue, dto.Outputs[0].Script.Mode,
	)
	require.NotNil(t, dto.Outputs[0].Script.OPTrue)
	require.Equal(t, uint64(4_000), dto.Outputs[0].AnchorValueSat)
	require.Len(t, dto.Outputs[0].Anchor.Tapscript.TapLeaves, 2)
	committed, err := psbtutil.Parse(driver.result.anchorPSBT)
	require.NoError(t, err)
	require.Len(t, committed.UnsignedTx.TxOut, 2)
	assetOutputIndex := driver.result.outputs[0].anchorOutputIndex
	require.Equal(
		t, int64(request.CarrierValueSat),
		committed.UnsignedTx.TxOut[assetOutputIndex].Value,
	)
}

// TestOnboardingFeeRate resolves an explicit rate without the estimator and a
// confirmation target through it.
func TestOnboardingFeeRate(t *testing.T) {
	t.Parallel()

	request, _, _ := testOnboardingRequest(t)
	funder := newFakeOnboardingFunder()
	funder.estimate = 499
	onboarder := &Onboarder{funder: funder}

	rate, err := onboarder.feeRate(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, chainfee.SatPerKWeight(500), rate)
	require.Empty(t, funder.estimated)

	// The estimate keeps its precision below a whole sat/vB.
	request.FeeRateSatPerVByte = 0
	request.TargetConf = 6
	rate, err = onboarder.feeRate(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, chainfee.SatPerKWeight(499), rate)
	require.Equal(t, []uint32{6}, funder.estimated)

	funder.estimate = 0
	_, err = onboarder.feeRate(t.Context(), request)
	require.ErrorContains(t, err, "is not positive")
}

// TestOnboardingRejectsInvalidEconomics verifies malformed wallet-funding
// authority is rejected before the durable workflow derives or stores state.
func TestOnboardingRejectsInvalidEconomics(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		mutate      func(*OnboardingRequest)
		errContains string
	}{
		{
			name: "carrier missing",
			mutate: func(request *OnboardingRequest) {
				request.CarrierValueSat = 0
			},
			errContains: "carrier value is required",
		},
		{
			name: "carrier overflows signed output",
			mutate: func(request *OnboardingRequest) {
				request.CarrierValueSat = math.MaxUint64
			},
			errContains: "carrier value",
		},
		{
			name: "carrier below dust",
			mutate: func(request *OnboardingRequest) {
				request.CarrierValueSat =
					onboardingDustFloorSat - 1
			},
			errContains: "below the Taproot dust floor",
		},
		{
			name: "fee selector missing",
			mutate: func(request *OnboardingRequest) {
				request.FeeRateSatPerVByte = 0
			},
			errContains: "exactly one",
		},
		{
			name: "fee selectors conflict",
			mutate: func(request *OnboardingRequest) {
				request.TargetConf = 6
			},
			errContains: "exactly one",
		},
		{
			name: "fee rate overflows",
			mutate: func(request *OnboardingRequest) {
				request.FeeRateSatPerVByte = math.MaxUint64
			},
			errContains: "fee rate",
		},
		{
			name: "maximum fee missing",
			mutate: func(request *OnboardingRequest) {
				request.MaxFeeSat = 0
			},
			errContains: "maximum fee is required",
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			request, _, _ := testOnboardingRequest(t)
			test.mutate(request)
			err := validateOnboardingRequest(request)
			require.ErrorContains(t, err, test.errContains)
		})
	}
}

// TestOnboardingLockID proves retry identity is stable while every
// carrier-funding economic choice remains part of that identity.
func TestOnboardingLockID(t *testing.T) {
	t.Parallel()

	request, _, _ := testOnboardingRequest(t)
	lockID := onboardingLockID(onboardingRequestDigest(request))
	require.Equal(
		t, lockID,
		onboardingLockID(
			onboardingRequestDigest(request),
		),
	)

	mutations := []func(*OnboardingRequest){
		func(request *OnboardingRequest) {
			request.CarrierValueSat++
		},
		func(request *OnboardingRequest) {
			request.FeeRateSatPerVByte++
		},
		func(request *OnboardingRequest) {
			request.FeeRateSatPerVByte = 0
			request.TargetConf = 6
		},
		func(request *OnboardingRequest) {
			request.MaxFeeSat++
		},
	}
	for _, mutate := range mutations {
		changed := *request
		mutate(&changed)
		require.NotEqual(
			t, lockID,
			onboardingLockID(
				onboardingRequestDigest(&changed),
			),
		)
	}
}

// TestOnboarderRejectsInvalidFundingSummary ensures a sealed package keeps the
// caller funding and fee bound of the durable request.
func TestOnboarderRejectsInvalidFundingSummary(t *testing.T) {
	t.Parallel()

	walletFunded := customanchor.FundingWalletFunded
	p2aFunded := customanchor.FundingExternalP2AFeeBump
	tests := []struct {
		name        string
		configure   func(*fakeOnboardingDriver, *OnboardingRequest)
		errContains string
	}{
		{
			name: "unsupported funding mode",
			configure: func(driver *fakeOnboardingDriver,
				_ *OnboardingRequest) {

				driver.fundingMode = &p2aFunded
			},
			errContains: "is not caller-funded exact",
		},
		{
			name: "backend funded",
			configure: func(driver *fakeOnboardingDriver,
				_ *OnboardingRequest) {

				driver.fundingMode = &walletFunded
			},
			errContains: "is not caller-funded exact",
		},
		{
			name: "actual fee exceeds maximum",
			configure: func(driver *fakeOnboardingDriver,
				request *OnboardingRequest) {

				driver.actualFeeSat = request.MaxFeeSat + 1
			},
			errContains: "exceeds maximum",
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			request, inventory, owner := testOnboardingRequest(t)
			driver := newFakeOnboardingDriver()
			test.configure(driver, request)
			store := newMemoryStore()
			onboarder := testOnboarder(
				driver, inventory, store, owner,
			)

			_, err := onboarder.Onboard(t.Context(), request)
			require.ErrorContains(t, err, test.errContains)
			require.Equal(t, 1, driver.commits)
			require.Zero(t, driver.verifications)
			require.Zero(t, driver.publishes)
		})
	}
}

// TestOnboarderRejectsIdempotencyRewrite binds the durable request identity
// before another asset transition can be attempted.
func TestOnboarderRejectsIdempotencyRewrite(t *testing.T) {
	t.Parallel()

	request, inventory, owner := testOnboardingRequest(t)
	driver := newFakeOnboardingDriver()
	store := newMemoryStore()
	onboarder := testOnboarder(
		driver, inventory, store, owner,
	)
	_, err := onboarder.Onboard(t.Context(), request)
	require.NoError(t, err)

	request.AssetAmount++
	_, err = onboarder.Onboard(t.Context(), request)
	require.ErrorContains(t, err, "idempotency key reused")
	require.Equal(t, 1, driver.commits)
}

// TestOnboarderRejectsPassiveAssets prevents silently moving
// another asset co-anchored beside the selected proof.
func TestOnboarderRejectsPassiveAssets(t *testing.T) {
	t.Parallel()

	request, inventory, owner := testOnboardingRequest(t)
	anchor := inventory.onlyAnchor()
	passive := *anchor.Assets[0]
	passive.Genesis.IssuanceID[0] ^= 1
	anchor.Assets = append(anchor.Assets, &passive)
	driver := newFakeOnboardingDriver()
	store := newMemoryStore()
	onboarder := testOnboarder(driver, inventory, store, owner)

	_, err := onboarder.Onboard(t.Context(), request)
	require.ErrorContains(t, err, "proof for every asset")
	require.Zero(t, driver.commits)
}

// TestOnboarderStopsAfterAmbiguousCommit ensures a transport failure that may
// have committed in the asset backend cannot create a competing transition on
// retry.
func TestOnboarderStopsAfterAmbiguousCommit(t *testing.T) {
	t.Parallel()

	request, inventory, owner := testOnboardingRequest(t)
	driver := newFakeOnboardingDriver()
	driver.commitErr = &customanchor.CommitAttemptError{
		Err:            errors.New("transport lost"),
		OutcomeUnknown: true,
	}
	store := newMemoryStore()
	onboarder := testOnboarder(driver, inventory, store, owner)

	_, err := onboarder.Onboard(t.Context(), request)
	require.ErrorIs(t, err, ErrReconciliationRequired)
	driver.commitErr = nil
	_, err = onboarder.Onboard(t.Context(), request)
	require.ErrorIs(t, err, ErrReconciliationRequired)
	require.Equal(t, 1, driver.commits)
}

// TestOnboarderFundsFromSeveralUtxos checks multi-anchor funding and change
// returned to the same wallet keys after replay.
func TestOnboarderFundsFromSeveralUtxos(t *testing.T) {
	t.Parallel()

	const boarded = uint64(40)
	request, inventory, owner := testMultiUtxoOnboardingRequest(t, boarded)
	driver := newFakeOnboardingDriver()
	store := newMemoryStore()
	onboarder := testOnboarder(driver, inventory, store, owner)

	result, err := onboarder.Onboard(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, boarded, result.AssetAmount)

	// Derive each change key once.
	require.Equal(t, 2, inventory.derived)

	dto := driver.requests[0]
	require.Len(t, dto.Inputs, 2)
	require.Equal(
		t, "wavelength-onboarding-input-0", dto.Inputs[0].ID,
	)
	require.Equal(
		t, "wavelength-onboarding-input-1", dto.Inputs[1].ID,
	)
	require.Equal(
		t, testOnboardingFirstAmount, dto.Inputs[0].Amount,
	)
	require.Equal(
		t, testOnboardingSecondAmount, dto.Inputs[1].Amount,
	)
	require.Equal(t, request.ProofFiles[0], dto.Inputs[0].ProofFile)
	require.Equal(t, request.ProofFiles[1], dto.Inputs[1].ProofFile)

	// Both anchors precede the wallet input, and the Bitcoin change
	// follows both asset outputs.
	require.Len(t, dto.SigningPlans, 3)
	for idx := range dto.SigningPlans {
		plan := dto.SigningPlans[idx]
		require.EqualValues(t, idx, plan.InputIndex)
		require.Equal(t, idx < 2, plan.BackendSigned != nil)
		require.Equal(t, idx == 2, plan.CallerSigned != nil)
	}
	template, err := psbtutil.Parse(dto.AnchorPSBT)
	require.NoError(t, err)
	require.Len(t, template.UnsignedTx.TxIn, 3)
	require.Len(t, template.UnsignedTx.TxOut, 3)

	require.Len(t, dto.Outputs, 2)
	require.Equal(t, onboardingOutputID, dto.Outputs[0].ID)
	require.Equal(t, boarded, dto.Outputs[0].Amount)
	require.EqualValues(t, 0, dto.Outputs[0].AnchorOutputIndex)
	require.Equal(
		t, customanchor.AssetScriptOPTrue, dto.Outputs[0].Script.Mode,
	)

	change := dto.Outputs[1]
	require.Equal(t, onboardingChangeID, change.ID)
	require.Equal(t, testOnboardingTotalAmount-boarded, change.Amount)
	require.Equal(
		t, onboardingChangeOutputIndex, change.AnchorOutputIndex,
	)
	require.EqualValues(
		t, onboardingChangeValueSat, change.AnchorValueSat,
	)
	require.Equal(t, scriptExternal, change.Script.Mode)
	require.NotNil(t, change.Script.External)
	require.Empty(t, change.Anchor.Tapscript.TapLeaves)

	replayed, err := onboarder.Onboard(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, result.Outpoint, replayed.Outpoint)
	require.Equal(t, 1, driver.commits)
	require.Equal(t, 2, inventory.derived)
}

// TestOnboarderExactFundingKeepsOneOutput checks that exact funding derives
// no change keys or output.
func TestOnboarderExactFundingKeepsOneOutput(t *testing.T) {
	t.Parallel()

	request, inventory, owner := testMultiUtxoOnboardingRequest(
		t, testOnboardingTotalAmount,
	)
	driver := newFakeOnboardingDriver()
	store := newMemoryStore()
	onboarder := testOnboarder(driver, inventory, store, owner)

	result, err := onboarder.Onboard(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, testOnboardingTotalAmount, result.AssetAmount)
	require.Zero(t, inventory.derived)

	dto := driver.requests[0]
	require.Len(t, dto.Inputs, 2)
	require.Len(t, dto.Outputs, 1)
	require.Equal(t, onboardingOutputID, dto.Outputs[0].ID)

	// Only the wallet's Bitcoin change follows the asset output.
	template, err := psbtutil.Parse(dto.AnchorPSBT)
	require.NoError(t, err)
	require.Len(t, template.UnsignedTx.TxOut, 2)
}

// TestOnboarderRejectsInsufficientFunding keeps an onboarding that its
// funding proofs cannot cover from ever reaching the asset backend.
func TestOnboarderRejectsInsufficientFunding(t *testing.T) {
	t.Parallel()

	request, inventory, owner := testMultiUtxoOnboardingRequest(
		t, testOnboardingTotalAmount+1,
	)
	driver := newFakeOnboardingDriver()
	store := newMemoryStore()
	onboarder := testOnboarder(driver, inventory, store, owner)

	_, err := onboarder.Onboard(t.Context(), request)
	require.ErrorContains(t, err, "carry 55 units, the request boards 56")
	require.Zero(t, driver.commits)
}

// TestOnboarderRejectsDuplicateFundingProof keeps two proofs selecting one
// anchor from double-counting the units it holds.
func TestOnboarderRejectsDuplicateFundingProof(t *testing.T) {
	t.Parallel()

	request, inventory, owner := testMultiUtxoOnboardingRequest(t, 40)
	request.ProofFiles = [][]byte{
		request.ProofFiles[0], request.ProofFiles[0],
	}
	driver := newFakeOnboardingDriver()
	store := newMemoryStore()
	onboarder := testOnboarder(driver, inventory, store, owner)

	_, err := onboarder.Onboard(t.Context(), request)
	require.ErrorContains(t, err, "selects asset record")
	require.Zero(t, driver.commits)
}

// TestOnboardingProofSetDigestIsOrderIndependent checks stable retry identity
// across proof orderings.
func TestOnboardingProofSetDigestIsOrderIndependent(t *testing.T) {
	t.Parallel()

	request, _, _ := testMultiUtxoOnboardingRequest(t, 40)
	digest := onboardingRequestDigest(request)

	swapped := *request
	swapped.ProofFiles = [][]byte{
		request.ProofFiles[1], request.ProofFiles[0],
	}
	require.Equal(t, digest, onboardingRequestDigest(&swapped))

	// A different funding set is a different request.
	dropped := *request
	dropped.ProofFiles = request.ProofFiles[:1]
	require.NotEqual(t, digest, onboardingRequestDigest(&dropped))

	// One proof reaches the same identity through either field.
	single, _, _ := testOnboardingRequest(t)
	folded := *single
	folded.ProofFile = nil
	folded.ProofFiles = [][]byte{single.ProofFile}
	require.Equal(
		t, onboardingRequestDigest(single),
		onboardingRequestDigest(&folded),
	)
}

// TestOnboardingChangeFailsClosed proves every divergence between the
// pinned asset change and what the asset backend committed is refused.
func TestOnboardingChangeFailsClosed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		mutate      func(*commitResult, *onboardingChange)
		errContains string
	}{{
		name: "missing change output",
		mutate: func(result *commitResult, _ *onboardingChange) {
			result.outputs = result.outputs[:1]
		},
		errContains: "misses output",
	}, {
		name: "wrong anchor position",
		mutate: func(result *commitResult, _ *onboardingChange) {
			result.outputs[1].anchorOutputIndex = 7
		},
		errContains: "output index 7",
	}, {
		name: "wrong amount",
		mutate: func(result *commitResult, _ *onboardingChange) {
			result.outputs[1].amount++
		},
		errContains: "amount 16, want 15",
	}, {
		name: "wrong carrier value",
		mutate: func(result *commitResult, _ *onboardingChange) {
			result.outputs[1].anchorValueSat--
		},
		errContains: "value 999, want 1000",
	}, {
		name: "wallet script mode substituted",
		mutate: func(result *commitResult, _ *onboardingChange) {
			result.outputs[1].scriptMode =
				customanchor.AssetScriptOPTrue
		},
		errContains: "is not the pinned external wallet key",
	}, {
		name: "another script key",
		mutate: func(result *commitResult, _ *onboardingChange) {
			result.outputs[1].scriptKey[1] ^= 1
		},
		errContains: "script key does not reproduce",
	}, {
		name: "another anchor internal key",
		mutate: func(_ *commitResult, change *onboardingChange) {
			change.AnchorInternalKey.PubKey =
				deterministicKey(
					tapsdk.Hash{1}, "onboarding-test",
				)
		},
		errContains: "does not reproduce the pinned wallet script",
	}, {
		name: "missing roots",
		mutate: func(result *commitResult, _ *onboardingChange) {
			result.outputs[1].taprootMerkleRoot = tapsdk.Hash{}
		},
		errContains: "root hints are missing",
	}}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			committed, change, anchorTx := onboardingChangeFixture(
				t,
			)
			test.mutate(committed, change)

			err := checkOnboardingChange(
				change, committed.inputs[0].assetRef, false,
				committed, anchorTx,
			)
			require.ErrorContains(t, err, test.errContains)
		})
	}
}

// onboardingChangeFixture commits one onboarding with change and returns the
// sealed material its verification runs over.
func onboardingChangeFixture(t *testing.T) (*commitResult, *onboardingChange,
	*wire.MsgTx) {

	t.Helper()
	request, inventory, owner := testMultiUtxoOnboardingRequest(t, 40)
	driver := newFakeOnboardingDriver()
	store := newMemoryStore()
	onboarder := testOnboarder(driver, inventory, store, owner)

	_, err := onboarder.Onboard(t.Context(), request)
	require.NoError(t, err)

	committed := cloneCommitResult(driver.result)
	packet, err := psbtutil.Parse(committed.anchorPSBT)
	require.NoError(t, err)

	state, err := onboarder.loadState(
		t.Context(), request, onboardingRequestDigest(request),
	)
	require.NoError(t, err)
	require.NotNil(t, state.Change)
	require.EqualValues(t, 15, state.Change.Amount)

	// The unmutated material must pass, so every case below fails on its
	// own mutation alone.
	change := *state.Change
	require.NoError(
		t, checkOnboardingChange(
			&change, committed.inputs[0].assetRef, false, committed,
			packet.UnsignedTx,
		),
	)

	return committed, &change, packet.UnsignedTx
}

type fakeOnboardingDriver struct {
	mu              sync.Mutex
	requests        []*customanchor.Request
	result          *commitResult
	commitErr       error
	actualFeeSat    uint64
	fundingMode     *customanchor.FundingMode
	commits         int
	verifications   int
	publishes       int
	publishErr      error
	reconcileErr    error
	reconciliations int
	afterCommit     func()
	afterPublish    func()
}

func newFakeOnboardingDriver() *fakeOnboardingDriver {
	return &fakeOnboardingDriver{
		actualFeeSat: 250,
	}
}

func (d *fakeOnboardingDriver) CommitOnboarding(_ context.Context,
	request *customanchor.Request) (*commitResult, error) {

	if d.afterCommit != nil {
		defer d.afterCommit()
	}

	d.mu.Lock()
	d.commits++
	d.requests = append(d.requests, request.Clone())
	err := d.commitErr
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}

	result, err := fakeOnboardingCommit(request)
	if err != nil {
		return nil, err
	}

	// Each asset input spends one of the anchors, which lead the
	// template in signing plan order. the asset anchors carry its key
	// derivations, and the funder's inputs keep none of theirs.
	template, err := psbtutil.Parse(result.anchorPSBT)
	if err != nil {
		return nil, err
	}
	var anchors int
	for _, plan := range request.SigningPlans {
		if plan.BackendSigned != nil {
			anchors++
		}
	}
	for idx := range template.Inputs {
		template.Inputs[idx].Bip32Derivation = nil
		if idx < anchors {
			template.Inputs[idx].Bip32Derivation = []*psbt.
				Bip32Derivation{{
				PubKey: fakeOnboardingWalletKey,
			}}
		}
	}
	result.anchorPSBT, err = psbtutil.Serialize(template)
	if err != nil {
		return nil, err
	}
	result.inputs = make([]commitInput, len(request.Inputs))
	for idx := range request.Inputs {
		result.inputs[idx] = commitInput{
			logicalInputID: request.Inputs[idx].ID,
			anchorOutpoint: sdkOutpoint(
				template.UnsignedTx.TxIn[min(
					idx, anchors-1,
				)].PreviousOutPoint,
			),
			assetRef: request.Inputs[idx].AssetRef,
			amount:   request.Inputs[idx].Amount,
		}
	}
	result.fundingMode = request.Funding.Mode
	result.actualFeeSat = d.actualFeeSat
	if d.fundingMode != nil {
		result.fundingMode = *d.fundingMode
	}
	d.mu.Lock()
	d.result = cloneCommitResult(result)
	d.mu.Unlock()

	return result, nil
}

func (d *fakeOnboardingDriver) DecodePackage(encoded []byte) (*commitResult,
	error) {

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.result == nil || !bytes.Equal(encoded, d.result.packageBytes) {
		return nil, errors.New("unknown fake onboarding package")
	}

	return cloneCommitResult(d.result), nil
}

func (d *fakeOnboardingDriver) VerifyFinalOnboarding(packageBytes,
	finalPSBT []byte) error {

	d.mu.Lock()
	defer d.mu.Unlock()
	d.verifications++
	if d.result == nil ||
		!bytes.Equal(packageBytes, d.result.packageBytes) ||
		!sameOnboardingTestTx(finalPSBT, d.result.anchorPSBT) {
		return errors.New("final onboarding artifacts mismatch")
	}

	return nil
}

func (d *fakeOnboardingDriver) Publish(_ context.Context, packageBytes,
	finalPSBT []byte) error {

	if d.afterPublish != nil {
		defer d.afterPublish()
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	d.publishes++
	if d.result == nil ||
		!bytes.Equal(packageBytes, d.result.packageBytes) ||
		!sameOnboardingTestTx(finalPSBT, d.result.anchorPSBT) {
		return errors.New("published onboarding artifacts mismatch")
	}

	return d.publishErr
}

func testOnboardingRequest(t *testing.T) (*OnboardingRequest, *fakeInventory,
	keychain.KeyDescriptor) {

	t.Helper()
	issuance := tapsdk.AssetID(sha256Bytes([]byte("asset-id")))
	assetRef := tapsdk.AssetRefFromAssetID(issuance)

	scriptKey, err := tapsdk.ParsePubKey(
		testPrivateKey(t, 4).PubKey().SerializeCompressed(),
	)
	require.NoError(t, err)
	anchorOutpoint := tapsdk.Outpoint{
		Txid:  sha256Bytes([]byte("input-outpoint")),
		Index: 1,
	}
	asset := &tapsdk.AssetRecord{
		AssetRef: assetRef,
		Genesis: tapsdk.IssuanceGenesis{
			IssuanceID: issuance,
		},
		Amount: 21, ScriptKey: tapsdk.ScriptKey{
			PubKey: scriptKey,
		},
	}
	inventory := &fakeInventory{
		verification: &tapsdk.VerifyProofResponse{
			Valid: true,
			DecodedProof: &tapsdk.DecodedProof{
				AssetRef: assetRef, IssuanceID: issuance,
				ScriptKey: scriptKey, Amount: 21,
				Outpoint: anchorOutpoint,
			},
		},
		utxos: map[string]*tapsdk.ManagedUtxo{
			anchorOutpoint.String(): {
				OutPoint: anchorOutpoint,
				TaprootAssetRoot: tapsdk.Hash(
					sha256Bytes(
						[]byte("root"),
					),
				),
				Assets: []*tapsdk.AssetRecord{
					asset,
				},
			},
		},
	}

	owner := testPrivateKey(t, 20)
	operator := testPrivateKey(t, 21)
	anchorKey := testPrivateKey(t, 22)
	anchor := inventory.onlyAnchor()
	anchor.AmtSat = 1_000
	anchor.InternalKey, _ = tapsdk.ParsePubKey(
		anchorKey.PubKey().SerializeCompressed(),
	)
	ownerDescriptor := keychain.KeyDescriptor{
		KeyLocator: keychain.KeyLocator{
			Family: 91,
			Index:  7,
		},
		PubKey: owner.PubKey(),
	}

	return &OnboardingRequest{
		RequestID:   "asset-onboarding-request",
		AssetRef:    assetRef.String(),
		AssetAmount: 21,
		ProofFile: append(
			[]byte(nil), []byte("confirmed-proof")...,
		),
		CarrierValueSat:    4_000,
		FeeRateSatPerVByte: 2,
		MaxFeeSat:          1_000,
		OperatorKey:        operator.PubKey(),
		ExitDelay:          144,
	}, inventory, ownerDescriptor
}

// Amounts of the two-anchor onboarding fixture: the base fixture's anchor
// holds 21 units and a second one holds 34.
const (
	testOnboardingFirstAmount  = uint64(21)
	testOnboardingSecondAmount = uint64(34)
	testOnboardingTotalAmount  = testOnboardingFirstAmount +
		testOnboardingSecondAmount
)

// testMultiUtxoOnboardingRequest funds a boarding output and change from two
// anchors of the same asset.
func testMultiUtxoOnboardingRequest(t *testing.T, boarded uint64) (
	*OnboardingRequest, *fakeInventory, keychain.KeyDescriptor) {

	t.Helper()
	request, inventory, owner := testOnboardingRequest(t)
	first := inventory.onlyAnchor()
	require.Equal(t, testOnboardingFirstAmount, first.Assets[0].Amount)
	firstProof := append([]byte(nil), request.ProofFile...)

	scriptKey, err := tapsdk.ParsePubKey(
		testPrivateKey(t, 24).PubKey().SerializeCompressed(),
	)
	require.NoError(t, err)
	second := &tapsdk.ManagedUtxo{
		OutPoint: tapsdk.Outpoint{
			Txid:  sha256Bytes([]byte("second-onboarding-anchor")),
			Index: 3,
		},
		AmtSat:      first.AmtSat,
		InternalKey: first.InternalKey,
		TaprootAssetRoot: tapsdk.Hash(
			sha256Bytes(
				[]byte("second-onboarding-root"),
			),
		),
		Assets: []*tapsdk.AssetRecord{{
			AssetRef: first.Assets[0].AssetRef,
			Genesis:  first.Assets[0].Genesis,
			Amount:   testOnboardingSecondAmount,
			ScriptKey: tapsdk.ScriptKey{
				PubKey: scriptKey,
			},
		}},
	}
	inventory.utxos[second.OutPoint.String()] = second

	secondProof := []byte("second-confirmed-proof")
	inventory.verifications = map[string]*tapsdk.VerifyProofResponse{
		string(firstProof): inventory.verification,
		string(secondProof): {
			Valid: true,
			DecodedProof: &tapsdk.DecodedProof{
				AssetRef:   second.Assets[0].AssetRef,
				IssuanceID: second.Assets[0].Genesis.IssuanceID,
				ScriptKey:  scriptKey,
				Amount:     second.Assets[0].Amount,
				Outpoint:   second.OutPoint,
			},
		},
	}

	request.ProofFile = nil
	request.ProofFiles = [][]byte{firstProof, secondProof}
	request.AssetAmount = boarded

	return request, inventory, owner
}

func testOnboarder(driver onboardingDriver, inventory *fakeInventory,
	store Store, owner keychain.KeyDescriptor,
) *Onboarder {

	return &Onboarder{
		driver:    driver,
		inventory: inventory,
		keys:      inventory,
		store:     store,
		funder:    newFakeOnboardingFunder(),
		deriveOwnerKey: func(context.Context) (*keychain.KeyDescriptor,
			error) {

			key := owner

			return &key, nil
		},
	}
}

// TestOnboarderSharedAnchor consumes all same-issuance records with one
// Bitcoin input and signing plan, including after a journal replay.
func TestOnboarderSharedAnchor(t *testing.T) {
	t.Parallel()
	req, inventory, owner := testMultiUtxoOnboardingRequest(t, 40)
	firstProof := inventory.verifications[string(req.ProofFiles[0])]
	firstTip := firstProof.DecodedProof
	secondProof := inventory.verifications[string(req.ProofFiles[1])]
	secondTip := secondProof.DecodedProof
	first := inventory.utxos[firstTip.Outpoint.String()]
	second := inventory.utxos[secondTip.Outpoint.String()]
	delete(inventory.utxos, secondTip.Outpoint.String())
	secondTip.Outpoint = firstTip.Outpoint
	first.Assets = append(first.Assets, second.Assets...)
	driver := newFakeOnboardingDriver()
	store := newMemoryStore()
	onboarder := testOnboarder(driver, inventory, store, owner)
	result, err := onboarder.Onboard(t.Context(), req)
	require.NoError(t, err)
	require.EqualValues(t, 40, result.AssetAmount)
	dto := driver.requests[0]
	require.Len(t, dto.Inputs, 2)
	require.Len(t, dto.SigningPlans, 2)
	require.NotNil(t, dto.SigningPlans[0].BackendSigned)
	require.NotNil(t, dto.SigningPlans[1].CallerSigned)
	anchor, err := psbtutil.Parse(dto.AnchorPSBT)
	require.NoError(t, err)
	require.Len(t, anchor.UnsignedTx.TxIn, 2)
	replay, err := onboarder.Onboard(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, result.Outpoint, replay.Outpoint)
	require.Equal(t, 1, driver.commits)
}

// TestOnboarderMultipleIssuances verifies that an onboarding can combine
// confirmed UTXOs across multiple issuances of one grouped asset and return
// every committed issuance leaf on the boarding output.
func TestOnboarderMultipleIssuances(t *testing.T) {
	t.Parallel()

	req, inventory, owner := testMultiUtxoOnboardingRequest(t, 40)
	secondProof := inventory.verifications[string(req.ProofFiles[1])]
	second := secondProof.DecodedProof
	secondIssuance := second.IssuanceID
	secondIssuance[0] ^= 1
	second.IssuanceID = secondIssuance

	// Update the matching inventory record to carry the second issuance.
	for _, utxo := range inventory.utxos {
		if utxo.OutPoint == second.Outpoint {
			utxo.Assets[0].Genesis.IssuanceID = secondIssuance
		}
	}

	// Simulate customanchor committing one output leaf per issuance on the
	// shared boarding output (30 from first issuance, 10 from second) plus
	// 15 units of change from the second issuance.
	firstIssuance := inventory.verifications[string(req.ProofFiles[0])].
		DecodedProof.IssuanceID
	driver := newFakeOnboardingDriver()
	multiDriver := &multiIssuanceOnboardingDriver{
		fakeOnboardingDriver: driver,
		firstIssuance:        firstIssuance,
		secondIssuance:       secondIssuance,
	}
	store := newMemoryStore()
	result, err := testOnboarder(multiDriver, inventory, store, owner).
		Onboard(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, 1, driver.commits)
	require.EqualValues(t, 40, result.AssetAmount)
	require.Len(t, result.Leaves, 2)
	require.EqualValues(
		t, 40, result.Leaves[0].Amount+result.Leaves[1].Amount,
	)
	require.NotEqual(
		t, result.Leaves[0].IssuanceID, result.Leaves[1].IssuanceID,
	)
	require.NotEmpty(t, result.Leaves[0].OPTrueWitness)
	require.NotEmpty(t, result.Leaves[1].OPTrueWitness)

	// A tampered multi-issuance change script key must be rejected.
	tamperedReq, tamperedInv, tamperedOwner := testMultiUtxoOnboardingRequest(
		t, 40,
	)
	tamperedSecond := tamperedInv.verifications[string(
		tamperedReq.ProofFiles[1],
	)].DecodedProof
	tamperedSecond.IssuanceID = secondIssuance
	for _, utxo := range tamperedInv.utxos {
		if utxo.OutPoint == tamperedSecond.Outpoint {
			utxo.Assets[0].Genesis.IssuanceID = secondIssuance
		}
	}
	tamperedDriver := &multiIssuanceOnboardingDriver{
		fakeOnboardingDriver: newFakeOnboardingDriver(),
		firstIssuance:        firstIssuance,
		secondIssuance:       secondIssuance,
		tamperChangeKey:      true,
	}
	_, err = testOnboarder(
		tamperedDriver, tamperedInv, newMemoryStore(), tamperedOwner,
	).Onboard(t.Context(), tamperedReq)
	require.ErrorContains(t, err, "does not reproduce the pinned wallet")
}

type multiIssuanceOnboardingDriver struct {
	*fakeOnboardingDriver
	firstIssuance   tapsdk.AssetID
	secondIssuance  tapsdk.AssetID
	tamperChangeKey bool
}

func (d *multiIssuanceOnboardingDriver) CommitOnboarding(ctx context.Context,
	request *customanchor.Request) (*commitResult, error) {

	res, err := d.fakeOnboardingDriver.CommitOnboarding(ctx, request)
	if err != nil {
		return nil, err
	}
	res.inputs[0].issuanceID = d.firstIssuance
	res.inputs[1].issuanceID = d.secondIssuance

	// Split the boarding output into two issuance leaves on the same anchor
	// output, preserving total amount = 40 (30 + 10).
	board0 := res.outputs[0]
	board0.issuanceID = d.firstIssuance
	board0.amount = 30

	board1 := board0
	board1.issuanceID = d.secondIssuance
	board1.amount = 10
	board1.scriptKey[1] ^= 0xff

	changeOut := res.outputs[1]
	changeOut.issuanceID = d.secondIssuance
	derivedKey, err := customanchor.DeriveUniqueScriptKey(
		request.Outputs[1].Script.External.ScriptKey, d.secondIssuance,
	)
	if err != nil {
		return nil, err
	}
	if d.tamperChangeKey {
		derivedKey[1] ^= 0xaa
	}
	changeOut.scriptKey = derivedKey

	res.outputs = []commitOutput{board0, board1, changeOut}
	d.mu.Lock()
	d.result = cloneCommitResult(res)
	d.mu.Unlock()

	return res, nil
}

// ReconcileOnboarding models read-only backend evidence after a lost response.
func (d *fakeOnboardingDriver) ReconcileOnboarding(context.Context,
	[]byte) error {

	d.reconciliations++

	return d.reconcileErr
}

// TestOnboarderReconcilesPublication never republishes an ambiguous attempt.
func TestOnboarderReconcilesPublication(t *testing.T) {
	t.Parallel()
	request, inventory, owner := testOnboardingRequest(t)
	driver := newFakeOnboardingDriver()
	driver.publishErr = &customanchor.PublishAttemptError{
		Err:            errors.New("response lost"),
		OutcomeUnknown: true,
	}
	driver.reconcileErr = ErrReconciliationRequired
	store := newMemoryStore()
	onboarder := testOnboarder(driver, inventory, store, owner)
	_, err := onboarder.Onboard(t.Context(), request)
	require.ErrorIs(t, err, ErrReconciliationRequired)
	_, err = testOnboarder(driver, inventory, store, owner).Onboard(
		t.Context(), request,
	)
	require.ErrorIs(t, err, ErrReconciliationRequired)
	require.Equal(t, 1, driver.publishes)
	driver.reconcileErr = nil
	_, err = testOnboarder(driver, inventory, store, owner).Onboard(
		t.Context(), request,
	)
	require.NoError(t, err)
	require.Equal(t, 1, driver.publishes)
	require.Equal(t, 1, driver.commits)
	require.Equal(t, 2, driver.reconciliations)
}

// TestOnboarderRecordsCancelledResults reopens the on-disk journal after
// cancellation at each completed side effect and resumes without repeating it.
func TestOnboarderRecordsCancelledResults(t *testing.T) {
	t.Parallel()

	for _, stage := range []string{
		"commit",
		"rejected commit",
		"sign",
		"publish",
	} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()

			request, inventory, owner := testOnboardingRequest(t)
			driver := newFakeOnboardingDriver()
			store := newMemoryStore()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch stage {
			case "commit":
				driver.afterCommit = cancel

			case "rejected commit":
				driver.afterCommit = cancel
				driver.commitErr = errors.New("commit rejected")

			case "publish":
				driver.afterPublish = cancel
			}

			onboarder := testOnboarder(
				driver, inventory, store, owner,
			)
			funder := testFunder(t, onboarder)
			if stage == "sign" {
				funder.afterSign = cancel
			}
			_, err := onboarder.Onboard(ctx, request)
			if stage == "publish" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}

			// Read the journal itself: the onboarder's retained
			// state cannot satisfy the recovery assertions.
			encoded, err := store.Load(
				t.Context(),
				onboardingStorePrefix+request.RequestID,
			)
			require.NoError(t, err)
			var state onboardingState
			require.NoError(t, json.Unmarshal(encoded, &state))
			require.Empty(t, state.Attempt)

			// A rejected commit frees the wallet input for a fresh
			// funding; every later stage keeps it reserved.
			if stage == "rejected commit" {
				require.Empty(t, state.FundedPSBT)
				require.Empty(t, funder.leases)
			} else {
				require.NotEmpty(t, state.FundedPSBT)
				require.Len(t, funder.leases, 1)
			}
			if stage != "rejected commit" {
				require.Equal(
					t, driver.result.packageBytes,
					state.TransferPackage,
				)
			}
			if stage == "sign" || stage == "publish" {
				expected, err := finalizeOnboardingTestPSBT(
					driver.result.anchorPSBT,
				)
				require.NoError(t, err)
				require.Equal(
					t, expected, state.FinalAnchorPSBT,
				)
			}
			require.Equal(t, stage == "publish", state.Published)

			driver.afterCommit = nil
			driver.afterPublish = nil
			driver.commitErr = nil
			restarted := testOnboarder(
				driver, inventory, store, owner,
			)
			funder.afterSign = nil
			restarted.funder = funder
			_, err = restarted.Onboard(t.Context(), request)
			require.NoError(t, err)
			wantCommits := 1
			if stage == "rejected commit" {
				wantCommits++
			}
			require.Equal(t, wantCommits, driver.commits)
			require.Equal(t, wantCommits, funder.funds)
			require.Equal(t, 1, funder.signs)
			require.Equal(t, 1, driver.publishes)
			require.Zero(t, driver.reconciliations)
		})
	}
}

// testWalletWitness is the fake wallet's witness, serialized as a single-item
// stack.
var testWalletWitness = []byte{1, 1, txscript.OP_2}

// finalizeOnboardingTestPSBT returns a committed transaction as the fake wallet
// signs it: its own input final, and the asset anchors left for the asset
// backend.
func finalizeOnboardingTestPSBT(raw []byte) ([]byte, error) {
	packet, err := psbtutil.Parse(raw)
	if err != nil {
		return nil, err
	}
	for i := range packet.Inputs {
		if isFakeOnboardingWalletInput(&packet.Inputs[i]) {
			packet.Inputs[i].FinalScriptWitness = testWalletWitness
		}
	}

	return psbtutil.Serialize(packet)
}

// sameOnboardingTestTx allows the signer to add witnesses to the funded PSBT.
func sameOnboardingTestTx(a, b []byte) bool {
	left, err := psbtutil.Parse(a)
	if err != nil {
		return false
	}
	right, err := psbtutil.Parse(b)
	if err != nil {
		return false
	}

	return bytes.Equal(
		serializeTx(left.UnsignedTx), serializeTx(right.UnsignedTx),
	)
}

// TestOnboarderIncompleteSignatureRetry keeps the committed package but asks
// the funder again after restart if it left its input unsigned.
func TestOnboarderIncompleteSignatureRetry(t *testing.T) {
	t.Parallel()
	request, inventory, owner := testOnboardingRequest(t)
	driver := newFakeOnboardingDriver()
	store := newMemoryStore()
	onboarder := testOnboarder(driver, inventory, store, owner)
	testFunder(t, onboarder).skipSign = true
	_, err := onboarder.Onboard(t.Context(), request)
	require.ErrorContains(t, err, "funder left input 1 unsigned")
	require.Equal(t, 1, driver.commits)
	require.Zero(t, driver.publishes)

	encoded, err := store.Load(
		t.Context(), onboardingStorePrefix+request.RequestID,
	)
	require.NoError(t, err)
	var state onboardingState
	require.NoError(t, json.Unmarshal(encoded, &state))
	require.NotEmpty(t, state.TransferPackage)
	require.Empty(t, state.FinalAnchorPSBT)
	restarted := testOnboarder(driver, inventory, store, owner)
	_, err = restarted.Onboard(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, 1, driver.commits)
	require.Equal(t, 1, driver.publishes)
}

// TestOnboarderCommitErrorDetails preserves lease metadata and the cause needed
// by the caller to reconcile an ambiguous wallet-funded commit.
func TestOnboarderCommitErrorDetails(t *testing.T) {
	t.Parallel()
	cause := errors.New("commit response lost")
	for _, commitErr := range []error{
		&customanchor.CommitAttemptError{
			Err: cause, OutcomeUnknown: true,
		},
		&customanchor.CommitResponseError{
			Err: cause,
		},
	} {
		request, inventory, owner := testOnboardingRequest(t)
		driver := newFakeOnboardingDriver()
		driver.commitErr = commitErr
		store := newMemoryStore()
		onboarder := testOnboarder(driver, inventory, store, owner)
		_, err := onboarder.Onboard(t.Context(), request)
		require.ErrorIs(t, err, ErrReconciliationRequired)
		require.ErrorIs(t, err, cause)
		require.ErrorIs(t, err, commitErr)
	}
}

// TestOnboardingComposedScript binds the helper's result to the onboarder's
// actual two-leaf output, including the disclosed asset commitment.
func TestOnboardingComposedScript(t *testing.T) {
	t.Parallel()
	request, inventory, owner := testOnboardingRequest(t)
	driver := newFakeOnboardingDriver()
	store := newMemoryStore()
	result, err := testOnboarder(driver, inventory, store, owner).Onboard(
		t.Context(), request,
	)
	require.NoError(t, err)
	script, internalKey, root, err := arkscript.ComposedBoardingScript(
		result.PolicyTemplate, result.TaprootAssetRoot,
	)
	require.NoError(t, err)
	require.Equal(t, result.PkScript, script)
	outputKey := txscript.ComputeTaprootOutputKey(internalKey, root[:])
	derived, err := txscript.PayToTaprootScript(outputKey)
	require.NoError(t, err)
	require.Equal(t, script, derived)
	changed := result.TaprootAssetRoot
	changed[0] ^= 1
	other, _, _, err := arkscript.ComposedBoardingScript(
		result.PolicyTemplate, changed,
	)
	require.NoError(t, err)
	require.NotEqual(t, script, other)
	_, _, _, err = arkscript.ComposedBoardingScript([]byte{0xff}, changed)
	require.Error(t, err)
}
