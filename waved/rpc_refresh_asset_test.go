package waved

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/round"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightninglabs/wavelength/waverpc"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func testWavedAssetRef(seed byte) string {
	return tapsdk.AssetRefFromAssetID(tapsdk.AssetID{seed}).String()
}

// newRefreshAssetVTXO constructs a live asset-bearing VTXO descriptor whose
// PkScript is composed with its Taproot Asset sibling root so it satisfies
// VTXO persistence invariants.
func newRefreshAssetVTXO(t *testing.T, hashByte byte, assetRef string,
	assetAmount uint64) *vtxo.Descriptor {

	t.Helper()

	desc := newRefreshEstimateVTXO(t, hashByte, 1_000, 1_000)
	root := chainhash.HashH([]byte("refresh-asset-root:" + assetRef))

	composedPkScript, _, _, err := arkscript.ComposedBoardingScript(
		desc.PolicyTemplate, root,
	)
	require.NoError(t, err)

	desc.PkScript = composedPkScript
	desc.TaprootAssetRoot = &root
	desc.TaprootAssetRef = assetRef
	desc.TaprootAssetAmount = assetAmount

	return desc
}

func refreshAllDryRunReq() *waverpc.RefreshVTXOsRequest {
	return &waverpc.RefreshVTXOsRequest{
		Selection: &waverpc.RefreshVTXOsRequest_All{
			All: true,
		},
		DryRun: true,
	}
}

func refreshExplicitReq(ops ...string) *waverpc.RefreshVTXOsRequest {
	return &waverpc.RefreshVTXOsRequest{
		Selection: &waverpc.RefreshVTXOsRequest_Outpoints{
			Outpoints: &waverpc.OutpointSelection{
				Outpoints: ops,
			},
		},
	}
}

func refreshExplicitDryRunReq(ops ...string) *waverpc.RefreshVTXOsRequest {
	return &waverpc.RefreshVTXOsRequest{
		Selection: &waverpc.RefreshVTXOsRequest_Outpoints{
			Outpoints: &waverpc.OutpointSelection{
				Outpoints: ops,
			},
		},
		DryRun: true,
	}
}

