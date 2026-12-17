package lnruntime

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errUnexpectedAuditFundingCall = errors.New("unexpected funding call")

type auditFundingBackend struct {
	NativeFundingBackend

	calls atomic.Int32
}

func (b *auditFundingBackend) ExpectedFundingOutput(lndfunding.PendingChanID) (
	*wire.TxOut, error) {

	b.calls.Add(1)

	return nil, errUnexpectedAuditFundingCall
}

func (b *auditFundingBackend) RegisterBacking(VirtualFunding) error {
	b.calls.Add(1)

	return errUnexpectedAuditFundingCall
}

func (b *auditFundingBackend) FundingFinalized(context.Context,
	arkchannel.Terms, arkchannel.Backing) (bool, error) {

	b.calls.Add(1)

	return false, errUnexpectedAuditFundingCall
}

func (b *auditFundingBackend) ChannelActive(context.Context, arkchannel.Terms,
	arkchannel.Backing) (bool, error) {

	b.calls.Add(1)

	return false, errUnexpectedAuditFundingCall
}

type auditFundingSigner struct {
	input.Signer

	calls atomic.Int32
}

func (s *auditFundingSigner) SignOutputRaw(tx *wire.MsgTx,
	desc *input.SignDescriptor) (input.Signature, error) {

	s.calls.Add(1)

	return s.Signer.SignOutputRaw(tx, desc)
}

type auditRecoveryManager struct {
	ChannelRecoveryManager

	calls atomic.Int32
}

func (m *auditRecoveryManager) InstallRecoveryPackage(context.Context,
	arkchannel.ID, arkchannel.Terms, arkchannel.VTXOBinding,
	arkchannel.RecoveryPackage) error {

	m.calls.Add(1)

	return errUnexpectedAuditFundingCall
}

type auditRecordStore struct {
	arkchannel.Store

	record arkchannel.Record
}

func (s *auditRecordStore) Get(_ context.Context, id arkchannel.ID) (
	arkchannel.Record, error) {

	if id != s.record.Snapshot.Terms.ID {
		return arkchannel.Record{}, arkchannel.ErrNotFound
	}

	return s.record, nil
}

// TestFundingPeerRPCRejectsUnboundChannel proves signing, backing installation,
// and recovery installation cannot run before a prepared OOR source is bound.
func TestFundingPeerRPCRejectsUnboundChannel(t *testing.T) {
	t.Parallel()

	record, _ := testExplicitFundingRecord(t)
	record.Snapshot.Source = nil
	record.Snapshot.Phase = arkchannel.PhaseRequested
	terms := record.Snapshot.Terms

	server, backend, signer, recovery := newAuditFundingRPCServer(
		t, record,
	)

	for _, test := range []struct {
		name string
		req  *arkchannelrpc.SyncFundingRequest
	}{
		{
			name: "sign backing",
			req: &arkchannelrpc.SyncFundingRequest{
				ChannelId: terms.ID[:],
				Step: &arkchannelrpc.SyncFundingRequest_SignBackingPsbt{ //nolint:ll
					SignBackingPsbt: []byte{
						1,
					},
				},
			},
		},
		{
			name: "install backing",
			req: &arkchannelrpc.SyncFundingRequest{
				ChannelId: terms.ID[:],
				Step: &arkchannelrpc.SyncFundingRequest_InstallBacking{ //nolint:ll
					InstallBacking: &arkchannelrpc.ChannelBacking{}, //nolint:ll
				},
			},
		},
		{
			name: "install recovery",
			req: &arkchannelrpc.SyncFundingRequest{
				ChannelId: terms.ID[:],
				Step: &arkchannelrpc.SyncFundingRequest_InstallRecovery{ //nolint:ll
					InstallRecovery: &arkchannelrpc.ChannelRecoveryPackage{}, //nolint:ll
				},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := server.SyncFunding(t.Context(), test.req)
			require.Equal(
				t, codes.FailedPrecondition, status.Code(err),
			)
			require.ErrorContains(
				t, err, "no bound prepared OOR source",
			)
		})
	}

	require.Zero(t, backend.calls.Load())
	require.Zero(t, signer.calls.Load())
	require.Zero(t, recovery.calls.Load())
}

