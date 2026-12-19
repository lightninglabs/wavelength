package waved

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/lightninglabs/wavelength/unroll"
	"github.com/lightninglabs/wavelength/vhtlcrecovery"
	"github.com/lightninglabs/wavelength/vhtlcrecovery/coordinator"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestArmVHTLCRecoveryRequiresRequestID verifies that the RPC boundary rejects
// a missing idempotency key before the request can reach durable storage.
func TestArmVHTLCRecoveryRequiresRequestID(t *testing.T) {
	t.Parallel()

	walletReady := make(chan struct{})
	close(walletReady)

	rpcServer := &RPCServer{
		server: &Server{
			walletReady:   walletReady,
			vhtlcRecovery: &coordinator.Service{},
		},
	}

	_, err := rpcServer.ArmVHTLCRecovery(
		context.Background(), &waverpc.ArmVHTLCRecoveryRequest{},
	)
	require.Error(t, err)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Contains(t, status.Convert(err).Message(), "request_id")
}

// TestCancelVHTLCRecoveryMissingIsIdempotent verifies stale swap metadata can
// cancel a recovery row that disappeared with a local database reset without
// wedging the swap FSM behind a permanent NotFound.
func TestCancelVHTLCRecoveryMissingIsIdempotent(t *testing.T) {
	t.Parallel()

	walletReady := make(chan struct{})
	close(walletReady)

	recoveryService, err := coordinator.NewService(
		coordinator.ServiceConfig{
			Store:  missingRecoveryStore{},
			Unroll: noopUnrollRegistry{},
			Exiter: noopUnrollRegistry{},
		},
	)
	require.NoError(t, err)

	rpcServer := &RPCServer{
		server: &Server{
			walletReady:   walletReady,
			vhtlcRecovery: recoveryService,
		},
	}

	resp, err := rpcServer.CancelVHTLCRecovery(
		context.Background(), &waverpc.CancelVHTLCRecoveryRequest{
			RecoveryId: "missing-recovery",
			Reason:     "cooperative settlement observed",
		},
	)
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Nil(t, resp.GetStatus())
}

// TestRecoveryPolicyTemplateRoundTrip verifies that recovery target
// materialization can reconstruct the semantic vHTLC policy needed by custom
// refresh from the durable recovery tuple.
func TestRecoveryPolicyTemplateRoundTrip(t *testing.T) {
	t.Parallel()

	policy, preimage, senderPriv, receiverPriv, serverPriv :=
		testVHTLCPolicyFixture(t)
	expected, err := policy.Template.Encode()
	require.NoError(t, err)

	pkScript, err := policy.PkScript()
	require.NoError(t, err)

	preimageHash := preimage.Hash()
	got, err := recoveryPolicyTemplate(vhtlcrecovery.RecoveryJob{
		SenderPubkey: cloneRPCBytes(
			senderPriv.PubKey().SerializeCompressed(),
		),
		ReceiverPubkey: cloneRPCBytes(
			receiverPriv.PubKey().SerializeCompressed(),
		),
		ServerPubkey: cloneRPCBytes(
			serverPriv.PubKey().SerializeCompressed(),
		),
		RefundLocktime:                       144,
		UnilateralClaimDelay:                 10,
		UnilateralRefundDelay:                20,
		UnilateralRefundWithoutReceiverDelay: 30,
		PreimageHash:                         preimageHash[:],
	}, pkScript)
	require.NoError(t, err)
	require.Equal(t, expected, got)
}

