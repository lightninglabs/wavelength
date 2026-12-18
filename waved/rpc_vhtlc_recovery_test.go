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
// matches.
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
		walletReady:   walletReady,
		vhtlcRecovery: recoveryService,
	}}

	// The caller names the asset the vHTLC carries.
	req := armRequestFromJob(job)
	req.TaprootAssetRoot = job.TaprootAssetRoot[:]
	req.TaprootAssetRef = job.TaprootAssetRef
	req.TaprootAssetAmount = job.TaprootAssetAmount
	_, err = rpcServer.ArmVHTLCRecovery(ctx, req)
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
		RoundID:                   "round-asset-vhtlc",
		CommitmentTxID:            chainhash.Hash{0x66},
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
	f := newDepositFixture(t)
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
	require.NoError(t, f.journal.Store(
		ctx, vtxoClaimDestPrefix+local.Outpoint.String(),
		[]byte(testExternalV2Dest),
	))
	rpcServer.server.vtxoStore = vtxoStore
	rpcServer.server.assetClient = &fakeV2AddrDecoder{backend: f.backend}
	rpcServer.server.assetJournal = f.journal

	req = armRequestFromJob(job)
	req.RequestId = "req-local"
	_, err = rpcServer.ArmVHTLCRecovery(ctx, req)
	require.NoError(t, err)
	require.Len(t, store.armed, 2)
	armed = store.armed[1]
	require.True(t, armed.IsAsset())
	require.Equal(t, *job.TaprootAssetRoot, *armed.TaprootAssetRoot)
	require.Equal(t, job.TaprootAssetRef, armed.TaprootAssetRef)
	require.Equal(t, job.TaprootAssetAmount, armed.TaprootAssetAmount)
}
