package wallet

import (
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

func testWalletAssetRef(seed byte) string {
	return tapsdk.AssetRefFromAssetID(tapsdk.AssetID{seed}).String()
}

// newTestAssetVTXODescriptorWithKeys builds a valid composed Taproot Asset VTXO
// descriptor using caller-supplied owner and operator keys.
func newTestAssetVTXODescriptorWithKeys(t *testing.T, op wire.OutPoint,
	ownerKey, operatorKey *btcec.PublicKey, amount btcutil.Amount,
	assetRef string, assetAmount uint64) (*VTXODescriptor, []byte) {

	t.Helper()

	const exitDelay uint32 = 144

	policyTemplate, err := arkscript.EncodeStandardVTXOTemplate(
		ownerKey, operatorKey, exitDelay,
	)
	require.NoError(t, err)

	uncomposedTemplate, err := arkscript.DecodePolicyTemplate(
		policyTemplate,
	)
	require.NoError(t, err)

	uncomposedPkScript, err := uncomposedTemplate.PkScript()
	require.NoError(t, err)

	assetRoot := chainhash.HashH([]byte("asset-refresh-root:" + assetRef))
	composedPkScript, _, _, err := arkscript.ComposedBoardingScript(
		policyTemplate, assetRoot,
	)
	require.NoError(t, err)
	require.NotEqual(t, uncomposedPkScript, composedPkScript)

	desc := &VTXODescriptor{
		Outpoint:       op,
		Amount:         amount,
		PolicyTemplate: policyTemplate,
		PkScript:       composedPkScript,
		Expiry:         exitDelay,
		ClientKey: keychain.KeyDescriptor{
			PubKey: ownerKey,
			KeyLocator: keychain.KeyLocator{
				Family: 100,
				Index:  7,
			},
		},
		OperatorKey:        operatorKey,
		TaprootAssetRoot:   &assetRoot,
		TaprootAssetRef:    assetRef,
		TaprootAssetAmount: assetAmount,
	}

	return desc, uncomposedPkScript
}

// newTestAssetVTXODescriptor builds a valid composed Taproot Asset VTXO
// descriptor whose PkScript commits to both the standard Ark policy tree and
// the sibling Taproot Asset commitment root.
func newTestAssetVTXODescriptor(t *testing.T, op wire.OutPoint,
	amount btcutil.Amount, assetRef string,
	assetAmount uint64) (*VTXODescriptor, []byte) {

	t.Helper()

	ownerPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	return newTestAssetVTXODescriptorWithKeys(
		t, op, ownerPriv.PubKey(), operatorPriv.PubKey(), amount,
		assetRef, assetAmount,
	)
}

// newTestBTCVTXODescriptorWithKeys builds a plain Bitcoin VTXO descriptor
// using caller-supplied owner and operator keys.
func newTestBTCVTXODescriptorWithKeys(t *testing.T, op wire.OutPoint,
	ownerKey, operatorKey *btcec.PublicKey,
	amount btcutil.Amount) *VTXODescriptor {

	t.Helper()

	const exitDelay uint32 = 144

	policyTemplate, err := arkscript.EncodeStandardVTXOTemplate(
		ownerKey, operatorKey, exitDelay,
	)
	require.NoError(t, err)

	template, err := arkscript.DecodePolicyTemplate(policyTemplate)
	require.NoError(t, err)

	pkScript, err := template.PkScript()
	require.NoError(t, err)

	return &VTXODescriptor{
		Outpoint:       op,
		Amount:         amount,
		PolicyTemplate: policyTemplate,
		PkScript:       pkScript,
		Expiry:         exitDelay,
		ClientKey: keychain.KeyDescriptor{
			PubKey: ownerKey,
			KeyLocator: keychain.KeyLocator{
				Family: 100,
				Index:  3,
			},
		},
		OperatorKey: operatorKey,
	}
}

// newTestBTCVTXODescriptor builds a plain Bitcoin VTXO descriptor for mixed
// refresh tests.
func newTestBTCVTXODescriptor(t *testing.T, op wire.OutPoint,
	amount btcutil.Amount) *VTXODescriptor {

	t.Helper()

	ownerPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	return newTestBTCVTXODescriptorWithKeys(
		t, op, ownerPriv.PubKey(), operatorPriv.PubKey(), amount,
	)
}

// TestComposeAssetForfeitAuthSpend verifies that the composed exit spend binds
// strictly to the composed asset VTXO PkScript, canonicalizes the asset ref,
// and fails closed on missing/invalid metadata or script mismatches.
func TestComposeAssetForfeitAuthSpend(t *testing.T) {
	t.Parallel()

	ref := testWalletAssetRef(0x01)
	desc, uncomposedPkScript := newTestAssetVTXODescriptor(
		t, testOutpoint(1), 1_000, ref, 500,
	)

	authSpend, canonicalRef, err := composeAssetForfeitAuthSpend(desc)
	require.NoError(t, err)
	require.Equal(t, ref, canonicalRef)
	require.NoError(t, authSpend.VerifyBindsToPkScript(desc.PkScript))
	require.Error(t, authSpend.VerifyBindsToPkScript(uncomposedPkScript))

	t.Run("missing asset root", func(t *testing.T) {
		t.Parallel()

		bad := *desc
		bad.TaprootAssetRoot = nil
		_, _, err := composeAssetForfeitAuthSpend(&bad)
		require.Error(t, err)
	})

	t.Run("missing asset ref", func(t *testing.T) {
		t.Parallel()

		bad := *desc
		bad.TaprootAssetRef = ""
		_, _, err := composeAssetForfeitAuthSpend(&bad)
		require.Error(t, err)
	})

	t.Run("invalid asset ref", func(t *testing.T) {
		t.Parallel()

		bad := *desc
		bad.TaprootAssetRef = "not-a-valid-ref"
		_, _, err := composeAssetForfeitAuthSpend(&bad)
		require.Error(t, err)
	})

	t.Run("zero asset amount", func(t *testing.T) {
		t.Parallel()

		bad := *desc
		bad.TaprootAssetAmount = 0
		_, _, err := composeAssetForfeitAuthSpend(&bad)
		require.Error(t, err)
	})

	t.Run("missing operator key", func(t *testing.T) {
		t.Parallel()

		bad := *desc
		bad.OperatorKey = nil
		_, _, err := composeAssetForfeitAuthSpend(&bad)
		require.Error(t, err)
	})

	t.Run("mismatched pkscript", func(t *testing.T) {
		t.Parallel()

		bad := *desc
		bad.PkScript = uncomposedPkScript
		_, _, err := composeAssetForfeitAuthSpend(&bad)
		require.Error(t, err)
	})
}

// TestRefreshAssetOnlyRejectedBeforeReservation verifies that refreshing only
// asset VTXOs without a plain Bitcoin VTXO fails before reserving any VTXO or
// registering an intent with the round actor.
func TestRefreshAssetOnlyRejectedBeforeReservation(t *testing.T) {
	t.Parallel()

	op := testOutpoint(11)
	assetDesc, _ := newTestAssetVTXODescriptor(
		t, op, 1_000, testWalletAssetRef(0x11), 400,
	)

	mgr := &mockVTXOManagerBehavior{
		forfeitReserveResp: &actormsg.ReserveForfeitResponse{},
	}
	roundActor := &mockRoundActorBehavior{}
	w := newTestWalletWithManagerAndRound(
		t, mgr, roundActor,
		testVTXOReader(
			map[wire.OutPoint]*VTXODescriptor{
				op: assetDesc,
			},
		),
	)

	res := w.Receive(t.Context(), &RefreshVTXOsRequest{
		TargetOutpoints: []wire.OutPoint{op},
		ForceRefresh:    true,
	})
	require.True(t, res.IsErr())
	require.ErrorContains(t, res.Err(), "plain Bitcoin VTXO")
	require.Empty(t, mgr.forfeitReserveReqs)
	require.Equal(t, 0, roundActor.registerCalls)
}

// TestRefreshMixedBTCAndAssetVTXOs verifies that a mixed refresh splits
// ReserveForfeitRequest by asset flag (never setting AllowAssetTransition on
// BTC inputs), preserves composed AuthSpend with IsCustom=false, tags every
// replacement with RefreshSourceOutpoint, and rolls back reservations cleanly
// on partial or registration failure (including under a cancelled caller ctx).
func TestRefreshMixedBTCAndAssetVTXOs(t *testing.T) {
	t.Parallel()

	btcOP := testOutpoint(21)
	assetOP := testOutpoint(22)
	assetRef := testWalletAssetRef(0x22)
	btcDesc := newTestBTCVTXODescriptor(t, btcOP, 50_000)
	assetDesc, _ := newTestAssetVTXODescriptor(
		t, assetOP, 1_000, assetRef, 250,
	)
	vtxoMap := map[wire.OutPoint]*VTXODescriptor{
		btcOP:   btcDesc,
		assetOP: assetDesc,
	}

	t.Run("splits reservation flags and tags source outpoints", func(
		t *testing.T) {

		t.Parallel()

		mgr := &mockVTXOManagerBehavior{
			forfeitReserveResp: &actormsg.ReserveForfeitResponse{},
		}
		roundActor := &mockRoundActorBehavior{}
		w := newTestWalletWithManagerAndRound(
			t, mgr, roundActor, testVTXOReader(vtxoMap),
		)

		res := w.Receive(t.Context(), &RefreshVTXOsRequest{
			TargetOutpoints: []wire.OutPoint{btcOP, assetOP},
			ForceRefresh:    true,
		})
		rawResp, err := res.Unpack()
		require.NoError(t, err)

		resp, ok := rawResp.(*RefreshVTXOsResponse)
		require.True(t, ok)
		require.Equal(t, 2, resp.RefreshingCount)
		require.Empty(t, resp.Errors)

		require.Len(t, mgr.forfeitReserveReqs, 2)
		require.False(t, mgr.forfeitReserveReqs[0].AllowAssetTransition)
		require.Equal(
			t, []wire.OutPoint{btcOP},
			mgr.forfeitReserveReqs[0].Outpoints,
		)
		require.True(t, mgr.forfeitReserveReqs[1].AllowAssetTransition)
		require.Equal(
			t, []wire.OutPoint{assetOP},
			mgr.forfeitReserveReqs[1].Outpoints,
		)

		intent := roundActor.capturedIntent
		require.NotNil(t, intent)
		require.Len(t, intent.Forfeits, 2)
		require.Len(t, intent.VTXOs, 2)

		require.False(t, intent.Forfeits[0].IsCustom)
		require.Nil(t, intent.Forfeits[0].AuthSpend)

		assetForfeit := intent.Forfeits[1]
		require.False(t, assetForfeit.IsCustom)
		require.NotNil(t, assetForfeit.AuthSpend)
		require.NoError(
			t, assetForfeit.AuthSpend.VerifyBindsToPkScript(
				assetDesc.PkScript,
			),
		)
		require.Equal(t, assetRef, assetForfeit.AssetRef)
		require.Equal(t, uint64(250), assetForfeit.AssetAmount)

		require.False(t, intent.VTXOs[0].FixedAmount)
		require.Empty(t, intent.VTXOs[0].AssetRef)
		require.NotNil(t, intent.VTXOs[0].RefreshSourceOutpoint)
		require.Equal(t, btcOP, *intent.VTXOs[0].RefreshSourceOutpoint)

		require.True(t, intent.VTXOs[1].FixedAmount)
		require.Equal(
			t, types.VTXOOriginRoundRefresh, intent.VTXOs[1].Origin,
		)
		require.Equal(t, assetRef, intent.VTXOs[1].AssetRef)
		require.Equal(t, uint64(250), intent.VTXOs[1].AssetAmount)
		require.Equal(t, assetDesc.Amount, intent.VTXOs[1].Amount)
		require.NotNil(t, intent.VTXOs[1].RefreshSourceOutpoint)
		require.Equal(
			t, assetOP, *intent.VTXOs[1].RefreshSourceOutpoint,
		)
	})

	t.Run("same owner multiple asset and BTC VTXOs keep distinct sources",
		func(t *testing.T) {
			t.Parallel()

			ownerPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)
			operatorPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			opBTC := testOutpoint(31)
			opA1 := testOutpoint(32)
			opA2 := testOutpoint(33)

			dBTC := newTestBTCVTXODescriptorWithKeys(
				t, opBTC, ownerPriv.PubKey(),
				operatorPriv.PubKey(), 50_000,
			)
			dA1, _ := newTestAssetVTXODescriptorWithKeys(
				t, opA1, ownerPriv.PubKey(),
				operatorPriv.PubKey(), 1_000,
				testWalletAssetRef(0x32), 100,
			)
			dA2, _ := newTestAssetVTXODescriptorWithKeys(
				t, opA2, ownerPriv.PubKey(),
				operatorPriv.PubKey(), 1_000,
				testWalletAssetRef(0x33), 200,
			)

			reserveResp := &actormsg.ReserveForfeitResponse{}
			mgr := &mockVTXOManagerBehavior{
				forfeitReserveResp: reserveResp,
			}
			roundActor := &mockRoundActorBehavior{}
			w := newTestWalletWithManagerAndRound(
				t, mgr, roundActor,
				testVTXOReader(
					map[wire.OutPoint]*VTXODescriptor{
						opBTC: dBTC,
						opA1:  dA1,
						opA2:  dA2,
					},
				),
			)

			res := w.Receive(t.Context(), &RefreshVTXOsRequest{
				TargetOutpoints: []wire.OutPoint{
					opBTC, opA1, opA2,
				},
				ForceRefresh: true,
			})
			require.True(t, res.IsOk(), "got err: %v", res.Err())
			require.Len(t, roundActor.capturedIntent.VTXOs, 3)
			require.Equal(
				t, opBTC, *roundActor.capturedIntent.VTXOs[0].
					RefreshSourceOutpoint,
			)
			require.Equal(
				t, opA1, *roundActor.capturedIntent.VTXOs[1].
					RefreshSourceOutpoint,
			)
			require.Equal(
				t, opA2, *roundActor.capturedIntent.VTXOs[2].
					RefreshSourceOutpoint,
			)
		})

	t.Run("rolls back BTC reservation when asset reserve fails", func(
		t *testing.T) {

		t.Parallel()

		reserveResp := &actormsg.ReserveForfeitResponse{}
		releaseResp := &actormsg.ReleaseForfeitResponse{}
		ctx, cancel := context.WithCancel(t.Context())
		mgr := &mockVTXOManagerBehavior{
			forfeitReserveResp: reserveResp,
			forfeitReleaseResp: releaseResp,
			forfeitReserveFn: func(
				req *actormsg.ReserveForfeitRequest) error {

				if req.AllowAssetTransition {
					// Cancel caller ctx to confirm rollback
					// uses a detached context.
					cancel()

					return errors.New("asset locked")
				}

				return nil
			},
		}
		roundActor := &mockRoundActorBehavior{}
		w := newTestWalletWithManagerAndRound(
			t, mgr, roundActor, testVTXOReader(vtxoMap),
		)

		res := w.Receive(
			ctx, &RefreshVTXOsRequest{
				TargetOutpoints: []wire.OutPoint{
					btcOP, assetOP,
				},
				ForceRefresh: true,
			},
		)
		require.True(t, res.IsErr())
		require.Equal(t, 0, roundActor.registerCalls)
		require.Len(t, mgr.forfeitReleaseReqs, 1)
		require.Equal(
			t, []wire.OutPoint{btcOP},
			mgr.forfeitReleaseReqs[0].Outpoints,
		)
	})

	t.Run("rolls back both reservations on round rejection", func(
		t *testing.T) {

		t.Parallel()

		reserveResp := &actormsg.ReserveForfeitResponse{}
		releaseResp := &actormsg.ReleaseForfeitResponse{}
		mgr := &mockVTXOManagerBehavior{
			forfeitReserveResp: reserveResp,
			forfeitReleaseResp: releaseResp,
		}
		roundActor := &mockRoundActorBehavior{
			registerErr: errors.New("round busy"),
		}
		w := newTestWalletWithManagerAndRound(
			t, mgr, roundActor, testVTXOReader(vtxoMap),
		)

		res := w.Receive(
			t.Context(), &RefreshVTXOsRequest{
				TargetOutpoints: []wire.OutPoint{
					btcOP, assetOP,
				},
				ForceRefresh: true,
			},
		)
		require.True(t, res.IsErr())
		require.Len(t, mgr.forfeitReleaseReqs, 1)
		require.Equal(
			t, []wire.OutPoint{btcOP, assetOP},
			mgr.forfeitReleaseReqs[0].Outpoints,
		)
	})

	t.Run("cancelled ctx during register does not release accepted intent",
		func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			reserveResp := &actormsg.ReserveForfeitResponse{}
			releaseResp := &actormsg.ReleaseForfeitResponse{}
			mgr := &mockVTXOManagerBehavior{
				forfeitReserveResp: reserveResp,
				forfeitReleaseResp: releaseResp,
			}
			roundActor := &mockRoundActorBehavior{
				onRegister: cancel,
			}
			w := newTestWalletWithManagerAndRound(
				t, mgr, roundActor, testVTXOReader(vtxoMap),
			)

			res := w.Receive(
				ctx, &RefreshVTXOsRequest{
					TargetOutpoints: []wire.OutPoint{
						btcOP, assetOP,
					},
					ForceRefresh: true,
				},
			)
			require.True(t, res.IsOk(), "got err: %v", res.Err())
			require.Equal(t, 1, roundActor.registerCalls)
			require.Empty(t, mgr.forfeitReleaseReqs)
		})
}