// TestArmVHTLCRecoveryAssetMetadataAndExitDestination verifies validation of
// optional Taproot Asset fields on ArmVHTLCRecoveryRequest, exit-destination
// enforcement for both materialized and remote unmaterialized asset vHTLCs,
// and echoing of asset fields on VHTLCRecoveryStatus.
func TestArmVHTLCRecoveryAssetMetadataAndExitDestination(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)
	ref, err := tapsdk.ParseAssetRef(f.assetRef)
	require.NoError(t, err)

	vtxoStore, _, _, _, _ := newSendOORTestStores(t)
	store := &recordingRecoveryStore{
		jobs: make(map[string]vhtlcrecovery.RecoveryJob),
	}
	service, err := coordinator.NewService(coordinator.ServiceConfig{
		Store:  store,
		Unroll: noopUnrollRegistry{},
		Exiter: noopUnrollRegistry{},
	})
	require.NoError(t, err)

	walletReady := make(chan struct{})
	close(walletReady)

	rpcServer := &RPCServer{
		server: &Server{
			walletReady:   walletReady,
			vhtlcRecovery: service,
			vtxoStore:     vtxoStore,
			cfg: &Config{
				Assets: &AssetsConfig{
					Enabled: true,
				},
			},
			assetClient: &fakeV2AddrDecoder{
				backend: f.backend,
			},
			assetJournal: f.journal,
		},
	}

	assetRoot := f.leafHash
	remoteOutpoint := wire.OutPoint{
		Hash: chainhash.Hash{
			0x11,
			0x22,
		},
		Index: 1,
	}
	baseReq := func() *waverpc.ArmVHTLCRecoveryRequest {
		return &waverpc.ArmVHTLCRecoveryRequest{
			RequestId:    "req-asset-vhtlc",
			SwapId:       []byte("swap-1"),
			Direction:    rpcDirectionReceive,
			Action:       rpcActionClaim,
			VtxoOutpoint: remoteOutpoint.String(),
		}
	}

	invalidCases := []struct {
		name   string
		mutate func(*waverpc.ArmVHTLCRecoveryRequest)
	}{
		{
			name: "short root",
			mutate: func(r *waverpc.ArmVHTLCRecoveryRequest) {
				r.TaprootAssetRoot = bytes.Repeat(
					[]byte{0x01}, 31,
				)
				r.TaprootAssetRef = f.assetRef
				r.TaprootAssetAmount = 100
			},
		},
		{
			name: "long root",
			mutate: func(r *waverpc.ArmVHTLCRecoveryRequest) {
				r.TaprootAssetRoot = bytes.Repeat(
					[]byte{0x01}, 33,
				)
				r.TaprootAssetRef = f.assetRef
				r.TaprootAssetAmount = 100
			},
		},
		{
			name: "zero root",
			mutate: func(r *waverpc.ArmVHTLCRecoveryRequest) {
				r.TaprootAssetRoot = make(
					[]byte, chainhash.HashSize,
				)
				r.TaprootAssetRef = f.assetRef
				r.TaprootAssetAmount = 100
			},
		},
		{
			name: "root without ref and amount",
			mutate: func(r *waverpc.ArmVHTLCRecoveryRequest) {
				r.TaprootAssetRoot = assetRoot[:]
			},
		},
		{
			name: "root without amount",
			mutate: func(r *waverpc.ArmVHTLCRecoveryRequest) {
				r.TaprootAssetRoot = assetRoot[:]
				r.TaprootAssetRef = f.assetRef
			},
		},
		{
			name: "ref without root",
			mutate: func(r *waverpc.ArmVHTLCRecoveryRequest) {
				r.TaprootAssetRef = f.assetRef
				r.TaprootAssetAmount = 100
			},
		},
		{
			name: "amount without root",
			mutate: func(r *waverpc.ArmVHTLCRecoveryRequest) {
				r.TaprootAssetAmount = 100
			},
		},
		{
			name: "invalid asset ref",
			mutate: func(r *waverpc.ArmVHTLCRecoveryRequest) {
				r.TaprootAssetRoot = assetRoot[:]
				r.TaprootAssetRef = "not-a-valid-ref"
				r.TaprootAssetAmount = 100
			},
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			req := baseReq()
			tc.mutate(req)
			_, err := rpcServer.ArmVHTLCRecovery(ctx, req)
			require.Equal(
				t, codes.InvalidArgument, status.Code(err),
			)
		})
	}

	// Remote unmaterialized asset vHTLC (not in vtxoStore) is rejected when
	// no default exit address is configured.
	assetReq := baseReq()
	assetReq.TaprootAssetRoot = assetRoot[:]
	assetReq.TaprootAssetRef = f.assetRef
	assetReq.TaprootAssetAmount = 500
	_, err = rpcServer.ArmVHTLCRecovery(ctx, assetReq)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// Arming an asset vHTLC without an asset client or vtxoStore also fails
	// closed when no exit destination exists.
	minimalRPC := &RPCServer{
		server: &Server{
			walletReady:   walletReady,
			vhtlcRecovery: service,
		},
	}
	_, err = minimalRPC.ArmVHTLCRecovery(ctx, assetReq)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "Taproot Assets are not enabled")

	// A locally materialized asset VTXO without an exit destination stays
	// rejected even when the arm request omits asset fields.
	localOp := wire.OutPoint{Hash: chainhash.Hash{0x33, 0x44}, Index: 0}
	localRoot := assetRoot
	require.NoError(
		t,
		vtxoStore.SaveVTXO(
			ctx, &vtxo.Descriptor{
				Outpoint:                  localOp,
				Amount:                    btcutil.Amount(330),
				PolicyTemplate:            f.template,
				PkScript:                  f.pkScript,
				ClientKey:                 f.ownerKey,
				OperatorKey:               f.operatorKey,
				RoundID:                   "round-1",
				CommitmentTxID:            chainhash.Hash{0x99},
				BatchExpiry:               10_000,
				RelativeExpiry:            144,
				CreatedHeight:             100,
				Status:                    vtxo.VTXOStatusLive,
				TaprootAssetRoot:          &localRoot,
				TaprootAssetRef:           f.assetRef,
				TaprootAssetAmount:        500,
				TaprootAssetSealedPackage: []byte("sealed-pkg"),
			},
		),
	)
	// A locally materialized asset VTXO rejects a plain Bitcoin arm
	// request upfront with InvalidArgument.
	localReq := baseReq()
	localReq.RequestId = "req-local-asset-plain"
	localReq.VtxoOutpoint = localOp.String()
	_, err = rpcServer.ArmVHTLCRecovery(ctx, localReq)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// A locally materialized asset VTXO also rejects mismatched root,
	// amount, or ref upfront with InvalidArgument.
	wrongRoot := assetRoot
	wrongRoot[0] ^= 0xff
	mismatchRootReq := baseReq()
	mismatchRootReq.RequestId = "req-local-asset-wrong-root"
	mismatchRootReq.VtxoOutpoint = localOp.String()
	mismatchRootReq.TaprootAssetRoot = wrongRoot[:]
	mismatchRootReq.TaprootAssetRef = f.assetRef
	mismatchRootReq.TaprootAssetAmount = 500
	_, err = rpcServer.ArmVHTLCRecovery(ctx, mismatchRootReq)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	mismatchAmtReq := baseReq()
	mismatchAmtReq.RequestId = "req-local-asset-wrong-amt"
	mismatchAmtReq.VtxoOutpoint = localOp.String()
	mismatchAmtReq.TaprootAssetRoot = assetRoot[:]
	mismatchAmtReq.TaprootAssetRef = f.assetRef
	mismatchAmtReq.TaprootAssetAmount = 999
	_, err = rpcServer.ArmVHTLCRecovery(ctx, mismatchAmtReq)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// An asset arm request over a stored plain Bitcoin VTXO is rejected
	// upfront with InvalidArgument.
	btcOp := wire.OutPoint{Hash: chainhash.Hash{0x55, 0x66}, Index: 0}
	require.NoError(
		t,
		vtxoStore.SaveVTXO(
			ctx, &vtxo.Descriptor{
				Outpoint:       btcOp,
				Amount:         btcutil.Amount(1_000),
				PolicyTemplate: f.template,
				PkScript:       f.pkScript,
				ClientKey:      f.ownerKey,
				OperatorKey:    f.operatorKey,
				RoundID:        "round-1",
				CommitmentTxID: chainhash.Hash{0x98},
				BatchExpiry:    10_000,
				RelativeExpiry: 144,
				CreatedHeight:  100,
				Status:         vtxo.VTXOStatusLive,
			},
		),
	)
	assetOverBTCReq := baseReq()
	assetOverBTCReq.RequestId = "req-asset-over-btc"
	assetOverBTCReq.VtxoOutpoint = btcOp.String()
	assetOverBTCReq.TaprootAssetRoot = assetRoot[:]
	assetOverBTCReq.TaprootAssetRef = f.assetRef
	assetOverBTCReq.TaprootAssetAmount = 500
	_, err = rpcServer.ArmVHTLCRecovery(ctx, assetOverBTCReq)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Plain Bitcoin vHTLC succeeds without any default exit address and
	// echoes empty asset fields.
	plainReq := baseReq()
	plainReq.RequestId = "req-plain-vhtlc"
	plainResp, err := rpcServer.ArmVHTLCRecovery(ctx, plainReq)
	require.NoError(t, err)
	require.Empty(t, plainResp.GetStatus().GetTaprootAssetRoot())
	require.Empty(t, plainResp.GetStatus().GetTaprootAssetRef())
	require.Zero(t, plainResp.GetStatus().GetTaprootAssetAmount())

	// Configure a reusable V2 default exit address; arming the remote
	// unmaterialized asset vHTLC now succeeds and echoes all three fields.
	defaultDest := "taprt1qdefaultreusablev2dest"
	f.backend.decoded[defaultDest] = &tapsdk.Address{
		Encoded:          defaultDest,
		AssetRef:         ref,
		Amount:           0,
		ProofCourierAddr: testCourierAddr,
		AddressVersion:   tapsdk.AddressVersionV2,
	}
	rpcServer.server.cfg.Assets.DefaultExitAddresses = []string{defaultDest}

	// Non-canonical uppercase taproot_asset_ref is canonicalized on arm.
	parts := strings.SplitN(f.assetRef, ":", 2)
	if len(parts) == 2 {
		assetReq.TaprootAssetRef = parts[0] + ":" +
			strings.ToUpper(parts[1])
	}
	armedResp, err := rpcServer.ArmVHTLCRecovery(ctx, assetReq)
	require.NoError(t, err)
	require.True(t, armedResp.GetCreated())
	require.Equal(
		t, assetRoot[:], armedResp.GetStatus().GetTaprootAssetRoot(),
	)
	require.Equal(
		t, f.assetRef, armedResp.GetStatus().GetTaprootAssetRef(),
	)
	require.EqualValues(
		t, 500, armedResp.GetStatus().GetTaprootAssetAmount(),
	)

	statusResp, err := rpcServer.GetVHTLCRecoveryStatus(
		ctx, &waverpc.GetVHTLCRecoveryStatusRequest{
			RecoveryId: armedResp.GetRecoveryId(),
		},
	)
	require.NoError(t, err)
	require.True(t, statusResp.GetFound())
	require.Equal(
		t, assetRoot[:], statusResp.GetStatus().GetTaprootAssetRoot(),
	)
	require.Equal(
		t, f.assetRef, statusResp.GetStatus().GetTaprootAssetRef(),
	)
	require.EqualValues(
		t, 500, statusResp.GetStatus().GetTaprootAssetAmount(),
	)
}

