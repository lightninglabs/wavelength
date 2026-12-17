//go:build mobile && wavewalletrpc && swapruntime

package mobile

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/lightninglabs/wavelength/rpc/wavewalletrpc"
	"github.com/lightninglabs/wavelength/sdk/wavewalletdk"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

// refreshWalletServer is a fake wallet service. It remembers every Refresh
// request and how long the caller gave it to answer, and replies with
// whatever resp or err the test set up.
type refreshWalletServer struct {
	wavewalletrpc.UnimplementedWalletServiceServer

	requests  []*wavewalletrpc.RefreshRequest
	deadlines []time.Duration
	resp      *wavewalletrpc.RefreshResponse
	err       error
}

// Refresh records the request and sends back the canned answer.
//
// gRPC passes the caller's time limit along with the request, so we can see
// on this side whether the facade set one. We store the time left, or zero
// if there was no limit.
func (s *refreshWalletServer) Refresh(ctx context.Context,
	req *wavewalletrpc.RefreshRequest) (*wavewalletrpc.RefreshResponse,
	error) {

	var remaining time.Duration
	if deadline, ok := ctx.Deadline(); ok {
		remaining = time.Until(deadline)
	}
	s.requests = append(s.requests, req)
	s.deadlines = append(s.deadlines, remaining)
	if s.err != nil {
		return nil, s.err
	}

	return s.resp, nil
}

// startRefreshClient runs srv on an in-memory connection and makes it the
// wallet the mobile package talks to. That way Refresh goes through the real
// SDK client and its error handling, not a shortcut.
func startRefreshClient(t *testing.T, srv *refreshWalletServer) {
	t.Helper()
	resetMobileState(t)

	lis := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	wavewalletrpc.RegisterWalletServiceServer(server, srv)
	go func() {
		_ = server.Serve(lis)
	}()
	t.Cleanup(server.Stop)

	dialer := func(ctx context.Context, _ string) (net.Conn, error) {
		return lis.DialContext(ctx)
	}
	cfg := wavewalletdk.ConnectConfig{
		Address:  "passthrough:///bufnet",
		Insecure: true,
		DialOptions: []grpc.DialOption{
			grpc.WithContextDialer(dialer),
		},
	}
	connect := func(ctx, _ context.Context) (*wavewalletdk.Client, error) {
		return wavewalletdk.Connect(ctx, cfg)
	}
	require.NoError(t, startEmbedded(connect))
}

// TestRefreshDryRunReturnsFeePreview checks the first half of the usual
// flow. A dry run with no outpoints should ask the wallet about every VTXO
// it can refresh, and the fee should come back in the JSON field names the
// bindings use.
func TestRefreshDryRunReturnsFeePreview(t *testing.T) {
	srv := &refreshWalletServer{
		resp: &wavewalletrpc.RefreshResponse{
			QueuedOutpoints: []string{
				"a:0",
				"b:1",
			},
			DryRun: true,
			FeeEstimate: &wavewalletrpc.RefreshFeeEstimate{
				EstimatedTotalFeeSat: proto.Int64(1234),
			},
		},
	}
	startRefreshClient(t, srv)

	raw, err := Refresh([]byte(`{"DryRun":true}`))
	require.NoError(t, err)

	require.Len(t, srv.requests, 1)
	require.True(t, srv.requests[0].GetDryRun())
	require.Empty(t, srv.requests[0].GetOutpoints())
	require.JSONEq(t, `{
		"QueuedOutpoints":["a:0","b:1"],
		"DryRun":true,
		"FeeEstimate":{
			"TotalFeeSat":1234,
			"FreeRefreshEligible":false,
			"EstimateError":""
		}
	}`, string(raw))
}

