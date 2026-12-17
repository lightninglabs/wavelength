package swaps

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/lightninglabs/wavelength/swaprpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type testSwapServiceClient struct {
	swaprpc.SwapServiceClient

	info             *swaprpc.GetInfoResponse
	infoErr          error
	infoCalls        int
	authorizeErr     error
	authorizeReply   *swaprpc.AuthorizeInSwapRefundResponse
	recoveryInfo     *swaprpc.GetSwapRecoveryInfoResponse
	recoveryInfoErr  error
	ackErr           error
	signForfeitResp  *swaprpc.SignInSwapForfeitResponse
	signForfeitErr   error
	submitForfeitErr error
	lastAckReq       *swaprpc.AcknowledgeOutSwapHtlcRequest
	lastSignReq      *swaprpc.SignInSwapForfeitRequest
	lastSubmitSigReq *swaprpc.SubmitOutSwapForfeitSignatureRequest
	listCreditReqs   []*swaprpc.ListCreditsRequest
}

// GetInfo records every discovery attempt so a disabled server cannot
// silently turn one channel operation into a retry loop.
func (c *testSwapServiceClient) GetInfo(context.Context,
	*swaprpc.GetInfoRequest, ...grpc.CallOption) (*swaprpc.GetInfoResponse,
	error) {

	c.infoCalls++

	return c.info, c.infoErr
}

// TestChannelDiscovery checks the distinction between an explicit server
// setting, a missing method and a failed request on both transports.
func TestChannelDiscovery(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		rest bool
		code codes.Code
		want codes.Code
		text string
	}{
		{
			name: "disabled", want: codes.FailedPrecondition,
			text: "Ark channels are disabled on the swap server",
		},
		{
			name: "missing grpc method", code: codes.Unimplemented,
			want: codes.FailedPrecondition,
			text: "supports GetInfo",
		},
		{
			name: "missing rest route", rest: true,
			code: codes.NotFound, want: codes.FailedPrecondition,
			text: "supports GetInfo",
		},
		{
			name: "offline", code: codes.Unavailable,
			want: codes.Unavailable, text: "transport failure",
		},
		{
			name: "unauthorized", code: codes.PermissionDenied,
			want: codes.PermissionDenied, text: "transport failure",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			peer := &testSwapServiceClient{
				info: &swaprpc.GetInfoResponse{},
				infoErr: status.Error(
					test.code, "transport failure",
				),
			}
			conn := newSwapServerConn(peer)
			conn.isREST = test.rest
			client := NewSwapClient(conn, nil, nil, nil)
			client.SetArkChannelPaymentBridge(
				&testArkChannelPaymentBridge{}, true,
			)

			// Reject before creating a route or invoice.
			session, err := client.StartReceiveViaArkChannel(
				t.Context(), 1_000,
			)
			require.Nil(t, session)
			require.Equal(t, test.want, status.Code(err))
			require.ErrorContains(t, err, test.text)
			require.Equal(t, 1, peer.infoCalls)

			// A new user request observes a newly enabled hub.
			peer.infoErr = nil
			peer.info.ArkChannelsEnabled = true
			require.NoError(t, client.CheckArkChannels(t.Context()))
			require.Equal(t, 2, peer.infoCalls)
		})
	}
}

// TestChannelDiscoveryNetwork rejects an enabled hub on a different
// chain before requesting a route and accepts a matching network.
func TestChannelDiscoveryNetwork(t *testing.T) {
	t.Parallel()

	peer := &testSwapServiceClient{
		info: &swaprpc.GetInfoResponse{
			ArkChannelsEnabled: true,
			Network:            "testnet3",
		},
	}
	client := NewSwapClient(newSwapServerConn(peer), nil, nil, nil)
	client.SetChainParams(&chaincfg.RegressionNetParams)
	client.SetArkChannelPaymentBridge(&testArkChannelPaymentBridge{}, true)

	session, err := client.StartReceiveViaArkChannel(t.Context(), 1_000)
	require.Nil(t, session)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "testnet3")
	require.ErrorContains(t, err, "regtest")
	require.Equal(t, 1, peer.infoCalls)

	peer.info.Network = "regtest"
	require.NoError(t, client.CheckArkChannels(t.Context()))
	peer.info.Network = ""
	require.NoError(t, client.CheckArkChannels(t.Context()))
}

