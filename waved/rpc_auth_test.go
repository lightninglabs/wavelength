package waved

import (
	"testing"

	btcrpcserver "github.com/btcsuite/btcwallet/rpc/rpcserver"
	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	"github.com/lightninglabs/wavelength/rpc/swapclientrpc"
	"github.com/lightninglabs/wavelength/rpc/wavewalletrpc"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"gopkg.in/macaroon-bakery.v2/bakery"
)

// TestWavedRPCPermissionsMapsReadMethods verifies read-only methods require
// the read permission.
func TestWavedRPCPermissionsMapsReadMethods(t *testing.T) {
	t.Parallel()

	for _, fullMethod := range []string{
		waverpc.DaemonService_GetInfo_FullMethodName,
		waverpc.DaemonService_ListTransactions_FullMethodName,
		waverpc.DaemonService_WatchRounds_FullMethodName,
		waverpc.DaemonService_EstimateFee_FullMethodName,
		waverpc.DaemonService_GetBalance_FullMethodName,
		waverpc.MacaroonService_ListPermissions_FullMethodName,
		arkchannelrpc.ArkChannelService_GetChannel_FullMethodName,
		arkchannelrpc.ArkChannelService_ListChannels_FullMethodName,
	} {
		ops, ok := wavedRPCPermissions[fullMethod]
		require.True(t, ok, fullMethod)
		require.Equal(
			t, []string{"read"}, opActions(
				ops,
			),
			fullMethod,
		)
	}
}

// TestWavedRPCPermissionsMapsMutatingMethods verifies mutating methods
// require the write permission even when their names could look query-shaped.
func TestWavedRPCPermissionsMapsMutatingMethods(t *testing.T) {
	t.Parallel()

	fullDaemonMethod := func(method string) string {
		return "/" + waverpc.DaemonService_ServiceDesc.ServiceName +
			"/" + method
	}
	arkChannelService :=
		arkchannelrpc.ArkChannelService_ServiceDesc.ServiceName
	fullArkChannelMethod := func(method string) string {
		return "/" + arkChannelService + "/" + method
	}

	for _, fullMethod := range []string{
		waverpc.DaemonService_GenSeed_FullMethodName,
		waverpc.DaemonService_UnlockWallet_FullMethodName,
		waverpc.DaemonService_ReceiveAuthKey_FullMethodName,
		waverpc.DaemonService_RefreshVTXOs_FullMethodName,
		waverpc.DaemonService_SignReceiveAuthMessage_FullMethodName,
		waverpc.DaemonService_SignOutSwapHtlcAck_FullMethodName,
		wavewalletrpc.WalletService_RecvOnActiveChannel_FullMethodName,
		fullArkChannelMethod("PromoteVTXO"),
		fullArkChannelMethod("PayLightningInvoice"),
		fullArkChannelMethod("MaterializeAndForceClose"),
		fullArkChannelMethod("RefreshChannel"),
		fullArkChannelMethod("SetAutomaticChannel"),
		fullDaemonMethod("SubmitForfeitParticipantSignatures"),
	} {
		ops, ok := wavedRPCPermissions[fullMethod]
		require.True(t, ok, fullMethod)
		require.Equal(
			t, []string{"write"}, opActions(
				ops,
			),
			fullMethod,
		)
	}
}

// TestRemovedChannelPaymentPermissions denies removed demo payment paths even
// to callers with otherwise valid channel permissions.
func TestRemovedChannelPaymentPermissions(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"SendPayment", "ReceivePayment"} {
		fullMethod := "/arkchannelrpc.ArkChannelService/" + method
		require.NotContains(t, wavedRPCPermissions, fullMethod)
	}
}

// TestExitExportRequiresWritePermission protects executable signed ancestry
// from read-only observers even though export does not mutate wallet state.
func TestExitExportRequiresWritePermission(t *testing.T) {
	t.Parallel()
	for _, method := range []string{
		wavewalletrpc.WalletService_ExportExit_FullMethodName,
		wavewalletrpc.WalletService_ExportExits_FullMethodName,
	} {
		ops, ok := wavedRPCPermissions[method]
		require.True(t, ok)
		require.Equal(
			t, []bakery.Op{
				{Entity: entityOnChain, Action: "write"},
			},
			ops,
		)
	}
}

