package wavewalletdk

import (
	"io"
	"time"

	"github.com/lightninglabs/wavelength/waved"
)

// MaxSigningWorkers is the largest bounded MuSig2 worker count accepted by
// the embedded daemon and mobile configuration surfaces.
const MaxSigningWorkers = waved.MaxSigningWorkers

// Config controls the embedded daemon and wallet facade.
type Config struct {
	// DurableRoundRuntime enables persisted round recovery. Keep this true
	// independently of notification consent once the wallet adopts it.
	DurableRoundRuntime bool

	// HostDrivenIngress starts mailbox intake paused. A durable host must
	// explicitly run a bounded window or call SetHostForeground(true).
	HostDrivenIngress bool

	// DaemonConfig supplies the full daemon config. When nil, wavewalletdk
	// starts from waved.DefaultConfig and applies the convenience fields
	// below.
	DaemonConfig *waved.Config

	// DataDir is the root directory for daemon and wallet state.
	DataDir string

	// Network selects the bitcoin network.
	Network string

	// DebugLevel controls daemon logging verbosity.
	DebugLevel string

	// LogWriter receives daemon logs. Nil uses waved's default stdout.
	LogWriter io.Writer

	// AllowMainnet must be true when Network is mainnet. This is an
	// enable-only convenience override; set DaemonConfig directly when
	// a caller-owned config needs an explicit false value.
	AllowMainnet bool

	// ServerAddress is the Ark operator mailbox edge server address. Empty
	// selects the daemon network+transport default.
	ServerAddress string

	// ServerTransport selects how the embedded daemon talks to the Ark
	// operator and mailbox edge. Empty defaults to gRPC.
	ServerTransport Transport

	// ServerTLSCertPath pins the Ark operator TLS certificate.
	ServerTLSCertPath string

	// ServerInsecure disables TLS for the Ark operator connection. This
	// is an enable-only convenience override; set DaemonConfig directly
	// when a caller-owned config needs an explicit false value.
	ServerInsecure bool

	// WalletType selects the backing wallet implementation.
	WalletType string

	// WalletEsploraURL is used by the lwwallet backend.
	WalletEsploraURL string

	// WalletPasswordFile enables daemon auto-unlock for lwwallet.
	WalletPasswordFile string

	// WalletPollInterval overrides the lwwallet chain poll interval.
	WalletPollInterval time.Duration

	// WalletRecoveryWindow overrides the wallet address look-ahead window.
	WalletRecoveryWindow uint32

	// WalletFeeURL is the fee estimator endpoint used by btcwallet.
	WalletFeeURL string

	// WalletBtcwalletBlockHeadersSource is a local file path or HTTP(S)
	// URL that btcwallet/neutrino imports block headers from on startup.
	WalletBtcwalletBlockHeadersSource string

	// WalletBtcwalletFilterHeadersSource is a local file path or HTTP(S)
	// URL that btcwallet/neutrino imports compact filter headers from on
	// startup.
	WalletBtcwalletFilterHeadersSource string

	// AssetsEnabled turns on Taproot Assets, which the daemon then holds
	// and verifies itself. False keeps the daemon configuration, which
	// disables assets by default.
	AssetsEnabled bool

	// AssetGroupKeys lists, as hex compressed public keys, the asset
	// groups the daemon trusts.
	AssetGroupKeys []string

	// AssetCourierAddr is the proof courier of the wallet's Taproot Asset
	// addresses, as authmailbox+universerpc://host:port. Empty keeps the
	// daemon configuration, which names no courier by default, and the
	// wallet then creates no address.
	AssetCourierAddr string

	// AssetCourierEndpoints lists the proof couriers the daemon does not
	// reach as their address says, each as host:port=target or
	// host:port=target=tlscertpath.
	AssetCourierEndpoints []string

	// SwapServerAddress is the swap server address for the selected
	// transport. Empty selects the daemon network+transport default.
	SwapServerAddress string

	// ArkChannelsEnabled permits explicit channel open, pay and receive.
	// While a channel is active, PrepareSend prefers it for invoices it can
	// pay. Receives keep their existing rail, and an empty wallet does not
	// start a peer on opt-in alone. Keep the same DataDir for
	// recovery; existing channels remain protected without this opt-in.
	ArkChannelsEnabled bool

	// SwapNotificationIssuer pins the configured swap source's compressed
	// public identity. Empty leaves swap notifications unsupported.
	SwapNotificationIssuer string

	// SwapServerTransport selects how the embedded daemon talks to the
	// swap server. Empty defaults to gRPC.
	SwapServerTransport Transport

	// SwapServerTLSCertPath pins the swap server TLS certificate.
	SwapServerTLSCertPath string

	// SwapServerInsecure disables TLS for the swap server connection.
	// This is an enable-only convenience override; set DaemonConfig
	// directly when a caller-owned config needs an explicit false value.
	SwapServerInsecure bool

	// SwapDatabaseFileName is the daemon-owned swap SQLite database path.
	SwapDatabaseFileName string

	// MaxOperatorFeeSat caps the per-round operator fee the daemon accepts.
	MaxOperatorFeeSat int64

	// MaxPaymentCLTV is the largest total Lightning payment CLTV that
	// automatic VTXO maintenance reserves. Zero preserves the daemon
	// configuration, including the swap-enabled default. Pass
	// WithMaxPaymentCLTVDisabled to Start to force an explicit zero.
	MaxPaymentCLTV int32

	// AutoRefreshFeeFloorSat is retained for configuration compatibility.
	//
	// Deprecated: automatic refresh always requires a zero fee.
	AutoRefreshFeeFloorSat int64

	// AutoRefreshFeeRatePPM is retained for configuration compatibility.
	//
	// Deprecated: automatic refresh always requires a zero fee.
	AutoRefreshFeeRatePPM uint32

	// SigningWorkers bounds concurrent VTXO MuSig2 signer sessions. Zero
	// selects the wallet-backend default and one forces serial signing.
	SigningWorkers int

	// EagerRoundJoin makes the embedded daemon's wallet drive
	// round-joining without waiting for a follow-up Board /
	// LeaveVTXOs RPC. With the flag on, freshly confirmed boarding
	// deposits join the next round automatically, and the wallet's
	// Exit / cooperative-leave path fires registration immediately
	// rather than batching. The wavewalletrpc-tagged embedded build
	// that wavewalletdk targets already defaults this to true via
	// waved.DefaultConfig, so leaving this field at the zero
	// value is the right choice for nearly every host. Set true
	// only to force the override when supplying a caller-owned
	// DaemonConfig that currently carries false. To force eager
	// round-join OFF, pass WithEagerRoundJoinDisabled() to Start
	// rather than mutating this field.
	EagerRoundJoin bool

	// BufferSize overrides the bufconn listener buffer size.
	BufferSize int
}
