package waved

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/btcwbackend"
	"github.com/lightninglabs/wavelength/chainbackends"
	"github.com/lightninglabs/wavelength/credit"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/db/sqlc"
	"github.com/lightninglabs/wavelength/lwwallet"
	mailboxpb "github.com/lightninglabs/wavelength/mailbox/pb"
	"github.com/lightninglabs/wavelength/metrics"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/rpc/roundpb"
	"github.com/lightninglabs/wavelength/unroll"
	"github.com/lightninglabs/wavelength/waverpc"
	"google.golang.org/grpc"
)

const (
	// DefaultDataDir is the default root data directory for waved. It
	// lives under the user's home directory.
	DefaultDataDir = "~/.waved"

	// DefaultNetwork is the default bitcoin network the daemon operates
	// on.
	DefaultNetwork = "mainnet"

	// DefaultRPCHost is the default listen address for the daemon's own
	// gRPC server.
	DefaultRPCHost = "localhost:10029"

	// DefaultRPCGatewayHost is the default listen address for the
	// daemon's HTTP/JSON gateway.
	DefaultRPCGatewayHost = "localhost:10031"

	// DefaultLndHost is the default address for connecting to the local
	// lnd instance.
	DefaultLndHost = "localhost:10009"

	// DefaultServerHost is the default address for the ark operator's
	// mailbox edge server.
	DefaultServerHost = "localhost:10010"

	// defaultSwapServerHost is the default address for the swap server.
	defaultSwapServerHost = "localhost:10030"

	// defaultMainnetServerGRPCHost is the public mainnet Ark operator gRPC
	// endpoint.
	defaultMainnetServerGRPCHost = "wavelength." +
		"lightning.finance:443"

	// defaultMainnetServerRESTHost is the public mainnet Ark operator REST
	// endpoint. The external NLB and dual-SAN certificates from
	// lightning-infra#3592 only cover the gRPC names. The prod REST
	// ingress still serves the raw cluster hostname on its own, so this
	// name stays dark until the ingress host and matching certificate SAN
	// work in lightning-infra#3749 lands.
	defaultMainnetServerRESTHost = "wavelength-rest." +
		"lightning.finance"

	// defaultMainnetSwapServerGRPCHost is the public mainnet swap server
	// gRPC endpoint.
	defaultMainnetSwapServerGRPCHost = "swap.wavelength." +
		"lightning.finance:443"

	// defaultMainnetSwapServerRESTHost is the public mainnet swap server
	// REST endpoint. Not routable yet either; see
	// defaultMainnetServerRESTHost.
	defaultMainnetSwapServerRESTHost = "swapd-rest." +
		"lightning.finance"

	// defaultTestnet3ServerGRPCHost is the public testnet3 Ark operator
	// gRPC endpoint.
	defaultTestnet3ServerGRPCHost = "test.wavelength." +
		"lightning.finance:443"

	// defaultTestnet3ServerRESTHost is the public testnet3 Ark operator
	// REST endpoint.
	defaultTestnet3ServerRESTHost = "test.wavelength-rest." +
		"lightning.finance"

	// defaultTestnet3SwapServerGRPCHost is the public testnet3 swap server
	// gRPC endpoint.
	defaultTestnet3SwapServerGRPCHost = "swap.test.wavelength." +
		"lightning.finance:443"

	// defaultTestnet3SwapServerRESTHost is the public testnet3 swap server
	// REST endpoint.
	defaultTestnet3SwapServerRESTHost = "test.swapd-rest." +
		"lightning.finance"

	// defaultTestnet4ServerGRPCHost is the public testnet4 Ark operator
	// gRPC endpoint. No friendly-domain CNAME exists yet; the public NLB
	// stays behind the raw cluster hostname until the certificate work
	// in lightning-infra#3517 lands.
	defaultTestnet4ServerGRPCHost = "lumosd-testnet4.testnet." +
		"lightningcluster.com:443"

	// defaultTestnet4ServerRESTHost is the public testnet4 Ark operator
	// REST endpoint.
	defaultTestnet4ServerRESTHost = "test4.wavelength-rest." +
		"lightning.finance"

	// defaultTestnet4SwapServerGRPCHost is the public testnet4 swap server
	// gRPC endpoint. No friendly-domain CNAME exists yet; see
	// defaultTestnet4ServerGRPCHost.
	defaultTestnet4SwapServerGRPCHost = "swapd-testnet4.testnet." +
		"lightningcluster.com:443"

	// defaultTestnet4SwapServerRESTHost is the public testnet4 swap server
	// REST endpoint.
	defaultTestnet4SwapServerRESTHost = "test4.swapd-rest." +
		"lightning.finance"

	// defaultSignetServerGRPCHost is the public signet Ark operator gRPC
	// endpoint.
	defaultSignetServerGRPCHost = "signet.wavelength." +
		"lightning.finance:443"

	// defaultSignetServerRESTHost is the public signet Ark operator REST
	// endpoint. The REST client adds the HTTPS scheme when the configured
	// host is bare.
	defaultSignetServerRESTHost = "signet.wavelength-rest." +
		"lightning.finance"

	// defaultSignetSwapServerGRPCHost is the public signet swap server gRPC
	// endpoint.
	defaultSignetSwapServerGRPCHost = "swap.signet.wavelength." +
		"lightning.finance:443"

	// defaultSignetSwapServerRESTHost is the public signet swap server REST
	// endpoint. The REST client adds the HTTPS scheme when the configured
	// host is bare.
	defaultSignetSwapServerRESTHost = "signet.swapd-rest." +
		"lightning.finance"

	// The legacy proof scan floors are rounded well below the first
	// supported deployment on each public network. No compatible Ark
	// operator existed on these networks before the floors. The extra
	// margin covers incomplete deployment history and operator database
	// resets while avoiding scans of earlier chain history.
	defaultMainnetLegacyProofScanFloor uint32 = 950_000
	testnet3LegacyProofScanFloor       uint32 = 4_940_000
	testnet4LegacyProofScanFloor       uint32 = 140_000
	signetLegacyProofScanFloor         uint32 = 300_000

	// DefaultIndexerServerID is the canonical operator identifier used
	// in signed indexer proofs.
	DefaultIndexerServerID = "lumosd"

	// DefaultRPCTimeout is the default timeout for RPC calls to lnd.
	DefaultRPCTimeout = 30 * time.Second

	// DefaultDebugLevel is the default logging verbosity.
	DefaultDebugLevel = "info"

	// DefaultShutdownTimeout is the maximum duration to wait for
	// graceful shutdown of the actor system and subsystems.
	DefaultShutdownTimeout = 10 * time.Second

	// DefaultForfeitCollectionTimeout is the default wall-clock
	// deadline for collecting forfeit signatures from VTXO actors
	// during a round.
	DefaultForfeitCollectionTimeout = 2 * time.Minute

	// DefaultSigningWorkers selects backend-aware MuSig2 concurrency. The
	// profiled lwwallet backend uses a small bounded pool, while other
	// signer backends remain serial unless explicitly configured otherwise.
	DefaultSigningWorkers = 0

	// DefaultMaxActiveReceiveSwaps caps daemon-owned receive workers. Each
	// worker owns a long poll and remains active until its invoice settles
	// or expires.
	DefaultMaxActiveReceiveSwaps = 128

	// DefaultLwwalletSigningWorkers is the bounded MuSig2 concurrency used
	// by the profiled in-process lwwallet signer in automatic mode.
	DefaultLwwalletSigningWorkers = 4

	// MaxSigningWorkers prevents a local configuration mistake from
	// creating an excessive number of simultaneous cryptographic jobs.
	MaxSigningWorkers = 64

	// DefaultWalletType is the default wallet backend. The "lwwallet"
	// backend uses an in-process lightweight wallet backed by
	// btcwallet and Esplora, requiring no external lnd node.
	DefaultWalletType = "lwwallet"

	// WalletTypeLnd selects lnd as the wallet backend.
	WalletTypeLnd = "lnd"

	// WalletTypeLwwallet selects the lightweight in-process wallet
	// backed by btcwallet and Esplora.
	WalletTypeLwwallet = "lwwallet"

	// WalletTypeBtcwallet selects the in-process wallet backed by
	// btcwallet and neutrino (BIP 157/158 compact block filters).
	WalletTypeBtcwallet = "btcwallet"

	// DefaultEsploraPollInterval is the default interval at which the
	// lwwallet polls the Esplora API for new blocks and transactions.
	// Mainnet blocks land roughly every 10 minutes, so a 30 s cadence
	// stays comfortably within one block's worth of latency while
	// keeping the request volume well under the public mempool.space
	// rate limits. Tests / regtest environments that mine blocks on
	// demand should override this to a sub-second value via the
	// `wallet.pollinterval` config knob.
	DefaultEsploraPollInterval = 30 * time.Second

	// DefaultRecoveryWindow is the default address look-ahead window
	// used during lwwallet recovery.
	DefaultRecoveryWindow = 100

	// DefaultMaxOperatorFeeSat is the default client-side cap on
	// the per-round operator fee under the seal-time fee
	// handshake. 0.01 BTC — generous for regtest/testnet and well
	// below any reasonable mainnet abuse threshold. Operators that
	// need a stricter cap override via the `maxoperatorfeesat`
	// config knob.
	DefaultMaxOperatorFeeSat int64 = 1_000_000

	// DefaultMaxPaymentCLTV is the total Lightning payment CLTV reserved by
	// automatic maintenance in swap-enabled builds. Added to a typical
	// 150 to 186 block exit budget and the 72-block retry buffer, it starts
	// refresh with roughly 700 to 740 blocks left. That covers a ~390-block
	// merchant route plus the swap server's claim reserve and refund
	// headroom. The reserve applies only when the exit budget, retry
	// buffer, this reserve, and one more retry buffer fit inside the batch
	// lifetime; otherwise maintenance keeps the ordinary exit-and-retry
	// floor.
	DefaultMaxPaymentCLTV int32 = 480

	// RPCTransportGRPC selects native gRPC for daemon-owned outbound RPCs.
	RPCTransportGRPC = "grpc"

	// RPCTransportREST selects grpc-gateway HTTP/JSON for daemon-owned
	// outbound RPCs.
	RPCTransportREST = "rest"

	// DefaultSwapRecoveryCooperativeFailureGracePeriod is how long the
	// daemon-owned swap runtime keeps retrying cooperative vHTLC settlement
	// after the first observed cooperative send failure before automatic
	// on-chain recovery may start.
	DefaultSwapRecoveryCooperativeFailureGracePeriod = time.Hour

	// DefaultSwapRecoveryMinMarginBlocks is the block-height safety margin
	// that lets receive-side claim recovery override the wall-clock grace
	// period before the sender refund locktime can make waiting unsafe.
	DefaultSwapRecoveryMinMarginBlocks = uint32(12)

	// DefaultSwapRecoveryMaxFeeRateSatPerKW caps swapruntime-armed vHTLC
	// exit spends at 100 sat/vbyte. The cap is copied into the recovery row
	// at arm time so later config changes cannot silently loosen an
	// existing job.
	DefaultSwapRecoveryMaxFeeRateSatPerKW int32 = 25_000
)