// TestRefreshVTXOsAssetSelection verifies that RefreshVTXOs gates asset VTXOs
// on Assets.Enabled, live status, operator admission, and fee-funding plain BTC
// presence for both --all and explicit outpoint selections.
func TestRefreshVTXOsAssetSelection(t *testing.T) {
	t.Parallel()

	admittedRef := testWavedAssetRef(0x11)
	unadmittedRef := testWavedAssetRef(0x22)

	setupServer := func(t *testing.T, assetsEnabled bool,
		admitted ...string) (*RPCServer, vtxo.VTXOStore) {

		t.Helper()

		svc := &fakeArkService{responseFn: scaledEstimateFn}
		r, vtxoStore := newRefreshEstimateServer(t, svc, 900)
		r.server.cfg = &Config{
			Assets: &AssetsConfig{
				Enabled: assetsEnabled,
			},
		}
		if len(admitted) > 0 {
			r.server.storeOperatorTerms(&types.OperatorTerms{
				AssetRefs: admitted,
			})
		}

		return r, vtxoStore
	}

	t.Run("all skips asset VTXOs when assets disabled", func(t *testing.T) {
		t.Parallel()

		r, vtxoStore := setupServer(t, false, admittedRef)
		btcDesc := newRefreshEstimateVTXO(t, 0x01, 50_000, 1_000)
		assetDesc := newRefreshAssetVTXO(t, 0x02, admittedRef, 100)
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), btcDesc))
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), assetDesc))

		resp, err := r.RefreshVTXOs(t.Context(), refreshAllDryRunReq())
		require.NoError(t, err)
		require.Equal(
			t, []string{outpointStr(btcDesc)}, resp.QueuedOutpoints,
		)
	})

	t.Run("all includes admitted live asset VTXO alongside BTC", func(
		t *testing.T) {

		t.Parallel()

		r, vtxoStore := setupServer(t, true, admittedRef)
		btcDesc := newRefreshEstimateVTXO(t, 0x03, 50_000, 1_000)
		assetDesc := newRefreshAssetVTXO(t, 0x04, admittedRef, 250)
		expiredAsset := newRefreshAssetVTXO(t, 0x05, admittedRef, 300)
		expiredAsset.Status = vtxo.VTXOStatusExpired
		unadmittedAsset := newRefreshAssetVTXO(
			t, 0x06, unadmittedRef, 400,
		)

		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), btcDesc))
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), assetDesc))
		require.NoError(
			t,
			vtxoStore.SaveVTXO(
				t.Context(), expiredAsset,
			),
		)
		require.NoError(
			t,
			vtxoStore.UpdateVTXOStatus(
				t.Context(), expiredAsset.Outpoint,
				vtxo.VTXOStatusExpired,
			),
		)
		require.NoError(
			t,
			vtxoStore.SaveVTXO(
				t.Context(), unadmittedAsset,
			),
		)

		resp, err := r.RefreshVTXOs(t.Context(), refreshAllDryRunReq())
		require.NoError(t, err)
		require.ElementsMatch(
			t, []string{
				outpointStr(btcDesc), outpointStr(assetDesc),
			}, resp.QueuedOutpoints,
		)
	})

	t.Run("all returns empty when wallet holds only asset VTXOs", func(
		t *testing.T) {

		t.Parallel()

		r, vtxoStore := setupServer(t, true, admittedRef)
		assetDesc := newRefreshAssetVTXO(t, 0x07, admittedRef, 250)
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), assetDesc))

		resp, err := r.RefreshVTXOs(t.Context(), refreshAllDryRunReq())
		require.NoError(t, err)
		require.Empty(t, resp.QueuedOutpoints)
	})

	t.Run("explicit asset VTXO fails when assets disabled", func(
		t *testing.T) {

		t.Parallel()

		r, vtxoStore := setupServer(t, false, admittedRef)
		btcDesc := newRefreshEstimateVTXO(t, 0x08, 50_000, 1_000)
		assetDesc := newRefreshAssetVTXO(t, 0x09, admittedRef, 100)
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), btcDesc))
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), assetDesc))

		req := refreshExplicitDryRunReq(
			outpointStr(btcDesc), outpointStr(assetDesc),
		)
		_, err := r.RefreshVTXOs(t.Context(), req)
		require.Error(t, err)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("explicit expired asset VTXO fails with FailedPrecondition",
		func(t *testing.T) {
			t.Parallel()

			r, vtxoStore := setupServer(t, true, admittedRef)
			btcDesc := newRefreshEstimateVTXO(
				t, 0x0a, 50_000, 1_000,
			)
			expiredAsset := newRefreshAssetVTXO(
				t, 0x0b, admittedRef, 100,
			)
			expiredAsset.Status = vtxo.VTXOStatusExpired
			require.NoError(
				t,
				vtxoStore.SaveVTXO(
					t.Context(), btcDesc,
				),
			)
			require.NoError(
				t,
				vtxoStore.SaveVTXO(
					t.Context(), expiredAsset,
				),
			)
			require.NoError(
				t,
				vtxoStore.UpdateVTXOStatus(
					t.Context(), expiredAsset.Outpoint,
					vtxo.VTXOStatusExpired,
				),
			)

			req := refreshExplicitDryRunReq(
				outpointStr(btcDesc), outpointStr(expiredAsset),
			)
			_, err := r.RefreshVTXOs(t.Context(), req)
			require.Error(t, err)
			require.Equal(
				t, codes.FailedPrecondition, status.Code(err),
			)
		})

	t.Run("explicit unadmitted asset VTXO fails with FailedPrecondition",
		func(t *testing.T) {
			t.Parallel()

			r, vtxoStore := setupServer(t, true, admittedRef)
			btcDesc := newRefreshEstimateVTXO(
				t, 0x0c, 50_000, 1_000,
			)
			assetDesc := newRefreshAssetVTXO(
				t, 0x0d, unadmittedRef, 100,
			)
			require.NoError(
				t,
				vtxoStore.SaveVTXO(
					t.Context(), btcDesc,
				),
			)
			require.NoError(
				t,
				vtxoStore.SaveVTXO(
					t.Context(), assetDesc,
				),
			)

			req := refreshExplicitDryRunReq(
				outpointStr(btcDesc), outpointStr(assetDesc),
			)
			_, err := r.RefreshVTXOs(t.Context(), req)
			require.Error(t, err)
			require.Equal(
				t, codes.FailedPrecondition, status.Code(err),
			)
		})

	t.Run("explicit asset-only fails with InvalidArgument", func(
		t *testing.T) {

		t.Parallel()

		r, vtxoStore := setupServer(t, true, admittedRef)
		assetDesc := newRefreshAssetVTXO(t, 0x0e, admittedRef, 500)
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), assetDesc))

		req := refreshExplicitDryRunReq(outpointStr(assetDesc))
		_, err := r.RefreshVTXOs(t.Context(), req)
		require.Error(t, err)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("explicit mixed BTC and admitted asset succeeds", func(
		t *testing.T) {

		t.Parallel()

		r, vtxoStore := setupServer(t, true, admittedRef)
		btcDesc := newRefreshEstimateVTXO(t, 0x0f, 50_000, 1_000)
		assetDesc := newRefreshAssetVTXO(t, 0x10, admittedRef, 500)
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), btcDesc))
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), assetDesc))

		req := refreshExplicitDryRunReq(
			outpointStr(btcDesc), outpointStr(assetDesc),
		)
		resp, err := r.RefreshVTXOs(t.Context(), req)
		require.NoError(t, err)
		require.ElementsMatch(
			t, []string{
				outpointStr(btcDesc), outpointStr(assetDesc),
			}, resp.QueuedOutpoints,
		)
	})
}