// TestRefreshAssetOnlyAllowedWhenFreeOptIn verifies that asset-only refresh
// batches proceed when AllowFreeAssetOnly is explicitly set, reserve strictly
// with AllowAssetTransition=true (never issuing a plain-BTC forfeit
// reservation), preserve composed asset metadata and carrier amounts, and
// remain fail-closed when AllowFreeAssetOnly is false even if a companion BTC
// input fails to load.
func TestRefreshAssetOnlyAllowedWhenFreeOptIn(t *testing.T) {
	t.Parallel()

	assetRef := testWalletAssetRef(0x55)

	t.Run("single 330-sat asset VTXO allowed with opt-in", func(
		t *testing.T) {

		t.Parallel()

		op := testOutpoint(51)
		desc, _ := newTestAssetVTXODescriptor(t, op, 330, assetRef, 750)
		mgr := &mockVTXOManagerBehavior{
			forfeitReserveResp: &actormsg.ReserveForfeitResponse{},
		}
		roundActor := &mockRoundActorBehavior{}
		w := newTestWalletWithManagerAndRound(
			t, mgr, roundActor,
			testVTXOReader(
				map[wire.OutPoint]*VTXODescriptor{
					op: desc,
				},
			),
		)

		res := w.Receive(t.Context(), &RefreshVTXOsRequest{
			TargetOutpoints:    []wire.OutPoint{op},
			ForceRefresh:       true,
			AllowFreeAssetOnly: true,
		})
		require.True(t, res.IsOk(), "got err: %v", res.Err())
		require.Len(t, mgr.forfeitReserveReqs, 1)
		require.True(t, mgr.forfeitReserveReqs[0].AllowAssetTransition)
		require.Equal(
			t, []wire.OutPoint{op},
			mgr.forfeitReserveReqs[0].Outpoints,
		)
		require.Equal(t, 1, roundActor.registerCalls)

		intent := roundActor.capturedIntent
		require.Len(t, intent.Forfeits, 1)
		require.Equal(t, assetRef, intent.Forfeits[0].AssetRef)
		require.Equal(t, uint64(750), intent.Forfeits[0].AssetAmount)
		require.False(t, intent.Forfeits[0].IsCustom)
		require.NotNil(t, intent.Forfeits[0].AuthSpend)

		require.Len(t, intent.VTXOs, 1)
		require.EqualValues(t, 330, intent.VTXOs[0].Amount)
		require.True(t, intent.VTXOs[0].FixedAmount)
		require.False(t, intent.VTXOs[0].IsChange)
		require.Equal(t, assetRef, intent.VTXOs[0].AssetRef)
		require.Equal(t, uint64(750), intent.VTXOs[0].AssetAmount)
		require.NotNil(t, intent.VTXOs[0].RefreshSourceOutpoint)
		require.Equal(t, op, *intent.VTXOs[0].RefreshSourceOutpoint)
	})

	t.Run("multiple asset VTXOs allowed with opt-in", func(t *testing.T) {
		t.Parallel()

		op1 := testOutpoint(52)
		op2 := testOutpoint(53)
		desc1, _ := newTestAssetVTXODescriptor(
			t, op1, 330, assetRef, 100,
		)
		desc2, _ := newTestAssetVTXODescriptor(
			t, op2, 330, assetRef, 200,
		)
		mgr := &mockVTXOManagerBehavior{
			forfeitReserveResp: &actormsg.ReserveForfeitResponse{},
		}
		roundActor := &mockRoundActorBehavior{}
		w := newTestWalletWithManagerAndRound(
			t, mgr, roundActor,
			testVTXOReader(
				map[wire.OutPoint]*VTXODescriptor{
					op1: desc1,
					op2: desc2,
				},
			),
		)

		res := w.Receive(t.Context(), &RefreshVTXOsRequest{
			TargetOutpoints:    []wire.OutPoint{op1, op2},
			ForceRefresh:       true,
			AllowFreeAssetOnly: true,
		})
		require.True(t, res.IsOk(), "got err: %v", res.Err())
		require.Len(t, mgr.forfeitReserveReqs, 1)
		require.True(t, mgr.forfeitReserveReqs[0].AllowAssetTransition)
		require.Len(t, roundActor.capturedIntent.VTXOs, 2)
		require.NotEqual(
			t, *roundActor.capturedIntent.VTXOs[0].
				RefreshSourceOutpoint,
			*roundActor.capturedIntent.VTXOs[1].
				RefreshSourceOutpoint,
		)
	})

	t.Run("missing companion BTC without opt-in stays rejected", func(
		t *testing.T) {

		t.Parallel()

		btcOP := testOutpoint(54)
		assetOP := testOutpoint(55)
		assetDesc, _ := newTestAssetVTXODescriptor(
			t, assetOP, 330, assetRef, 100,
		)
		mgr := &mockVTXOManagerBehavior{
			forfeitReserveResp: &actormsg.ReserveForfeitResponse{},
		}
		roundActor := &mockRoundActorBehavior{}
		w := newTestWalletWithManagerAndRound(
			t, mgr, roundActor,
			testVTXOReader(
				map[wire.OutPoint]*VTXODescriptor{
					assetOP: assetDesc,
				},
			),
		)

		res := w.Receive(t.Context(), &RefreshVTXOsRequest{
			TargetOutpoints: []wire.OutPoint{btcOP, assetOP},
			ForceRefresh:    true,
		})
		require.True(t, res.IsErr())
		require.ErrorContains(t, res.Err(), "plain Bitcoin VTXO")
		require.Empty(t, mgr.forfeitReserveReqs)
		require.Equal(t, 0, roundActor.registerCalls)
	})
}