// Config holds all configuration for the waved daemon.
type Config struct {
	// DurableRoundRuntime selects persistent round consumption for embedded
	// hosts. It is programmatic only; ordinary daemon configuration retains
	// its runner.
	DurableRoundRuntime bool `mapstructure:"-"`
	// HostDrivenIngress leaves ingress paused at startup for a bounded host
	// pump. It requires DurableRoundRuntime and does not stop domain actor
	// workers.
	HostDrivenIngress bool `mapstructure:"-"`

	// DataDir is the root data directory for all daemon state. Database
	// files, logs, and TLS material are stored under this directory.
	DataDir string `mapstructure:"datadir"`

	// Network selects the bitcoin network: mainnet, testnet, testnet4,
	// regtest, simnet, or signet.
	Network string `mapstructure:"network"`

	// DebugLevel controls the verbosity of daemon logging. A single value
	// sets the global level for all subsystems (e.g. "info"). A
	// comma-separated list of subsystem=level pairs sets per-subsystem
	// levels (e.g. "ROND=debug,OORC=trace,info"). The last bare level in
	// the list (without a '=') sets the default for unlisted subsystems.
	// Valid levels: trace, debug, info, warn, error, critical, off.
	DebugLevel string `mapstructure:"debuglevel"`

	// LogDirPath overrides the network-scoped directory used by the CLI
	// for persistent daemon log files. When empty, logs are written under
	// DataDir/logs/<network>.
	LogDirPath string `mapstructure:"logdir"`

	// LogWriter is the sink for daemon log output. When nil, waved
	// writes logs to stdout.
	LogWriter io.Writer

	// MailboxEdgeFactory optionally wraps the mailbox transport edge used
	// by the serverconn runtime. Test harnesses use this to intercept
	// durable transport traffic without changing production config files.
	MailboxEdgeFactory MailboxEdgeFactory

	// PackageSubmitter optionally provides atomic parent+child
	// package submission for the unroll subsystem. Typically backed
	// by a direct bitcoind RPC client. Set programmatically by the
	// test harness; not serialized to config files.
	PackageSubmitter chainbackends.PackageSubmitter

	// FailUnrollBroadcastReason is a TEST-ONLY hook. When non-empty, the
	// unroll subsystem's tx-confirmation requests are rejected with this
	// reason before any broadcast, simulating a proof tx that cannot enter
	// the mempool (e.g. "min relay fee not met" on a sub-dust exit). It
	// lets integration tests reproduce the wavelength#602 failure mode —
	// a unilateral exit that fails terminally with no on-chain footprint —
	// and verify the VTXO is recovered to live. Empty in production; not
	// serialized to config files.
	FailUnrollBroadcastReason string

	// UnrollAdmissionHook is a TEST-ONLY hook that runs before a VTXO
	// notification reaches the unroll registry. Tests may alter the request
	// to reproduce a policy-less trigger winning admission after recovery
	// materialization. The hook must not block. Nil in production; not
	// serialized to config files.
	UnrollAdmissionHook func(*unroll.EnsureUnrollRequest)

	// CustomOORSendHook is a TEST-ONLY admission hook for custom-input
	// transfers, including SDK calls that bypass the gRPC interceptors.
	// It must not block. Nil in production; not loaded from config files.
	CustomOORSendHook func(context.Context, *waverpc.SendOORRequest) error

	// Lnd configures the connection to the backing lnd node.
	Lnd *LndConfig `mapstructure:"lnd"`

	// Assets selects the backend that verifies Taproot Assets.
	Assets *AssetsConfig `mapstructure:"assets"`

	// Server configures the connection to the ark operator's mailbox
	// edge server.
	Server *ServerConfig `mapstructure:"server"`

	// RPC configures the daemon's own gRPC server that external tools
	// (CLI, GUI) connect to.
	RPC *RPCConfig `mapstructure:"rpc"`

	// RPCServiceRegistrars are programmatic hooks that may register
	// optional subservers on the daemon gRPC server after DaemonService is
	// registered. They are not loaded from config files because they wire
	// compiled-in runtime capabilities, such as swapruntime, rather than
	// user-provided daemon settings.
	RPCServiceRegistrars []RPCServiceRegistrar

	// UnaryServerInterceptors wrap every unary RPC handler on the daemon
	// gRPC server. Like RPCServiceRegistrars they wire compiled-in runtime
	// capabilities (such as mapping wavewalletrpc sentinel errors to
	// machine-readable status codes), not user-provided daemon settings.
	UnaryServerInterceptors []grpc.UnaryServerInterceptor

	// RPCGatewayRegistrars are programmatic hooks that may register
	// optional subservers on the daemon HTTP/JSON gateway after
	// DaemonService is registered.
	RPCGatewayRegistrars []RPCGatewayRegistrar

	// WalletReadyHooks are programmatic hooks that run after the
	// wallet-derived mailbox transport and wallet-dependent actors are
	// initialized, but before daemon readiness is marked. Host-driven mode
	// keeps intake paused until the host explicitly enables it. They are
	// used by optional subservers that must register RPC surfaces while
	// locked but defer background work until the wallet can sign.
	WalletReadyHooks []WalletReadyHook

	// Wallet configures the wallet backend used for signing, key
	// derivation, and chain access.
	Wallet *WalletConfig `mapstructure:"wallet"`

	// ForfeitCollectionTimeout is the maximum wall-clock
	// duration to wait for forfeit signatures during a round.
	// If zero, the default of 2 minutes is used.
	//nolint:ll
	ForfeitCollectionTimeout time.Duration `mapstructure:"forfeitcollectiontimeout"`

	// SigningWorkers bounds the number of VTXO signer sessions processed in
	// parallel. Zero selects a backend-aware default and one preserves the
	// original serial behavior.
	SigningWorkers int `mapstructure:"signingworkers"`

	// AdmissionTimeout bounds accepted rounds until their signature
	// checkpoint. Non-positive values select the 30-minute default.
	AdmissionTimeout time.Duration `mapstructure:"admissiontimeout"`

	// RegistrationTimeout bounds the wait for the server's RoundJoined
	// watermark after sending a JoinRoundRequest. Scheduled attempts add
	// the time remaining until their selected cutoff. If zero, the round
	// package default is used; a negative value disables the timeout.
	RegistrationTimeout time.Duration `mapstructure:"registrationtimeout"`

	// AllowMainnet must be set to true explicitly to run the daemon
	// on mainnet. This guard prevents accidentally operating on
	// mainnet during development, since DefaultNetwork is "mainnet".
	AllowMainnet bool `mapstructure:"allow-mainnet"`

	// AllowInsecureMainnet permits the rpc.notls and rpc.no-macaroons
	// options on mainnet TCP listeners. Both are refused on mainnet by
	// default so a stray flag can't silently expose an unauthenticated,
	// plaintext RPC surface. Deployments that terminate TLS and enforce
	// authentication at an external proxy must set this explicitly to
	// acknowledge that the daemon's own RPC listener runs without
	// transport security. See the lightning-infra tracking issue for the
	// deployment rationale.
	//
	// It also permits a non-loopback rpc.gateway.listenaddr, plaintext
	// server.insecure and swap.serverinsecure links, and the public dev
	// wallet password that the WAVED_LWWALLET_SEED path falls back to
	// when WAVED_WALLET_PASSWORD is unset.
	AllowInsecureMainnet bool `mapstructure:"allow-insecure-mainnet"`

	// Unroll configures the unilateral-exit subsystem.
	Unroll *UnrollConfig `mapstructure:"unroll"`

	// Swap configures the optional swapruntime subserver. The fields are
	// inert in default builds because the SwapClientService is not
	// registered unless the daemon is compiled with the swapruntime tag.
	Swap *SwapConfig `mapstructure:"swap"`

	// SwapWallet configures the optional wavewalletrpc subserver (the
	// simplified high-level wallet facade composed over the swap
	// runtime and the cooperative-leave subsystem). The fields are
	// inert in default builds because the WalletService is not
	// registered unless the daemon is compiled with both the
	// wavewalletrpc and swapruntime tags.
	SwapWallet *SwapWalletConfig `mapstructure:"swapwallet"`

	// ActivityStore is the canonical activity-log projector the
	// wavewalletrpc subserver writes to as wallet state advances. It is
	// injected programmatically by the server, never deserialized, and is a
	// top-level field (not under SwapWallet) because the subserver is
	// registered by build tag regardless of whether the operator supplied a
	// [swapwallet] config section. A nil value disables projection.
	ActivityStore ActivityStore `mapstructure:"-"`

	// MaxOperatorFeeSat caps the per-round operator fee the client
	// is willing to pay under the #270 seal-time fee handshake.
	// Every JoinRoundQuote is compared against this value before
	// the client accepts; a quote above the cap is rejected with
	// JoinRoundRejectOutbox and the FSM transitions to
	// ClientFailedState without signing. A zero / negative value
	// fails closed (every quote rejected) so an unset cap cannot
	// silently disable the protection. Defaults to 1_000_000 sats
	// (0.01 BTC), generous enough for regtest/testnet but well
	// below any reasonable mainnet abuse threshold.
	MaxOperatorFeeSat int64 `mapstructure:"maxoperatorfeesat"`

	// AutoRefreshFeeFloorSat is retained for configuration compatibility.
	//
	// Deprecated: automatic refresh always requires a zero fee.
	AutoRefreshFeeFloorSat int64 `mapstructure:"autorefreshfeefloorsat"`

	// AutoRefreshFeeRatePPM is retained for configuration compatibility.
	//
	// Deprecated: automatic refresh always requires a zero fee.
	AutoRefreshFeeRatePPM uint32 `mapstructure:"autorefreshfeerateppm"`

	// MaxPaymentCLTV is the largest total Lightning payment CLTV that
	// automatic VTXO maintenance keeps available above the dynamic
	// unilateral-exit and refresh-retry budgets. Zero disables this extra
	// reserve. Swap-enabled builds default to DefaultMaxPaymentCLTV.
	MaxPaymentCLTV int32 `mapstructure:"maxpaymentcltv"`

	// OOR configures off-band receive/send actor behavior.
	OOR *OORConfig `mapstructure:"oor"`

	// FeeEstimation configures optional external chain fee providers for
	// the lnd wallet backend (e.g. mempool.space). Disabled by default.
	FeeEstimation *FeeEstimationConfig `mapstructure:"feeestimation"`

	// EagerRoundJoin makes the wallet actor drive round-joining
	// without waiting for a follow-up Board / LeaveVTXOs RPC. With
	// the flag on, every freshly confirmed boarding UTXO runs the
	// existing Board path inline, and cooperative-leave intents are
	// forwarded with TriggerRegistration=true so the round FSM
	// leaves PendingRoundAssembly immediately. Off keeps the
	// batched semantics that operator-driven hosts rely on
	// (wavecli, server deployments); wallet-shaped SDK hosts
	// (sdk/wavewalletdk) get the eager behavior by default so
	// user-visible "deposit" and "exit" actions translate into a
	// full round join end-to-end.
	//
	// DefaultConfig seeds this from defaultEagerRoundJoin(), which
	// is build-tag-aware: false on the standalone non-wavewalletrpc
	// build and true when waved is compiled with the wavewalletrpc
	// build tag (both the standalone cmd/waved binary and the
	// sdk/wavewalletdk embedded path).
	EagerRoundJoin bool `mapstructure:"eagerroundjoin"`

	// DB groups the per-backend database tuning knobs under the db.sqlite.*
	// and db.postgres.* namespaces. A value type so a zero-value Config can
	// never carry a nil sub-config into the start path.
	DB DBConfig `mapstructure:"db"`

	// Pprof configures the optional net/http/pprof debug server. It is
	// disabled by default and must be explicitly opted into via a
	// non-empty listen address. A value type so a zero-value Config can
	// never carry a nil pprof config into the start path.
	Pprof PprofConfig `mapstructure:"pprof"`

	// Metrics configures the optional Prometheus /metrics HTTP server.
	// It is disabled by default and must be explicitly opted into via a
	// non-empty listen address. A value type so a zero-value Config can
	// never carry a nil metrics config into the start path.
	Metrics metrics.ServerConfig `mapstructure:"metrics"`

	// Health exposes unauthenticated local responsiveness checks on a
	// separate listener. An empty address disables it.
	Health HealthConfig `mapstructure:"health"`
}

