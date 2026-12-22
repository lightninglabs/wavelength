package vtxo

import (
	"context"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/round"
	"github.com/stretchr/testify/require"
)

var (
	testCanonicalAssetRef = tapsdk.AssetRefFromAssetID(
		tapsdk.AssetID{0x01},
	).String()

	testForeignAssetRef = tapsdk.AssetRefFromAssetID(
		tapsdk.AssetID{0x02},
	).String()
)

// newComposedAssetTestDescriptor builds a live standard asset VTXO whose
// PkScript commits to TapBranch(policy_root, assetRoot).
func newComposedAssetTestDescriptor(t *testing.T, h *vtxoTestHarness,
	assetRef string, assetAmount uint64,
	carrier btcutil.Amount) *Descriptor {

	t.Helper()

	desc := h.newTestDescriptor()
	desc.Amount = carrier
	desc.BatchExpiry = 2_000
	desc.CreatedHeight = 100
	desc.RelativeExpiry = testExitDelay

	assetRoot := chainhash.HashH([]byte(assetRef + desc.Outpoint.String()))
	desc.TaprootAssetRoot = &assetRoot
	desc.TaprootAssetRef = assetRef
	desc.TaprootAssetAmount = assetAmount

	policy, err := arkscript.NewVTXOPolicy(
		desc.ClientKey.PubKey, desc.OperatorKey, desc.RelativeExpiry,
	)
	require.NoError(t, err)
	composed, err := arkscript.ComposeWithSiblingRoot(
		policy.CompiledPolicy, assetRoot,
	)
	require.NoError(t, err)
	pkScript, err := txscript.PayToTaprootScript(composed.OutputKey())
	require.NoError(t, err)
	desc.PkScript = pkScript

	return desc
}

// TestAssetVTXOAutoRefreshFreeWindowAndRotation verifies that a live
// asset-bearing VTXO waits outside the free refresh window (throttling terms
// lookups), enters PendingForfeit inside the window with a 330-sat carrier
// below the plain Bitcoin floor, attaches a composed BIP-322 AuthSpend bound
// to the old output script, and rebuilds PolicyTemplate for a rotated operator
// key.
func TestAssetVTXOAutoRefreshFreeWindowAndRotation(t *testing.T) {
	t.Parallel()

	h := newVTXOTestHarness(t)
	desc := newComposedAssetTestDescriptor(
		t, h, strings.ToUpper(testCanonicalAssetRef), 500, 330,
	)
	desc.Ancestry = []Ancestry{{TreeDepth: 2}}

	rotatedOp, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	// criticalThreshold = 156 (144 + 2*6), safetyFloor = 228 (156 + 72).
	// A 200-block free window sits below safetyFloor so CheckExpiry reports
	// NeedsRefresh at remaining=280 while ShouldWaitForFreeRefreshWindow
	// defers until remaining <= 200.
	window := uint32(200)
	cfg := DefaultExpiryConfig()
	cfg.RefreshThresholdBlocks = 300
	cfg.CriticalThresholdBlocks = 36
	cfg.MinRefreshBuffer = 72
	cfg.MinRefreshAmount = func() btcutil.Amount { return 1_000 }
	cfg.MinAssetRefreshAmount = func() btcutil.Amount { return 330 }
	cfg.FreeRefreshWindow = func() uint32 { return window }
	cfg.CanAutoRefreshAsset = func(ref string) bool {
		return strings.EqualFold(ref, testCanonicalAssetRef)
	}
	h.withExpiryConfig(cfg)

	h.store.On(
		"UpdateVTXOStatus", h.ctx, desc.Outpoint,
		VTXOStatusPendingForfeit,
	).Return(nil).Once()

	manager := newMockManagerRef(t)
	var fetches int
	actor := newRefreshTestActor(
		h, desc, manager,
		func(context.Context) (*btcec.PublicKey, error) {
			fetches++

			return rotatedOp.PubKey(), nil
		},
	)

	// Outside free refresh window (remaining=280 > 200): polls once and
	// stays Live.
	_, err = actor.Receive(
		h.ctx, h.newBlockEpochEvent(desc.BatchExpiry-280),
	).Unpack()
	require.NoError(t, err)
	require.IsType(t, &LiveState{}, actor.state)
	require.Equal(t, 1, fetches)
	require.Empty(t, manager.getMessages())

	// Next block is throttled by autoRefreshTermsPollBlocks.
	_, err = actor.Receive(
		h.ctx, h.newBlockEpochEvent(desc.BatchExpiry-279),
	).Unpack()
	require.NoError(t, err)
	require.IsType(t, &LiveState{}, actor.state)
	require.Equal(t, 1, fetches)

	// Entering free refresh window (remaining=200 > criticalThreshold=156):
	// fetches fresh key, reserves VTXO, and relays RefreshVTXORequest with
	// composed AuthSpend and rotated replacement PolicyTemplate.
	_, err = actor.Receive(
		h.ctx, h.newBlockEpochEvent(desc.BatchExpiry-200),
	).Unpack()
	require.NoError(t, err)
	require.Equal(t, 2, fetches)
	require.IsType(t, &PendingForfeitState{}, actor.state)

	msgs := manager.getMessages()
	require.Len(t, msgs, 1)
	relay, ok := msgs[0].(*RelayToRoundMsg)
	require.True(t, ok)
	req, ok := relay.Payload.(*round.RefreshVTXORequest)
	require.True(t, ok)
	require.True(t, req.Automatic)
	require.True(t, req.ExpandCohort)
	require.Equal(t, desc.Outpoint, req.VTXOOutpoint)
	require.Equal(t, int64(330), req.Amount)
	require.Equal(t, testCanonicalAssetRef, req.AssetRef)
	require.EqualValues(t, 500, req.AssetAmount)
	require.NotNil(t, req.AuthSpend)
	require.NoError(t, req.AuthSpend.VerifyBindsToPkScript(desc.PkScript))

	tmpl, err := arkscript.DecodePolicyTemplate(req.PolicyTemplate)
	require.NoError(t, err)
	params, err := arkscript.DecodeStandardVTXOParams(tmpl)
	require.NoError(t, err)
	require.Equal(
		t,
		schnorr.SerializePubKey(
			rotatedOp.PubKey(),
		),
		schnorr.SerializePubKey(params.OperatorKey),
	)
	require.Equal(
		t, schnorr.SerializePubKey(desc.ClientKey.PubKey),
		schnorr.SerializePubKey(params.OwnerKey),
	)
	h.store.AssertExpectations(t)
}

