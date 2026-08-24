package unroll

import (
	"context"
	"errors"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/recovery"
	"github.com/lightninglabs/wavelength/txconfirm"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
)

// ErrExitSpendNotMatured is returned by ExitSpendPolicy.BuildSpendTx when the
// caller asks the policy to build a transaction that would be non-final at the
// current chain height. Callers must defer the build until the height catches
// up to the policy's RequiredLockTime rather than retrying immediately, since
// the produced transaction would otherwise be rejected by the mempool with
// non-BIP-65-final until the absolute locktime is reached.
var ErrExitSpendNotMatured = errors.New("exit spend not matured")

// ErrExitSpendDust means the current fee quote leaves a payout below its
// script's relay dust threshold. Callers retain the claim and defer submission
// without consuming the terminal build-failure budget.
var ErrExitSpendDust = errors.New("sweep output is below dust threshold")

// ProofAssembler resolves the immutable local recovery proof for one target
// outpoint.
type ProofAssembler interface {
	// EnsureProof builds or retrieves the recovery proof for the target.
	EnsureProof(ctx context.Context,
		target wire.OutPoint) (*recovery.Proof, error)
}

// SweepWallet provides the wallet operations needed to build and sign the
// final timeout sweep.
type SweepWallet interface {
	input.Signer

	// NewWalletPkScript returns a fresh wallet-managed destination script
	// for the sweep output.
	NewWalletPkScript(ctx context.Context) ([]byte, error)
}

// ExitPolicyKind names a durable exit-spend policy. It is a typed string so
// the type system catches confused arguments where `Kind` and `Ref` would
// otherwise both be raw strings — the registry admission boundary verifies
// the pair as a single identity, and stored snapshots round-trip values
// through the typed form rather than free-form strings.
type ExitPolicyKind string

const (
	// StandardVTXOTimeoutExitPolicyKind identifies the built-in timeout
	// sweep policy for normal Ark VTXOs.
	StandardVTXOTimeoutExitPolicyKind ExitPolicyKind = "standard_vtxo_" +
		"timeout"
)

// String returns the underlying string form of the policy kind.
func (k ExitPolicyKind) String() string {
	return string(k)
}

// ExitSpendRequest carries the materialized on-chain output and local signing
// context needed to build the final exit spend.
type ExitSpendRequest struct {
	// TargetOutpoint is the materialized on-chain output to spend.
	TargetOutpoint wire.OutPoint

	// TargetOutput is the output being spent.
	TargetOutput *wire.TxOut

	// DestinationPkScript receives the recovered funds.
	DestinationPkScript []byte

	// FeeRateSatPerVByte is the selected fee rate for the exit spend.
	FeeRateSatPerVByte int64

	// CurrentHeight is the last persisted best chain height from the
	// unroll job. It may lag the live chain tip and is unused by the
	// standard policy, but is available to future policies that need
	// height context for timelock validation.
	CurrentHeight int32

	// Signer signs the exit spend.
	Signer input.Signer
}

// ExitSpendPolicyRequest identifies the durable exit policy to reconstruct.
type ExitSpendPolicyRequest struct {
	// Kind is the durable policy kind persisted with the unroll job.
	Kind ExitPolicyKind

	// Ref is an optional policy-specific durable-state reference. The
	// built-in standard timeout policy requires this to be empty;
	// non-standard policy kinds require a non-empty ref so restart can
	// reconstruct the same policy from domain-owned SQL state.
	Ref string

	// StandardDescriptor is the descriptor used by the built-in standard
	// VTXO timeout policy. Custom resolvers may ignore it when their
	// policy-specific state is addressed by Kind and Ref.
	StandardDescriptor *vtxo.Descriptor
}

// ExitSpendPolicy describes how unroll spends the materialized target output
// once the Ark lineage has been brought on chain.
type ExitSpendPolicy interface {
	// Kind returns the durable policy kind persisted with the unroll job.
	Kind() ExitPolicyKind

	// CSVDelay returns the relative delay required by this policy. The
	// wrapping proof descriptor's relative expiry must be at least this
	// value. The actor fails the sweep build if the policy declares a
	// larger CSV than the proof can satisfy, rather than broadcasting a
	// non-final transaction.
	CSVDelay() uint32

	// RequiredLockTime returns the absolute nLockTime required by this
	// policy's spend, or 0 if the policy has no absolute locktime. The
	// unroll FSM uses this value to defer broadcast until
	// CurrentHeight >= RequiredLockTime so the policy never produces a
	// non-final transaction that the mempool will reject.
	RequiredLockTime() uint32

	// FeeEstimateFallbackSatPerVByte returns the emergency fixed fee rate
	// to use when estimation is unavailable, or zero to defer construction.
	// A policy should return a positive value only when another valid spend
	// path can race it and waiting is less safe than using a low fee.
	FeeEstimateFallbackSatPerVByte() int64

	// ValidateTarget verifies this policy can spend the materialized target
	// output.
	ValidateTarget(target *wire.TxOut) error

	// BuildSpendTx builds and signs the exit transaction.
	BuildSpendTx(ctx context.Context,
		req ExitSpendRequest) (*wire.MsgTx, error)
}

// ErrAssetClaimPermanent marks deterministic asset-claim failures (such as a
// missing or invalid sealed package, policy mismatch, or missing policy
// resolver) that should consume the sweep-build retry budget and surface on
// the job rather than deferring indefinitely at every block.
var ErrAssetClaimPermanent = errors.New("asset VTXO claim failed permanently")