// DBConfig groups the per-backend database tuning knobs. Only the SQLite
// knobs are wired today; the daemon always opens SQLite, so the Postgres
// namespace is reserved for a future Postgres-tuning change.
type DBConfig struct {
	// Sqlite holds the SQLite-backend durability knobs, exposed on the
	// daemon under the db.sqlite.* namespace.
	Sqlite DBSqliteConfig `mapstructure:"sqlite"`

	// Postgres is reserved for future Postgres-backend tuning knobs. It is
	// intentionally empty today: the daemon always opens SQLite, and
	// Postgres durability tuning is deferred to a separate change.
	Postgres DBPostgresConfig `mapstructure:"postgres"`
}

// DBSqliteConfig holds the SQLite-backend durability knobs exposed on the
// daemon under the db.sqlite.* namespace.
type DBSqliteConfig struct {
	// Synchronous selects the SQLite synchronous (commit durability)
	// level. One of "full", "normal", or "off"; an empty value resolves to
	// the safe default ("normal"). Under WAL mode "normal" omits the
	// per-commit WAL fsync of "full" for substantially higher write
	// throughput, replaying any tail dropped on power loss via the
	// idempotent persistence stack. See db.SqliteConfig.Synchronous.
	Synchronous string `mapstructure:"synchronous"`

	// NoFullfsync disables the SQLite fullfsync pragma. The pragma only
	// matters on macOS, where it makes flushes wait on a full hardware
	// cache flush; with the default synchronous=normal level it governs
	// the WAL checkpoint sync, which recurs continuously under sustained
	// write load. Write-heavy macOS deployments that accept the weaker
	// flush guarantee can disable it for substantially higher throughput.
	// No effect on other platforms. See db.SqliteConfig.NoFullfsync.
	NoFullfsync bool `mapstructure:"nofullfsync"`
}

// DBPostgresConfig is reserved for future Postgres-backend tuning knobs. It
// is intentionally empty: the daemon always opens SQLite, and Postgres
// durability tuning is deferred to a separate change.
type DBPostgresConfig struct{}

// RPCServiceRegistrar registers one optional daemon gRPC subserver on the
// daemon's existing listener.
//
// Registrars are invoked after the core DaemonService is registered but before
// the server begins accepting requests. A registrar may return a cleanup
// function for any resources it owns, such as background workers, stores, or
// upstream gRPC connections; that cleanup is called during daemon shutdown.
type RPCServiceRegistrar func(
	ctx context.Context, grpcServer *grpc.Server, rpcServer *RPCServer,
	cfg *Config,
) (func(), error)

// RPCGatewayRegistrar registers one optional daemon HTTP/JSON subserver on
// the daemon gateway.
type RPCGatewayRegistrar func(
	ctx context.Context, mux *runtime.ServeMux, endpoint string,
	opts []grpc.DialOption, rpcServer *RPCServer, cfg *Config,
) error

// WalletReadyHook runs once after the daemon wallet is unlocked and all
// wallet-dependent daemon services have started.
type WalletReadyHook func(ctx context.Context) error

// UnrollConfig configures the unilateral-exit subsystem.
type UnrollConfig struct {
	// BumpAfterBlocks is the number of blocks after which unroll
	// will attempt a fee-bump rebroadcast. Zero uses the default
	// of 6.
	BumpAfterBlocks int32 `mapstructure:"bumpafterblocks"`

	// MaxFeeRateSatPerVByte caps fee estimates to prevent runaway
	// fees. Zero uses the default of 100 sat/vB.
	MaxFeeRateSatPerVByte int64 `mapstructure:"maxfeeratesatpervbyte"`
}

// FeeEstimationConfig groups optional external chain fee providers used by the
// lnd wallet backend's fee estimator. It is namespaced separately from the
// wallet config so its mempool.space provider is not confused with the
// Esplora/mempool.space chain backend that powers the lwwallet.
type FeeEstimationConfig struct {
	// MempoolSpace configures the optional mempool.space fee provider.
	MempoolSpace *MempoolSpaceFeeConfig `mapstructure:"mempoolspace"`
}

// MempoolSpaceFeeConfig configures the optional mempool.space fee provider.
// When enabled, the lnd chain backend composes a minimum-selecting fee
// estimator over the local WalletKit estimator and a mempool.space estimator,
// choosing the lower of the two live estimates.
type MempoolSpaceFeeConfig struct {
	// Enabled turns on the mempool.space fee provider. It applies only to
	// the lnd wallet backend; the lwwallet and btcwallet backends own their
	// own fee sources.
	Enabled bool `mapstructure:"enabled"`

	// URL optionally overrides the network-default mempool.space
	// recommended-fee endpoint. It must be an absolute https URL (plaintext
	// http is rejected except for a loopback host). When empty, the
	// network-default endpoint is used.
	URL string `mapstructure:"url"`
}

// MempoolSpaceFeeEnabled reports whether the mempool.space fee provider is
// enabled. It is nil-safe so callers do not need to probe the nested config.
func (c *Config) MempoolSpaceFeeEnabled() bool {
	return c.FeeEstimation != nil &&
		c.FeeEstimation.MempoolSpace != nil &&
		c.FeeEstimation.MempoolSpace.Enabled
}

// MempoolSpaceFeeURL returns the configured mempool.space endpoint override, or
// the empty string when none is set (the network default is then used).
func (c *Config) MempoolSpaceFeeURL() string {
	if c.FeeEstimation == nil || c.FeeEstimation.MempoolSpace == nil {
		return ""
	}

	return c.FeeEstimation.MempoolSpace.URL
}

// OORConfig configures off-band transfer actor behavior.
type OORConfig struct {
	// Limits configures advanced incoming OOR receive safety caps.
	Limits *OORLimitsConfig `mapstructure:"limits"`

	// MaxTransientSubmitRetry bounds the cumulative wall-clock time the OOR
	// FSM keeps re-driving a transient submit rejection
	// (OOR_REJECT_INPUT_NOT_SPENDABLE, OOR_REJECT_USER_BALANCE, or
	// OOR_REJECT_INTERNAL) while awaiting submit acceptance before failing
	// the session terminally. A
	// zero value selects defaultMaxTransientSubmitRetry; a negative value
	// is rejected by Config.Validate. The config key is shortened to
	// "maxsubmitretry" so the tagged field line stays within 80 columns.
	MaxTransientSubmitRetry time.Duration `mapstructure:"maxsubmitretry"`
}

// defaultMaxTransientSubmitRetry is the default cap on how long waved keeps
// re-driving a transient OOR submit rejection before giving up. It must outlast
// a several-block operator confirmation catch-up at the
// oorTransientRejectRetryDelay (15s) retry cadence: ~6 mainnet blocks at
// ~10 min/block is ~60 min, so a normal INPUT_NOT_SPENDABLE (the operator's
// chain view simply lagging a block this client already saw) always clears well
// within the window, while a genuinely-stuck input or a never-draining
// USER_BALANCE recipient gives up after the cap instead of retrying forever.
// An OOR_REJECT_INTERNAL fault (e.g. a briefly unavailable operator backing
// store) is likewise expected to clear well within the window.
const defaultMaxTransientSubmitRetry = time.Hour

// OORLimitsConfig configures advanced incoming OOR receive safety caps.
type OORLimitsConfig struct {
	// MaxCheckpoints caps checkpoint transactions allowed in one incoming
	// OOR transfer.
	MaxCheckpoints uint32 `mapstructure:"maxcheckpoints"`

	// MaxVTXOMatches caps VTXOs returned by one indexer lookup during
	// incoming OOR receive.
	MaxVTXOMatches uint32 `mapstructure:"maxvtxomatches"`

	// MaxMailboxItems caps items decoded from one stored mailbox message.
	MaxMailboxItems uint32 `mapstructure:"maxmailboxitems"`

	// MaxMailboxScriptBytes caps address-script bytes decoded from one
	// stored mailbox message.
	MaxMailboxScriptBytes uint32 `mapstructure:"maxmailboxscriptbytes"`
}

// minOORMailboxScriptBytes is the smallest standard script cap accepted by
// daemon config validation. It covers a v1 P2TR output script.
const minOORMailboxScriptBytes uint32 = 34

// defaultOORConfig returns daemon defaults for OOR actor settings.
func defaultOORConfig() *OORConfig {
	limits := oor.DefaultReceiveLimits()

	return &OORConfig{
		Limits: &OORLimitsConfig{
			MaxCheckpoints:        limits.MaxCheckpoints,
			MaxVTXOMatches:        limits.MaxVTXOMatches,
			MaxMailboxItems:       limits.MaxMailboxItems,
			MaxMailboxScriptBytes: limits.MaxMailboxScriptBytes,
		},
		MaxTransientSubmitRetry: defaultMaxTransientSubmitRetry,
	}
}