// newRefreshAssetVTXOWithExpiry constructs a live asset-bearing VTXO
// descriptor with an explicit carrier amount and batch expiry height.
func newRefreshAssetVTXOWithExpiry(t *testing.T, hashByte byte,
	carrier btcutil.Amount, batchExpiry int32, assetRef string,
	assetAmount uint64) *vtxo.Descriptor {

	t.Helper()

	desc := newRefreshEstimateVTXO(t, hashByte, carrier, batchExpiry)
	root := chainhash.HashH([]byte("refresh-asset-root:" + assetRef))

	composedPkScript, _, _, err := arkscript.ComposedBoardingScript(
		desc.PolicyTemplate, root,
	)
	require.NoError(t, err)

	desc.PkScript = composedPkScript
	desc.TaprootAssetRoot = &root
	desc.TaprootAssetRef = assetRef
	desc.TaprootAssetAmount = assetAmount

	return desc
}

// attachRefreshTestWallet installs a recording wallet actor on r for testing
// the real (non-dry-run) RefreshVTXOs dispatch.
func attachRefreshTestWallet(t *testing.T, r *RPCServer) *refreshTestWallet {
	t.Helper()

	system := actor.NewActorSystem()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(
			context.Background(), 5*time.Second,
		)
		defer cancel()

		require.NoError(t, system.Shutdown(shutdownCtx))
	})

	testWallet := &refreshTestWallet{}
	walletKey := actor.NewServiceKey[
		wallet.WalletMsg, wallet.WalletResp,
	](
		"refresh-asset-test-wallet",
	)
	walletRef := walletKey.Spawn(
		system, "refresh-asset-test-wallet", testWallet,
	)

	walletReady := make(chan struct{})
	close(walletReady)
	r.server.walletReady = walletReady
	r.server.walletRef = fn.Some(walletRef)
	r.server.walletServicesReady = resolvedSignal()

	return testWallet
}

