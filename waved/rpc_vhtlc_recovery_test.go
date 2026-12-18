package waved

import (
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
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

// armRecoveryStore records the jobs armed through it and checks their asset
// metadata as the durable store does.
type armRecoveryStore struct {
	missingRecoveryStore

	armed []vhtlcrecovery.RecoveryJob
}

func (s *armRecoveryStore) ArmRecovery(_ context.Context,
	job vhtlcrecovery.RecoveryJob) (*vhtlcrecovery.RecoveryJob, bool,
	error) {

	if err := job.ValidateAssetMetadata(); err != nil {
		return nil, false, err
	}
	s.armed = append(s.armed, job)

	return &job, true, nil
}

// armRequestFromJob builds the public arm request for a recovery job, leaving
// out its asset fields.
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

// TestArmVHTLCRecoveryAssetVHTLC checks that ArmVHTLCRecovery arms an asset
// vHTLC as an asset job, from the request's asset fields or, when the request
// has none, from the wallet's record of the VTXO. Without the commitment root
// recovery targets the bare policy script, which the asset output never
// matches. An asset job needs assets enabled and an exit destination, since a
// vHTLC claim cannot wait for one, and request fields that contradict the
// wallet's record are refused.
func TestArmVHTLCRecoveryAssetVHTLC(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	job, _, composedScript, _ := newTestAssetVHTLCRecoveryJob(
		t, vhtlcrecovery.ActionClaim,
	)

	walletReady := make(chan struct{})
	close(walletReady)
	store := &armRecoveryStore{}
	recoveryService, err := coordinator.NewService(
		coordinator.ServiceConfig{
			Store:  store,
			Unroll: noopUnrollRegistry{},
			Exiter: noopUnrollRegistry{},
		},
	)
	require.NoError(t, err)
	rpcServer := &RPCServer{server: &Server{
		cfg: &Config{
			Assets: &AssetsConfig{
				Enabled: true,
			},
		},
		walletReady:   walletReady,
		vhtlcRecovery: recoveryService,
	}}

	// The caller names the asset of a vHTLC this wallet does not hold.
	assetReq := armRequestFromJob(job)
	assetReq.TaprootAssetRoot = job.TaprootAssetRoot[:]
	assetReq.TaprootAssetRef = job.TaprootAssetRef
	assetReq.TaprootAssetAmount = job.TaprootAssetAmount

	// Without the asset backend the job could never claim the asset.
	_, err = rpcServer.ArmVHTLCRecovery(ctx, assetReq)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// Nor without an exit destination for the asset.
	f := newDepositFixture(t)
	rpcServer.server.assetClient = &fakeV2AddrDecoder{backend: f.backend}
	rpcServer.server.assetJournal = f.journal
	_, err = rpcServer.ArmVHTLCRecovery(ctx, assetReq)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Empty(t, store.armed)

	require.NoError(
		t,
		f.journal.Store(
			ctx, vtxoClaimDestPrefix+job.VTXOOutpoint.String(),
			[]byte(testExternalV2Dest),
		),
	)
	_, err = rpcServer.ArmVHTLCRecovery(ctx, assetReq)
	require.NoError(t, err)
	require.Len(t, store.armed, 1)
	armed := store.armed[0]
	require.True(t, armed.IsAsset())
	require.Equal(t, *job.TaprootAssetRoot, *armed.TaprootAssetRoot)
	require.Equal(t, job.TaprootAssetRef, armed.TaprootAssetRef)
	require.Equal(t, job.TaprootAssetAmount, armed.TaprootAssetAmount)

	// The armed job finds the composed asset output.
	serverKey, err := btcec.ParsePubKey(job.ServerPubkey)
	require.NoError(t, err)
	meta := &vtxo.Descriptor{
		Outpoint:    job.VTXOOutpoint,
		Amount:      1_000,
		PkScript:    composedScript,
		OperatorKey: serverKey,
		Ancestry: []vtxo.Ancestry{
			{
				TreeDepth: 1,
			},
		},
		RoundID: "round-asset-vhtlc",
		CommitmentTxID: chainhash.Hash{
			0x66,
		},
		BatchExpiry:               1_000,
		CreatedHeight:             100,
		TaprootAssetRef:           job.TaprootAssetRef,
		TaprootAssetSealedPackage: []byte("sealed-ark-vhtlc-package"),
	}
	armed.ExitPolicyKind = job.ExitPolicyKind
	_, err = recoveryDescriptor(armed, meta)
	require.NoError(t, err)

	// A request with no asset fields for an asset VTXO this wallet holds
	// takes them from the wallet's record.
	vtxoStore, _, _, _, _ := newSendOORTestStores(t)
	policy, err := recoveryPolicy(job)
	require.NoError(t, err)
	policyTemplate, err := policy.Template.Encode()
	require.NoError(t, err)
	local := *meta
	local.PkScript = composedScript
	local.PolicyTemplate = policyTemplate
	local.Ancestry = nil
	local.ClientKey = f.ownerKey
	local.Status = vtxo.VTXOStatusLive
	local.TaprootAssetRoot = job.TaprootAssetRoot
	local.TaprootAssetAmount = job.TaprootAssetAmount
	require.NoError(t, vtxoStore.SaveVTXO(ctx, &local))
	rpcServer.server.vtxoStore = vtxoStore

	req := armRequestFromJob(job)
	req.RequestId = "req-local"
	_, err = rpcServer.ArmVHTLCRecovery(ctx, req)
	require.NoError(t, err)
	require.Len(t, store.armed, 2)
	armed = store.armed[1]
	require.True(t, armed.IsAsset())
	require.Equal(t, *job.TaprootAssetRoot, *armed.TaprootAssetRoot)
	require.Equal(t, job.TaprootAssetRef, armed.TaprootAssetRef)
	require.Equal(t, job.TaprootAssetAmount, armed.TaprootAssetAmount)

	// Asset fields that contradict the wallet's record are refused, since
	// a wrong arm would block the right one.
	otherRoot := chainhash.HashH([]byte("other-root"))
	for _, mutate := range []func(*waverpc.ArmVHTLCRecoveryRequest){
		func(r *waverpc.ArmVHTLCRecoveryRequest) {
			r.TaprootAssetRoot = otherRoot[:]
		},
		func(r *waverpc.ArmVHTLCRecoveryRequest) {
			r.TaprootAssetAmount++
		},
	} {
		bad := armRequestFromJob(job)
		bad.RequestId = "req-bad"
		bad.TaprootAssetRoot = job.TaprootAssetRoot[:]
		bad.TaprootAssetRef = job.TaprootAssetRef
		bad.TaprootAssetAmount = job.TaprootAssetAmount
		mutate(bad)
		_, err = rpcServer.ArmVHTLCRecovery(ctx, bad)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
	require.Len(t, store.armed, 2)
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
	store := &armRecoveryStore{}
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
	require.Empty(t, store.armed)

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
	require.Empty(t, store.armed)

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
	require.Empty(t, store.armed)

	// The matching request is armed.
	good := assetReq()
	good.VtxoOutpoint = otherOutpoint.String()
	_, err = rpcServer.ArmVHTLCRecovery(ctx, good)
	require.NoError(t, err)
	require.Len(t, store.armed, 1)
}