// OORMaxTransientSubmitRetry returns the cumulative retry-window cap for
// transient OOR submit rejections, falling back to the default when the OOR
// config is absent or left unset.
func (c *Config) OORMaxTransientSubmitRetry() time.Duration {
	if c == nil || c.OOR == nil || c.OOR.MaxTransientSubmitRetry <= 0 {
		return defaultMaxTransientSubmitRetry
	}

	return c.OOR.MaxTransientSubmitRetry
}

// OORReceiveLimits returns the incoming OOR receive limits configured for this
// daemon.
func (c *Config) OORReceiveLimits() oor.ReceiveLimits {
	if c == nil || c.OOR == nil || c.OOR.Limits == nil {
		return oor.DefaultReceiveLimits()
	}

	return oor.ReceiveLimits{
		MaxCheckpoints:        c.OOR.Limits.MaxCheckpoints,
		MaxVTXOMatches:        c.OOR.Limits.MaxVTXOMatches,
		MaxMailboxItems:       c.OOR.Limits.MaxMailboxItems,
		MaxMailboxScriptBytes: c.OOR.Limits.MaxMailboxScriptBytes,
	}
}

// SwapConfig configures the optional daemon-owned swap executor.
//
// The struct is present in all builds so configuration files can be stable, but
// the fields are only consumed when the daemon is compiled with swapruntime and
// registers SwapClientService.
type SwapConfig struct {
	// ServerAddress is the swap server endpoint used by the daemon
	// executor. Its meaning follows ServerTransport: host:port for gRPC,
	// or an HTTP gateway base URL for REST. Empty selects the configured
	// network+transport default.
	ServerAddress string `mapstructure:"serveraddress"`

	// ServerTransport selects the daemon-owned swap server transport.
	// Empty values default to gRPC.
	ServerTransport string `mapstructure:"servertransport"`

	// ServerTLSCertPath is an optional TLS certificate path for the
	// swap server connection. When set, the daemon uses the certificate
	// instead of system roots or insecure local credentials.
	ServerTLSCertPath string `mapstructure:"servertlscertpath"`

	// ServerInsecure disables TLS for the swap server connection. This
	// should only be used for explicit regtest/dev deployments.
	ServerInsecure bool `mapstructure:"serverinsecure"`

	// NotificationIssuer pins the canonical compressed identity of the
	// configured swap notification source. Empty disables its registration.
	// A challenge obtained from an unpinned source never chooses its
	// audience.
	NotificationIssuer string `mapstructure:"notificationissuer"`

	// DatabaseFileName is the daemon-owned swap SQLite database path. When
	// empty, the daemon stores swaps under NetworkDir()/swaps.db so a
	// network DB reset clears persisted swap activity with the main daemon
	// DB.
	DatabaseFileName string `mapstructure:"databasefilename"`

	// MaxActiveReceiveSwaps caps the accumulated receive workers owned by
	// the daemon, including workers restored after restart. Zero selects
	// DefaultMaxActiveReceiveSwaps.
	MaxActiveReceiveSwaps int `mapstructure:"maxactivereceiveswaps"`

	// ArkChannelsEnabled admits explicit open, pay and receive requests.
	// It opens nothing by itself. While a channel is active, the wallet's
	// ordinary invoice sends use it when it can pay, and swaps otherwise.
	ArkChannelsEnabled bool `mapstructure:"arkchannelsenabled"`

	// SuppressArkChannelRuntime disables the recovery runtime. Startup
	// rejects this override while the database contains recoverable state.
	SuppressArkChannelRuntime bool `mapstructure:"disablearkchannelruntime"`

	// VHTLCRecovery controls when the daemon-owned swap runtime escalates
	// an already-armed vHTLC recovery row from cooperative retry into
	// on-chain unroll.
	VHTLCRecovery SwapVHTLCRecoveryConfig `mapstructure:"vhtlcrecovery"`

	// Credit configures the daemon-owned credit subsystem, chiefly the
	// wallet-owned auto-redeem policy.
	Credit CreditConfig `mapstructure:"credit"`

	// SuppressResume disables swapclientserver's own synchronous
	// resume-on-startup sweep so a higher layer (wavewalletrpc subserver)
	// can own the unified resume policy. Default false preserves identical
	// behavior for swapruntime-only builds: the swap subserver continues to
	// resume its pending sessions before Register returns. The flag is set
	// programmatically by the wavewalletrpc registrar; it is not loaded
	// from config files.
	SuppressResume bool `mapstructure:"-"`

	// Backend is populated by swapclientserver.Register after the swap
	// subserver is fully wired. Higher layers (the wavewalletrpc subserver)
	// read this handle to drive in-Go calls into the swap runtime without
	// going through the gRPC stub. The field is set programmatically by
	// the registrar; it is never loaded from config files.
	Backend SwapBackend `mapstructure:"-"`

	// CreditServer and CreditDaemon are populated by
	// swapclientserver.Register (only under the swapruntime build tag) so
	// the daemon can construct the credit durable-actor subsystem with the
	// swap-server credit surface and the wallet/daemon surface. Both are
	// nil in builds without the swap runtime, in which case the credit
	// subsystem is not started. They are set programmatically by the
	// registrar; never loaded from config files.
	CreditServer credit.CreditServer `mapstructure:"-"`
	CreditDaemon credit.CreditDaemon `mapstructure:"-"`

	// CreditRegistry is a lazy service-key reference to the credit registry
	// actor, published by the daemon before the swap registrars run so the
	// wavewalletrpc subserver can route credit-backed Send/Recv through the
	// credit subsystem. It resolves at Tell/Ask time, after the registry
	// has registered under the credit service key. Nil until the daemon
	// publishes it; set programmatically, never loaded from config files.
	CreditRegistry actor.ActorRef[credit.CreditMsg,
		credit.CreditResp] `mapstructure:"-"`

	// CreditEarmarkSetter wires the wallet's credit-earmark provider into
	// the auto-redeem policy. The daemon populates it when it builds the
	// credit registry; the wavewalletrpc subserver calls it once its
	// prepared-send store exists, so the sweep never redeems credits a
	// pending credit-backed send is about to spend. Nil in builds without
	// the credit subsystem; set programmatically, never from config files.
	CreditEarmarkSetter func(credit.EarmarkFunc) `mapstructure:"-"`

	// ArkChannelMailbox is the authenticated swap server mailbox edge
	// published by swapclientserver for the channel control runtime. It is
	// process wiring, never user configuration.
	ArkChannelMailbox mailboxpb.MailboxServiceClient `mapstructure:"-"`

	// CheckArkChannels queries the swap server before opening or paying.
	// Recovery must remain available even if discovery is offline.
	CheckArkChannels func(context.Context) error `mapstructure:"-"`
}

// CreditConfig configures the daemon-owned credit subsystem.
type CreditConfig struct {
	// AutoRedeemDisabled turns off the wallet-owned auto-redeem that
	// materializes idle available credits back into a vTXO. Auto-redeem is
	// on by default; operators who prefer to manage credit redemption
	// manually set this to true.
	AutoRedeemDisabled bool `mapstructure:"autoredeemdisabled"`

	// AutoRedeemMinSat optionally delays redemption above the live operator
	// VTXO floor. A settled receive triggers at or above the greater of
	// this value and the live floor; zero uses the live floor alone.
	AutoRedeemMinSat uint64 `mapstructure:"autoredeemminsat"`

	// MaxAwaitingPolls caps how many reconciliation polls a pay top-up,
	// credit-only pay, or redemption may take before terminal failure. It
	// does not cap inbound credit receives because the server-owned invoice
	// lifecycle is authoritative for those operations. It is the
	// backstop that stops a credit-backed send from parking forever when
	// the server never reports a terminal state (wavelength#880). Zero
	// applies credit.DefaultMaxAwaitingPolls: the fail-fast bound cannot be
	// disabled from config because an unbounded wait is the hang this
	// guards against; operators who need a longer ceiling set an explicit
	// larger value.
	MaxAwaitingPolls uint32 `mapstructure:"maxawaitingpolls"`
}

// MaxAwaitingPollsOrDefault resolves the awaiting-state poll cap the credit
// registry runs with. A zero value (the default) is coerced to
// credit.DefaultMaxAwaitingPolls so the production daemon never runs with the
// unbounded wait that lets a credit-backed send hang forever
// (wavelength#880); a non-zero value is an explicit operator override.
func (c CreditConfig) MaxAwaitingPollsOrDefault() uint32 {
	if c.MaxAwaitingPolls == 0 {
		return credit.DefaultMaxAwaitingPolls
	}

	return c.MaxAwaitingPolls
}

// SwapVHTLCRecoveryConfig controls automatic escalation from cooperative vHTLC
// retry to daemon-owned on-chain recovery. Arming is still immediate and cheap;
// this policy only gates the expensive unroll transition.
type SwapVHTLCRecoveryConfig struct {
	// AutoEscalate allows the daemon-owned swap runtime to start on-chain
	// recovery without a manual command once the grace/deadline policy says
	// cooperative retry is no longer safe or useful.
	// New receive exits still require a readable height and enough time
	// for exit ancestry plus claim CSV before the sender can refund.
	AutoEscalate bool `mapstructure:"autoescalate"`

	// CooperativeFailureGracePeriod is measured from the first cooperative
	// vHTLC send failure. While the period is open, the swap runtime keeps
	// retrying cooperative settlement unless deadline pressure overrides
	// the wait.
	CooperativeFailureGracePeriod time.Duration `mapstructure:"cooperativefailuregraceperiod"` //nolint:ll

	// MinRecoveryMarginBlocks triggers deadline pressure before the latest
	// viable claim-exit start, accounting for ancestry and claim CSV. It
	// may override grace, but cannot authorize an already-too-late exit.
	MinRecoveryMarginBlocks uint32 `mapstructure:"minrecoverymarginblocks"`

	// MaxFeeRateSatPerKW caps the final vHTLC recovery exit-spend fee rate.
	MaxFeeRateSatPerKW int32 `mapstructure:"maxfeeratesatperkw"`
}

// WithDefaults fills unset numeric vHTLC recovery fields with production
// defaults while preserving AutoEscalate. This lets operators set
// autoescalate=false without that explicit manual-recovery mode being rewritten
// back to the default automatic policy.
func (c SwapVHTLCRecoveryConfig) WithDefaults() SwapVHTLCRecoveryConfig {
	if c.MinRecoveryMarginBlocks == 0 {
		c.MinRecoveryMarginBlocks = DefaultSwapRecoveryMinMarginBlocks
	}
	if c.MaxFeeRateSatPerKW == 0 {
		c.MaxFeeRateSatPerKW = DefaultSwapRecoveryMaxFeeRateSatPerKW
	}

	return c
}

