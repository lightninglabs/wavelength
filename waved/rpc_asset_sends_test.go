package waved

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/embedded"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeAssetSender records sends as transfers of a fake backend.
type fakeAssetSender struct {
	backend *fakeSendBackend

	// sent are the requests the sender paid.
	sent []*tapsdk.SendAssetRequest

	// sendErr fails the next sends.
	sendErr error

	estimate    *embedded.SendEstimate
	estimateErr error
}

// SendAsset records a transfer that pays the recipient's amount and keeps
// 100 units of change.
func (f *fakeAssetSender) SendAsset(_ context.Context,
	req *tapsdk.SendAssetRequest) (*tapsdk.AssetTransfer, error) {

	if f.sendErr != nil {
		return nil, f.sendErr
	}
	f.sent = append(f.sent, req)

	amount, _ := req.Recipients[0].Amount()
	groupKey := tapsdk.PubKey{0x02, 0x07}
	transfer := &tapsdk.AssetTransfer{
		TransferTimestamp: int64(100 - len(f.sent)),
		AnchorTxid:        fmt.Sprintf("%064x", len(f.sent)),
		AnchorTxChainFees: 715,
		Label:             req.Label,
		Inputs: []tapsdk.TransferInput{{
			IssuanceID: tapsdk.AssetID{
				0x07,
			},
			GroupKey: &groupKey,
			Amount:   amount + 100,
		}},
		Outputs: []tapsdk.TransferOutput{{
			Amount: amount,
		}, {
			Amount:           100,
			ScriptKeyIsLocal: true,
		}},
	}
	f.backend.transfers = append(f.backend.transfers, transfer)

	return transfer, nil
}

// EstimateSend returns the scripted estimate.
func (f *fakeAssetSender) EstimateSend(context.Context,
	*tapsdk.SendAssetRequest) (*embedded.SendEstimate, error) {

	return f.estimate, f.estimateErr
}

// fakeSendBackend lists the transfers of a fake asset backend.
type fakeSendBackend struct {
	tapsdk.Client

	transfers []*tapsdk.AssetTransfer

	// addrs are the addresses of the wallet.
	addrs []*tapsdk.Address
}

// QueryAddrs returns the addresses of the wallet.
func (f *fakeSendBackend) QueryAddrs(context.Context, *tapsdk.AddressQuery) (
	[]*tapsdk.Address, error) {

	return f.addrs, nil
}

// ListTransfers returns the recorded transfers.
func (f *fakeSendBackend) ListTransfers(context.Context,
	*tapsdk.ListTransfersRequest) ([]*tapsdk.AssetTransfer, error) {

	return f.transfers, nil
}

// newAssetSendFixture returns an RPC server whose asset backend pays
// addresses through a fake sender.
func newAssetSendFixture() (*RPCServer, *fakeAssetSender) {
	backend := &fakeSendBackend{}
	sender := &fakeAssetSender{backend: backend}
	server := newAssetChainTestServer(nil)
	server.assetClient = backend
	server.assetSender = sender

	return &RPCServer{server: server}, sender
}

// testSendKey returns a public key that differs per seed.
func testSendKey(seed byte) tapsdk.PubKey {
	digest := sha256.Sum256([]byte{seed})
	_, pub := btcec.PrivKeyFromBytes(digest[:])

	var key tapsdk.PubKey
	copy(key[:], pub.SerializeCompressed())

	return key
}

// testSendAddress returns a regtest version 2 address that names amount
// units, or no amount for zero.
func testSendAddress(t *testing.T, amount uint64) string {
	t.Helper()

	return testSendAddressTo(t, amount, 2)
}

// testSendAddressTo returns a regtest version 2 address of the script key of
// a seed.
func testSendAddressTo(t *testing.T, amount uint64, seed byte) string {
	t.Helper()

	addr, err := tapsdk.EncodeAddress(&tapsdk.Address{
		AddressVersion:   tapsdk.AddressVersionV2,
		AssetVersion:     tapsdk.AssetVersionV1,
		AssetRef:         tapsdk.AssetRefFromGroupKey(testSendKey(1)),
		Amount:           amount,
		ScriptKey:        testSendKey(seed),
		InternalKey:      testSendKey(3),
		ProofCourierAddr: testCourierAddr,
	}, tapsdk.NetworkRegtest)
	require.NoError(t, err)

	return addr
}

