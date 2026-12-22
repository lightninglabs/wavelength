package waved

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/embedded"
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
	// An asset arm must carry a vHTLC policy that composes an output
	// script, so every request takes the policy of a test vHTLC.
	policyJob, _, _, _ := newTestAssetVHTLCRecoveryJob(
		t, vhtlcrecovery.ActionClaim,
	)
	baseReq := func() *waverpc.ArmVHTLCRecoveryRequest {
		req := armRequestFromJob(policyJob)
		req.RequestId = "req-asset-vhtlc"
		req.SwapId = []byte("swap-1")
		req.Direction = rpcDirectionReceive
		req.VtxoOutpoint = remoteOutpoint.String()

		return req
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
	require.ErrorContains(t, err, "asset root mismatch")

	mismatchAmtReq := baseReq()
	mismatchAmtReq.RequestId = "req-local-asset-wrong-amt"
	mismatchAmtReq.VtxoOutpoint = localOp.String()
	mismatchAmtReq.TaprootAssetRoot = assetRoot[:]
	mismatchAmtReq.TaprootAssetRef = f.assetRef
	mismatchAmtReq.TaprootAssetAmount = 999
	_, err = rpcServer.ArmVHTLCRecovery(ctx, mismatchAmtReq)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "asset amount mismatch")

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
	require.ErrorContains(t, err, "plain Bitcoin VTXO")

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

// armRequestFromJob builds the arm request that carries a recovery job's
// vHTLC policy, outpoint and claim parameters.
func armRequestFromJob(
	job vhtlcrecovery.RecoveryJob) *waverpc.ArmVHTLCRecoveryRequest {

	return &waverpc.ArmVHTLCRecoveryRequest{
		RequestId:                            job.RequestID,
		SwapId:                               job.SwapID,
		Direction:                            rpcDirectionPay,
		Action:                               rpcActionClaim,
		VtxoOutpoint:                         job.VTXOOutpoint.String(),
		VtxoAmountSat:                        job.VTXOAmountSat,
		SenderPubkey:                         job.SenderPubkey,
		ReceiverPubkey:                       job.ReceiverPubkey,
		ServerPubkey:                         job.ServerPubkey,
		RefundLocktime:                       job.RefundLocktime,
		UnilateralClaimDelay:                 job.UnilateralClaimDelay,
		UnilateralRefundDelay:                job.UnilateralRefundDelay,
		UnilateralRefundWithoutReceiverDelay: job.UnilateralRefundWithoutReceiverDelay, //nolint:ll
		PreimageHash:                         job.PreimageHash,
		SignerKeyFamily:                      job.SignerKeyFamily,
		SignerKeyIndex:                       job.SignerKeyIndex,
		DestinationScript:                    job.DestinationScript,
		MaxFeeRateSatPerKw:                   job.MaxFeeRateSatPerKWeight, //nolint:ll
	}
}