// SwapRecoveryResult summarizes vHTLC recovery work performed by the optional
// swap runtime during seed restore.
type SwapRecoveryResult struct {
	// RecoveredVHTLCs counts recoverable rows returned by the swap server
	// that had vHTLC metadata the runtime could validate.
	RecoveredVHTLCs uint32

	// RecoveredVHTLCRefunds counts pay-side refund recovery rows armed
	// from recovered in-swaps.
	RecoveredVHTLCRefunds uint32

	// RecoveredVHTLCClaims counts receive-side claim recovery rows armed
	// from recovered out-swaps.
	RecoveredVHTLCClaims uint32
}

// SwapBackend is the in-Go handle exposed by swapclientserver after Register
// completes. It lets higher-level subservers (such as the wavewalletrpc
// subserver) drive the swap runtime without dialing the daemon's gRPC server
// from inside the same process. The interface is intentionally small and grows
// only as new wallet-layer needs arise.
type SwapBackend interface {
	// ResumePending re-arms background workers for every persisted
	// pending swap session. It is idempotent: payment hashes already
	// owned by an active worker are skipped. Callers invoke it once
	// when the active resume policy is allowed to start background
	// workers.
	ResumePending(ctx context.Context)

	// RecoverVHTLCs asks the swap runtime to discover swap-server-owned
	// recoverable vHTLC rows and arm daemon-owned recovery jobs.
	RecoverVHTLCs(ctx context.Context) (*SwapRecoveryResult, error)
}

// ActivityStore is the wavewalletrpc subserver's handle on the canonical
// activity log. *db.ActivityPersistenceStore satisfies it; the projector
// writes through ProjectEntry from the emit sites and the startup backfill,
// and the List read path pages current-state rows through ListEntries. The
// interface keeps the daemon-side store out of the swapwallet build-tag
// boundary and lets tests pass nil.
type ActivityStore interface {
	// ProjectEntry advances the activity row to the projected state and
	// records the transition, atomically. It returns the event_seq assigned
	// to the appended transition, or 0 when the projection was
	// change-suppressed (no transition, so nothing to emit).
	ProjectEntry(ctx context.Context,
		p db.ActivityProjection) (int64, error)

	// RepairCreditReceivePollCap atomically reopens only a receive row
	// carrying the exact legacy local poll-cap failure and appends its
	// corrective pending event. Ordinary terminal rows remain immutable.
	RepairCreditReceivePollCap(ctx context.Context, p db.ActivityProjection,
		failedStatus int64, legacyFailureReason string) (int64, error)

	// GetEntry returns the current durable projection for one canonical id.
	// The live projector uses it to retain immutable request context in a
	// later sparse lifecycle event.
	GetEntry(ctx context.Context,
		canonicalID string) (sqlc.ActivityEntry, error)

	// RemoveEntry deletes a projection and its transition events after the
	// history merger proves that the row is internal accounting rather than
	// user activity. The underlying accounting ledger is not changed.
	RemoveEntry(ctx context.Context, canonicalID string) error

	// ListEntries returns up to limit current-state rows newest-first,
	// starting after the (cursorCreated, cursorID) keyset. A cursorCreated
	// of 0 starts from the newest row.
	ListEntries(ctx context.Context, cursorCreated int64, cursorID string,
		limit int32) ([]sqlc.ActivityEntry, error)

	// ListEntriesByKindStatus returns up to limit rows of the given kind
	// and status, paged by canonical_id ascending after cursorID. It backs
	// the startup rehydration of the wallet-local pending map, scanning
	// only the matching rows rather than decoding the whole feed.
	ListEntriesByKindStatus(ctx context.Context, kind, status int64,
		cursorID string, limit int32) ([]sqlc.ActivityEntry, error)

	// PullEvents returns up to limit append-only transition rows with
	// event_seq strictly greater than cursor, oldest-first. It is the
	// resumable-subscribe replay primitive: a reconnecting client passes
	// the last event_seq it processed and receives everything after it.
	PullEvents(ctx context.Context, cursor int64,
		limit int32) ([]sqlc.ActivityEvent, error)

	// CountByStatus returns the number of current-state rows in the given
	// status. It backs the wallet status summary's full-feed pending count,
	// which the paginated List path cannot report.
	CountByStatus(ctx context.Context, status int64) (int64, error)
}

// SwapWalletConfig configures the optional wavewalletrpc subserver. The struct
// is present in all builds so configuration files stay stable, but the
// fields are only consumed when the daemon is compiled with both the
// wavewalletrpc and swapruntime build tags.
type SwapWalletConfig struct {
	// Deadline is the wallet-level timeout applied to every PENDING
	// entry. When an entry is older than this duration without
	// transitioning to a terminal state, the runtime overlays its
	// status as FAILED with failure_reason="timed_out" so the user
	// surface never hangs on a stuck swap. Zero means use the
	// package default (30 minutes). The wallet deadline lives ABOVE
	// the swap FSM's own deadline; it never mutates underlying swap
	// state.
	Deadline time.Duration `mapstructure:"deadline"`

	// DefaultListLimit is the page size used when a List or
	// SubscribeWallet snapshot request omits a limit. Zero means use
	// the package default (100). The configured value is also clamped
	// to MaxListLimit so a misconfiguration cannot silently fan out
	// unbounded DB work.
	DefaultListLimit uint32 `mapstructure:"defaultlistlimit"`

	// MaxListLimit caps the per-call list page size. Larger callers
	// are clamped to this maximum. Zero means use the package default
	// (1000).
	MaxListLimit uint32 `mapstructure:"maxlistlimit"`

	// SubscribeBuffer is the per-subscriber channel buffer used by
	// SubscribeWallet. A slow consumer drops updates when its buffer
	// saturates; it can reconcile via List on reconnect. Zero means
	// use the package default (32).
	SubscribeBuffer uint32 `mapstructure:"subscribebuffer"`
}

// MailboxEdgeFactory constructs the mailbox edge client used by the
// serverconn runtime. The base client already carries the daemon's configured
// operator RPC auth, so wrappers must delegate to it rather than rebuilding a
// client from the raw connection.
type MailboxEdgeFactory func(
	conn grpc.ClientConnInterface, base mailboxpb.MailboxServiceClient,
) mailboxpb.MailboxServiceClient

// LndConfig holds connection parameters for the backing lnd node.
type LndConfig struct {
	// Host is the network address of the lnd gRPC interface.
	Host string `mapstructure:"host"`

	// TLSPath is the path to lnd's TLS certificate file. If empty, the
	// default lnd TLS cert location is used.
	TLSPath string `mapstructure:"tlspath"`

	// MacaroonPath is the full path to the lnd admin macaroon. If empty,
	// the default lnd macaroon location for the active network is used.
	MacaroonPath string `mapstructure:"macaroonpath"`

	// RPCTimeout is the maximum duration for individual RPC calls to
	// lnd. If zero, DefaultRPCTimeout is used.
	RPCTimeout time.Duration `mapstructure:"rpctimeout"`

	// Account is the lnd wallet account this daemon may spend from. It
	// bounds coin selection, change, address derivation and signing, but
	// not what the daemon can observe: imported boarding scripts live in
	// lnd's watch-only account and stay visible either way.
	//
	// Empty selects lndbackend.DefaultWalletAccount, lnd's built-in
	// "default" account, which is where a freshly funded node keeps its
	// coins. Set this when several daemons share one lnd node, so that one
	// daemon's spending cannot drain another's funds. The named account
	// must already exist on the node (lnd's `wallet accounts create`) and
	// must be taproot-scoped: every lnd address this daemon derives for
	// itself asks for a taproot address, and lnd resolves a custom account
	// name within the key scope implied by the requested address type, so
	// an account created under any other scope resolves as "not found".
	Account string `mapstructure:"account"`
}

// ServerConfig holds connection parameters for the ark operator's mailbox
// edge server.
type ServerConfig struct {
	// Host is the ark operator endpoint. Its meaning follows Transport:
	// host:port for gRPC, or an HTTP gateway base URL for REST. Empty
	// selects the configured network+transport default.
	Host string `mapstructure:"host"`

	// Transport selects the daemon-owned outbound transport for ArkService
	// and MailboxService clients. OOR traffic uses the mailbox edge, so it
	// follows this selector as well. Empty values default to gRPC.
	Transport string `mapstructure:"transport"`

	// TLSCertPath is the path to the operator's TLS certificate for
	// verifying the server connection. If empty, the system cert pool
	// is used.
	TLSCertPath string `mapstructure:"tlscertpath"`

	// Insecure disables TLS for the server connection. This should only
	// be used in regtest or development environments.
	Insecure bool `mapstructure:"insecure"`

	// MacaroonPath is the path to the operator macaroon used for
	// outbound ArkService and MailboxService requests.
	MacaroonPath string `mapstructure:"macaroonpath"`

	// MaxTreeNodes caps the number of nodes accepted in a VTXO tree
	// received from the server. This prevents memory exhaustion from
	// oversized tree payloads. It also scales the aggregate batch node,
	// output, and co-signer budgets. If zero, the default of
	// roundpb.DefaultMaxTreeNodes (5,000) is used.
	MaxTreeNodes int `mapstructure:"maxtreenodes"`
}

// RPCConfig holds configuration for the daemon's own gRPC server.
type RPCConfig struct {
	// ListenAddr is the network address the gRPC server binds to when the
	// daemon opens its own TCP listener. Valid RPC configurations either
	// set ListenAddr to a non-empty address or supply Listener
	// programmatically.
	ListenAddr string `mapstructure:"listenaddr"`

	// Listener is an optional pre-created listener. When non-nil, the
	// daemon serves on this listener instead of binding to ListenAddr.
	// This enables SDK-style embedding and in-memory transports such as
	// bufconn in tests. Listener is programmatic-only and is not loaded
	// from config files.
	Listener net.Listener

	// Gateway contains the HTTP/JSON gateway configuration for the
	// daemon RPC server.
	Gateway *GatewayConfig `mapstructure:"gateway"`

	// TLSCertPath is the path to the daemon's TLS certificate. If empty,
	// one is auto-generated in the data directory.
	TLSCertPath string `mapstructure:"tlscertpath"`

	// TLSKeyPath is the path to the daemon's TLS private key. If empty,
	// one is auto-generated in the data directory.
	TLSKeyPath string `mapstructure:"tlskeypath"`

	// NoTLS disables TLS on the daemon RPC listener. This should only be
	// used by explicit local development or injected-listener paths.
	NoTLS bool `mapstructure:"notls"`

	// MacaroonPath is the path to the daemon RPC macaroon. If empty, one
	// is auto-generated under the network data directory.
	MacaroonPath string `mapstructure:"macaroonpath"`

	// NoMacaroons disables daemon RPC macaroon authentication. This should
	// only be used by explicit local development or injected-listener
	// paths.
	NoMacaroons bool `mapstructure:"no-macaroons"`
}