// TestAssetVTXOAutoRefreshFailClosedGuards verifies that asset auto-refresh
// refuses to reserve when disabled, unadmitted, below the asset carrier floor,
// missing metadata, outside a zero window, on criticalRefreshEvent, or in
// ExpiredState.
func TestAssetVTXOAutoRefreshFailClosedGuards(t *testing.T) {
	t.Parallel()

	newBaseConfig := func() *ExpiryConfig {
		cfg := DefaultExpiryConfig()
		cfg.RefreshThresholdBlocks = 300
		cfg.CriticalThresholdBlocks = 36
		cfg.MinRefreshBuffer = 72
		cfg.MinRefreshAmount = func() btcutil.Amount { return 1_000 }
		cfg.MinAssetRefreshAmount = func() btcutil.Amount { return 330 }
		cfg.FreeRefreshWindow = func() uint32 { return 240 }
		cfg.CanAutoRefreshAsset = func(ref string) bool {
			return strings.EqualFold(ref, testCanonicalAssetRef)
		}

		return cfg
	}

	tests := []struct {
		name      string
		mutateCfg func(*ExpiryConfig)
		mutateVTX func(*Descriptor)
		event     func(*Descriptor) VTXOEvent
		expired   bool
	}{
		{
			name: "nil CanAutoRefreshAsset fails closed",
			mutateCfg: func(c *ExpiryConfig) {
				c.CanAutoRefreshAsset = nil
			},
		},
		{
			name: "unadmitted asset stays live",
			mutateCfg: func(c *ExpiryConfig) {
				c.CanAutoRefreshAsset = func(string) bool {
					return false
				}
			},
		},
		{
			name: "sub-floor asset carrier stays live",
			mutateVTX: func(d *Descriptor) {
				d.Amount = 329
			},
		},
		{
			name: "zero free refresh window stays live",
			mutateCfg: func(c *ExpiryConfig) {
				c.FreeRefreshWindow = func() uint32 {
					return 0
				}
			},
		},
		{
			name: "missing asset ref stays live",
			mutateVTX: func(d *Descriptor) {
				d.TaprootAssetRef = ""
			},
		},
		{
			name: "zero asset amount stays live",
			mutateVTX: func(d *Descriptor) {
				d.TaprootAssetAmount = 0
			},
		},
		{
			name: "criticalRefreshEvent never auto-refreshes asset",
			event: func(d *Descriptor) VTXOEvent {
				return &criticalRefreshEvent{
					Height: d.BatchExpiry - 10,
				}
			},
		},
		{
			name:    "expired asset VTXO never auto-reclaims",
			expired: true,
			event: func(d *Descriptor) VTXOEvent {
				return &BlockEpochEvent{
					Height: d.BatchExpiry + 5,
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newVTXOTestHarness(t)
			desc := newComposedAssetTestDescriptor(
				t, h, testCanonicalAssetRef, 500, 330,
			)
			cfg := newBaseConfig()
			if tc.mutateCfg != nil {
				tc.mutateCfg(cfg)
			}
			if tc.mutateVTX != nil {
				tc.mutateVTX(desc)
			}
			h.withExpiryConfig(cfg)

			if tc.expired {
				h.withState(&ExpiredState{
					VTXO:           desc,
					ObservedHeight: desc.BatchExpiry + 1,
				})
			} else {
				h.withState(&LiveState{VTXO: desc})
			}

			var evt VTXOEvent = &BlockEpochEvent{
				Height: desc.BatchExpiry - 200,
			}
			if tc.event != nil {
				evt = tc.event(desc)
			}

			_, err := h.sendEvent(evt)
			require.NoError(t, err)
			if tc.expired {
				assertState[*ExpiredState](h)
			} else {
				assertState[*LiveState](h)
			}
			require.Empty(t, h.outboxMessages)
		})
	}
}

// TestAssetVTXOAutoRefreshScriptMismatchSkipsReservation verifies that an
// asset VTXO whose stored PkScript does not match the standard composed policy
// (e.g., a custom-policy asset output) is rejected before FetchOperatorKey or
// PendingForfeit reservation so it cannot churn status writes every block,
// while composeAssetAutoRefreshFields retains its own defense-in-depth check.
func TestAssetVTXOAutoRefreshScriptMismatchSkipsReservation(t *testing.T) {
	t.Parallel()

	h := newVTXOTestHarness(t)
	desc := newComposedAssetTestDescriptor(
		t, h, testCanonicalAssetRef, 500, 330,
	)
	// Corrupt the stored PkScript so AuthSpend binding fails.
	desc.PkScript = append([]byte(nil), desc.PkScript...)
	desc.PkScript[len(desc.PkScript)-1] ^= 0xff

	cfg := DefaultExpiryConfig()
	cfg.RefreshThresholdBlocks = 300
	cfg.CriticalThresholdBlocks = 36
	cfg.MinAssetRefreshAmount = func() btcutil.Amount { return 330 }
	cfg.FreeRefreshWindow = func() uint32 { return 240 }
	cfg.CanAutoRefreshAsset = func(string) bool { return true }
	h.withExpiryConfig(cfg)

	var keyFetches int
	manager := newMockManagerRef(t)
	actor := newRefreshTestActor(
		h, desc, manager,
		func(context.Context) (*btcec.PublicKey, error) {
			keyFetches++

			return desc.OperatorKey, nil
		},
	)

	_, err := actor.Receive(
		h.ctx, h.newBlockEpochEvent(desc.BatchExpiry-200),
	).Unpack()
	require.NoError(t, err)
	require.Zero(t, keyFetches, "misbound asset must not poll operator")
	require.IsType(t, &LiveState{}, actor.state)
	require.Empty(t, manager.getMessages())
	h.store.AssertExpectations(t)

	// Defense-in-depth: direct composition call also rejects the misbound
	// descriptor.
	_, _, _, err = composeAssetAutoRefreshFields(desc)
	require.Error(t, err)
}

// TestAssetAutoRefreshRetryCooldownStaggered verifies that released asset
// auto-refreshes apply a staggered retry cooldown relative to plain Bitcoin
// refreshes so co-failed or deferred cohorts do not collide in lockstep.
func TestAssetAutoRefreshRetryCooldownStaggered(t *testing.T) {
	t.Parallel()

	h := newVTXOTestHarness(t)
	assetDesc := newComposedAssetTestDescriptor(
		t, h, testCanonicalAssetRef, 500, 330,
	)
	btcDesc := h.newTestDescriptor()
	btcDesc.BatchExpiry = 2_000

	assetActor := NewVTXOActor(h.ctx, &VTXOActorConfig{
		VTXO:         assetDesc,
		Store:        h.store,
		ExpiryConfig: DefaultExpiryConfig(),
	})
	btcActor := NewVTXOActor(h.ctx, &VTXOActorConfig{
		VTXO:         btcDesc,
		Store:        h.store,
		ExpiryConfig: DefaultExpiryConfig(),
	})

	assetActor.recordAutomaticRefreshRelease(
		h.ctx,
		&PendingForfeitState{
			VTXO:              assetDesc,
			RequestedAtHeight: 1_800,
		},
		&ForfeitReleasedEvent{},
	)
	btcActor.recordAutomaticRefreshRelease(
		h.ctx,
		&PendingForfeitState{
			VTXO:              btcDesc,
			RequestedAtHeight: 1_800,
		},
		&ForfeitReleasedEvent{},
	)

	require.Equal(
		t, int32(1_800)+autoRefreshRetryDelayBlocks,
		btcActor.autoRefreshRetryHeight,
	)
	require.Equal(
		t, int32(1_800)+autoRefreshRetryDelayBlocks+
			assetAutoRefreshRetryStaggerBlocks,
		assetActor.autoRefreshRetryHeight,
	)
	require.NotEqual(
		t, btcActor.autoRefreshRetryHeight,
		assetActor.autoRefreshRetryHeight,
	)
}

// TestAssetAutoRefreshCohortIsolationAndGrouping verifies that an asset
// auto-refresh leader groups only same-batch, same-asset eligible siblings
// (excluding plain Bitcoin and foreign-asset VTXOs), and that a plain Bitcoin
// leader never pulls asset siblings into its cohort.
func TestAssetAutoRefreshCohortIsolationAndGrouping(t *testing.T) {
	t.Parallel()

	const (
		batchExpiry   int32 = 2_000
		triggerHeight int32 = 1_900
	)

	makeAssetDesc := func(index uint32, assetRef string) *Descriptor {
		d := deterministicCohortDescriptor(t, index, batchExpiry)
		d.Amount = 330
		root := chainhash.HashH([]byte{byte(index + 10)})
		d.TaprootAssetRoot = &root
		d.TaprootAssetRef = assetRef
		d.TaprootAssetAmount = 100

		policy, err := arkscript.NewVTXOPolicy(
			d.ClientKey.PubKey, d.OperatorKey, d.RelativeExpiry,
		)
		require.NoError(t, err)
		composed, err := arkscript.ComposeWithSiblingRoot(
			policy.CompiledPolicy, root,
		)
		require.NoError(t, err)
		pkScript, err := txscript.PayToTaprootScript(
			composed.OutputKey(),
		)
		require.NoError(t, err)
		d.PkScript = pkScript

		return d
	}

	assetLeader := makeAssetDesc(0, testCanonicalAssetRef)
	assetSibling := makeAssetDesc(1, strings.ToUpper(testCanonicalAssetRef))
	foreignAsset := makeAssetDesc(2, testForeignAssetRef)
	btcSibling := deterministicCohortDescriptor(t, 3, batchExpiry)

	cfg := DefaultExpiryConfig()
	cfg.FreeRefreshWindow = func() uint32 { return 144 }
	cfg.MinAssetRefreshAmount = func() btcutil.Amount { return 330 }
	cfg.CanAutoRefreshAsset = func(ref string) bool {
		return strings.EqualFold(ref, testCanonicalAssetRef) ||
			strings.EqualFold(ref, testForeignAssetRef)
	}

	newCohortMgr := func(t *testing.T) (*Manager, *MockVTXOStore,
		*mockRoundActorRef) {

		t.Helper()
		store := &MockVTXOStore{}
		roundRef := newMockRoundActorRef(t)
		mgr := NewManager(&ManagerConfig{
			Store:        store,
			RoundActor:   roundRef,
			ExpiryConfig: cfg,
		})

		return mgr, store, roundRef
	}

	t.Run("asset leader groups only same-asset siblings", func(
		t *testing.T) {

		t.Parallel()

		mgr, store, roundRef := newCohortMgr(t)
		siblingRef := newCohortActorRef(
			assetSibling, &LiveState{
				VTXO: assetSibling,
			},
		)
		foreignRef := newCohortActorRef(
			foreignAsset, &LiveState{
				VTXO: foreignAsset,
			},
		)
		btcRef := newCohortActorRef(
			btcSibling, &LiveState{
				VTXO: btcSibling,
			},
		)
		mgr.actors[assetSibling.Outpoint] = siblingRef
		mgr.actors[foreignAsset.Outpoint] = foreignRef
		mgr.actors[btcSibling.Outpoint] = btcRef

		expectCohortListings(
			store,
			[]*Descriptor{
				assetLeader, assetSibling, foreignAsset,
				btcSibling,
			},
			nil,
		)

		leaderReq := autoRefreshLeaderRequest(
			assetLeader, triggerHeight,
		)
		leaderReq.AssetRef = testCanonicalAssetRef
		leaderReq.AssetAmount = 100

		res := mgr.handleRelayToRound(t.Context(), &RelayToRoundMsg{
			Payload: leaderReq,
		})
		require.NoError(t, res.Err())

		cohorts := roundRef.getMessages()
		require.Len(t, cohorts, 1)
		cohort, ok := cohorts[0].(*round.RefreshVTXOCohortRequest)
		require.True(t, ok)
		require.Len(t, cohort.Requests, 2)
		require.Equal(
			t, assetLeader.Outpoint,
			cohort.Requests[0].VTXOOutpoint,
		)
		require.Equal(
			t, assetSibling.Outpoint,
			cohort.Requests[1].VTXOOutpoint,
		)

		_, foreignAsks, _ := foreignRef.snapshot()
		require.Zero(t, foreignAsks)
		_, btcAsks, _ := btcRef.snapshot()
		require.Zero(t, btcAsks)
		store.AssertExpectations(t)
	})

	t.Run("bitcoin leader excludes asset siblings", func(t *testing.T) {
		t.Parallel()

		mgr, store, roundRef := newCohortMgr(t)
		btcLeader := deterministicCohortDescriptor(t, 4, batchExpiry)
		btcPeer := deterministicCohortDescriptor(t, 5, batchExpiry)
		btcPeerRef := newCohortActorRef(
			btcPeer, &LiveState{
				VTXO: btcPeer,
			},
		)
		assetPeerRef := newCohortActorRef(
			assetSibling, &LiveState{
				VTXO: assetSibling,
			},
		)
		mgr.actors[btcPeer.Outpoint] = btcPeerRef
		mgr.actors[assetSibling.Outpoint] = assetPeerRef

		expectCohortListings(
			store, []*Descriptor{btcLeader, btcPeer, assetSibling},
			nil,
		)

		res := mgr.handleRelayToRound(t.Context(), &RelayToRoundMsg{
			Payload: autoRefreshLeaderRequest(
				btcLeader, triggerHeight,
			),
		})
		require.NoError(t, res.Err())

		cohorts := roundRef.getMessages()
		require.Len(t, cohorts, 1)
		cohort, ok := cohorts[0].(*round.RefreshVTXOCohortRequest)
		require.True(t, ok)
		require.Len(t, cohort.Requests, 2)
		require.Equal(
			t, btcLeader.Outpoint, cohort.Requests[0].VTXOOutpoint,
		)
		require.Equal(
			t, btcPeer.Outpoint, cohort.Requests[1].VTXOOutpoint,
		)
		_, assetAsks, _ := assetPeerRef.snapshot()
		require.Zero(t, assetAsks)
		store.AssertExpectations(t)
	})
}
