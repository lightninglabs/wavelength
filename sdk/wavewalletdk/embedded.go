package wavewalletdk

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/lightninglabs/wavelength/waved"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

const defaultBufConnSize = 1 << 20

// DefaultConfig returns a wavewalletdk config with waved defaults. Wallet
// payment methods are enabled only when built with wavewalletrpc and
// swapruntime.
func DefaultConfig() Config {
	cfg := waved.DefaultConfig()

	return Config{
		DataDir:              cfg.DataDir,
		Network:              cfg.Network,
		DebugLevel:           cfg.DebugLevel,
		ServerAddress:        cfg.Server.Host,
		ServerTransport:      Transport(cfg.Server.Transport),
		ServerTLSCertPath:    cfg.Server.TLSCertPath,
		ServerInsecure:       cfg.Server.Insecure,
		WalletType:           cfg.Wallet.Type,
		WalletEsploraURL:     cfg.Wallet.EsploraURL,
		WalletPasswordFile:   cfg.Wallet.PasswordFile,
		WalletPollInterval:   cfg.Wallet.PollInterval,
		WalletRecoveryWindow: cfg.Wallet.RecoveryWindow,
		WalletFeeURL:         cfg.Wallet.FeeURL,
		WalletBtcwalletBlockHeadersSource: cfg.Wallet.
			BtcwBlockSource,
		WalletBtcwalletFilterHeadersSource: cfg.Wallet.
			BtcwFilterSource,
		SwapServerAddress:      cfg.Swap.ServerAddress,
		ArkChannelsEnabled:     cfg.Swap.ArkChannelsEnabled,
		SwapNotificationIssuer: cfg.Swap.NotificationIssuer,
		SwapServerTransport:    Transport(cfg.Swap.ServerTransport),
		SwapServerTLSCertPath:  cfg.Swap.ServerTLSCertPath,
		SwapServerInsecure:     cfg.Swap.ServerInsecure,
		SwapDatabaseFileName:   cfg.Swap.DatabaseFileName,
		MaxOperatorFeeSat:      cfg.MaxOperatorFeeSat,
		MaxPaymentCLTV:         cfg.MaxPaymentCLTV,
		AutoRefreshFeeFloorSat: cfg.AutoRefreshFeeFloorSat,
		AutoRefreshFeeRatePPM:  cfg.AutoRefreshFeeRatePPM,
		SigningWorkers:         cfg.SigningWorkers,
		EagerRoundJoin:         cfg.EagerRoundJoin,
		DurableRoundRuntime:    cfg.DurableRoundRuntime,
		HostDrivenIngress:      cfg.HostDrivenIngress,
	}
}

// startOptions holds the resolved functional-option state for Start. Options
// are applied AFTER the convenience Config / DaemonConfig merge so they can
// override values that the merge or the build-tagged waved.DefaultConfig
// would otherwise leave in place.
type startOptions struct {
	disableEagerRoundJoin bool
	disableMaxPaymentCLTV bool
}

// Option mutates the embedded daemon configuration during Start. Functional
// options express knobs that cannot be modeled by Config's plain-bool
// enable-only fields, where "leave at zero" cannot be distinguished from
// "explicit false".
type Option func(*startOptions)

// WithEagerRoundJoinDisabled forces the embedded daemon's
// waved.Config.EagerRoundJoin to false, even when DefaultConfig or a
// caller-supplied DaemonConfig would otherwise set it true. This is the
// wavewalletdk-side knob for hosts that need the batched (operator-driven)
// round-join semantics under the wavewalletrpc build, where DefaultConfig
// flips the default to true for wallet-shaped UX.
func WithEagerRoundJoinDisabled() Option {
	return func(o *startOptions) {
		o.disableEagerRoundJoin = true
	}
}

// WithMaxPaymentCLTVDisabled forces automatic maintenance to omit the
// Lightning payment lifetime reserve. It provides an explicit zero for hosts
// whose plain Config value would otherwise defer to the daemon default.
func WithMaxPaymentCLTVDisabled() Option {
	return func(o *startOptions) {
		o.disableMaxPaymentCLTV = true
	}
}