// GatewayConfig contains configuration for an HTTP/JSON grpc-gateway
// listener.
type GatewayConfig struct {
	// Enabled controls whether the HTTP gateway starts with its
	// owning gRPC server.
	Enabled bool `mapstructure:"enabled"`

	// ListenAddr is the network address the gateway binds to.
	ListenAddr string `mapstructure:"listenaddr"`

	// AllowedOrigins lists browser origins that may call the gateway.
	// Empty means no cross-origin browser access; requests without an
	// Origin header, such as CLI or local service calls, are still served.
	// Use "*" to allow browser requests from any origin.
	AllowedOrigins []string `mapstructure:"allowedorigins"`

	// Listener is an optional pre-created listener. When non-nil,
	// the gateway serves on this listener instead of binding to
	// ListenAddr. This is programmatic-only and is not loaded from
	// config files.
	Listener net.Listener
}

// DefaultGatewayConfig returns an enabled HTTP gateway config.
func DefaultGatewayConfig() *GatewayConfig {
	return &GatewayConfig{
		Enabled:    true,
		ListenAddr: DefaultRPCGatewayHost,
	}
}

// PprofConfig configures the optional net/http/pprof debug server.
//
// SECURITY: pprof exposes sensitive runtime and debug data — goroutine
// stacks, heap and CPU profiles, the command line, and the symbol table —
// any of which can leak internal state or enable denial-of-service. It is
// opt-in (disabled by default) and is served on its own private HTTP mux
// that is never attached to the daemon's gRPC/gateway listeners. Operators
// who enable it should bind ListenAddr to a loopback or firewalled address
// (e.g. "127.0.0.1:6060") and never expose it to untrusted networks.
type PprofConfig struct {
	// ListenAddr is the network address the pprof HTTP server binds to.
	// An empty value (the default) disables pprof entirely. A non-empty
	// value such as "127.0.0.1:6060" starts a dedicated HTTP server
	// exposing the standard net/http/pprof endpoints.
	ListenAddr string `mapstructure:"listen"`

	// BlockProfileRate, when greater than zero, is passed to
	// runtime.SetBlockProfileRate at startup to enable blocking-profile
	// collection. Zero (the default) leaves block profiling disabled.
	BlockProfileRate int `mapstructure:"blockprofilerate"`

	// MutexProfileFraction, when greater than zero, is passed to
	// runtime.SetMutexProfileFraction at startup to enable mutex-contention
	// profiling. Zero (the default) leaves mutex profiling disabled.
	MutexProfileFraction int `mapstructure:"mutexprofilefraction"`
}

// WalletConfig selects and configures the wallet backend.
type WalletConfig struct {
	// Type selects the wallet backend: "lnd" uses a connected lnd
	// node, "lwwallet" uses an in-process lightweight wallet backed
	// by btcwallet and Esplora.
	Type string `mapstructure:"type"`

	// EsploraURL is the base URL of the Esplora REST API used by the
	// lwwallet backend for chain data. Only used when Type is
	// "lwwallet". Empty falls back to the network-default endpoint
	// (see lwwallet.DefaultEsploraURL); regtest and simnet have no
	// default and must set this explicitly.
	EsploraURL string `mapstructure:"esploraurl"`

	// PollInterval controls how often the lwwallet backend polls the
	// Esplora API for new blocks. If zero,
	// DefaultEsploraPollInterval is used.
	PollInterval time.Duration `mapstructure:"pollinterval"`

	// RecoveryWindow is the address look-ahead window used during
	// lwwallet key recovery. If zero, DefaultRecoveryWindow is used.
	RecoveryWindow uint32 `mapstructure:"recoverywindow"`

	// PasswordFile is the path to a file containing the wallet
	// password for auto-unlock at daemon startup. The file contents
	// are read and trailing newlines are stripped. When set alongside
	// an existing wallet database, the daemon unlocks the wallet
	// automatically without requiring an UnlockWallet RPC call.
	PasswordFile string `mapstructure:"password_file"`

	// DBBackend selects the database engine the lwwallet backend
	// keeps btcwallet's wallet database in: "bolt" (the default) uses
	// the classic BoltDB file, "sqlite" uses a SQLite database so the
	// network directory holds no BoltDB file at all. Both live in the
	// network directory. Only used when Type is "lwwallet".
	DBBackend string `mapstructure:"dbbackend"`

	// BtcwalletPeers is a list of host:port addresses for neutrino
	// to connect to exclusively (no DNS seeding). Only used when
	// Type is "btcwallet".
	BtcwalletPeers []string `mapstructure:"btcwallet_peers"`

	// BtcwalletAddPeers is a list of additional persistent peers
	// for neutrino. DNS seeding still runs. Only used when Type is
	// "btcwallet".
	BtcwalletAddPeers []string `mapstructure:"btcwallet_addpeers"`

	// BtcwBlockSource is a local file path or HTTP(S)
	// URL that neutrino imports block headers from on startup.
	// Only used when Type is "btcwallet".
	BtcwBlockSource string `mapstructure:"btcwallet_blockheaderssource"`

	// BtcwFilterSource is a local file path or HTTP(S)
	// URL that neutrino imports compact filter headers from on
	// startup. Only used when Type is "btcwallet".
	BtcwFilterSource string `mapstructure:"btcwallet_filterheaderssource"`

	// BtcwalletDataDir is the directory for neutrino's chain data
	// (headers, cfilters). Defaults to the network data directory.
	// Only used when Type is "btcwallet".
	BtcwalletDataDir string `mapstructure:"btcwallet_datadir"`

	// FeeURL is the URL for the fee estimation API endpoint used by
	// the btcwallet/neutrino backend, since neutrino has no mempool
	// visibility. Empty falls back to the default
	// nodes.lightning.computer endpoint for the configured network;
	// regtest and simnet have no default and must set this
	// explicitly.
	FeeURL string `mapstructure:"feeurl"`

	// PersistFilters controls whether neutrino writes compact block
	// filters to disk in addition to the in-memory cache.
	PersistFilters bool `mapstructure:"persist_filters"`

	// NeutrinoSQLite stores neutrino's chain state in SQLite instead of
	// the legacy bbolt and flat-file stores. Existing bbolt data is
	// imported once on the first start (neutrino_migrations version 2);
	// the import is never skipped. Set to false to stay on bbolt.
	NeutrinoSQLite bool `mapstructure:"neutrino_sqlite"`

	// DisableGlobalLoggers prevents btcwallet/neutrino package globals
	// from being wired to the daemon logger. This is intended for
	// parallel in-process tests that collect per-test log artifacts.
	DisableGlobalLoggers bool `mapstructure:"disable_btcwallet_global_logs"`
}

// DefaultConfig returns a Config populated with sensible defaults.
func DefaultConfig() *Config {
	swapRecoveryGrace := DefaultSwapRecoveryCooperativeFailureGracePeriod
	swapRecoveryMargin := DefaultSwapRecoveryMinMarginBlocks
	swapRecoveryFeeCap := DefaultSwapRecoveryMaxFeeRateSatPerKW
	swapRecovery := SwapVHTLCRecoveryConfig{
		AutoEscalate:                  false,
		CooperativeFailureGracePeriod: swapRecoveryGrace,
		MinRecoveryMarginBlocks:       swapRecoveryMargin,
		MaxFeeRateSatPerKW:            swapRecoveryFeeCap,
	}

	return &Config{
		DataDir:    DefaultDataDir,
		Network:    DefaultNetwork,
		DebugLevel: DefaultDebugLevel,
		Lnd: &LndConfig{
			Host:       DefaultLndHost,
			RPCTimeout: DefaultRPCTimeout,
		},
		Assets: defaultAssetsConfig(),
		Server: &ServerConfig{
			Transport:    RPCTransportGRPC,
			MaxTreeNodes: roundpb.DefaultMaxTreeNodes,
		},
		RPC: &RPCConfig{
			ListenAddr: DefaultRPCHost,
			Gateway:    DefaultGatewayConfig(),
		},
		Wallet: &WalletConfig{
			Type:           DefaultWalletType,
			PollInterval:   DefaultEsploraPollInterval,
			RecoveryWindow: DefaultRecoveryWindow,
			DBBackend:      lwwallet.DBBackendBolt,
			NeutrinoSQLite: true,
		},
		Swap: &SwapConfig{
			ServerTransport:       RPCTransportGRPC,
			MaxActiveReceiveSwaps: DefaultMaxActiveReceiveSwaps,
			VHTLCRecovery:         swapRecovery,
		},
		MaxOperatorFeeSat: DefaultMaxOperatorFeeSat,
		MaxPaymentCLTV:    defaultMaxPaymentCLTV(),
		SigningWorkers:    DefaultSigningWorkers,
		OOR:               defaultOORConfig(),
		FeeEstimation: &FeeEstimationConfig{
			MempoolSpace: &MempoolSpaceFeeConfig{},
		},
		EagerRoundJoin: defaultEagerRoundJoin(),
	}
}