// TestRefreshForwardsOutpoints checks the second half. The outpoints the
// host names should reach the wallet as they are. If the fee could not be
// worked out, the total should come back as null, not 0, so nobody mistakes
// it for a free refresh.
func TestRefreshForwardsOutpoints(t *testing.T) {
	srv := &refreshWalletServer{
		resp: &wavewalletrpc.RefreshResponse{
			QueuedOutpoints: []string{
				"c:2",
			},
			FeeEstimate: &wavewalletrpc.RefreshFeeEstimate{
				EstimateError: "quotes unavailable",
			},
		},
	}
	startRefreshClient(t, srv)

	raw, err := Refresh([]byte(`{"Outpoints":["c:2","d:3"]}`))
	require.NoError(t, err)

	require.Len(t, srv.requests, 1)
	require.False(t, srv.requests[0].GetDryRun())
	require.Equal(t, []string{"c:2", "d:3"}, srv.requests[0].GetOutpoints())
	require.JSONEq(t, `{
		"QueuedOutpoints":["c:2"],
		"DryRun":false,
		"FeeEstimate":{
			"TotalFeeSat":null,
			"FreeRefreshEligible":false,
			"EstimateError":"quotes unavailable"
		}
	}`, string(raw))
}

// TestRefreshDeadlineFollowsDryRun checks the time limits. A dry run only
// reads, so it should get the 10 second read limit. A real refresh has to
// wait for a round, so it should get no limit at all.
func TestRefreshDeadlineFollowsDryRun(t *testing.T) {
	srv := &refreshWalletServer{
		resp: &wavewalletrpc.RefreshResponse{},
	}
	startRefreshClient(t, srv)

	_, err := Refresh([]byte(`{"DryRun":true}`))
	require.NoError(t, err)
	_, err = Refresh([]byte(`{"Outpoints":["a:0"]}`))
	require.NoError(t, err)

	require.Len(t, srv.deadlines, 2)

	// The server reads the time left a moment after the call starts, so it
	// is a bit under 10 seconds. Anything at or under 5 seconds means the
	// limit got shorter, and anything over 10 means it got longer.
	require.LessOrEqual(t, srv.deadlines[0], defaultReadTimeout)
	require.Greater(t, srv.deadlines[0], defaultReadTimeout/2)
	require.Zero(t, srv.deadlines[1])
}

// TestRefreshRejectsMalformedRequest checks that a request we cannot read
// is turned away here, before the wallet service ever sees it.
func TestRefreshRejectsMalformedRequest(t *testing.T) {
	srv := &refreshWalletServer{
		resp: &wavewalletrpc.RefreshResponse{},
	}
	startRefreshClient(t, srv)

	for name, body := range map[string]string{
		"bad json":         `{"DryRun":`,
		"outpoints string": `{"Outpoints":"a:0"}`,
		"dry run string":   `{"DryRun":"yes"}`,
	} {
		raw, err := Refresh([]byte(body))
		require.ErrorContains(t, err, "decode request", name)
		require.Nil(t, raw, name)
	}
	require.Empty(t, srv.requests)
}

// TestRefreshFailsWhenNotStarted checks that calling Refresh before the
// wallet starts gives a clear "not started" error rather than a crash.
func TestRefreshFailsWhenNotStarted(t *testing.T) {
	resetMobileState(t)

	raw, err := Refresh([]byte(`{"DryRun":true}`))
	require.ErrorContains(t, err, "not started")
	require.Nil(t, raw)
}

// TestRefreshReturnsWalletNotReady checks that when the wallet is locked,
// the host gets the wallet's own "not ready" error back unchanged, so it can
// tell the user to unlock it.
func TestRefreshReturnsWalletNotReady(t *testing.T) {
	srv := &refreshWalletServer{
		err: waverpc.WalletNotReadyStateError(
			"wallet is not ready",
			waverpc.WalletNotReadyStateLocked,
		),
	}
	startRefreshClient(t, srv)

	raw, err := Refresh(nil)
	require.Nil(t, raw)
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.True(t, waverpc.IsWalletNotReadyError(err))

	require.Len(t, srv.requests, 1)
	require.False(t, srv.requests[0].GetDryRun())
	require.Empty(t, srv.requests[0].GetOutpoints())
}