// ErrAssetDestinationRequired marks a matured asset VTXO exit that is safely
// confirmed on-chain and waiting for an external Taproot Assets V2 destination
// address before the final claim can be built and broadcast.
var ErrAssetDestinationRequired = errors.New("asset exit destination address " +
	"required")

// AssetExitSpendPolicy is an optional interface implemented by custom
// ExitSpendPolicy implementations (such as composed vHTLC recovery policies)
// that support asset-preserving unilateral claims.
type AssetExitSpendPolicy interface {
	// ExitSpendPath returns a copy of the compiled spend path (composed
	// with the Taproot Asset sibling root when targeting an asset output).
	ExitSpendPath() *arkscript.SpendPath

	// SignerKeyDescriptor returns the local wallet key descriptor used to
	// sign the exit leaf.
	SignerKeyDescriptor() keychain.KeyDescriptor
}

// AssetClaimRequest carries the matured asset VTXO together with the unroll
// job's exit policy identity and current chain height so the claimer can
// select either the standard VTXO exit leaf or a custom composed exit leaf
// (such as a vHTLC unilateral claim or refund) and enforce CLTV locktimes.
type AssetClaimRequest struct {
	// VTXO is the materialized asset VTXO descriptor being claimed.
	VTXO *vtxo.Descriptor

	// HeightHint bounds the block scan for confirming the VTXO's tree path.
	HeightHint uint32

	// CurrentHeight is the latest persisted chain height observed by the
	// unroll actor, used for CLTV maturity enforcement on custom exit
	// policies.
	CurrentHeight int32

	// ExitPolicyKind identifies the durable exit policy kind (empty or
	// StandardVTXOTimeoutExitPolicyKind selects the standard VTXO exit).
	ExitPolicyKind ExitPolicyKind

	// ExitPolicyRef identifies the durable policy instance (for example, a
	// vHTLC recovery job ID).
	ExitPolicyRef string
}

// AssetClaimer claims an asset VTXO whose exit leaf has matured: it spends
// the leaf through that leaf into the asset wallet, so the asset becomes an
// ordinary holding. The claim pays no fee and carries a P2A anchor, so
// txconfirm relays it with a CPFP child. Every call for one VTXO returns the
// same transaction. HeightHint bounds the scan for the confirmations of the
// VTXO's tree path.
type AssetClaimer interface {
	// ClaimAssetVTXO builds or retrieves the stable claim transaction for
	// the matured exit leaf.
	ClaimAssetVTXO(ctx context.Context,
		req AssetClaimRequest) (*wire.MsgTx, error)
}

// PreSignedExitSpendPolicy is implemented by policies whose final spend is
// fixed before the unroll actor reaches CSV maturity. Another authorized
// participant may publish that exact transaction first, so the target spend
// watcher must recognize it as successful completion instead of an external
// conflict.
type PreSignedExitSpendPolicy interface {
	ExitSpendPolicy

	// PreSignedSpendTx returns an isolated copy of the immutable, fully
	// signed final spend.
	PreSignedSpendTx() (*wire.MsgTx, error)
}

// ExitSpendPolicyResolver reconstructs a policy from the durable identity
// stored with an unroll job. Custom actor factories can inject resolvers for
// their policy families; the built-in actor default handles standard VTXO
// timeout jobs.
type ExitSpendPolicyResolver interface {
	// ResolveExitSpendPolicy returns the policy for the given kind/ref
	// pair.
	ResolveExitSpendPolicy(ctx context.Context,
		req ExitSpendPolicyRequest) (ExitSpendPolicy, error)
}

// ResolverKindSupport is an optional interface that exit-spend policy
// resolvers can implement to advertise which durable policy kinds they
// can reconstruct. The unroll registry uses this at boot to refuse to
// start when persisted non-terminal jobs reference a kind that no
// installed resolver covers, instead of silently leaving those jobs
// stuck on every block until a sweep is attempted. Implementations
// should treat unknown / empty kinds conservatively: return true for
// the kinds they can handle and false otherwise.
type ResolverKindSupport interface {
	// SupportsKind reports whether this resolver can reconstruct
	// policies for the given durable kind.
	SupportsKind(kind ExitPolicyKind) bool
}

// ChainSource is the subset of the chainsource actor API used by the unroll
// actor.
type ChainSource = chainsource.ChainSourceMsg

// TxConfirmRef is the shared tx-confirmation actor used by unroll jobs.
type TxConfirmRef = txconfirm.Msg

// VTXOStore is the descriptor store the actor uses to load its target input.
type VTXOStore = vtxo.VTXOStore

// OwnedWalletScriptChecker answers whether an on-chain pkScript belongs to
// this daemon's backing wallet. The answer comes from a durable registry the
// daemon writes when it mints a script, because the supported wallet backends
// answer script ownership differently or not at all.
//
// A script the registry has never seen returns false. For the exit-proceeds
// record that means the sweep output is not identified and no proceeds row is
// written, which loses the ability to reverse a later credit -- an
// overstatement -- rather than mis-naming somebody else's output as ours.
type OwnedWalletScriptChecker interface {
	// IsOwnedWalletScript reports whether pkScript is a backing-wallet
	// script this daemon minted.
	IsOwnedWalletScript(ctx context.Context, pkScript []byte) (bool, error)
}