// TestExitBatchRequiresWritePermission prevents read-only batch admission.
func TestExitBatchRequiresWritePermission(t *testing.T) {
	t.Parallel()
	for _, method := range []string{
		wavewalletrpc.WalletService_ExitBatch_FullMethodName,
		wavewalletrpc.WalletService_SubmitExitBatch_FullMethodName,
		wavewalletrpc.WalletService_ResolveExitBatch_FullMethodName,
	} {
		ops, ok := wavedRPCPermissions[method]
		require.True(t, ok, method)
		require.Equal(
			t, []bakery.Op{
				{Entity: entityOnChain, Action: "write"},
			},
			ops,
			method,
		)
	}
}

// TestWalletRefreshRequiresVTXOWritePermission checks the wallet-layer
// Refresh carries the same permission as the RefreshVTXOs it proxies, so it
// cannot become a way around a macaroon that may not spend VTXOs.
func TestWalletRefreshRequiresVTXOWritePermission(t *testing.T) {
	t.Parallel()

	daemonMethod := waverpc.DaemonService_RefreshVTXOs_FullMethodName
	walletMethod := wavewalletrpc.WalletService_Refresh_FullMethodName
	daemonOps, ok := wavedRPCPermissions[daemonMethod]
	require.True(t, ok)
	walletOps, ok := wavedRPCPermissions[walletMethod]
	require.True(t, ok)
	require.Equal(
		t, []bakery.Op{
			{Entity: entityVTXO, Action: "write"},
		},
		walletOps,
	)
	require.Equal(t, daemonOps, walletOps)
}

// TestWavedRPCPermissionsProtectsMacaroonBaking verifies only the dedicated
// generate operation authorizes credential creation.
func TestWavedRPCPermissionsProtectsMacaroonBaking(t *testing.T) {
	t.Parallel()

	fullMethod := waverpc.MacaroonService_BakeMacaroon_FullMethodName
	ops, ok := wavedRPCPermissions[fullMethod]
	require.True(t, ok, fullMethod)
	require.Equal(t, []bakery.Op{{
		Entity: entityMacaroon,
		Action: "generate",
	}}, ops)
}

// TestWavedRPCPermissionsCoversBtcwallet verifies btcwallet's public RPC
// surface is fully covered by the daemon's fail-closed permission map.
func TestWavedRPCPermissionsCoversBtcwallet(t *testing.T) {
	t.Parallel()

	grpcServer := grpc.NewServer()
	t.Cleanup(grpcServer.Stop)

	btcrpcserver.StartVersionService(grpcServer)
	btcwalletrpc.RegisterWalletServiceServer(
		grpcServer, &btcwalletrpc.UnimplementedWalletServiceServer{},
	)

	permissions, err := registeredRPCPermissions(grpcServer)
	require.NoError(t, err)

	for _, fullMethod := range []string{
		"/walletrpc.WalletService/TransactionNotifications",
		"/walletrpc.WalletService/SpentnessNotifications",
		"/walletrpc.WalletService/AccountNotifications",
	} {
		ops, ok := permissions[fullMethod]
		require.True(t, ok, fullMethod)
		require.Equal(t, []string{"read"}, opActions(ops), fullMethod)
	}
}

// TestWavedRPCPermissionsUseGranularEntities verifies the permission map is
// sliced into multiple logical entities rather than a single all-or-nothing
// entity, and that every method names a known entity.
func TestWavedRPCPermissionsUseGranularEntities(t *testing.T) {
	t.Parallel()

	known := make(map[string]struct{}, len(wavedEntities))
	for _, entity := range wavedEntities {
		known[entity] = struct{}{}
	}

	seen := make(map[string]struct{})
	for fullMethod, ops := range wavedRPCPermissions {
		require.NotEmpty(t, ops, fullMethod)
		for _, op := range ops {
			_, ok := known[op.Entity]
			require.True(
				t, ok, "%s: unknown entity %q", fullMethod,
				op.Entity,
			)
			seen[op.Entity] = struct{}{}
		}
	}

	// The whole point of the taxonomy: more than one entity is in use, so
	// least-privilege macaroons are possible.
	require.Greater(t, len(seen), 1)
}