func (c *testSwapServiceClient) AuthorizeInSwapRefund(context.Context,
	*swaprpc.AuthorizeInSwapRefundRequest, ...grpc.CallOption) (
	*swaprpc.AuthorizeInSwapRefundResponse, error) {

	return c.authorizeReply, c.authorizeErr
}

// GetSwapRecoveryInfo returns the peer capability advertisement.
func (c *testSwapServiceClient) GetSwapRecoveryInfo(context.Context,
	*swaprpc.GetSwapRecoveryInfoRequest, ...grpc.CallOption) (
	*swaprpc.GetSwapRecoveryInfoResponse, error) {

	return c.recoveryInfo, c.recoveryInfoErr
}

// TestRefundPayoutCapabilityRequiresPeerAdvertisement keeps old and
// unavailable peers from being selected for the two-signature request.
func TestRefundPayoutCapabilityRequiresPeerAdvertisement(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		advertise bool
		peerErr   error
		rest      bool
		want      bool
		wantErr   bool
	}{
		{
			name:      "advertised",
			advertise: true,
			want:      true,
		},
		{
			name: "not advertised",
		},
		{name: "old grpc peer", peerErr: status.Error(
			codes.Unimplemented, "no discovery",
		)},
		{name: "old rest peer", rest: true, peerErr: status.Error(
			codes.NotFound, "no route",
		)},
		{name: "discovery unavailable", peerErr: status.Error(
			codes.Unavailable, "offline",
		), wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			info := &swaprpc.GetSwapRecoveryInfoResponse{
				SupportsRefundPayout: test.advertise,
			}
			client := &testSwapServiceClient{
				recoveryInfo:    info,
				recoveryInfoErr: test.peerErr,
			}
			conn := newSwapServerConn(client)
			conn.isREST = test.rest
			supported, err := conn.SupportsRefundPayout(
				t.Context(),
			)
			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, test.want, supported)
		})
	}
}

func (c *testSwapServiceClient) AcknowledgeOutSwapHtlc(_ context.Context,
	req *swaprpc.AcknowledgeOutSwapHtlcRequest, _ ...grpc.CallOption) (
	*swaprpc.AcknowledgeOutSwapHtlcResponse, error) {

	c.lastAckReq = req

	return nil, c.ackErr
}

func (c *testSwapServiceClient) SignInSwapForfeit(_ context.Context,
	req *swaprpc.SignInSwapForfeitRequest, _ ...grpc.CallOption) (
	*swaprpc.SignInSwapForfeitResponse, error) {

	c.lastSignReq = req
	if c.signForfeitErr != nil {
		return nil, c.signForfeitErr
	}

	return c.signForfeitResp, nil
}

func (c *testSwapServiceClient) SubmitOutSwapForfeitSignature(_ context.Context,
	req *swaprpc.SubmitOutSwapForfeitSignatureRequest,
	_ ...grpc.CallOption) (*swaprpc.SubmitOutSwapForfeitSignatureResponse,
	error) {

	c.lastSubmitSigReq = req
	if c.submitForfeitErr != nil {
		return nil, c.submitForfeitErr
	}

	return &swaprpc.SubmitOutSwapForfeitSignatureResponse{}, nil
}

// ListCredits records account-scoped requests for authorization assertions.
func (c *testSwapServiceClient) ListCredits(_ context.Context,
	req *swaprpc.ListCreditsRequest, _ ...grpc.CallOption) (
	*swaprpc.ListCreditsResponse, error) {

	c.listCreditReqs = append(c.listCreditReqs, req)

	return &swaprpc.ListCreditsResponse{}, nil
}