// resolveDaemonConfig merges the wavewalletdk convenience Config onto a
// waved.Config, runs the swap-runtime + wavewalletrpc registrars, and applies
// functional options. It is the pure (no I/O, no bufconn) slice of Start so
// option semantics can be unit-tested without booting a daemon. Options apply
// AFTER the merge and the registrars so they win over the build-tag default
// seeded by waved.DefaultConfig and any value carried on a caller-owned
// DaemonConfig.
func resolveDaemonConfig(cfg Config, opts ...Option) (*waved.Config, error) {
	var o startOptions
	for _, opt := range opts {
		opt(&o)
	}

	daemonCfg, err := daemonConfig(cfg)
	if err != nil {
		return nil, err
	}

	if err := configureSwapRuntime(daemonCfg); err != nil {
		return nil, err
	}
	configureWalletRPC(daemonCfg, true)

	if o.disableEagerRoundJoin {
		daemonCfg.EagerRoundJoin = false
	}
	if o.disableMaxPaymentCLTV {
		daemonCfg.MaxPaymentCLTV = 0
	}

	return daemonCfg, nil
}

// Start starts an embedded waved runtime and returns the wallet facade.
//
//nolint:contextcheck // embedded daemon lifetime is detached from dial ctx
func Start(ctx context.Context, cfg Config, opts ...Option) (*Client, error) {
	if err := requireEmbeddedWalletRuntime(); err != nil {
		return nil, err
	}

	daemonCfg, err := resolveDaemonConfig(cfg, opts...)
	if err != nil {
		return nil, err
	}

	bufferSize := cfg.BufferSize
	if bufferSize == 0 {
		bufferSize = defaultBufConnSize
	}

	listener := bufconn.Listen(bufferSize)
	if daemonCfg.RPC == nil {
		daemonCfg.RPC = &waved.RPCConfig{}
	}
	daemonCfg.RPC.Listener = listener
	daemonCfg.RPC.NoTLS = true
	daemonCfg.RPC.NoMacaroons = true
	if daemonCfg.RPC.Gateway != nil {
		// Embedded wavewalletdk talks to waved through the private
		// bufconn listener above. The public HTTP gateway would need a
		// browser-incompatible TCP listener in WASM and is not needed
		// by native embedders using this in-process API.
		daemonCfg.RPC.Gateway.Enabled = false
	}

	if err := daemonCfg.Validate(); err != nil {
		_ = listener.Close()

		return nil, fmt.Errorf("invalid daemon config: %w", err)
	}

	server, err := waved.NewServer(daemonCfg)
	if err != nil {
		_ = listener.Close()

		return nil, fmt.Errorf("create embedded daemon: %w", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	runErrChan := make(chan error, 1)
	runDoneChan := make(chan error, 1)
	waitErrChan := make(chan error, 1)
	go func() {
		runErr := server.RunWithContext(runCtx)
		runErrChan <- runErr
		runDoneChan <- runErr
		waitErrChan <- runErr
		close(waitErrChan)
	}()

	dialOpts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(dialCtx context.Context, _ string) (
			net.Conn, error) {

			return listener.DialContext(dialCtx)
		}),
		grpc.WithChainUnaryInterceptor(errorReconstructInterceptor),
	}

	conn, err := grpc.NewClient("passthrough:///bufnet", dialOpts...)
	if err != nil {
		cancel()
		// No handle has been published. Startup retains ownership until
		// the daemon returns, even after the caller deadline expires.
		runErr := waitForRunExit(context.Background(), runErrChan)
		listenerErr := listener.Close()

		return nil, fmt.Errorf("dial embedded daemon: %w",
			errors.Join(err, runErr, listenerErr))
	}

	if err := waitForReady(ctx, conn, runDoneChan); err != nil {
		closeErr := conn.Close()
		cancel()
		// No handle has been published. Startup retains ownership until
		// the daemon returns, even after the caller deadline expires.
		runErr := waitForRunExit(context.Background(), runErrChan)
		listenerErr := listener.Close()

		return nil, fmt.Errorf("wait for embedded daemon readiness: %w",
			errors.Join(err, closeErr, runErr, listenerErr))
	}

	client := newClient(conn, true, waitErrChan,
		func(closeCtx context.Context) error {
			closeErr := conn.Close()
			cancel()
			runErr := waitForRunExit(closeCtx, runErrChan)
			listenerErr := listener.Close()

			return errors.Join(closeErr, runErr, listenerErr)
		},
	)
	client.readActivityBatch = server.ReadCurrentActivityBatch
	client.activityCursor = server.ActivityEventCursor
	client.readVTXOAnchors = server.ReadVTXOAnchors
	client.readOORAmount = server.ReadOORAmount
	client.readOORDiagnosticPackages = server.ReadOORDiagnosticPackages
	client.readLightningReceipts = server.ReadLightningReceipts
	client.setHostForeground = server.SetHostForeground
	client.processNext = server.ProcessNext
	client.runReceiptWindow = server.RunReceiptWindow
	client.runMaintenanceWindow = server.RunMaintenanceWindow
	client.runWorkWindow = server.RunWorkWindow
	client.cancelReceiptWindow = server.CancelReceiptWindow
	client.waitWalletServicesReady = server.WaitForWalletServicesReady
	client.recoverWalletState = server.RecoverWalletState
	client.setFeedGrant = server.SetNotificationFeedGrant
	client.setSwapFeedGrant = server.SetSwapFeedGrant
	client.setNotificationSubscription = server.SetNotificationSubscription
	client.setSwapNotificationSubscription =
		server.SetSwapNotificationSubscription

	return client, nil
}