func newAuditFundingRPCServer(t *testing.T, record arkchannel.Record) (
	*PeerRPCServer, *auditFundingBackend, *auditFundingSigner,
	*auditRecoveryManager) {

	t.Helper()

	coordinator, err := arkchannel.NewCoordinator(&auditRecordStore{
		record: record,
	})
	require.NoError(t, err)
	service, err := arkchannel.NewService(
		arkchannel.PartyHub, coordinator,
	)
	require.NoError(t, err)

	return newAuditFundingRPCServerWithService(t, record, service)
}

func newAuditFundingRPCServerWithService(t *testing.T, record arkchannel.Record,
	service *arkchannel.Service) (*PeerRPCServer, *auditFundingBackend,
	*auditFundingSigner, *auditRecoveryManager) {

	t.Helper()

	key := testIntentKey(t)
	backend := &auditFundingBackend{}
	signer := &auditFundingSigner{
		Signer: input.NewMockSigner([]*btcec.PrivateKey{key}, nil),
	}
	endpoint, err := NewNativeFundingEndpoint(
		arkchannel.PartyHub, backend, signer, keychain.KeyDescriptor{
			PubKey: key.PubKey(),
		}, service,
	)
	require.NoError(t, err)
	recovery := &auditRecoveryManager{}
	terms := record.Snapshot.Terms
	server, err := NewPeerRPCServer(PeerRPCServerConfig{
		RemoteNode: terms.ClientNodeKey,
		Info: FundingPeerInfo{
			HubNodeKey:       terms.HubNodeKey,
			HubArkKey:        terms.VTXO.HubArkKey,
			HubChannelKey:    terms.VTXO.HubChannelKey,
			ArkOperatorKey:   terms.VTXO.ArkOperatorKey,
			ChannelDelay:     terms.VTXO.ChannelDelay,
			FunderDelay:      terms.VTXO.FunderDelay,
			MinimumExitDelay: terms.VTXO.MinExitDelay,
		},
		Service:  service,
		Funding:  endpoint,
		Node:     &NativeNode{},
		Recovery: recovery,
	})
	require.NoError(t, err)

	return server, backend, signer, recovery
}

var _ NativeFundingBackend = (*auditFundingBackend)(nil)
var _ arkchannel.Store = (*auditRecordStore)(nil)

// TestFundingControlsRejectReplacedSigningArtifact proves the hub cannot
// sign a new native reservation after a backing was accepted durably.
func TestFundingControlsRejectReplacedSigningArtifact(t *testing.T) {
	t.Parallel()

	record, _ := testExplicitFundingRecord(t)
	terms := record.Snapshot.Terms
	record.Snapshot.Source = testIntentBinding(
		t, terms, terms.Capacity+1_000, 0,
	)
	tx := wire.NewMsgTx(2)
	tx.AddTxOut(
		&wire.TxOut{
			Value:    int64(terms.Capacity),
			PkScript: []byte{81},
		},
	)
	initial, err := psbt.NewFromUnsignedTx(tx.Copy())
	require.NoError(t, err)
	template, err := arkchannel.NewBackingTemplate(
		initial, terms, *record.Snapshot.Source,
	)
	require.NoError(t, err)
	record.Snapshot.Backing = &arkchannel.Backing{
		ChannelPoint: template.ChannelPoint(),
	}
	server, backend, signer, _ := newAuditFundingRPCServer(t, record)
	tx.TxOut[0].PkScript = []byte{82}
	packet, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	var raw bytes.Buffer
	require.NoError(t, packet.Serialize(&raw))
	req := &arkchannelrpc.SyncFundingRequest{
		ChannelId: terms.ID[:],
		Step: &arkchannelrpc.SyncFundingRequest_SignBackingPsbt{
			SignBackingPsbt: raw.Bytes(),
		},
	}
	_, err = server.SyncFunding(t.Context(), req)
	require.ErrorContains(t, err, "backing does not match channel FSM")
	require.True(t, fundingRPCErrorIsDefinitive(err))
	require.Zero(t, backend.calls.Load())
	require.Zero(t, signer.calls.Load())

	// An exact artifact replay still has to prove the original native
	// funding reservation; the FSM check must not bypass that binding.
	tx.TxOut[0].PkScript = []byte{81}
	packet, err = psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	raw.Reset()
	require.NoError(t, packet.Serialize(&raw))
	req.Step = &arkchannelrpc.SyncFundingRequest_SignBackingPsbt{
		SignBackingPsbt: raw.Bytes(),
	}
	_, err = server.SyncFunding(t.Context(), req)
	require.ErrorIs(t, err, errUnexpectedAuditFundingCall)
	require.False(t, fundingRPCErrorIsDefinitive(err))
	require.Equal(t, int32(1), backend.calls.Load())
	require.Zero(t, signer.calls.Load())
}