func testForfeitSignaturePayload() *ForfeitSignaturePayload {
	return &ForfeitSignaturePayload{
		RequestID: []byte("request-id"),
		PaymentHash: lntypes.Hash{
			1,
			2,
			3,
		},
		VHTLCOutpoint:         "vhtlc:0",
		VHTLCAmountSat:        42_000,
		VHTLCPkScript:         []byte("vhtlc-pk-script"),
		VHTLCPolicyTemplate:   []byte("policy"),
		ForfeitSpendPath:      []byte("forfeit-path"),
		UnsignedForfeitTx:     []byte("unsigned-tx"),
		ConnectorOutpoint:     "connector:0",
		ConnectorAmountSat:    330,
		ConnectorPkScript:     []byte("connector-pk-script"),
		ServerForfeitPkScript: []byte("server-forfeit-pk-script"),
	}
}

// TestCreditAccountRPCRequiresSigner verifies an account-scoped request never
// reaches the server when the transport has no wallet signer.
func TestCreditAccountRPCRequiresSigner(t *testing.T) {
	t.Parallel()

	client := &testSwapServiceClient{}
	conn := newSwapServerConn(client)
	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	_, err = conn.ListCredits(t.Context(), []byte{2, 3, 4}, 10)
	require.ErrorContains(
		t, err, "credit account authorization signer is required",
	)
	require.Empty(t, client.listCreditReqs)

	_, err = conn.RequestChannelID(
		t.Context(), privKey.PubKey(), lntypes.Hash{1},
		btcutil.Amount(1_000), 30, false, nil, nil,
	)
	require.ErrorContains(
		t, err, "credit account authorization signer is required",
	)
}

// TestCreditAccountRPCUsesFreshAuthorization verifies every account-scoped
// call carries a valid signature with a new nonce.
func TestCreditAccountRPCUsesFreshAuthorization(t *testing.T) {
	t.Parallel()

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	accountKey := privKey.PubKey().SerializeCompressed()
	fixedNow := time.Unix(1_800_000_000, 0)
	nonceBytes := append(
		bytes.Repeat(
			[]byte{1}, 32,
		),
		bytes.Repeat([]byte{2}, 32)...,
	)

	client := &testSwapServiceClient{}
	conn := newSwapServerConn(client)
	conn.authNow = func() time.Time {
		return fixedNow
	}
	conn.authRand = bytes.NewReader(nonceBytes)
	conn.creditAccountSigner = func(_ context.Context, gotAccountKey []byte,
		requestDigest [32]byte, expiresAtUnix int64,
		nonce [creditAccountNonceSize]byte) (*schnorr.Signature,
		error) {

		require.Equal(t, accountKey, gotAccountKey)
		digest := swaprpc.CreditAccountAuthDigest(
			accountKey, requestDigest, expiresAtUnix, nonce[:],
		)

		return schnorr.Sign(privKey, digest[:])
	}

	for range 2 {
		_, err := conn.ListCredits(t.Context(), accountKey, 10)
		require.NoError(t, err)
	}
	require.Len(t, client.listCreditReqs, 2)

	for _, req := range client.listCreditReqs {
		auth := req.GetAccountAuthorization()
		require.NotNil(t, auth)
		require.Equal(
			t, fixedNow.Add(creditAccountAuthorizationTTL).Unix(),
			auth.GetExpiresAtUnix(),
		)

		requestDigest, gotAccount, err :=
			swaprpc.CreditAccountRequestDigest(req)
		require.NoError(t, err)
		require.Equal(t, accountKey, gotAccount)
		digest := swaprpc.CreditAccountAuthDigest(
			accountKey, requestDigest, auth.GetExpiresAtUnix(),
			auth.GetNonce(),
		)
		sig, err := schnorr.ParseSignature(auth.GetSignature())
		require.NoError(t, err)
		require.True(t, sig.Verify(digest[:], privKey.PubKey()))
	}
	require.NotEqual(
		t,
		client.listCreditReqs[0].GetAccountAuthorization().GetNonce(),
		client.listCreditReqs[1].GetAccountAuthorization().GetNonce(),
	)
}