// TestRefreshVTXOsFreeWindowAssetOnly verifies that asset-only refreshes
// succeed with zero fee and no plain Bitcoin VTXOs when every selected asset
// VTXO is strictly inside FreeRefreshWindowBlocks, and stay rejected outside
// the window, across the boundary, or on mixed in/out selections.
func TestRefreshVTXOsFreeWindowAssetOnly(t *testing.T) {
	t.Parallel()

	admittedRef := testWavedAssetRef(0x33)

	setupServer := func(t *testing.T, height int32, window uint32) (
		*RPCServer, vtxo.VTXOStore) {

		t.Helper()

		svc := &fakeArkService{responseFn: scaledEstimateFn}
		r, vtxoStore := newRefreshEstimateServer(t, svc, height)
		r.server.cfg = &Config{
			Assets: &AssetsConfig{
				Enabled: true,
			},
		}
		r.server.storeOperatorTerms(&types.OperatorTerms{
			AssetRefs:               []string{admittedRef},
			FreeRefreshWindowBlocks: window,
		})

		return r, vtxoStore
	}

	t.Run("explicit inside window dry run succeeds with zero fee", func(
		t *testing.T) {

		t.Parallel()

		r, vtxoStore := setupServer(t, 950, 100)
		assetDesc := newRefreshAssetVTXOWithExpiry(
			t, 0x21, 330, 1_000, admittedRef, 500,
		)
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), assetDesc))

		resp, err := r.RefreshVTXOs(
			t.Context(),
			refreshExplicitDryRunReq(
				outpointStr(assetDesc),
			),
		)
		require.NoError(t, err)
		require.Equal(
			t, []string{outpointStr(assetDesc)},
			resp.QueuedOutpoints,
		)
		require.NotNil(t, resp.FeeEstimate)
		require.True(t, resp.FeeEstimate.FreeRefreshEligible)
		require.NotNil(t, resp.FeeEstimate.EstimatedTotalFeeSat)
		require.Zero(t, *resp.FeeEstimate.EstimatedTotalFeeSat)
		require.Len(t, resp.FeeEstimate.Outpoints, 1)
		require.True(
			t, resp.FeeEstimate.Outpoints[0].InFreeRefreshWindow,
		)
		require.Equal(
			t, int64(330), resp.FeeEstimate.Outpoints[0].AmountSat,
		)
	})

	t.Run("explicit inside window real path sets AllowFreeAssetOnly", func(
		t *testing.T) {

		t.Parallel()

		r, vtxoStore := setupServer(t, 950, 100)
		testWallet := attachRefreshTestWallet(t, r)
		assetDesc := newRefreshAssetVTXOWithExpiry(
			t, 0x22, 330, 1_000, admittedRef, 500,
		)
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), assetDesc))

		resp, err := r.RefreshVTXOs(
			t.Context(),
			refreshExplicitReq(
				outpointStr(assetDesc),
			),
		)
		require.NoError(t, err)
		require.Equal(t, "queued", resp.Status)
		require.Equal(
			t, []string{outpointStr(assetDesc)},
			resp.QueuedOutpoints,
		)
		require.Len(t, testWallet.reqs, 1)
		require.Equal(
			t, []wire.OutPoint{assetDesc.Outpoint},
			testWallet.reqs[0].TargetOutpoints,
		)
		require.True(t, testWallet.reqs[0].AllowFreeAssetOnly)
	})

	t.Run("explicit mixed BTC and asset leaves AllowFreeAssetOnly false",
		func(t *testing.T) {
			t.Parallel()

			r, vtxoStore := setupServer(t, 950, 100)
			testWallet := attachRefreshTestWallet(t, r)
			btcDesc := newRefreshEstimateVTXO(
				t, 0x23, 50_000, 1_000,
			)
			assetDesc := newRefreshAssetVTXOWithExpiry(
				t, 0x24, 330, 1_000, admittedRef, 500,
			)
			require.NoError(
				t,
				vtxoStore.SaveVTXO(
					t.Context(), btcDesc,
				),
			)
			require.NoError(
				t,
				vtxoStore.SaveVTXO(
					t.Context(), assetDesc,
				),
			)

			_, err := r.RefreshVTXOs(
				t.Context(),
				refreshExplicitReq(
					outpointStr(btcDesc),
					outpointStr(assetDesc),
				),
			)
			require.NoError(t, err)
			require.Len(t, testWallet.reqs, 1)
			require.False(t, testWallet.reqs[0].AllowFreeAssetOnly)
		})

	t.Run("explicit exact boundary accepted and outside rejected", func(
		t *testing.T) {

		t.Parallel()

		r, vtxoStore := setupServer(t, 900, 100)
		atBoundary := newRefreshAssetVTXOWithExpiry(
			t, 0x25, 330, 1_000, admittedRef, 100,
		)
		outside := newRefreshAssetVTXOWithExpiry(
			t, 0x26, 330, 1_001, admittedRef, 100,
		)
		atExpiry := newRefreshAssetVTXOWithExpiry(
			t, 0x27, 330, 900, admittedRef, 100,
		)
		for _, desc := range []*vtxo.Descriptor{
			atBoundary, outside, atExpiry,
		} {
			require.NoError(
				t,
				vtxoStore.SaveVTXO(
					t.Context(), desc,
				),
			)
		}

		resp, err := r.RefreshVTXOs(
			t.Context(),
			refreshExplicitDryRunReq(
				outpointStr(atBoundary),
			),
		)
		require.NoError(t, err)
		require.Equal(
			t, []string{outpointStr(atBoundary)},
			resp.QueuedOutpoints,
		)
		require.True(t, resp.FeeEstimate.FreeRefreshEligible)
		require.Zero(t, *resp.FeeEstimate.EstimatedTotalFeeSat)

		_, err = r.RefreshVTXOs(
			t.Context(),
			refreshExplicitDryRunReq(
				outpointStr(outside),
			),
		)
		require.Error(t, err)
		require.Equal(t, codes.InvalidArgument, status.Code(err))

		_, err = r.RefreshVTXOs(
			t.Context(),
			refreshExplicitDryRunReq(
				outpointStr(atExpiry),
			),
		)
		require.Error(t, err)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("explicit mixed inside and outside window rejected", func(
		t *testing.T) {

		t.Parallel()

		r, vtxoStore := setupServer(t, 950, 100)
		inside := newRefreshAssetVTXOWithExpiry(
			t, 0x28, 330, 1_000, admittedRef, 100,
		)
		outside := newRefreshAssetVTXOWithExpiry(
			t, 0x29, 330, 1_200, admittedRef, 100,
		)
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), inside))
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), outside))

		_, err := r.RefreshVTXOs(
			t.Context(),
			refreshExplicitDryRunReq(
				outpointStr(inside), outpointStr(outside),
			),
		)
		require.Error(t, err)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("explicit returns Unavailable when chain height unavailable",
		func(t *testing.T) {
			t.Parallel()

			r, vtxoStore := setupServer(t, 950, 100)
			r.server.chainBackend = nil
			assetDesc := newRefreshAssetVTXOWithExpiry(
				t, 0x2a, 330, 1_000, admittedRef, 100,
			)
			require.NoError(
				t,
				vtxoStore.SaveVTXO(
					t.Context(), assetDesc,
				),
			)

			_, err := r.RefreshVTXOs(
				t.Context(),
				refreshExplicitDryRunReq(
					outpointStr(assetDesc),
				),
			)
			require.Error(t, err)
			require.Equal(t, codes.Unavailable, status.Code(err))
		})

	t.Run("sub-floor asset carrier rejected on explicit and skipped on all",
		func(t *testing.T) {
			t.Parallel()

			r, vtxoStore := setupServer(t, 950, 100)
			r.server.storeOperatorTerms(&types.OperatorTerms{
				AssetRefs:               []string{admittedRef},
				FreeRefreshWindowBlocks: 100,
				AssetCarrierFloor:       500,
			})
			subFloor := newRefreshAssetVTXOWithExpiry(
				t, 0x2d, 330, 1_000, admittedRef, 100,
			)
			atFloor := newRefreshAssetVTXOWithExpiry(
				t, 0x2e, 500, 1_000, admittedRef, 100,
			)
			require.NoError(
				t,
				vtxoStore.SaveVTXO(
					t.Context(), subFloor,
				),
			)
			require.NoError(
				t,
				vtxoStore.SaveVTXO(
					t.Context(), atFloor,
				),
			)

			_, err := r.RefreshVTXOs(
				t.Context(),
				refreshExplicitDryRunReq(
					outpointStr(subFloor),
				),
			)
			require.Error(t, err)
			require.Equal(
				t, codes.FailedPrecondition, status.Code(err),
			)

			resp, err := r.RefreshVTXOs(
				t.Context(), refreshAllDryRunReq(),
			)
			require.NoError(t, err)
			require.Equal(
				t, []string{outpointStr(atFloor)},
				resp.QueuedOutpoints,
			)
		})

	t.Run("fresh operator terms override stale wide window cache", func(
		t *testing.T) {

		t.Parallel()

		opKey, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		svc := &fakeArkService{
			responseFn: scaledEstimateFn,
			getInfoResponse: &arkrpc.GetInfoResponse{
				Pubkey: opKey.PubKey().
					SerializeCompressed(),
				DustLimit:               330,
				MinVtxoAmountSat:        1_000,
				AssetCarrierFloorSat:    330,
				FreeRefreshWindowBlocks: 10,
				SelectedArkVersion:      1,
				Assets: []*arkrpc.AssetPolicy{{
					AssetRef: admittedRef,
				}},
			},
		}
		r, vtxoStore := newRefreshEstimateServer(t, svc, 950)
		r.server.cfg = &Config{
			Assets: &AssetsConfig{
				Enabled: true,
			},
		}
		// Seed a stale cached window (100 blocks) that would wrongly
		// admit a VTXO with 50 blocks remaining if GetInfo were not
		// refreshed.
		r.server.storeOperatorTerms(&types.OperatorTerms{
			AssetRefs:               []string{admittedRef},
			FreeRefreshWindowBlocks: 100,
			AssetCarrierFloor:       330,
		})
		assetDesc := newRefreshAssetVTXOWithExpiry(
			t, 0x2f, 330, 1_000, admittedRef, 100,
		)
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), assetDesc))

		_, err = r.RefreshVTXOs(
			t.Context(),
			refreshExplicitDryRunReq(
				outpointStr(assetDesc),
			),
		)
		require.Error(t, err)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.Equal(
			t, uint32(10),
			r.server.loadOperatorTerms().FreeRefreshWindowBlocks,
		)
	})

	t.Run("all keeps only free-window asset VTXOs when no BTC", func(
		t *testing.T) {

		t.Parallel()

		r, vtxoStore := setupServer(t, 950, 100)
		inside := newRefreshAssetVTXOWithExpiry(
			t, 0x2b, 330, 1_000, admittedRef, 100,
		)
		outside := newRefreshAssetVTXOWithExpiry(
			t, 0x2c, 330, 1_200, admittedRef, 100,
		)
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), inside))
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), outside))

		resp, err := r.RefreshVTXOs(t.Context(), refreshAllDryRunReq())
		require.NoError(t, err)
		require.Equal(
			t, []string{outpointStr(inside)}, resp.QueuedOutpoints,
		)
		require.NotNil(t, resp.FeeEstimate)
		require.True(t, resp.FeeEstimate.FreeRefreshEligible)
		require.Zero(t, *resp.FeeEstimate.EstimatedTotalFeeSat)
	})

	t.Run("assets disabled skips GetInfo refresh", func(t *testing.T) {
		t.Parallel()

		opKey, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		svc := &fakeArkService{
			responseFn: scaledEstimateFn,
			getInfoResponse: &arkrpc.GetInfoResponse{
				Pubkey: opKey.PubKey().
					SerializeCompressed(),
				FreeRefreshWindowBlocks: 999,
				SelectedArkVersion:      1,
			},
		}
		r, _ := newRefreshEstimateServer(t, svc, 950)
		r.server.cfg = &Config{
			Assets: &AssetsConfig{
				Enabled: false,
			},
		}
		r.server.storeOperatorTerms(&types.OperatorTerms{
			FreeRefreshWindowBlocks: 10,
		})

		resp, err := r.RefreshVTXOs(t.Context(), refreshAllDryRunReq())
		require.NoError(t, err)
		require.Empty(t, resp.QueuedOutpoints)
		require.Equal(
			t, uint32(10),
			r.server.loadOperatorTerms().FreeRefreshWindowBlocks,
			"BTC-only wallet must not call GetInfo on refresh",
		)
	})

	t.Run("round assembly conflict maps to FailedPrecondition", func(
		t *testing.T) {

		t.Parallel()

		r, vtxoStore := setupServer(t, 950, 100)
		testWallet := attachRefreshTestWallet(t, r)
		testWallet.err = fmt.Errorf("round rejected refresh intent: %w",
			round.ErrRoundAssemblyConflict)
		assetDesc := newRefreshAssetVTXOWithExpiry(
			t, 0x30, 330, 1_000, admittedRef, 100,
		)
		require.NoError(t, vtxoStore.SaveVTXO(t.Context(), assetDesc))

		_, err := r.RefreshVTXOs(
			t.Context(),
			refreshExplicitReq(
				outpointStr(assetDesc),
			),
		)
		require.Error(t, err)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
	})
}