// TestSendAsset pays an address once per request ID: a retry returns the
// send of the first call, and another address or amount under the same ID
// fails. The units sent leave the change out.
func TestSendAsset(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	rpcServer, sender := newAssetSendFixture()
	req := &waverpc.SendAssetRequest{
		RequestId:   "pay-1",
		Address:     testSendAddress(t, 0),
		Amount:      300,
		SatPerVbyte: 5,
	}

	sent, err := rpcServer.SendAsset(ctx, req)
	require.NoError(t, err)
	require.Len(t, sender.sent, 1)
	require.True(
		t, strings.HasPrefix(sender.sent[0].Label, "asset-send/"),
	)
	require.True(t, strings.HasSuffix(sender.sent[0].Label, "/pay-1"))
	require.EqualValues(t, 5, sender.sent[0].FeeRate.SatPerVByteCeil())
	require.Equal(t, "pay-1", sent.RequestId)
	require.EqualValues(t, 300, sent.Amount)
	require.EqualValues(t, 715, sent.ChainFeeSat)
	groupKey := tapsdk.PubKey{0x02, 0x07}
	require.Equal(
		t, tapsdk.AssetRefFromGroupKey(groupKey).String(),
		sent.AssetRef,
	)

	retried, err := rpcServer.SendAsset(ctx, req)
	require.NoError(t, err)
	require.Equal(t, sent.AnchorTxid, retried.AnchorTxid)
	require.Len(t, sender.sent, 1)

	req.Amount = 200
	_, err = rpcServer.SendAsset(ctx, req)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	req.Amount = 300
	req.Address = testSendAddressTo(t, 0, 4)
	_, err = rpcServer.SendAsset(ctx, req)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	require.Len(t, sender.sent, 1)

	// Another request ID pays again, and the sends list oldest first.
	req.RequestId = "pay-2"
	_, err = rpcServer.SendAsset(ctx, req)
	require.NoError(t, err)
	listed, err := rpcServer.ListAssetSends(
		ctx, &waverpc.ListAssetSendsRequest{},
	)
	require.NoError(t, err)
	require.Len(t, listed.Sends, 2)
	require.Equal(t, "pay-2", listed.Sends[0].RequestId)
	require.Equal(t, "pay-1", listed.Sends[1].RequestId)
}

