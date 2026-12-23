package ark

import (
	"context"
	"testing"
	"time"

	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// indexedWaitRPC captures the additive fields without requiring an operator.
type indexedWaitRPC struct {
	waverpc.DaemonServiceClient
	request           *waverpc.GetIndexedVTXOByPkScriptRequest
	response          *waverpc.GetIndexedVTXOByPkScriptResponse
	sessionRequest    *waverpc.GetIndexedOORSessionByTxidRequest
	sessionResponse   *waverpc.GetIndexedOORSessionByTxidResponse
	assetRequest      *waverpc.SendAssetOORRequest
	assetResponse     *waverpc.SendAssetOORResponse
	readinessRequest  *waverpc.CheckInArkAssetSwapReadinessRequest
	readinessResponse *waverpc.CheckInArkAssetSwapReadinessResponse
	readinessErr      error
}

// GetIndexedVTXOByPkScript records the wait request and returns scripted state.
func (d *indexedWaitRPC) GetIndexedVTXOByPkScript(_ context.Context,
	req *waverpc.GetIndexedVTXOByPkScriptRequest, _ ...grpc.CallOption) (
	*waverpc.GetIndexedVTXOByPkScriptResponse, error) {

	d.request = req

	return d.response, nil
}

// GetIndexedOORSessionByTxid records the session request and returns scripted
// state.
func (d *indexedWaitRPC) GetIndexedOORSessionByTxid(_ context.Context,
	req *waverpc.GetIndexedOORSessionByTxidRequest, _ ...grpc.CallOption) (
	*waverpc.GetIndexedOORSessionByTxidResponse, error) {

	d.sessionRequest = req

	return d.sessionResponse, nil
}

// SendAssetOOR records the asset OOR request and returns scripted state.
func (d *indexedWaitRPC) SendAssetOOR(_ context.Context,
	req *waverpc.SendAssetOORRequest, _ ...grpc.CallOption) (
	*waverpc.SendAssetOORResponse, error) {

	d.assetRequest = req

	return d.assetResponse, nil
}

// CheckInArkAssetSwapReadiness records the readiness probe and returns
// scripted state.
func (d *indexedWaitRPC) CheckInArkAssetSwapReadiness(_ context.Context,
	req *waverpc.CheckInArkAssetSwapReadinessRequest,
	_ ...grpc.CallOption) (*waverpc.CheckInArkAssetSwapReadinessResponse,
	error) {

	d.readinessRequest = req
	if d.readinessErr != nil {
		return nil, d.readinessErr
	}

	return d.readinessResponse, nil
}

// TestWaitIndexedVTXOCompatibility proves older responses cannot suppress
// fallback or bypass policy authorization, including on empty results.
func TestWaitIndexedVTXOCompatibility(t *testing.T) {
	t.Parallel()
	for _, supported := range []bool{false, true} {
		for _, wait := range []time.Duration{
			0, time.Nanosecond, 2 * time.Second, time.Hour,
		} {
			response := &waverpc.GetIndexedVTXOByPkScriptResponse{}
			response.PolicyAuthorized = true
			response.WaitSupported = supported
			d := &indexedWaitRPC{response: response}
			c := &Client{daemon: d}
			info, waited, err := c.WaitIndexedVTXO(
				t.Context(), []byte{1}, []byte{2},
				waverpc.VTXOStatus_VTXO_STATUS_SPENT, wait,
			)
			require.NoError(t, err)
			require.Nil(t, info)
			require.Equal(t, supported && wait > 0, waited)
			require.Equal(t, []byte{2}, d.request.PolicyTemplate)
			require.LessOrEqual(
				t, d.request.WaitForMatchMs, uint32(30000),
			)
			if wait > 0 {
				require.Positive(t, d.request.WaitForMatchMs)
			}
			d.response.PolicyAuthorized = false
			_, _, err = c.WaitIndexedVTXO(
				t.Context(), []byte{1}, []byte{2},
				waverpc.VTXOStatus_VTXO_STATUS_SPENT, wait,
			)
			require.ErrorContains(
				t, err, "did not authorize indexed policy",
			)
			require.Equal(t, codes.Unimplemented, status.Code(err))
		}
	}
}

// TestWaitIndexedAssetVTXOAndPolicySession verifies verified asset lookup
// fail-closed semantics and policy-scoped OOR session lookup forwarding.
func TestWaitIndexedAssetVTXOAndPolicySession(t *testing.T) {
	t.Parallel()

	root := make([]byte, 32)
	root[0] = 0x42
	assetRef := "asset:01010101010101010101010101010101" +
		"01010101010101010101010101010101"

	d := &indexedWaitRPC{
		response: &waverpc.GetIndexedVTXOByPkScriptResponse{
			Vtxo: &waverpc.VTXO{
				Outpoint: "11111111111111111111111111111111" +
					"11111111111111111111111111111111:0",
				AmountSat: 330,
			},
			PolicyAuthorized:          true,
			WaitSupported:             true,
			TaprootAssetSealedPackage: []byte("sealed"),
			AssetPackageVerified:      true,
		},
		sessionResponse: &waverpc.GetIndexedOORSessionByTxidResponse{
			ArkPsbt: []byte("ark"),
			CheckpointPsbts: [][]byte{
				[]byte("cp"),
			},
		},
	}
	c := &Client{daemon: d}

	got, waited, err := c.WaitIndexedAssetVTXO(
		t.Context(), []byte{0x51}, []byte{0x02}, root, assetRef, 500,
		waverpc.VTXOStatus_VTXO_STATUS_LIVE, time.Second,
	)
	require.NoError(t, err)
	require.True(t, waited)
	require.NotNil(t, got)
	require.Equal(t, []byte("sealed"), got.SealedPackage)
	require.Equal(t, root, d.request.GetTaprootAssetRoot())
	require.Equal(t, assetRef, d.request.GetVerifyAssetRef())
	require.EqualValues(t, 500, d.request.GetVerifyAssetAmount())

	// Older daemon omitting AssetPackageVerified must fail closed.
	d.response.AssetPackageVerified = false
	_, _, err = c.WaitIndexedAssetVTXO(
		t.Context(), []byte{0x51}, []byte{0x02}, root, assetRef, 500,
		waverpc.VTXOStatus_VTXO_STATUS_LIVE, time.Second,
	)
	require.Equal(t, codes.Unimplemented, status.Code(err))

	// Policy-scoped OOR session lookup forwards policy and asset root.
	session, err := c.GetIndexedOORSessionWithPolicy(
		t.Context(), []byte{0x51}, []byte{0x02}, root, "222222222222"+
			"2222222222222222222222222222222222222222222222222222",
	)
	require.NoError(t, err)
	require.Equal(t, []byte("ark"), session.ArkPSBT)
	require.Equal(t, []byte{0x02}, d.sessionRequest.GetPolicyTemplate())
	require.Equal(t, root, d.sessionRequest.GetTaprootAssetRoot())
}

// TestSendAssetOORHelpers verifies policy-funded and custom-input SendAssetOOR
// SDK wrappers forward ExistingOnly and asset custom input metadata.
func TestSendAssetOORHelpers(t *testing.T) {
	t.Parallel()

	root := make([]byte, 32)
	root[0] = 0xaa
	assetRef := "asset:03030303030303030303030303030303" +
		"03030303030303030303030303030303"

	readyResp := &waverpc.CheckInArkAssetSwapReadinessResponse{
		Ready: true,
	}
	d := &indexedWaitRPC{
		assetResponse: &waverpc.SendAssetOORResponse{
			Status:              "submitted",
			SessionId:           "sess-1",
			RecipientOutpoint:   "tx:0",
			RecipientCarrierSat: 330,
			SpentOutpoints: []string{
				"tx:0",
			},
			TaprootAssetRoot: root,
			RecipientPkScript: []byte{
				0x51,
				0x20,
			},
		},
		readinessResponse: readyResp,
	}
	c := &Client{daemon: d}

	res, err := c.SendAssetOORWithPolicyOptionsDetails(
		t.Context(), assetRef, 250, []byte("policy"), OORSendOptions{
			IdempotencyKey: "k-1",
			ExistingOnly:   true,
		},
	)
	require.NoError(t, err)
	require.Equal(t, "sess-1", res.SessionID)
	require.Equal(t, "tx:0", res.RecipientOutpoint)
	require.EqualValues(t, 330, res.RecipientCarrierSat)
	require.Equal(t, root, res.TaprootAssetRoot)
	require.True(t, d.assetRequest.GetExistingOnly())
	require.Equal(t, "k-1", d.assetRequest.GetIdempotencyKey())

	customRes, err := c.SendAssetOORWithCustomInputs(
		t.Context(), assetRef, 250, make([]byte, 32),
		[]CustomOORInput{{
			Outpoint:                  "tx:0",
			VTXOPolicyTemplate:        []byte("pol"),
			SpendPath:                 []byte("path"),
			AmountSat:                 330,
			PkScript:                  []byte{0x51},
			TaprootAssetRoot:          root,
			TaprootAssetRef:           assetRef,
			TaprootAssetAmount:        250,
			TaprootAssetSealedPackage: []byte("pkg"),
		}}, "claim-1",
	)
	require.NoError(t, err)
	require.Equal(t, "sess-1", customRes.SessionID)
	require.False(t, customRes.Failed)
	require.Equal(t, []string{"tx:0"}, customRes.SpentOutpoints)
	require.Len(t, d.assetRequest.GetCustomInputs(), 1)
	ci := d.assetRequest.GetCustomInputs()[0]
	require.Equal(t, root, ci.GetTaprootAssetRoot())
	require.Equal(t, assetRef, ci.GetTaprootAssetRef())
	require.EqualValues(t, 250, ci.GetTaprootAssetAmount())
	require.Equal(t, []byte("pkg"), ci.GetTaprootAssetSealedPackage())

	// Older daemon that ignores custom_inputs (omitting or mismatching
	// spent_outpoints) must fail closed.
	d.assetResponse.SpentOutpoints = nil
	_, err = c.SendAssetOORWithCustomInputs(
		t.Context(), assetRef, 250, make([]byte, 32), []CustomOORInput{
			{Outpoint: "tx:0"},
		}, "claim-2",
	)
	require.ErrorContains(t, err, "do not match requested")

	// Failed pre-PONR replay surfaces Failed + FailedBeforePONR.
	d.assetResponse = &waverpc.SendAssetOORResponse{
		Status:           "failed",
		SessionId:        "sess-dead",
		FailedBeforePonr: true,
	}
	failedRes, err := c.SendAssetOORWithCustomInputs(
		t.Context(), assetRef, 250, make([]byte, 32), []CustomOORInput{
			{Outpoint: "tx:0"},
		}, "claim-3",
	)
	require.NoError(t, err)
	require.True(t, failedRes.Failed)
	require.True(t, failedRes.FailedBeforePONR)
	require.Equal(t, "sess-dead", failedRes.SessionID)

	// Readiness check succeeds when daemon reports Ready=true and fails
	// when unimplemented or not ready.
	require.NoError(
		t,
		c.CheckInArkAssetSwapReadiness(
			t.Context(), assetRef,
		),
	)
	require.Equal(t, assetRef, d.readinessRequest.GetAssetRef())
	d.readinessErr = status.Error(codes.Unimplemented, "old daemon")
	require.Error(t, c.CheckInArkAssetSwapReadiness(t.Context(), assetRef))
}