// Validate checks the config for internal consistency and returns an error
// if any required fields are missing or invalid.
func (c *Config) Validate() error {
	if err := c.expandPaths(); err != nil {
		return err
	}

	switch c.Network {
	case "mainnet", "testnet", "testnet4", "regtest", "simnet", "signet":
	default:
		return fmt.Errorf("unknown network %q", c.Network)
	}

	// Require explicit opt-in for mainnet to prevent accidental
	// use during development.
	if c.Network == "mainnet" && !c.AllowMainnet {
		return fmt.Errorf("running on mainnet requires " +
			"--allow-mainnet flag or allow-mainnet=true in config")
	}

	// Under the seal-time fee handshake MaxOperatorFeeSat is the
	// sole client-side defense against a server quoting an
	// excessive operator fee. A zero / negative value is a
	// misconfiguration — not a "no cap" sentinel — so refuse to
	// start rather than silently accepting any fee.
	if c.MaxOperatorFeeSat <= 0 {
		return fmt.Errorf("maxoperatorfeesat must be positive: got %d",
			c.MaxOperatorFeeSat)
	}
	if c.MaxPaymentCLTV < 0 {
		return fmt.Errorf("maxpaymentcltv must be non-negative: got %d",
			c.MaxPaymentCLTV)
	}

	if c.SigningWorkers < 0 {
		return fmt.Errorf("signingworkers must be non-negative: got %d",
			c.SigningWorkers)
	}
	if c.SigningWorkers > MaxSigningWorkers {
		return fmt.Errorf("signingworkers exceeds maximum %d: got %d",
			MaxSigningWorkers, c.SigningWorkers)
	}

	if c.OOR == nil {
		c.OOR = defaultOORConfig()
	}
	if c.OOR.Limits == nil {
		c.OOR.Limits = defaultOORConfig().Limits
	}
	if err := validateOORLimitsConfig(c.OOR.Limits); err != nil {
		return err
	}

	// A negative retry window is a misconfiguration; a zero value selects
	// the default so operators do not have to spell out the cap.
	if c.OOR.MaxTransientSubmitRetry < 0 {
		return fmt.Errorf("oor.maxsubmitretry must not be "+
			"negative: got %s", c.OOR.MaxTransientSubmitRetry)
	}
	if c.OOR.MaxTransientSubmitRetry == 0 {
		c.OOR.MaxTransientSubmitRetry = defaultMaxTransientSubmitRetry
	}

	// Validate wallet config.
	if err := c.validateWalletConfig(); err != nil {
		return err
	}
	if err := c.validateAssetsConfig(); err != nil {
		return err
	}

	// The mempool.space fee provider only composes with the lnd backend's
	// fee estimator; the lwwallet and btcwallet backends own their own fee
	// sources, so enabling it there would silently do nothing.
	if c.MempoolSpaceFeeEnabled() && c.Wallet.Type != WalletTypeLnd {
		return fmt.Errorf("feeestimation.mempoolspace is only "+
			"supported with wallet.type lnd, not %q", c.Wallet.Type)
	}

	if c.Server == nil {
		return fmt.Errorf("server config is required")
	}
	if err := validateRPCTransport(
		"server.transport", c.Server.Transport,
	); err != nil {
		return err
	}
	if c.ArkServerAddress() == "" {
		return fmt.Errorf("server host is required")
	}
	if c.Swap != nil {
		if err := validateRPCTransport(
			"swap.servertransport", c.Swap.ServerTransport,
		); err != nil {
			return err
		}
	}
	if c.RPC == nil {
		return fmt.Errorf("rpc config is required")
	}
	if c.RPC.Listener == nil && c.RPC.ListenAddr == "" {
		return fmt.Errorf("rpc listen address or injected listener " +
			"is required")
	}
	if err := c.validateRPCSecurity(); err != nil {
		return err
	}
	if err := c.validateOutboundTLS(); err != nil {
		return err
	}
	if c.RPC.Gateway == nil {
		return fmt.Errorf("rpc gateway config is required")
	}
	if c.RPC.Gateway.Enabled && c.RPC.Gateway.Listener == nil &&
		c.RPC.Gateway.ListenAddr == "" {
		return fmt.Errorf("rpc gateway listen address or injected " +
			"listener is required")
	}
	if err := c.validateGatewayListenAddr(); err != nil {
		return err
	}
	if err := validateGatewayAllowedOrigins(
		c.RPC.Gateway.AllowedOrigins,
	); err != nil {
		return err
	}
	if c.Swap != nil {
		if c.Swap.MaxActiveReceiveSwaps < 0 {
			return fmt.Errorf("swap max active receive swaps " +
				"must be non-negative")
		}
		if c.Swap.MaxActiveReceiveSwaps == 0 {
			c.Swap.MaxActiveReceiveSwaps =
				DefaultMaxActiveReceiveSwaps
		}
		c.Swap.VHTLCRecovery = c.Swap.VHTLCRecovery.WithDefaults()
		recoveryPolicy := c.Swap.VHTLCRecovery
		gracePeriod := recoveryPolicy.CooperativeFailureGracePeriod
		if gracePeriod < 0 {
			return fmt.Errorf("swap vhtlc recovery cooperative " +
				"failure grace period must be non-negative")
		}
		if recoveryPolicy.AutoEscalate && gracePeriod == 0 {
			return fmt.Errorf("swap vhtlc recovery cooperative " +
				"failure grace period must be positive when " +
				"auto escalation is enabled")
		}
		if c.Swap.VHTLCRecovery.MaxFeeRateSatPerKW <= 0 {
			return fmt.Errorf("swap vhtlc recovery max fee rate " +
				"must be positive")
		}
	}

	return nil
}

// validateWalletConfig validates the wallet backend selection, filling in
// network-default Esplora/fee URLs for the lwwallet and btcwallet backends
// when left empty.
func (c *Config) validateWalletConfig() error {
	if c.Wallet == nil {
		return fmt.Errorf("wallet config is required")
	}

	// The database backend only exists for lwwallet, but the value is
	// checked whatever the wallet type: a typo is caught at startup
	// rather than at wallet-unlock time, and asking another wallet
	// type for SQLite would otherwise be silently ignored, leaving the
	// operator believing the directory holds no BoltDB file.
	switch c.Wallet.DBBackend {
	case "", lwwallet.DBBackendBolt:
		// An empty value keeps the lwwallet default.

	case lwwallet.DBBackendSQLite:
		if c.Wallet.Type != WalletTypeLwwallet {
			return fmt.Errorf("wallet.dbbackend %s is only "+
				"supported when wallet.type is %s",
				lwwallet.DBBackendSQLite, WalletTypeLwwallet)
		}

	default:
		return fmt.Errorf("unknown wallet.dbbackend %q, valid "+
			"values: %s, %s", c.Wallet.DBBackend,
			lwwallet.DBBackendBolt, lwwallet.DBBackendSQLite)
	}

	switch c.Wallet.Type {
	case WalletTypeLnd:
		// LND backend requires a valid lnd connection config.
		if c.Lnd == nil {
			return fmt.Errorf("lnd config is required when " +
				"wallet.type is lnd")
		}
		if c.Lnd.Host == "" {
			return fmt.Errorf("lnd host is required when " +
				"wallet.type is lnd")
		}

	case WalletTypeLwwallet:
		// Lightweight wallet requires an Esplora URL for chain
		// data. An empty value falls back to the network-default
		// endpoint for networks that have one; regtest and simnet
		// still require it explicitly.
		if c.Wallet.EsploraURL == "" {
			chainParams, err := networkToChainParams(c.Network)
			if err != nil {
				return err
			}
			esploraURL, err := lwwallet.DefaultEsploraURL(
				chainParams,
			)
			if err != nil {
				return fmt.Errorf("wallet.esploraurl is " +
					"required when wallet.type is lwwallet")
			}
			c.Wallet.EsploraURL = esploraURL
		}

	case WalletTypeBtcwallet:
		// Neutrino has no mempool visibility, so fee estimation
		// always requires an external API. An empty value falls
		// back to the default nodes.lightning.computer endpoint
		// for networks that have one; regtest and simnet still
		// require it explicitly.
		if c.Wallet.FeeURL == "" {
			chainParams, err := networkToChainParams(c.Network)
			if err != nil {
				return err
			}
			feeURL, err := btcwbackend.DefaultFeeURL(chainParams)
			if err != nil {
				return fmt.Errorf("wallet.feeurl is required " +
					"when wallet.type is btcwallet")
			}
			c.Wallet.FeeURL = feeURL
		}
		err := c.Wallet.validateBtcwalletHeadersImportConfig()
		if err != nil {
			return err
		}

	default:
		return fmt.Errorf("unknown wallet type %q, valid values: lnd, "+
			"lwwallet, btcwallet", c.Wallet.Type)
	}

	return nil
}

// transportEndpoints holds the gRPC and REST addresses for one service.
type transportEndpoints struct {
	grpc string
	rest string
}

// forTransport returns the endpoint matching transport. An empty transport
// selects gRPC, matching the daemon transport default.
func (e transportEndpoints) forTransport(transport string) string {
	switch transport {
	case "", RPCTransportGRPC:
		return e.grpc

	case RPCTransportREST:
		return e.rest

	default:
		return ""
	}
}

// networkEndpoints holds the Ark and swap service defaults for one network.
type networkEndpoints struct {
	ark  transportEndpoints
	swap transportEndpoints
}

// defaultNetworkEndpoints returns the outbound service defaults for network.
// Public networks use the Lightning Labs deployments; networks without a
// public service deployment keep the historical local development endpoints.
func defaultNetworkEndpoints(network string) (networkEndpoints, bool) {
	switch network {
	case "mainnet":
		return networkEndpoints{
			ark: transportEndpoints{
				grpc: defaultMainnetServerGRPCHost,
				rest: defaultMainnetServerRESTHost,
			},
			swap: transportEndpoints{
				grpc: defaultMainnetSwapServerGRPCHost,
				rest: defaultMainnetSwapServerRESTHost,
			},
		}, true

	case "regtest", "simnet":
		return networkEndpoints{
			ark: transportEndpoints{
				grpc: DefaultServerHost,
				rest: DefaultServerHost,
			},
			swap: transportEndpoints{
				grpc: defaultSwapServerHost,
				rest: defaultSwapServerHost,
			},
		}, true

	case "testnet":
		return networkEndpoints{
			ark: transportEndpoints{
				grpc: defaultTestnet3ServerGRPCHost,
				rest: defaultTestnet3ServerRESTHost,
			},
			swap: transportEndpoints{
				grpc: defaultTestnet3SwapServerGRPCHost,
				rest: defaultTestnet3SwapServerRESTHost,
			},
		}, true

	case "testnet4":
		return networkEndpoints{
			ark: transportEndpoints{
				grpc: defaultTestnet4ServerGRPCHost,
				rest: defaultTestnet4ServerRESTHost,
			},
			swap: transportEndpoints{
				grpc: defaultTestnet4SwapServerGRPCHost,
				rest: defaultTestnet4SwapServerRESTHost,
			},
		}, true

	case "signet":
		return networkEndpoints{
			ark: transportEndpoints{
				grpc: defaultSignetServerGRPCHost,
				rest: defaultSignetServerRESTHost,
			},
			swap: transportEndpoints{
				grpc: defaultSignetSwapServerGRPCHost,
				rest: defaultSignetSwapServerRESTHost,
			},
		}, true

	default:
		return networkEndpoints{}, false
	}
}

// ArkServerAddress returns the configured Ark operator address, or the
// network+transport default when server.host is empty.
func (c *Config) ArkServerAddress() string {
	if c == nil || c.Server == nil {
		return ""
	}
	if c.Server.Host != "" {
		return c.Server.Host
	}

	defaults, ok := defaultNetworkEndpoints(c.Network)
	if !ok {
		return ""
	}

	return defaults.ark.forTransport(c.Server.Transport)
}

// legacyProofScanFloor returns the earliest block where a supported deployment
// could have created a compatible commitment on the configured public network.
// The floor is network-wide and independent of operator identity because no
// compatible deployment existed before it. Local and unknown networks use
// block 1.
func (c *Config) legacyProofScanFloor() uint32 {
	if c == nil {
		return 1
	}

	switch c.Network {
	case "mainnet":
		return defaultMainnetLegacyProofScanFloor

	case "testnet":
		return testnet3LegacyProofScanFloor

	case "testnet4":
		return testnet4LegacyProofScanFloor

	case "signet":
		return signetLegacyProofScanFloor

	default:
		return 1
	}
}

// SwapServerAddress returns the configured swap server address, or the
// network+transport default when swap.serveraddress is empty.
func (c *Config) SwapServerAddress() string {
	if c == nil || c.Swap == nil {
		return ""
	}
	if c.Swap.ServerAddress != "" {
		return c.Swap.ServerAddress
	}

	defaults, ok := defaultNetworkEndpoints(c.Network)
	if !ok {
		return ""
	}

	return defaults.swap.forTransport(c.Swap.ServerTransport)
}