// TestFundingControlsRejectConflictingBacking proves the authenticated hub
// rejects a conflicting artifact before native mutation.
func TestFundingControlsRejectConflictingBacking(t *testing.T) {
	t.Parallel()

	record, _ := testExplicitFundingRecord(t)
	terms := record.Snapshot.Terms
	record.Snapshot.Source = testIntentBinding(
		t, terms, terms.Capacity+1_000, 0,
	)
	record.Snapshot.Backing = &arkchannel.Backing{
		Transaction: []byte{
			1,
		},
		ChannelPoint: wire.OutPoint{
			Hash: [32]byte{
				1,
			},
		},
	}
	server, backend, signer, _ := newAuditFundingRPCServer(t, record)
	req := &arkchannelrpc.SyncFundingRequest{
		ChannelId: terms.ID[:],
		Step: &arkchannelrpc.SyncFundingRequest_InstallBacking{
			InstallBacking: channelBackingToRPC(arkchannel.Backing{
				Transaction:  []byte{2},
				ChannelPoint: wire.OutPoint{Hash: [32]byte{2}},
			}),
		},
	}
	_, err := server.SyncFunding(t.Context(), req)
	require.ErrorContains(t, err, "backing does not match channel FSM")
	require.True(t, fundingRPCErrorIsDefinitive(err))
	require.Zero(t, backend.calls.Load())
	require.Zero(t, signer.calls.Load())
}

// TestFundingRPCRejections checks the exact status seen by a negotiator
// without treating arbitrary storage or signer errors as peer rejections.
func TestFundingRPCRejections(t *testing.T) {
	ctx := t.Context()
	record, _ := testExplicitFundingRecord(t)
	server, backend, signer, _ := newAuditFundingRPCServer(t, record)
	req := &arkchannelrpc.SyncFundingRequest{
		ChannelId: record.Snapshot.Terms.ID[:],
		Step: &arkchannelrpc.SyncFundingRequest_SignBackingPsbt{
			SignBackingPsbt: []byte{
				1,
			},
		},
	}
	_, err := server.SyncFunding(ctx, req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	other := *server
	other.cfg.RemoteNode = compressedIntentKey(testIntentKey(t))
	_, err = other.SyncFunding(ctx, req)
	require.Equal(t, codes.PermissionDenied, status.Code(err))

	req.ChannelId = make([]byte, 32)
	_, err = server.SyncFunding(ctx, req)
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Zero(t, backend.calls.Load())
	require.Zero(t, signer.calls.Load())
}

// TestFundingRPCOptionalServices checks a payment-only peer with a stored
// backing and a recovery request without a configured archive.
func TestFundingRPCOptionalServices(t *testing.T) {
	ctx := t.Context()
	terms, source, client, hub := statusPollChannel(t)
	backing := statusPollBacking(t, terms, source, client, hub)
	record := arkchannel.Record{Snapshot: arkchannel.Snapshot{
		Terms: terms, Source: &source, Backing: &backing,
		Phase: arkchannel.PhaseNegotiating,
	}}
	server, backend, _, _ := newAuditFundingRPCServer(t, record)
	limited, err := NewPeerRPCServer(PeerRPCServerConfig{
		RemoteNode: terms.ClientNodeKey, Service: server.cfg.Service,
	})
	require.NoError(t, err)
	_, err = limited.GetChannelState(
		ctx, &arkchannelrpc.GetChannelStateRequest{
			ChannelId: terms.ID[:],
		},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	req := &arkchannelrpc.SyncFundingRequest{
		ChannelId: terms.ID[:],
		Step:      &arkchannelrpc.SyncFundingRequest_InstallRecovery{},
	}
	_, err = limited.SyncFunding(ctx, req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	server.cfg.Recovery = nil
	_, err = server.SyncFunding(ctx, req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Zero(t, backend.calls.Load())
}
