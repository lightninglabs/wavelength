package waved

import (
	"context"
	"testing"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/baselib/actor"
	mailboxpb "github.com/lightninglabs/wavelength/mailbox/pb"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/serverconn"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestIncomingQueryErrorsLeaveSessionPending verifies that an operator error
// answer to either incoming OOR query is acked without driving the session.
// The transfer is already final at that point, so failing the session would
// hide a VTXO the wallet owns. The retry timer armed with the query owns both
// the re-query and the eventual give-up.
func TestIncomingQueryErrorsLeaveSessionPending(t *testing.T) {
	t.Parallel()

	sessionID := oor.SessionID{0x11, 0x22, 0x33}

	queries := []struct {
		method        string
		correlationID string
	}{{
		method: "ListVTXOsByScripts",
		correlationID: oor.IncomingMetadataCorrelationID(
			sessionID,
		),
	}, {
		method: "ListOORRecipientEventsByScript",
		correlationID: oor.IncomingResolveCorrelationID(
			sessionID, 7,
		),
	}}

	rpcCodes := []codes.Code{
		codes.ResourceExhausted, codes.Unavailable, codes.Internal,
		codes.Unauthenticated,
	}

	for _, query := range queries {
		for _, code := range rpcCodes {
			name := query.method + "/" + code.String()
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				assertQueryErrorNotRouted(
					t, sessionID, query.method,
					query.correlationID, code,
				)
			})
		}
	}
}

// assertQueryErrorNotRouted dispatches one indexer error answer through the OOR
// routes and requires that it is acked without reaching the OOR registry.
func assertQueryErrorNotRouted(t *testing.T, sessionID oor.SessionID, method,
	correlationID string, code codes.Code) {

	t.Helper()

	system := actor.NewActorSystem()
	t.Cleanup(func() {
		require.NoError(t, system.Shutdown(context.Background()))
	})

	// Stand in for the OOR registry, which receives every event the route
	// does not consume.
	driven := make(chan oor.OORDurableMsg, 2)
	record := func(_ context.Context,
		msg oor.OORDurableMsg) fn.Result[oor.ActorResp] {

		driven <- msg

		return fn.Ok[oor.ActorResp](&oor.DriveEventResponse{})
	}
	registry := actor.RegisterWithSystem(
		system, "oor-registry", oor.NewServiceKey(),
		actor.NewFunctionBehavior(record),
	)

	srv := &Server{
		cfg: DefaultConfig(),
		log: btclog.Disabled,
	}
	router := serverconn.NewEventRouter(system)
	srv.registerOOREventRoutes(router)

	const service = "arkrpc.IndexerService"
	dispatch := router.AsDispatcherMap()[mailboxrpc.ServiceMethod{
		Service: service,
		Method:  method,
	}]
	require.NotNil(t, dispatch)

	err := dispatch(t.Context(), &mailboxpb.Envelope{
		Headers: mailboxrpc.EncodeErrorHeaders(
			status.Error(code, "not now"),
		),
		Rpc: &mailboxpb.RpcMeta{
			Kind:          mailboxpb.RpcMeta_KIND_RESPONSE,
			Service:       service,
			Method:        method,
			CorrelationId: correlationID,
		},
	})
	require.NoError(t, err)

	// The registry mailbox is FIFO, so once this marker is answered any
	// event the route sent has been recorded ahead of it.
	marker := &oor.ResumeSessionRequest{SessionID: sessionID}
	_, err = registry.Ask(t.Context(), marker).Await(t.Context()).Unpack()
	require.NoError(t, err)
	require.Same(t, marker, <-driven)
}
