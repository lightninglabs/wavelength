package arkchannel

import (
	"errors"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// Event is a closed set of durable Ark-channel facts.
type Event interface {
	eventSealed()
}

// OORPreparationStarted records that the funder may now reserve wallet VTXOs
// for this channel. Persisting this fact before selection makes an interrupted
// preparation discoverable after a restart.
type OORPreparationStarted struct{}

func (*OORPreparationStarted) eventSealed() {}

// ExpirePrePONR abandons an armed channel only while its OOR commit action
// cannot have started. Replaying a stale expiry after the commit gate is a
// durable no-op rather than a generic failure.
type ExpirePrePONR struct {
	Reason string

	// PreparationAbsent is local evidence from a lookup by the durable
	// OOR key after the preparation lease expired.
	PreparationAbsent bool
}

func (*ExpirePrePONR) eventSealed() {}

// BindVTXO records the exact output of a durable prepared OOR transfer.
type BindVTXO struct {
	Binding VTXOBinding
}

func (*BindVTXO) eventSealed() {}

// FundingFinalized records that one endpoint's native lnd funding manager has
// persisted both initial commitments.
type FundingFinalized struct {
	Party Party
}

func (*FundingFinalized) eventSealed() {}

// BackingSigned records the fully signed VTXO-to-channel transaction.
type BackingSigned struct {
	Backing Backing
}

func (*BackingSigned) eventSealed() {}

// FundingCanceled records that lnd removed the abandoned pending channel.
type FundingCanceled struct{}

func (*FundingCanceled) eventSealed() {}

// OORFinalized records that the prepared OOR transfer completed at the Ark
// operator and the channel-policy VTXO now exists.
type OORFinalized struct {
	SessionID [32]byte
}

func (*OORFinalized) eventSealed() {}

// ErrActionNotReady is returned by an action handler that cannot finish yet
// but has nothing to undo, such as an activation waiting for an lnd link. An
// inline caller that just recorded an event leaves the action pending and
// carries on, since its own protocol may wait for the same condition. A resume
// replay reports it, so the worker retries and re-reads the row each time
// instead of waiting inside the action.
var ErrActionNotReady = errors.New("channel action not ready")

// ErrOORPostPONRFailure means the funding OOR failed after its point of no
// return. The source is no longer safe to release, but the channel-policy
// output has not been proven to exist, so the channel stays at its commit gate
// until the outcome is resolved.
var ErrOORPostPONRFailure = errors.New("channel OOR failed after point of no " +
	"return")

// OORUnresolved records that the prepared funding OOR failed after the
// operator co-signed it. The failure proves neither a releasable source nor a
// finalized channel-policy output, so it parks the commit gate instead of
// releasing or activating anything.
type OORUnresolved struct {
	SessionID [32]byte
}

func (*OORUnresolved) eventSealed() {}

// RecoveryPackageInstalled records that one endpoint installed and watches the
// complete source ancestry and OOR package chain.
type RecoveryPackageInstalled struct {
	Party Party
}

func (*RecoveryPackageInstalled) eventSealed() {}

// OORAborted records a definitive pre-PONR OOR failure. It proves the source
// reservation is safe to release and permits the pending lnd channel to be
// canceled.
type OORAborted struct {
	SessionID [32]byte
	Reason    string
}

func (*OORAborted) eventSealed() {}

// ChannelActive records that native lnd activated the expected channel point.
type ChannelActive struct {
	ChannelPointHash  chainhash.Hash
	ChannelPointIndex uint32
}

func (*ChannelActive) eventSealed() {}

// Materialize requests publication of the VTXO ancestry and backing. It may
// supersede a cooperative close only before both endpoints acknowledge the
// close artifact; after that point only exact backing chain evidence may do so.
type Materialize struct{}

func (*Materialize) eventSealed() {}

// SourceExpiring records that authenticated source lifetime has reached the
// local recovery deadline. Unlike an ordinary close request, it also protects
// a finalized source whose peer has not finished activation.
type SourceExpiring struct{}

func (*SourceExpiring) eventSealed() {}

// CooperativeCloseObserved records local confirmation of the exact authorized
// payout. Once expiry starts a competing exit, an off-chain receipt alone may
// not retire the native breach and commitment watchers.
type CooperativeCloseObserved struct {
	TxID chainhash.Hash
}

func (*CooperativeCloseObserved) eventSealed() {}

// SourceSpent records confirmed chain evidence that one of the channel
// source's on-path ancestors was spent.
type SourceSpent struct {
	OutPoint     wire.OutPoint
	SpendingTxID chainhash.Hash
}

func (*SourceSpent) eventSealed() {}

// BackingPublished records publication of the expected backing transaction.
type BackingPublished struct {
	TxID chainhash.Hash
}

func (*BackingPublished) eventSealed() {}

// BackingObserved records independent chain evidence for the expected backing
// transaction. It lets lnd resolution supersede an unfinished off-chain close
// without accepting a peer's claim as proof of publication.
type BackingObserved struct {
	TxID chainhash.Hash
}

func (*BackingObserved) eventSealed() {}

// ChannelClosed records completion of lnd's channel lifecycle.
type ChannelClosed struct{}

func (*ChannelClosed) eventSealed() {}

// RequestCooperativeClose fixes the replacement VTXO owners before either lnd
// endpoint stops accepting new HTLCs.
type RequestCooperativeClose struct {
	Request CooperativeCloseRequest
}

func (*RequestCooperativeClose) eventSealed() {}

// CooperativeCloseSigned records the exact locally validated hub authorization.
type CooperativeCloseSigned struct {
	Close CooperativeClose
}

func (*CooperativeCloseSigned) eventSealed() {}

// CooperativeCloseReady records the client's durable receipt of the exact
// authorization, the last barrier before OOR submission can start.
type CooperativeCloseReady struct {
	Receipt chainhash.Hash
}

func (*CooperativeCloseReady) eventSealed() {}

// CooperativeClosePublished records finalization of the exact ordinary OOR
// close. The historical type name is retained for durable compatibility.
type CooperativeClosePublished struct {
	TxID chainhash.Hash
}

func (*CooperativeClosePublished) eventSealed() {}

// ErrCooperativeCloseFailedPrePONR means the cooperative-close OOR failed
// before the operator co-signed it. The channel-policy VTXO is then provably
// unspent, so the channel can fall back to force close instead of waiting for
// the source batch to expire.
var ErrCooperativeCloseFailedPrePONR = errors.New("cooperative close OOR " +
	"failed before point of no return")

// CooperativeCloseFailed records local OOR evidence that the authorized
// cooperative close failed before its point of no return. The fixed close
// session cannot be retried, so the channel falls back to materialization.
type CooperativeCloseFailed struct {
	TxID chainhash.Hash
}

func (*CooperativeCloseFailed) eventSealed() {}

// CooperativeCloseFinalized records that one endpoint archived its lnd
// channel after the OOR close finalized.
type CooperativeCloseFinalized struct{}

func (*CooperativeCloseFinalized) eventSealed() {}

// CooperativeCloseAborted returns a pre-signature close attempt to the active
// phase and permits both lnd links to resume traffic.
type CooperativeCloseAborted struct{}

func (*CooperativeCloseAborted) eventSealed() {}

// Fail abandons negotiation before the OOR commit action becomes replayable.
type Fail struct {
	Reason string
}

func (*Fail) eventSealed() {}

// Action is side effect requested after its producing state is durable.
type Action interface {
	actionSealed()
}

// NegotiateFunding asks native lnd to negotiate against the bound VTXO.
type NegotiateFunding struct {
	Terms  Terms
	Source VTXOBinding
}

func (*NegotiateFunding) actionSealed() {}

// CommitOOR releases signing and transport for the prepared transfer only
// after both lnd endpoints have durably stored their initial commitments.
type CommitOOR struct {
	Terms  Terms
	Source VTXOBinding

	// Unresolved is set once a post-PONR failure was recorded. The replay
	// then only re-observes the session, and a failure that is still
	// unresolved is not reported again.
	Unresolved bool
}

func (*CommitOOR) actionSealed() {}

// PrepareRecovery installs the finalized source package at both endpoints
// before either native lnd channel may activate.
type PrepareRecovery struct {
	Terms  Terms
	Source VTXOBinding
}

func (*PrepareRecovery) actionSealed() {}

// AbortOOR releases the source VTXO reservation before canceling native lnd
// funding.
type AbortOOR struct {
	Terms  Terms
	Source VTXOBinding
	Reason string
}

func (*AbortOOR) actionSealed() {}

// ActivateChannel asks the virtual notifier to confirm the backing to lnd.
// The funder also replays the activation barrier with its peer, so
// activation never depends on the call that committed the OOR.
type ActivateChannel struct {
	Terms   Terms
	Source  VTXOBinding
	Backing Backing
}

func (*ActivateChannel) actionSealed() {}

// CancelFunding asks the native funding adapter to remove an abandoned lnd
// reservation before the Ark workflow becomes terminal.
type CancelFunding struct {
	Terms   Terms
	Source  VTXOBinding
	Backing *Backing
	Reason  string
}

func (*CancelFunding) actionSealed() {}

// PublishChannel first hands the channel to lnd's on-chain lifecycle, then
// publishes ancestry before the backing from either recovery-ready endpoint.
type PublishChannel struct {
	Terms   Terms
	Source  VTXOBinding
	Backing Backing
}

func (*PublishChannel) actionSealed() {}

// ForceCloseChannel asks native lnd to publish its latest commitment after
// the backing transaction is on chain.
type ForceCloseChannel struct {
	Backing Backing
}

func (*ForceCloseChannel) actionSealed() {}

// NegotiateCooperativeClose quiesces both lnd endpoints and records the hub's
// signature for an immediate 3-of-3 OOR checkpoint spend.
type NegotiateCooperativeClose struct {
	Terms   Terms
	Source  VTXOBinding
	Backing Backing
	Request CooperativeCloseRequest
}

func (*NegotiateCooperativeClose) actionSealed() {}

// PublishCooperativeClose asks the client-owned ordinary OOR actor to settle
// the authorized 3-of-3 close. The historical action name is retained for
// durable compatibility.
type PublishCooperativeClose struct {
	Terms  Terms
	Source VTXOBinding
	Close  CooperativeClose
}

func (*PublishCooperativeClose) actionSealed() {}

// FinalizeCooperativeClose archives the local lnd channel after the direct
// settlement confirmed.
type FinalizeCooperativeClose struct {
	Terms   Terms
	Source  VTXOBinding
	Backing Backing
	Request CooperativeCloseRequest
	Close   CooperativeClose
}

func (*FinalizeCooperativeClose) actionSealed() {}