// TestVTXOExpiryConfigAssetPolicy verifies that vtxoExpiryConfig fails closed
// when Taproot Assets are disabled and dynamically reads the asset carrier
// floor and operatorAdmitsAsset from cached operator terms when enabled.
func TestVTXOExpiryConfigAssetPolicy(t *testing.T) {
	t.Parallel()

	admittedRef := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0x31}).String()
	otherRef := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0x32}).String()

	t.Run("disabled assets leave asset callbacks nil", func(t *testing.T) {
		t.Parallel()

		srv := &Server{cfg: &Config{}}
		srv.storeOperatorTerms(&types.OperatorTerms{
			MinVTXOAmount:           1_000,
			AssetCarrierFloor:       330,
			FreeRefreshWindowBlocks: 144,
			AssetRefs:               []string{admittedRef},
		})

		cfg := srv.vtxoExpiryConfig()
		require.Nil(t, cfg.MinAssetRefreshAmount)
		require.Nil(t, cfg.CanAutoRefreshAsset)
		require.Equal(t, btcutil.Amount(1_000), cfg.MinRefreshAmount())
		require.Equal(t, uint32(144), cfg.FreeRefreshWindow())
	})

	t.Run("enabled assets track live operator terms", func(t *testing.T) {
		t.Parallel()

		srv := &Server{
			cfg: &Config{
				Assets: &AssetsConfig{
					Enabled: true,
				},
			},
		}
		srv.storeOperatorTerms(&types.OperatorTerms{
			MinVTXOAmount:           1_000,
			AssetCarrierFloor:       330,
			FreeRefreshWindowBlocks: 144,
			AssetRefs:               []string{admittedRef},
		})

		cfg := srv.vtxoExpiryConfig()
		require.NotNil(t, cfg.MinAssetRefreshAmount)
		require.NotNil(t, cfg.CanAutoRefreshAsset)
		require.Equal(
			t, btcutil.Amount(330), cfg.MinAssetRefreshAmount(),
		)
		require.True(t, cfg.CanAutoRefreshAsset(admittedRef))
		require.False(t, cfg.CanAutoRefreshAsset(otherRef))

		// Nil cached operator terms must fail closed without panicking.
		coldSrv := &Server{
			cfg: &Config{
				Assets: &AssetsConfig{
					Enabled: true,
				},
			},
		}
		coldCfg := coldSrv.vtxoExpiryConfig()
		require.False(t, coldCfg.CanAutoRefreshAsset(admittedRef))
		require.Zero(t, coldCfg.FreeRefreshWindow())

		// Updating cached operator terms immediately changes admission
		// and carrier floor without recreating ExpiryConfig.
		srv.storeOperatorTerms(&types.OperatorTerms{
			MinVTXOAmount:           2_000,
			AssetCarrierFloor:       500,
			FreeRefreshWindowBlocks: 288,
			AssetRefs:               []string{otherRef},
		})
		require.Equal(
			t, btcutil.Amount(500), cfg.MinAssetRefreshAmount(),
		)
		require.False(t, cfg.CanAutoRefreshAsset(admittedRef))
		require.True(t, cfg.CanAutoRefreshAsset(otherRef))
		require.Equal(t, uint32(288), cfg.FreeRefreshWindow())
	})
}