// requireEmbeddedWalletRuntime makes Start fail before booting a daemon when
// the current build cannot install the wallet RPC runtime. wavewalletdk's
// embedded mode owns swap resume through swapwallet, so both wavewalletrpc and
// swapruntime must be compiled in.
func requireEmbeddedWalletRuntime() error {
	if !swapRuntimeAvailable() || !walletRPCAvailable() {
		return ErrWalletRPCUnavailable
	}

	return nil
}

// daemonConfig builds the daemon config from either a full caller-supplied
// config or the wavewalletdk convenience fields.
func daemonConfig(cfg Config) (*waved.Config, error) {
	var daemonCfg *waved.Config
	if cfg.DaemonConfig != nil {
		daemonCfg = cloneDaemonConfig(cfg.DaemonConfig)
	} else {
		daemonCfg = waved.DefaultConfig()
	}

	applyConfigOverrides(daemonCfg, cfg)

	return daemonCfg, nil
}

// applyConfigOverrides applies only explicitly set convenience fields so a
// caller-provided DaemonConfig keeps ownership of detailed daemon knobs.
func applyConfigOverrides(daemonCfg *waved.Config, cfg Config) {
	if cfg.DataDir != "" {
		daemonCfg.DataDir = cfg.DataDir
	}
	if cfg.Network != "" {
		daemonCfg.Network = cfg.Network
	}
	if cfg.DebugLevel != "" {
		daemonCfg.DebugLevel = cfg.DebugLevel
	}
	if cfg.LogWriter != nil {
		daemonCfg.LogWriter = cfg.LogWriter
	}
	if cfg.AllowMainnet {
		daemonCfg.AllowMainnet = true
	}
	if cfg.AssetsEnabled || len(cfg.AssetGroupKeys) != 0 ||
		cfg.AssetCourierAddr != "" ||
		len(cfg.AssetCourierEndpoints) != 0 {

		if daemonCfg.Assets == nil {
			daemonCfg.Assets = &waved.AssetsConfig{}
		}
		if cfg.AssetsEnabled {
			daemonCfg.Assets.Enabled = true
		}
		if len(cfg.AssetGroupKeys) != 0 {
			daemonCfg.Assets.GroupKeys = append(
				[]string(nil), cfg.AssetGroupKeys...,
			)
		}
		if cfg.AssetCourierAddr != "" {
			daemonCfg.Assets.Courier.Addr = cfg.AssetCourierAddr
		}
		if len(cfg.AssetCourierEndpoints) != 0 {
			daemonCfg.Assets.Courier.Endpoints = append(
				[]string(nil), cfg.AssetCourierEndpoints...,
			)
		}
	}
	if cfg.MaxOperatorFeeSat != 0 {
		daemonCfg.MaxOperatorFeeSat = cfg.MaxOperatorFeeSat
	}
	if cfg.MaxPaymentCLTV != 0 {
		daemonCfg.MaxPaymentCLTV = cfg.MaxPaymentCLTV
	}
	if cfg.AutoRefreshFeeFloorSat != 0 {
		daemonCfg.AutoRefreshFeeFloorSat = cfg.AutoRefreshFeeFloorSat
	}
	if cfg.AutoRefreshFeeRatePPM != 0 {
		daemonCfg.AutoRefreshFeeRatePPM = cfg.AutoRefreshFeeRatePPM
	}
	if cfg.SigningWorkers != 0 {
		daemonCfg.SigningWorkers = cfg.SigningWorkers
	}
	if cfg.HostDrivenIngress {
		daemonCfg.HostDrivenIngress = true
	}
	if cfg.DurableRoundRuntime {
		daemonCfg.DurableRoundRuntime = true
	}
	if cfg.EagerRoundJoin {
		daemonCfg.EagerRoundJoin = true
	}

	if daemonCfg.Server == nil {
		daemonCfg.Server = &waved.ServerConfig{}
	}
	if cfg.ServerAddress != "" {
		daemonCfg.Server.Host = cfg.ServerAddress
	}
	if cfg.ServerTransport != "" {
		daemonCfg.Server.Transport = string(cfg.ServerTransport)
	}
	if cfg.ServerTLSCertPath != "" {
		daemonCfg.Server.TLSCertPath = cfg.ServerTLSCertPath
	}
	if cfg.ServerInsecure {
		daemonCfg.Server.Insecure = true
	}

	if daemonCfg.Wallet == nil {
		daemonCfg.Wallet = &waved.WalletConfig{}
	}
	if cfg.WalletType != "" {
		daemonCfg.Wallet.Type = cfg.WalletType
	}
	if cfg.WalletEsploraURL != "" {
		daemonCfg.Wallet.EsploraURL = cfg.WalletEsploraURL
	}
	if cfg.WalletPasswordFile != "" {
		daemonCfg.Wallet.PasswordFile = cfg.WalletPasswordFile
	}
	if cfg.WalletPollInterval != 0 {
		daemonCfg.Wallet.PollInterval = cfg.WalletPollInterval
	}
	if cfg.WalletRecoveryWindow != 0 {
		daemonCfg.Wallet.RecoveryWindow = cfg.WalletRecoveryWindow
	}
	if cfg.WalletFeeURL != "" {
		daemonCfg.Wallet.FeeURL = cfg.WalletFeeURL
	}
	if cfg.WalletBtcwalletBlockHeadersSource != "" {
		daemonCfg.Wallet.BtcwBlockSource =
			cfg.WalletBtcwalletBlockHeadersSource
	}
	if cfg.WalletBtcwalletFilterHeadersSource != "" {
		daemonCfg.Wallet.BtcwFilterSource =
			cfg.WalletBtcwalletFilterHeadersSource
	}

	if daemonCfg.Swap == nil {
		daemonCfg.Swap = &waved.SwapConfig{}
	}
	daemonCfg.Swap.ArkChannelsEnabled = daemonCfg.Swap.ArkChannelsEnabled ||
		cfg.ArkChannelsEnabled
	if cfg.SwapNotificationIssuer != "" {
		daemonCfg.Swap.NotificationIssuer = cfg.SwapNotificationIssuer
	}
	if cfg.SwapServerAddress != "" {
		daemonCfg.Swap.ServerAddress = cfg.SwapServerAddress
	}
	if cfg.SwapServerTransport != "" {
		daemonCfg.Swap.ServerTransport = string(cfg.SwapServerTransport)
	}
	if cfg.SwapServerTLSCertPath != "" {
		daemonCfg.Swap.ServerTLSCertPath = cfg.SwapServerTLSCertPath
	}
	if cfg.SwapServerInsecure {
		daemonCfg.Swap.ServerInsecure = true
	}
	if cfg.SwapDatabaseFileName != "" {
		daemonCfg.Swap.DatabaseFileName = cfg.SwapDatabaseFileName
	}
}