// validateBtcwalletHeadersImportConfig checks that header import sources are
// configured as the pair that neutrino requires.
func (w *WalletConfig) validateBtcwalletHeadersImportConfig() error {
	blockSet := w.BtcwBlockSource != ""
	filterSet := w.BtcwFilterSource != ""

	if blockSet != filterSet {
		return fmt.Errorf("both wallet.btcwallet_blockheaderssource " +
			"and wallet.btcwallet_filterheaderssource must be " +
			"specified together for headers import")
	}

	return nil
}

// validateGatewayAllowedOrigins rejects empty CORS origins. The wildcard
// origin "*" is allowed for public browser gateways whose RPCs authenticate
// explicitly per request rather than through ambient browser credentials.
func validateGatewayAllowedOrigins(origins []string) error {
	for _, origin := range origins {
		if strings.TrimSpace(origin) == "" {
			return fmt.Errorf("rpc.gateway.allowedorigins must "+
				"contain explicit origins or '*', got %q",
				origin)
		}
	}

	return nil
}

// validateRPCTransport checks an optional RPC transport selector.
func validateRPCTransport(name, transport string) error {
	switch transport {
	case "", RPCTransportGRPC, RPCTransportREST:
		return nil

	default:
		return fmt.Errorf("%s must be %q or %q: got %q", name,
			RPCTransportGRPC, RPCTransportREST, transport)
	}
}

// validateOORLimitsConfig rejects OOR safety caps that would disable receive
// decoding or make one configured cap impossible to satisfy under another.
func validateOORLimitsConfig(limits *OORLimitsConfig) error {
	if limits.MaxCheckpoints == 0 {
		return fmt.Errorf("oor.limits.maxcheckpoints must be positive")
	}

	if limits.MaxVTXOMatches == 0 {
		return fmt.Errorf("oor.limits.maxvtxomatches must be positive")
	}

	if limits.MaxMailboxItems == 0 {
		return fmt.Errorf("oor.limits.maxmailboxitems must be positive")
	}

	if limits.MaxMailboxScriptBytes < minOORMailboxScriptBytes {
		return fmt.Errorf("oor.limits.maxmailboxscriptbytes must be "+
			"at least %d bytes", minOORMailboxScriptBytes)
	}

	if limits.MaxMailboxItems < limits.MaxCheckpoints {
		return fmt.Errorf("oor.limits.maxmailboxitems must be >= " +
			"oor.limits.maxcheckpoints")
	}

	if limits.MaxMailboxItems < limits.MaxVTXOMatches {
		return fmt.Errorf("oor.limits.maxmailboxitems must be >= " +
			"oor.limits.maxvtxomatches")
	}

	return nil
}

// networkToChainParams maps a network name string to the corresponding
// btcd chain configuration parameters.
func networkToChainParams(network string) (*chaincfg.Params, error) {
	switch network {
	case "mainnet":
		return &chaincfg.MainNetParams, nil

	case "testnet":
		return &chaincfg.TestNet3Params, nil

	case "testnet4":
		return &chaincfg.TestNet4Params, nil

	case "regtest":
		return &chaincfg.RegressionNetParams, nil

	case "simnet":
		return &chaincfg.SimNetParams, nil

	case "signet":
		return &chaincfg.SigNetParams, nil

	default:
		return nil, fmt.Errorf("unknown network %q", network)
	}
}

// NetworkDir returns the network-scoped data directory (e.g.,
// /home/user/.waved/data/regtest). Path fields are normalized by
// Validate via expandPaths, so callers must validate before reaching
// this helper.
func (c *Config) NetworkDir() string {
	return filepath.Join(c.DataDir, "data", c.Network)
}

// LogDir returns the network-scoped log directory. Path fields are
// normalized by Validate via expandPaths, so callers must validate
// before reaching this helper.
func (c *Config) LogDir() string {
	if c.LogDirPath != "" {
		return c.LogDirPath
	}

	return filepath.Join(c.DataDir, "logs", c.Network)
}

// rpcTLSCertPath returns the default daemon RPC TLS certificate path.
func (c *Config) rpcTLSCertPath() string {
	return filepath.Join(c.NetworkDir(), "tls.cert")
}

// rpcTLSKeyPath returns the default daemon RPC TLS key path.
func (c *Config) rpcTLSKeyPath() string {
	return filepath.Join(c.NetworkDir(), "tls.key")
}

// rpcMacaroonPath returns the default daemon RPC macaroon path.
func (c *Config) rpcMacaroonPath() string {
	return filepath.Join(c.NetworkDir(), "admin.macaroon")
}

// validateRPCSecurity normalizes daemon RPC TLS and macaroon paths.
func (c *Config) validateRPCSecurity() error {
	if c.Network == "mainnet" && c.RPC.Listener == nil &&
		!c.AllowInsecureMainnet {

		if c.RPC.NoTLS {
			return fmt.Errorf("rpc.notls cannot be used on " +
				"mainnet TCP listeners unless " +
				"allow-insecure-mainnet is set")
		}
		if c.RPC.NoMacaroons {
			return fmt.Errorf("rpc.no-macaroons cannot be used " +
				"on mainnet TCP listeners unless " +
				"allow-insecure-mainnet is set")
		}
	}

	if !c.RPC.NoTLS {
		switch {
		case c.RPC.TLSCertPath == "" && c.RPC.TLSKeyPath == "":
			c.RPC.TLSCertPath = c.rpcTLSCertPath()
			c.RPC.TLSKeyPath = c.rpcTLSKeyPath()

		case c.RPC.TLSCertPath == "" || c.RPC.TLSKeyPath == "":
			return fmt.Errorf("rpc.tlscertpath and " +
				"rpc.tlskeypath must be set together")
		}
	}

	if !c.RPC.NoMacaroons && c.RPC.MacaroonPath == "" {
		c.RPC.MacaroonPath = c.rpcMacaroonPath()
	}

	return nil
}

// validateOutboundTLS refuses plaintext links to the operator and to the swap
// server on mainnet unless allow-insecure-mainnet is set. Both links carry the
// client's mailbox credentials and payment traffic.
func (c *Config) validateOutboundTLS() error {
	if c.Network != "mainnet" || c.AllowInsecureMainnet {
		return nil
	}

	if c.Server != nil && c.Server.Insecure {
		return fmt.Errorf("server.insecure is refused on mainnet " +
			"unless allow-insecure-mainnet is set")
	}
	if c.Swap != nil && c.Swap.ServerInsecure {
		return fmt.Errorf("swap.serverinsecure is refused on mainnet " +
			"unless allow-insecure-mainnet is set")
	}

	// A REST address with an explicit http:// scheme is used as given,
	// whatever the insecure flags say.
	addrs := []struct {
		name string
		addr string
	}{
		{
			name: "server.host",
			addr: c.ArkServerAddress(),
		},
		{
			name: "swap.serveraddress",
			addr: c.SwapServerAddress(),
		},
	}
	for _, a := range addrs {
		if strings.HasPrefix(strings.ToLower(a.addr), "http://") {
			return fmt.Errorf("%s %q is plaintext HTTP, which is "+
				"refused on mainnet unless "+
				"allow-insecure-mainnet is set", a.name, a.addr)
		}
	}

	return nil
}

// validateGatewayListenAddr keeps the HTTP/JSON gateway on loopback on
// mainnet. The gateway serves plain HTTP and forwards the macaroon header, so
// a reachable bind address exposes the credential to the network.
func (c *Config) validateGatewayListenAddr() error {
	gateway := c.RPC.Gateway
	if c.Network != "mainnet" || c.AllowInsecureMainnet ||
		!gateway.Enabled || gateway.Listener != nil {
		return nil
	}

	host, _, err := net.SplitHostPort(gateway.ListenAddr)
	if err != nil {
		return fmt.Errorf("invalid rpc.gateway.listenaddr %q: %w",
			gateway.ListenAddr, err)
	}

	if isLoopbackListenHost(host) {
		return nil
	}

	return fmt.Errorf("rpc.gateway.listenaddr %q must be a loopback "+
		"address on mainnet unless allow-insecure-mainnet is set",
		gateway.ListenAddr)
}

// isLoopbackListenHost reports whether a listener bound to host is reachable
// only over loopback. An empty host binds every interface.
func isLoopbackListenHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	addr, err := netip.ParseAddr(host)

	return err == nil && addr.IsLoopback()
}

// expandPaths normalizes filesystem path fields by expanding a leading tilde to
// the user's home directory. expandTilde is a no-op on empty strings and on
// paths that don't start with "~", so URL-or-path fields (e.g. BtcwBlockSource,
// BtcwFilterSource) pass through unchanged.
func (c *Config) expandPaths() error {
	fields := []*string{
		&c.DataDir,
		&c.LogDirPath,
	}

	if c.Lnd != nil {
		fields = append(fields,
			&c.Lnd.TLSPath, &c.Lnd.MacaroonPath,
		)
	}

	if c.Server != nil {
		fields = append(
			fields, &c.Server.TLSCertPath, &c.Server.MacaroonPath,
		)
	}

	if c.RPC != nil {
		fields = append(
			fields, &c.RPC.TLSCertPath, &c.RPC.TLSKeyPath,
			&c.RPC.MacaroonPath,
		)
	}

	if c.Wallet != nil {
		fields = append(
			fields, &c.Wallet.PasswordFile,
			&c.Wallet.BtcwalletDataDir, &c.Wallet.BtcwBlockSource,
			&c.Wallet.BtcwFilterSource,
		)
	}

	if c.Swap != nil {
		fields = append(
			fields, &c.Swap.DatabaseFileName,
			&c.Swap.ServerTLSCertPath,
		)
	}

	for _, p := range fields {
		expanded, err := expandTilde(*p)
		if err != nil {
			return fmt.Errorf("expand path %q: %w", *p, err)
		}
		*p = expanded
	}

	return nil
}

// expandTilde replaces a leading ~ or ~/ with the user's home
// directory. For example, "~/.waved" becomes "/home/user/.waved".
// It returns an error if the home directory cannot be determined.
func expandTilde(path string) (string, error) {
	if len(path) == 0 || path[0] != '~' {
		return path, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolving home directory: %w", err)
	}

	// Strip the leading "~" and any path separator that follows
	// it, so filepath.Join receives a relative suffix. Without
	// this, "~/.waved" would produce path[1:] == "/.waved"
	// which is absolute and causes Join to discard home.
	suffix := path[1:]
	if len(suffix) > 0 && os.IsPathSeparator(suffix[0]) {
		suffix = suffix[1:]
	}

	return filepath.Join(home, suffix), nil
}