// TestSendAssetRejects refuses a malformed send before it reaches the asset
// engine, and maps the engine's failures to statuses.
func TestSendAssetRejects(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	noAmount := testSendAddress(t, 0)
	fifty := testSendAddress(t, 50)
	v1, err := tapsdk.EncodeAddress(&tapsdk.Address{
		AddressVersion:   tapsdk.AddressVersionV1,
		AssetVersion:     tapsdk.AssetVersionV0,
		AssetRef:         tapsdk.AssetRefFromAssetID(tapsdk.AssetID{7}),
		Amount:           50,
		ScriptKey:        testSendKey(2),
		InternalKey:      testSendKey(3),
		ProofCourierAddr: testCourierAddr,
	}, tapsdk.NetworkRegtest)
	require.NoError(t, err)

	tests := []struct {
		name string
		req  *waverpc.SendAssetRequest
	}{{
		name: "no request ID",
		req: &waverpc.SendAssetRequest{
			Address: noAmount, Amount: 1,
		},
	}, {
		name: "long request ID",
		req: &waverpc.SendAssetRequest{
			RequestId: string(make([]byte, 65)),
			Address:   noAmount, Amount: 1,
		},
	}, {
		name: "no address",
		req: &waverpc.SendAssetRequest{
			RequestId: "a",
			Amount:    1,
		},
	}, {
		name: "undecodable address",
		req: &waverpc.SendAssetRequest{
			RequestId: "a", Address: "taprt1nope", Amount: 1,
		},
	}, {
		name: "no amount",
		req: &waverpc.SendAssetRequest{
			RequestId: "a", Address: noAmount,
		},
	}, {
		name: "version 1 address",
		req: &waverpc.SendAssetRequest{
			RequestId: "a", Address: v1, Amount: 50,
		},
	}, {
		name: "amount the address does not name",
		req: &waverpc.SendAssetRequest{
			RequestId: "a", Address: fifty, Amount: 60,
		},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rpcServer, sender := newAssetSendFixture()
			_, err := rpcServer.SendAsset(t.Context(), tc.req)
			require.Equal(
				t, codes.InvalidArgument, status.Code(err),
			)
			require.Empty(t, sender.sent)
		})
	}

	// An address that names its amount takes no other.
	rpcServer, sender := newAssetSendFixture()
	sent, err := rpcServer.SendAsset(ctx, &waverpc.SendAssetRequest{
		RequestId: "named", Address: fifty,
	})
	require.NoError(t, err)
	require.EqualValues(t, 50, sent.Amount)

	// A wallet that holds too little fails the precondition, and a
	// status of the engine passes through.
	req := &waverpc.SendAssetRequest{
		RequestId: "fails", Address: noAmount, Amount: 1,
	}
	sender.sendErr = fmt.Errorf("fund anchor transaction: %w",
		&anchorFundsError{
			needed:    2_000,
			available: 1_000,
			err:       errors.New("insufficient funds"),
		})
	_, err = rpcServer.SendAsset(ctx, req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "holds 1000 sat of the 2000 sat")

	sender.sendErr = status.Error(codes.Unavailable, "chain backend down")
	_, err = rpcServer.SendAsset(ctx, req)
	require.Equal(t, codes.Unavailable, status.Code(err))

	sender.sendErr = errors.New("unexpected")
	_, err = rpcServer.SendAsset(ctx, req)
	require.Equal(t, codes.Internal, status.Code(err))

	// An address of the wallet itself would keep every unit as change.
	own, ownSender := newAssetSendFixture()
	own.server.assetAddresses = true
	ownSender.backend.addrs = []*tapsdk.Address{{Encoded: noAmount}}
	_, err = own.SendAsset(ctx, &waverpc.SendAssetRequest{
		RequestId: "self", Address: noAmount, Amount: 1,
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = own.EstimateAssetSend(ctx, &waverpc.EstimateAssetSendRequest{
		Address: noAmount, Amount: 1,
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Empty(t, ownSender.sent)

	// A backend that pays no address refuses the calls.
	rpcServer.server.assetSender = nil
	_, err = rpcServer.SendAsset(ctx, req)
	require.Equal(t, codes.Unimplemented, status.Code(err))
	_, err = rpcServer.EstimateAssetSend(
		ctx, &waverpc.EstimateAssetSendRequest{
			Address: noAmount, Amount: 1,
		},
	)
	require.Equal(t, codes.Unimplemented, status.Code(err))
	_, err = rpcServer.ListAssetSends(
		ctx, &waverpc.ListAssetSendsRequest{},
	)
	require.Equal(t, codes.Unimplemented, status.Code(err))

	// A daemon without assets lists no send.
	rpcServer = &RPCServer{server: newAssetChainTestServer(nil)}
	listed, err := rpcServer.ListAssetSends(
		ctx, &waverpc.ListAssetSendsRequest{},
	)
	require.NoError(t, err)
	require.Empty(t, listed.Sends)
}

// TestEstimateAssetSend reports the engine's estimate of a send.
func TestEstimateAssetSend(t *testing.T) {
	t.Parallel()

	rpcServer, sender := newAssetSendFixture()
	feeRate, err := tapsdk.NewFeeRateSatPerVByte(4)
	require.NoError(t, err)
	sender.estimate = &embedded.SendEstimate{
		FeeRate:              feeRate,
		ChainFee:             1_432,
		RecipientAnchorValue: 1_000,
	}

	estimate, err := rpcServer.EstimateAssetSend(
		t.Context(), &waverpc.EstimateAssetSendRequest{
			Address: testSendAddress(t, 0), Amount: 25,
		},
	)
	require.NoError(t, err)
	require.Equal(t, &waverpc.AssetSendEstimate{
		SatPerVbyte:        4,
		ChainFeeSat:        1_432,
		RecipientAnchorSat: 1_000,
	}, estimate)
	require.Empty(t, sender.sent)
}