// TestWavedRPCPermissionsEntityMapping pins a representative method from each
// domain to its expected entity so a careless remap is caught.
func TestWavedRPCPermissionsEntityMapping(t *testing.T) {
	t.Parallel()

	fullDaemonMethod := func(method string) string {
		return "/" + waverpc.DaemonService_ServiceDesc.ServiceName +
			"/" + method
	}

	cases := map[string]string{
		fullDaemonMethod("GetInfo"):          entityInfo,
		fullDaemonMethod("ListVTXOs"):        entityVTXO,
		fullDaemonMethod("SendVTXO"):         entityVTXO,
		fullDaemonMethod("NewAddress"):       entityAddress,
		fullDaemonMethod("Board"):            entityOnChain,
		fullDaemonMethod("SendOnChain"):      entityOnChain,
		fullDaemonMethod("SendOOR"):          entityOOR,
		fullDaemonMethod("SendAssetOOR"):     entityOOR,
		fullDaemonMethod("JoinNextRound"):    entityRound,
		fullDaemonMethod("EstimateFee"):      entityFees,
		fullDaemonMethod("ArmVHTLCRecovery"): entityRecovery,
		fullDaemonMethod("ListTransactions"): entityActivity,
	}

	for fullMethod, entity := range cases {
		ops, ok := wavedRPCPermissions[fullMethod]
		require.True(t, ok, fullMethod)
		require.Len(t, ops, 1, fullMethod)
		require.Equal(t, entity, ops[0].Entity, fullMethod)
	}
}

// TestWavedReadOnlyPermissions verifies the read-only permission set is one
// read op per entity, authorizes every read method, and authorizes no mutating
// method.
func TestWavedReadOnlyPermissions(t *testing.T) {
	t.Parallel()

	readOnly := wavedReadOnlyPermissions()

	// The set must be exactly one read op per entity.
	require.Len(t, readOnly, len(wavedEntities))
	granted := make(map[bakery.Op]struct{}, len(readOnly))
	for _, op := range readOnly {
		require.Equal(t, "read", op.Action, op.Entity)
		granted[op] = struct{}{}
	}
	require.Len(t, granted, len(wavedEntities))

	// Every read method's ops must be granted; no write method's ops may be
	// granted. This is what makes the token strictly read-only.
	for fullMethod, ops := range wavedRPCPermissions {
		allRead := true
		for _, op := range ops {
			if op.Action != "read" {
				allRead = false
			}
		}

		for _, op := range ops {
			_, ok := granted[op]
			if allRead {
				require.True(
					t, ok, "%s: %v not granted", fullMethod,
					op,
				)
			} else if op.Action != "read" {
				require.False(
					t, ok, "%s: %v granted to read-only "+
						"token", fullMethod, op,
				)
			}
		}
	}
}

// TestWavedRPCPermissionsCoverDaemonServices registers every service the
// swapruntime/wavewalletrpc daemon serves and asserts the permission map covers
// all their methods, via the exact check the startup validator runs. Without
// this, an RPC added without a grant only fails when the daemon refuses to
// boot, not in CI.
func TestWavedRPCPermissionsCoverDaemonServices(t *testing.T) {
	t.Parallel()

	grpcServer := grpc.NewServer()
	t.Cleanup(grpcServer.Stop)

	waverpc.RegisterDaemonServiceServer(
		grpcServer, &waverpc.UnimplementedDaemonServiceServer{},
	)
	waverpc.RegisterMacaroonServiceServer(
		grpcServer, &waverpc.UnimplementedMacaroonServiceServer{},
	)
	arkchannelrpc.RegisterArkChannelServiceServer(
		grpcServer,
		&arkchannelrpc.UnimplementedArkChannelServiceServer{},
	)
	swapclientrpc.RegisterSwapClientServiceServer(
		grpcServer,
		&swapclientrpc.UnimplementedSwapClientServiceServer{},
	)
	wavewalletrpc.RegisterWalletServiceServer(
		grpcServer, &wavewalletrpc.UnimplementedWalletServiceServer{},
	)
	wavewalletrpc.RegisterWalletInspectionServiceServer(
		grpcServer,
		&wavewalletrpc.UnimplementedWalletInspectionServiceServer{},
	)

	_, err := registeredRPCPermissions(grpcServer)
	require.NoError(
		t, err, "every registered method needs a macaroon permission",
	)
}

// opActions extracts macaroon action strings for assertions.
func opActions(ops []bakery.Op) []string {
	actions := make([]string, 0, len(ops))
	for _, op := range ops {
		actions = append(actions, op.Action)
	}

	return actions
}