type recordingRecoveryStore struct {
	missingRecoveryStore
	jobs map[string]vhtlcrecovery.RecoveryJob
}

func (s *recordingRecoveryStore) ArmRecovery(_ context.Context,
	job vhtlcrecovery.RecoveryJob) (*vhtlcrecovery.RecoveryJob, bool,
	error) {

	stored := job
	stored.ID = "rec-" + job.RequestID
	stored.State = vhtlcrecovery.StateArmed
	s.jobs[stored.ID] = stored

	return &stored, true, nil
}

func (s *recordingRecoveryStore) GetRecovery(_ context.Context, id string) (
	*vhtlcrecovery.RecoveryJob, error) {

	job, ok := s.jobs[id]
	if !ok {
		return nil, db.ErrVHTLCRecoveryJobNotFound
	}

	return &job, nil
}

type missingRecoveryStore struct{}

func (missingRecoveryStore) ArmRecovery(context.Context,
	vhtlcrecovery.RecoveryJob) (*vhtlcrecovery.RecoveryJob, bool, error) {

	return nil, false, errors.New("unexpected arm recovery")
}

func (missingRecoveryStore) GetRecovery(context.Context, string) (
	*vhtlcrecovery.RecoveryJob, error) {

	return nil, db.ErrVHTLCRecoveryJobNotFound
}

