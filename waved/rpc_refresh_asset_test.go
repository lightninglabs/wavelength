package waved

import (
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/waverpc"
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