// cloneDaemonConfig copies reference-typed daemon config fields before
// wavewalletdk injects its private listener and optional service registrars.
func cloneDaemonConfig(cfg *waved.Config) *waved.Config {
	clone := *cfg

	if cfg.Lnd != nil {
		lndCfg := *cfg.Lnd
		clone.Lnd = &lndCfg
	}
	if cfg.Server != nil {
		serverCfg := *cfg.Server
		clone.Server = &serverCfg
	}
	if cfg.RPC != nil {
		rpcCfg := *cfg.RPC
		clone.RPC = &rpcCfg
	}
	if cfg.Wallet != nil {
		walletCfg := *cfg.Wallet
		walletCfg.BtcwalletPeers = append(
			[]string(nil), cfg.Wallet.BtcwalletPeers...,
		)
		walletCfg.BtcwalletAddPeers = append(
			[]string(nil), cfg.Wallet.BtcwalletAddPeers...,
		)
		clone.Wallet = &walletCfg
	}
	if cfg.Unroll != nil {
		unrollCfg := *cfg.Unroll
		clone.Unroll = &unrollCfg
	}
	if cfg.Swap != nil {
		swapCfg := *cfg.Swap
		clone.Swap = &swapCfg
	}
	if cfg.OOR != nil {
		oorCfg := *cfg.OOR
		clone.OOR = &oorCfg
	}
	if cfg.Assets != nil {
		assetsCfg := *cfg.Assets
		assetsCfg.GroupKeys = append(
			[]string(nil), cfg.Assets.GroupKeys...,
		)
		assetsCfg.Courier.Endpoints = append(
			[]string(nil), cfg.Assets.Courier.Endpoints...,
		)
		clone.Assets = &assetsCfg
	}
	if cfg.FeeEstimation != nil {
		feeCfg := *cfg.FeeEstimation
		if cfg.FeeEstimation.MempoolSpace != nil {
			mempoolCfg := *cfg.FeeEstimation.MempoolSpace
			feeCfg.MempoolSpace = &mempoolCfg
		}
		clone.FeeEstimation = &feeCfg
	}

	clone.RPCServiceRegistrars = append(
		[]waved.RPCServiceRegistrar(nil), cfg.RPCServiceRegistrars...,
	)
	clone.UnaryServerInterceptors = append(
		[]grpc.UnaryServerInterceptor(nil),
		cfg.UnaryServerInterceptors...,
	)
	clone.WalletReadyHooks = append(
		[]waved.WalletReadyHook(nil), cfg.WalletReadyHooks...,
	)

	return &clone
}