// TestRouteHintPathsFromProto verifies alternative route-hint paths convert
// to the SDK shape with path and hop order preserved, and that empty or
// invalid paths are rejected with the offending path index.
func TestRouteHintPathsFromProto(t *testing.T) {
	t.Parallel()

	backendOnePriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	backendTwoPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	backendOneID := backendOnePriv.PubKey().SerializeCompressed()
	backendTwoID := backendTwoPriv.PubKey().SerializeCompressed()

	hintToChannel := func(nodeID []byte,
		channelID uint64) *swaprpc.RouteHint {

		return &swaprpc.RouteHint{
			NodeId:             nodeID,
			ChannelId:          channelID,
			FeeBaseMsat:        1,
			FeeProportionalPpm: 2,
			CltvExpiryDelta:    40,
		}
	}

	// Two alternative paths convert in order, the first carrying two
	// ordered hops.
	hintPaths, err := routeHintPathsFromProto([]*swaprpc.RouteHintPath{{
		Hops: []*swaprpc.RouteHint{
			hintToChannel(backendOneID, 21),
			hintToChannel(backendOneID, 42),
		},
	}, {
		Hops: []*swaprpc.RouteHint{
			hintToChannel(backendTwoID, 42),
		},
	}})
	require.NoError(t, err)
	require.Len(t, hintPaths, 2)
	require.Len(t, hintPaths[0], 2)
	require.Len(t, hintPaths[1], 1)
	require.Equal(t, uint64(21), hintPaths[0][0].ChannelID)
	require.Equal(t, uint64(42), hintPaths[0][1].ChannelID)
	require.Equal(t, backendTwoID, hintPaths[1][0].NodeID)

	// A path without hops is rejected with its index.
	_, err = routeHintPathsFromProto([]*swaprpc.RouteHintPath{{
		Hops: []*swaprpc.RouteHint{
			hintToChannel(backendOneID, 42),
		},
	}, {}})
	require.ErrorContains(t, err, "route hint path 1 is empty")

	// An invalid hint inside a path wraps the path and hop index. A zero
	// channel ID never routes, so it must be rejected at conversion time.
	_, err = routeHintPathsFromProto([]*swaprpc.RouteHintPath{{
		Hops: []*swaprpc.RouteHint{
			hintToChannel(backendOneID, 0),
		},
	}})
	require.ErrorContains(t, err, "route hint path 0")
	require.ErrorContains(t, err, "hop 0")

	// No paths at all convert to an empty list; the caller decides
	// whether that is fatal.
	hintPaths, err = routeHintPathsFromProto(nil)
	require.NoError(t, err)
	require.Empty(t, hintPaths)
}