// GetRecoveryByRequestID models a missing indexed arm request.
func (missingRecoveryStore) GetRecoveryByRequestID(context.Context, string) (
	*vhtlcrecovery.RecoveryJob, error) {

	return nil, db.ErrVHTLCRecoveryJobNotFound
}

func (missingRecoveryStore) ListNonTerminalRecoveries(context.Context) (
	[]vhtlcrecovery.RecoveryJob, error) {

	return nil, errors.New("unexpected list non-terminal recoveries")
}

func (missingRecoveryStore) ListRecoveries(context.Context) (
	[]vhtlcrecovery.RecoveryJob, error) {

	return nil, errors.New("unexpected list recoveries")
}

func (missingRecoveryStore) EscalateRecovery(context.Context, string,
	[]byte) error {

	return errors.New("unexpected escalate recovery")
}

func (missingRecoveryStore) CancelRecovery(context.Context, string, string,
	[]byte) error {

	return errors.New("unexpected cancel recovery")
}

func (missingRecoveryStore) CompleteRecovery(context.Context, string) error {
	return errors.New("unexpected complete recovery")
}

func (missingRecoveryStore) FailRecovery(context.Context, string, error) error {
	return errors.New("unexpected fail recovery")
}

type noopUnrollRegistry struct{}

func (noopUnrollRegistry) ForceExit(context.Context,
	actormsg.ForceUnrollRequest) error {

	return errors.New("unexpected force exit")
}

func (noopUnrollRegistry) GetStatus(context.Context, wire.OutPoint) (
	*unroll.GetStatusResp, error) {

	return nil, errors.New("unexpected get unroll status")
}