// waitForRunExit bounds shutdown waits when startup or Stop cancels the
// embedded daemon runtime.
func waitForRunExit(ctx context.Context, runErrChan <-chan error) error {
	select {
	case runErr := <-runErrChan:
		return runErr

	case <-ctx.Done():
		return fmt.Errorf("wait for embedded daemon shutdown: %w",
			ctx.Err())
	}
}

// waitForReady forces the lazy gRPC client to dial the embedded daemon before
// Start returns.
func waitForReady(ctx context.Context, conn *grpc.ClientConn,
	runDoneChan <-chan error) error {

	conn.Connect()

	for {
		state := conn.GetState()
		if state == connectivity.Ready {
			return nil
		}
		if state == connectivity.Shutdown {
			return fmt.Errorf("grpc connection shut down before " +
				"readiness")
		}

		waitCtx, waitCancel := context.WithCancel(ctx)
		runExitErr := make(chan error, 1)
		if runDoneChan != nil {
			go func() {
				select {
				case runErr := <-runDoneChan:
					msg := "embedded daemon exited " +
						"before readiness"
					if runErr != nil {
						runExitErr <- fmt.Errorf(
							"%s: %w", msg, runErr)
					} else {
						runExitErr <- errors.New(msg)
					}

					waitCancel()

				case <-waitCtx.Done():
				}
			}()
		}

		if !conn.WaitForStateChange(waitCtx, state) {
			waitCancel()

			select {
			case err := <-runExitErr:
				return err

			default:
			}

			return fmt.Errorf("wait for grpc readiness: %w",
				ctx.Err())
		}

		waitCancel()
	}
}