// TestAuthorizeInSwapRefundPreservesStatusCode verifies the pay session can
// still distinguish retryable "not ready" authorization responses.
func TestAuthorizeInSwapRefundPreservesStatusCode(t *testing.T) {
	t.Parallel()

	conn := &GRPCSwapServerConn{
		client: &testSwapServiceClient{
			authorizeErr: status.Error(
				codes.FailedPrecondition, "refund unavailable",
			),
		},
	}

	_, err := conn.AuthorizeInSwapRefund(
		context.Background(), lntypes.Hash{}, "txid:0", 1, nil, nil,
		nil,
	)
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

// TestRefundPackageSeparatesSignatures pins the wire distinction between the
// receiver's checkpoint signature and its optional final-payout signature.
func TestRefundPackageSeparatesSignatures(t *testing.T) {
	t.Parallel()
	reply := &swaprpc.AuthorizeInSwapRefundResponse{
		Signature: &swaprpc.TaprootScriptSignature{
			Signature: []byte{
				1,
			},
		},
	}
	conn := GRPCSwapServerConn{client: &testSwapServiceClient{
		authorizeReply: reply,
	}}
	req := &swaprpc.AuthorizeInSwapRefundRequest{
		ArkPsbt: []byte{
			3,
		}, CheckpointPsbt: []byte{
			4,
		},
		RefundPubkey: []byte{
			5,
		}, OwnerProof: &swaprpc.SwapOwnerProof{},
	}
	_, err := conn.AuthorizeInSwapRefundPackage(t.Context(), req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	legacy, err := conn.AuthorizeInSwapRefund(
		t.Context(), lntypes.Hash{}, "source:0", 1, nil, nil,
		req.CheckpointPsbt,
	)
	require.NoError(t, err)
	require.Nil(t, legacy.PayoutSignature)
	reply.PayoutSignature = &swaprpc.TaprootScriptSignature{
		Signature: []byte{
			2,
		},
	}
	both, err := conn.AuthorizeInSwapRefundPackage(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, []byte{1}, both.Signature.Signature)
	require.NotNil(t, both.PayoutSignature)
	require.Equal(t, []byte{2}, both.PayoutSignature.Signature)
}

// TestAcknowledgeOutSwapHTLCPreservesStatusCode verifies the receive session
// can distinguish retryable or terminal server ACK failures by their original
// gRPC status code.
func TestAcknowledgeOutSwapHTLCPreservesStatusCode(t *testing.T) {
	t.Parallel()

	client := &testSwapServiceClient{
		ackErr: status.Error(codes.FailedPrecondition, "not ready"),
	}
	conn := &GRPCSwapServerConn{
		client: client,
	}

	pubkey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	ackSig, err := schnorr.Sign(pubkey, make([]byte, 32))
	require.NoError(t, err)

	hash := lntypes.Hash{1, 2, 3}
	err = conn.AcknowledgeOutSwapHTLC(
		context.Background(), hash, pubkey.PubKey(), ackSig,
	)
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, hash[:], client.lastAckReq.GetPaymentHash())
	require.Equal(
		t, pubkey.PubKey().SerializeCompressed(),
		client.lastAckReq.GetClientVhtlcPubkey(),
	)
	require.Equal(
		t, ackSig.Serialize(),
		client.lastAckReq.GetAcknowledgementSignature(),
	)
}

// TestAcknowledgeOutSwapHTLCRejectsMissingPubkey verifies malformed local
// state is rejected before an invalid request can reach the swap server.
func TestAcknowledgeOutSwapHTLCRejectsMissingPubkey(t *testing.T) {
	t.Parallel()

	client := &testSwapServiceClient{}
	conn := &GRPCSwapServerConn{
		client: client,
	}

	err := conn.AcknowledgeOutSwapHTLC(
		context.Background(), lntypes.Hash{}, nil, nil,
	)
	require.ErrorContains(t, err, "vHTLC pubkey must be provided")
	require.Nil(t, client.lastAckReq)
}

// TestAcknowledgeOutSwapHTLCRejectsMissingSignature verifies incomplete local
// acknowledgement state is rejected before sending the request.
func TestAcknowledgeOutSwapHTLCRejectsMissingSignature(t *testing.T) {
	t.Parallel()

	client := &testSwapServiceClient{}
	conn := &GRPCSwapServerConn{
		client: client,
	}
	pubkey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	err = conn.AcknowledgeOutSwapHTLC(
		context.Background(), lntypes.Hash{}, pubkey.PubKey(), nil,
	)
	require.ErrorContains(t, err, "signature must be provided")
	require.Nil(t, client.lastAckReq)
}

// TestSignInSwapForfeitMapsPayloadAndSignature verifies the in-swap refresh
// signing RPC preserves every field in the exact forfeit transcript and maps
// the participant signature back into the SDK shape.
func TestSignInSwapForfeitMapsPayloadAndSignature(t *testing.T) {
	t.Parallel()

	client := &testSwapServiceClient{
		signForfeitResp: &swaprpc.SignInSwapForfeitResponse{
			Signature: &swaprpc.ForfeitParticipantSignature{
				Pubkey:    []byte("server-key"),
				Signature: []byte("server-sig"),
			},
		},
	}
	conn := &GRPCSwapServerConn{
		client: client,
	}

	payload := testForfeitSignaturePayload()
	sig, err := conn.SignInSwapForfeit(t.Context(), payload)
	require.NoError(t, err)
	require.Equal(t, []byte("server-key"), sig.PubKey)
	require.Equal(t, []byte("server-sig"), sig.Signature)

	require.NotNil(t, client.lastSignReq)
	got := client.lastSignReq.GetPayload()
	require.Equal(t, payload.RequestID, got.GetRequestId())
	require.Equal(t, payload.PaymentHash[:], got.GetPaymentHash())
	require.Equal(t, payload.VHTLCOutpoint, got.GetVhtlcOutpoint())
	require.EqualValues(t, payload.VHTLCAmountSat, got.GetVhtlcAmountSat())
	require.Equal(t, payload.VHTLCPkScript, got.GetVhtlcPkScript())
	require.Equal(
		t, payload.VHTLCPolicyTemplate, got.GetVhtlcPolicyTemplate(),
	)
	require.Equal(t, payload.ForfeitSpendPath, got.GetForfeitSpendPath())
	require.Equal(t, payload.UnsignedForfeitTx, got.GetUnsignedForfeitTx())
	require.Equal(t, payload.ConnectorOutpoint, got.GetConnectorOutpoint())
	require.EqualValues(
		t, payload.ConnectorAmountSat, got.GetConnectorAmountSat(),
	)
	require.Equal(t, payload.ConnectorPkScript, got.GetConnectorPkScript())
	require.Equal(
		t, payload.ServerForfeitPkScript,
		got.GetServerForfeitPkScript(),
	)
}

// TestSubmitOutSwapForfeitSignatureMapsPayloadAndSignature verifies the
// receive-side refresh signature submission keeps the original forfeit
// transcript and participant signature intact.
func TestSubmitOutSwapForfeitSignatureMapsPayloadAndSignature(t *testing.T) {
	t.Parallel()

	client := &testSwapServiceClient{}
	conn := &GRPCSwapServerConn{
		client: client,
	}

	payload := testForfeitSignaturePayload()
	sig := &ForfeitParticipantSignature{
		PubKey:    []byte("receiver-key"),
		Signature: []byte("receiver-sig"),
	}

	err := conn.SubmitOutSwapForfeitSignature(t.Context(), payload, sig)
	require.NoError(t, err)

	require.NotNil(t, client.lastSubmitSigReq)
	gotPayload := client.lastSubmitSigReq.GetPayload()
	require.Equal(t, payload.RequestID, gotPayload.GetRequestId())
	require.Equal(t, payload.PaymentHash[:], gotPayload.GetPaymentHash())
	require.Equal(t, payload.VHTLCOutpoint, gotPayload.GetVhtlcOutpoint())

	gotSig := client.lastSubmitSigReq.GetSignature()
	require.Equal(t, sig.PubKey, gotSig.GetPubkey())
	require.Equal(t, sig.Signature, gotSig.GetSignature())
}

// TestSignInSwapForfeitPreservesStatusCode verifies retry decisions can inspect
// server-side forfeit signing errors.
func TestSignInSwapForfeitPreservesStatusCode(t *testing.T) {
	t.Parallel()

	conn := &GRPCSwapServerConn{
		client: &testSwapServiceClient{
			signForfeitErr: status.Error(
				codes.FailedPrecondition, "not ready",
			),
		},
	}

	_, err := conn.SignInSwapForfeit(
		t.Context(), testForfeitSignaturePayload(),
	)
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}