// TestArmVHTLCRecoveryAssetScriptChecks checks the arm-time checks that need no
// operator lookup. An asset policy that cannot build its output script is
// refused, and, for a VTXO the wallet holds, so is one whose script differs
// from the held output, including an asset named for a plain Bitcoin VTXO. Each
// wrong arm would otherwise be stored, block the right one by idempotency, and
// fail only when recovery escalates.
func TestArmVHTLCRecoveryAssetScriptChecks(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	job, _, composedScript, plainScript := newTestAssetVHTLCRecoveryJob(
		t, vhtlcrecovery.ActionClaim,
	)

	walletReady := make(chan struct{})
	close(walletReady)
	store := &recordingRecoveryStore{
		jobs: make(map[string]vhtlcrecovery.RecoveryJob),
	}
	recoveryService, err := coordinator.NewService(
		coordinator.ServiceConfig{
			Store:  store,
			Unroll: noopUnrollRegistry{},
			Exiter: noopUnrollRegistry{},
		},
	)
	require.NoError(t, err)
	f := newDepositFixture(t)
	require.NoError(
		t,
		f.journal.Store(
			ctx, vtxoClaimDestPrefix+job.VTXOOutpoint.String(),
			[]byte(testExternalV2Dest),
		),
	)
	rpcServer := &RPCServer{server: &Server{
		cfg: &Config{
			Assets: &AssetsConfig{
				Enabled: true,
			},
		},
		walletReady:   walletReady,
		vhtlcRecovery: recoveryService,
		assetClient: &fakeV2AddrDecoder{
			backend: f.backend,
		},
		assetJournal: f.journal,
	}}

	assetReq := func() *waverpc.ArmVHTLCRecoveryRequest {
		req := armRequestFromJob(job)
		req.TaprootAssetRoot = job.TaprootAssetRoot[:]
		req.TaprootAssetRef = job.TaprootAssetRef
		req.TaprootAssetAmount = job.TaprootAssetAmount

		return req
	}

	// A policy that cannot build its script is refused for a vHTLC the
	// wallet does not hold.
	bad := assetReq()
	bad.PreimageHash = bad.PreimageHash[:10]
	_, err = rpcServer.ArmVHTLCRecovery(ctx, bad)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Empty(t, store.jobs)

	// A plain Bitcoin VTXO the wallet holds takes no asset.
	vtxoStore, _, _, _, _ := newSendOORTestStores(t)
	policy, err := recoveryPolicy(job)
	require.NoError(t, err)
	policyTemplate, err := policy.Template.Encode()
	require.NoError(t, err)
	serverKey, err := btcec.ParsePubKey(job.ServerPubkey)
	require.NoError(t, err)
	plain := &vtxo.Descriptor{
		Outpoint:       job.VTXOOutpoint,
		Amount:         1_000,
		PkScript:       plainScript,
		PolicyTemplate: policyTemplate,
		OperatorKey:    serverKey,
		ClientKey:      f.ownerKey,
		Status:         vtxo.VTXOStatusLive,
		RoundID:        "round-plain-vhtlc",
		CommitmentTxID: chainhash.Hash{
			0x66,
		},
		BatchExpiry:   1_000,
		CreatedHeight: 100,
	}
	require.NoError(t, vtxoStore.SaveVTXO(ctx, plain))
	rpcServer.server.vtxoStore = vtxoStore

	_, err = rpcServer.ArmVHTLCRecovery(ctx, assetReq())
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "plain Bitcoin VTXO")
	require.Empty(t, store.jobs)

	// A held asset VTXO whose script the request's policy does not
	// compose is refused, though its asset fields agree.
	otherOutpoint := job.VTXOOutpoint
	otherOutpoint.Index = 1
	require.NoError(
		t,
		f.journal.Store(
			ctx, vtxoClaimDestPrefix+otherOutpoint.String(),
			[]byte(testExternalV2Dest),
		),
	)
	asset := *plain
	asset.Outpoint = otherOutpoint
	asset.PkScript = composedScript
	asset.TaprootAssetRoot = job.TaprootAssetRoot
	asset.TaprootAssetRef = job.TaprootAssetRef
	asset.TaprootAssetAmount = job.TaprootAssetAmount
	asset.TaprootAssetSealedPackage = []byte{1}
	require.NoError(t, vtxoStore.SaveVTXO(ctx, &asset))

	wrongPolicy := assetReq()
	wrongPolicy.VtxoOutpoint = otherOutpoint.String()
	wrongPolicy.RefundLocktime++
	_, err = rpcServer.ArmVHTLCRecovery(ctx, wrongPolicy)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Empty(t, store.jobs)

	// The matching request is armed.
	good := assetReq()
	good.VtxoOutpoint = otherOutpoint.String()
	_, err = rpcServer.ArmVHTLCRecovery(ctx, good)
	require.NoError(t, err)
	require.Len(t, store.jobs, 1)
}

// TestCheckInArkAssetSwapReadiness verifies that CheckInArkAssetSwapReadiness
// fails closed when Taproot Assets are disabled or assets.defaultexitaddress
// does not cover the requested asset, and succeeds when configured.
func TestCheckInArkAssetSwapReadiness(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	var assetID tapsdk.AssetID
	assetID[0] = 0x33
	parsedRef := tapsdk.AssetRefFromAssetID(assetID)
	assetRef := parsedRef.String()

	walletReady := make(chan struct{})
	close(walletReady)

	// Assets disabled -> FailedPrecondition.
	srv := &Server{
		walletReady: walletReady,
		cfg:         &Config{},
	}
	rpcSrv := NewRPCServer(srv)
	_, err := rpcSrv.CheckInArkAssetSwapReadiness(
		ctx, &waverpc.CheckInArkAssetSwapReadinessRequest{
			AssetRef: assetRef,
		},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// Empty asset_ref -> InvalidArgument.
	_, err = rpcSrv.CheckInArkAssetSwapReadiness(
		ctx, &waverpc.CheckInArkAssetSwapReadinessRequest{},
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Assets enabled without defaultexitaddress -> FailedPrecondition.
	f := newDepositFixture(t)
	defaultDest := "taprt1qreadinessvalidv2"
	f.backend.decoded[defaultDest] = &tapsdk.Address{
		Encoded:          defaultDest,
		AssetRef:         parsedRef,
		Amount:           0,
		ProofCourierAddr: testCourierAddr,
		AddressVersion:   tapsdk.AddressVersionV2,
	}
	srv.assetClient = &fakeV2AddrDecoder{backend: f.backend}
	srv.embeddedAssets = &embedded.Client{}
	srv.assetJournal = f.journal
	srv.cfg.Assets = &AssetsConfig{Enabled: true}

	_, err = rpcSrv.CheckInArkAssetSwapReadiness(
		ctx, &waverpc.CheckInArkAssetSwapReadinessRequest{
			AssetRef: assetRef,
		},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// Default exit address configured for assetRef -> Ready=true.
	srv.cfg.Assets.DefaultExitAddresses = []string{defaultDest}
	resp, err := rpcSrv.CheckInArkAssetSwapReadiness(
		ctx, &waverpc.CheckInArkAssetSwapReadinessRequest{
			AssetRef: assetRef,
		},
	)
	require.NoError(t, err)
	require.True(t, resp.GetReady())
}
