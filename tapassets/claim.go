package tapassets

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/customanchor"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/tx/arktx"
	"github.com/lightninglabs/wavelength/lib/tx/psbtutil"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
)

const (
	claimStorePrefix  = "claim/"
	claimStateVersion = uint16(1)

	claimInputID  = "wavelength-claim-input"
	claimOutputID = "wavelength-claim-output"

	claimAttemptPublish = "publish"
)

var (
	// ErrClaimWitnessInvalid indicates that the finalized Taproot witness
	// for a claim transaction failed Bitcoin script-engine verification.
	ErrClaimWitnessInvalid = errors.New("claim witness failed script " +
		"verification")

	// ErrClaimJournalConflict indicates that a claim journal key already
	// holds state sealed for a different request digest.
	ErrClaimJournalConflict = errors.New("claim journaled for a " +
		"different request")
)

// ClaimRequest describes an asset claim: the owner of a confirmed composed
// output spends it through the exit leaf of its Ark policy, which moves the
// asset into the asset wallet as an ordinary holding.
type ClaimRequest struct {
	// RequestID keys the claim's journal. A retry under the same ID
	// resumes the stored claim.
	RequestID string

	// Outpoint and Output identify the composed output.
	Outpoint wire.OutPoint
	Output   *wire.TxOut

	// ExitSpend is the output's exit leaf. Its control block binds to the
	// composed output, and its required sequence is the exit delay.
	ExitSpend *arkscript.SpendPath

	// OwnerKey signs the exit leaf.
	OwnerKey keychain.KeyDescriptor

	// AssetRef is the asset the output holds.
	AssetRef tapsdk.AssetRef

	// DestinationAddress is an optional external Taproot Assets V2 address
	// that receives the claimed asset directly with automatic courier proof
	// delivery. When empty, the asset is claimed to keys derived from the
	// local asset backend wallet.
	DestinationAddress string

	// Inputs are the asset pieces the output holds, one per issuance.
	// Only a grouped asset holds more than one.
	Inputs []ClaimInput
}

// ClaimInput is one asset piece of a claimed output.
type ClaimInput struct {
	// Amount is the number of units the piece holds.
	Amount uint64

	// ProofFile is the piece's confirmed proof file, ending in the claimed
	// output. The claim journal does not bind it, so a proof rebuilt from
	// the blocks of a reorganized chain still serves a journaled claim.
	ProofFile []byte

	// OPTrueWitness authorizes the spend of the piece under its OP_TRUE
	// script key. Ignored when UseBackendSigner is true.
	OPTrueWitness [][]byte

	// UseBackendSigner asks the asset backend to sign the piece's script
	// key directly (used for direct V2 boarding deposits whose asset leaves
	// sit under wallet-derived V2 script keys rather than OP_TRUE).
	UseBackendSigner bool
}

// amount returns the units of every piece of the claimed output.
func (r *ClaimRequest) amount() (uint64, error) {
	var total uint64
	for _, claimInput := range r.Inputs {
		if claimInput.Amount > math.MaxUint64-total {
			return 0, fmt.Errorf("claimed asset amount overflow")
		}
		total += claimInput.Amount
	}

	return total, nil
}

// inputProofs returns the proof file of every piece of the claimed output.
func (r *ClaimRequest) inputProofs() [][]byte {
	proofs := make([][]byte, len(r.Inputs))
	for idx, claimInput := range r.Inputs {
		proofs[idx] = claimInput.ProofFile
	}

	return proofs
}

// ClaimResult is the signed claim transaction. It pays no fee: its last
// output is a zero-value P2A anchor that a CPFP child spends.
type ClaimResult struct {
	Tx *wire.MsgTx

	// AssetOutpoint anchors the claimed asset in the asset wallet.
	AssetOutpoint wire.OutPoint
}

// ClaimerConfig holds the dependencies of a Claimer.
type ClaimerConfig struct {
	// Wallet is the asset wallet that receives the claimed asset.
	Wallet *tapsdk.Wallet

	// Store journals each claim.
	Store Store

	// Signer signs the exit leaf with the output owner's key.
	Signer ClaimSigner
}

// ClaimSigner signs a Taproot script-path input.
type ClaimSigner interface {
	SignOutputRaw(*wire.MsgTx,
		*input.SignDescriptor) (input.Signature, error)
}

// claimDriver commits and publishes one claim through tap-sdk.
type claimDriver interface {
	Commit(context.Context, *customanchor.Request,
		customanchor.ConfirmedProofVerifier) (*commitResult, error)

	DecodePackage([]byte) (*commitResult, error)

	PublishWithInputProofs(context.Context, []byte, []byte, [][]byte) error

	ReconcileOnboarding(context.Context, []byte) error
}

// Claimer builds, signs, and records asset claims to external Taproot Assets
// V2 destination addresses.
type Claimer struct {
	driver claimDriver
	store  Store
	signer ClaimSigner

	// mu serializes claims, since each journal entry has one writer.
	mu sync.Mutex
}

// claimState is the journal of one claim. The destination address is pinned
// before the commit, so every retry seals the same transaction.
type claimState struct {
	Version            uint16      `json:"version"`
	RequestDigest      tapsdk.Hash `json:"request_digest"`
	Attempt            string      `json:"attempt,omitempty"`
	DestinationAddress string      `json:"destination_address"`

	TransferPackage []byte `json:"transfer_package,omitempty"`
	FinalAnchorPSBT []byte `json:"final_anchor_psbt,omitempty"`
	Published       bool   `json:"published"`
}

// NewClaimer constructs the tap-sdk-backed claim workflow.
func NewClaimer(cfg ClaimerConfig) (*Claimer, error) {
	switch {
	case cfg.Wallet == nil:
		return nil, fmt.Errorf("tap-sdk wallet is required")

	case cfg.Store == nil:
		return nil, fmt.Errorf("taproot asset claim store is required")

	case cfg.Signer == nil:
		return nil, fmt.Errorf("taproot asset claim signer is required")
	}

	return &Claimer{
		driver: &sdkDriver{
			wallet: cfg.Wallet,
		},
		store:  cfg.Store,
		signer: cfg.Signer,
	}, nil
}

// HasJournal reports whether requestID already has a persisted claim journal
// entry. Once a claim is journaled its destination address is pinned.
func (c *Claimer) HasJournal(ctx context.Context, requestID string) (bool,
	error) {

	_, err := c.store.Load(ctx, claimStorePrefix+requestID)
	if errors.Is(err, ErrStoreNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return true, nil
}

// Prepare commits and signs one claim, or returns the journaled claim, without
// recording it in the asset backend. Once the commit succeeds, every retry
// returns the same transaction.
func (c *Claimer) Prepare(ctx context.Context, request *ClaimRequest) (
	*ClaimResult, error) {

	if err := validateClaimRequest(request); err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	state, err := c.prepare(ctx, request)
	if err != nil {
		return nil, err
	}

	return claimResult(state)
}

// Claim prepares one claim and records it in the asset backend, or resumes the
// journaled claim. A publish whose outcome is unknown is reconciled before the
// claim is published again.
func (c *Claimer) Claim(ctx context.Context, request *ClaimRequest) (
	*ClaimResult, error) {

	if err := validateClaimRequest(request); err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	state, err := c.prepare(ctx, request)
	if err != nil {
		return nil, err
	}
	if err := c.publish(ctx, request, state); err != nil {
		return nil, err
	}

	return claimResult(state)
}

// prepare loads the claim journal, then commits and signs whatever the
// journal lacks.
func (c *Claimer) prepare(ctx context.Context, request *ClaimRequest) (
	*claimState, error) {

	state, err := c.loadState(ctx, request)
	if err != nil {
		return nil, err
	}

	committed, err := c.commit(ctx, request, state)
	if err != nil {
		return nil, err
	}
	if len(state.FinalAnchorPSBT) != 0 {
		return state, nil
	}

	state.FinalAnchorPSBT, err = c.sign(request, committed.anchorPSBT)
	if err != nil {
		return nil, fmt.Errorf("sign claim: %w", err)
	}
	if err := c.storeResult(ctx, request.RequestID, state); err != nil {
		return nil, err
	}

	return state, nil
}

// claimResult extracts the signed claim transaction from its journal.
func claimResult(state *claimState) (*ClaimResult, error) {
	packet, err := psbtutil.Parse(state.FinalAnchorPSBT)
	if err != nil {
		return nil, err
	}
	tx, err := psbt.Extract(packet)
	if err != nil {
		return nil, fmt.Errorf("extract claim transaction: %w", err)
	}

	return &ClaimResult{
		Tx: tx,
		AssetOutpoint: wire.OutPoint{
			Hash:  tx.TxHash(),
			Index: 0,
		},
	}, nil
}

// commit resumes the sealed package or commits the claim in the asset backend.
func (c *Claimer) commit(ctx context.Context, request *ClaimRequest,
	state *claimState) (*commitResult, error) {

	if len(state.TransferPackage) != 0 {
		committed, err := c.driver.DecodePackage(state.TransferPackage)
		if err != nil {
			return nil, fmt.Errorf("restore claim package: %w", err)
		}

		return committed, nil
	}

	template, err := claimTemplate(request)
	if err != nil {
		return nil, err
	}
	anchorPSBT, err := psbtutil.Serialize(template)
	if err != nil {
		return nil, err
	}
	amount, err := request.amount()
	if err != nil {
		return nil, err
	}

	inputs := make([]customanchor.AssetInput, len(request.Inputs))
	for idx, claimInput := range request.Inputs {
		witnessPlan := customanchor.AssetWitnessPlan{
			Mode: customanchor.AssetWitnessCallerProvided,
			Stack: cloneByteSlices(
				claimInput.OPTrueWitness,
			),
		}
		if claimInput.UseBackendSigner {
			witnessPlan = customanchor.AssetWitnessPlan{
				Mode: customanchor.AssetWitnessBackendSigner,
			}
		}
		inputs[idx] = customanchor.AssetInput{
			ID:        fmt.Sprintf("%s-%d", claimInputID, idx),
			AssetRef:  request.AssetRef,
			Amount:    claimInput.Amount,
			ProofFile: bytes.Clone(claimInput.ProofFile),
			Witness:   witnessPlan,
		}
	}

	// Build the claimed asset output: either directly to an external
	// Taproot Assets V2 address (with automatic courier delivery) or to
	// locally derived keys of the asset backend.
	assetOut := customanchor.AssetOutput{
		ID:                claimOutputID,
		AssetRef:          request.AssetRef,
		Amount:            amount,
		AnchorOutputIndex: 0,
		AnchorValueSat:    uint64(request.Output.Value),
		Script: customanchor.AssetScriptPlan{
			Mode: customanchor.AssetScriptV2Address,
			V2Address: &customanchor.AssetV2AddressScriptPlan{
				Address: state.DestinationAddress,
			},
		},
	}

	requestDTO := &customanchor.Request{
		Inputs: inputs,
		Outputs: []customanchor.AssetOutput{
			assetOut,
		},
		AnchorPSBT: anchorPSBT,
		Funding:    callerFundedExact(),
		PassiveAssets: customanchor.PassiveAssets{
			Policy: customanchor.PassiveReject,
		},
		LossPolicy: customanchor.LossPolicy{
			Mode: customanchor.LossReject,
		},
		SigningPlans: []customanchor.InputSigningPlan{{
			InputIndex:   0,
			CallerSigned: &customanchor.CallerSignedPlan{},
		}},
	}

	committed, err := c.driver.Commit(ctx, requestDTO, nil)
	if err != nil {
		return nil, fmt.Errorf("commit claim %q: %w", request.RequestID,
			err)
	}
	if err := validateClaimCommit(committed, amount); err != nil {
		return nil, err
	}

	state.TransferPackage = bytes.Clone(committed.packageBytes)
	if err := c.storeResult(ctx, request.RequestID, state); err != nil {
		return nil, err
	}

	return committed, nil
}

// claimTemplate is the unsigned claim: the composed output spent through its
// exit leaf, the claimed asset's anchor at the full output value, and a P2A
// anchor. It pays no fee, so it relays only with a CPFP child.
func claimTemplate(request *ClaimRequest) (*psbt.Packet, error) {
	tx := wire.NewMsgTx(arktx.TxVersion)
	tx.LockTime = request.ExitSpend.RequiredLockTime
	seq := request.ExitSpend.RequiredSequence
	if seq == 0 && request.ExitSpend.RequiredLockTime != 0 {
		seq = wire.MaxTxInSequenceNum - 1
	}
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: request.Outpoint,
		Sequence:         seq,
	})
	tx.AddTxOut(wire.NewTxOut(request.Output.Value, nil))
	tx.AddTxOut(arkscript.AnchorOutput())

	packet, err := psbt.NewFromUnsignedTx(tx)
	if err != nil {
		return nil, err
	}
	packet.Inputs[0].WitnessUtxo = cloneTxOut(request.Output)
	if err := request.ExitSpend.AttachTapLeafScript(
		&packet.Inputs[0],
	); err != nil {
		return nil, fmt.Errorf("attach exit leaf: %w", err)
	}

	return packet, nil
}

// validateClaimCommit checks that the asset backend sealed a zero-fee claim
// that moves the whole claimed amount into its first output.
func validateClaimCommit(committed *commitResult, amount uint64) error {
	switch {
	case committed == nil:
		return fmt.Errorf("claim commit result is required")

	case committed.fundingMode != customanchor.FundingCallerFundedExact:
		return fmt.Errorf("unexpected claim funding mode %d",
			committed.fundingMode)

	case committed.actualFeeSat != 0:
		return fmt.Errorf("claim must pay no fee, got %d",
			committed.actualFeeSat)

	case len(committed.outputs) == 0:
		return fmt.Errorf("claim creates no asset output")
	}

	var total uint64
	for idx := range committed.outputs {
		output := &committed.outputs[idx]
		switch {
		case output.anchorOutputIndex != 0:
			return fmt.Errorf("claimed asset anchors at output %d",
				output.anchorOutputIndex)

		case output.amount > math.MaxUint64-total:
			return fmt.Errorf("claimed asset amount overflow")
		}
		total += output.amount
	}
	if total != amount {
		return fmt.Errorf("claim moves %d units, want %d", total,
			amount)
	}

	return nil
}

// sign signs the exit leaf of the committed claim and finalizes it.
func (c *Claimer) sign(request *ClaimRequest, anchorPSBT []byte) ([]byte,
	error) {

	packet, err := psbtutil.Parse(anchorPSBT)
	if err != nil {
		return nil, err
	}
	if len(packet.UnsignedTx.TxIn) != 1 ||
		packet.UnsignedTx.TxIn[0].PreviousOutPoint != request.Outpoint {
		return nil, fmt.Errorf("committed claim does not spend %v",
			request.Outpoint)
	}

	prevFetcher := txscript.NewCannedPrevOutputFetcher(
		request.Output.PkScript, request.Output.Value,
	)
	sigHashes := txscript.NewTxSigHashes(packet.UnsignedTx, prevFetcher)
	signDesc := request.ExitSpend.BuildSignDescriptor(
		request.OwnerKey, request.Output, sigHashes, prevFetcher, 0,
	)
	sig, err := c.signer.SignOutputRaw(packet.UnsignedTx, signDesc)
	if err != nil {
		return nil, err
	}
	witness, err := request.ExitSpend.SingleSigWitness(
		sig, signDesc.HashType,
	)
	if err != nil {
		return nil, err
	}

	var encoded bytes.Buffer
	if err := psbt.WriteTxWitness(&encoded, witness); err != nil {
		return nil, err
	}
	packet.Inputs[0].FinalScriptWitness = encoded.Bytes()
	finalTx, err := psbt.Extract(packet)
	if err != nil {
		return nil, fmt.Errorf("finalize claim: %w", err)
	}
	vm, err := txscript.NewEngine(
		request.Output.PkScript, finalTx, 0,
		txscript.StandardVerifyFlags, nil,
		txscript.NewTxSigHashes(finalTx, prevFetcher),
		request.Output.Value, prevFetcher,
	)
	if err != nil {
		return nil, fmt.Errorf("%w: init claim script engine: %w",
			ErrClaimWitnessInvalid, err)
	}
	if err := vm.Execute(); err != nil {
		return nil, fmt.Errorf("%w: verify claim witness: %w",
			ErrClaimWitnessInvalid, err)
	}

	return psbtutil.Serialize(packet)
}

// publish records the signed claim in the asset backend, with the proof files
// of the claimed output, since the asset backend may never have seen its
// history. The attempt is journaled first, and a retry after an attempt
// publishes again only once the asset backend reports no record of the claim.
// The asset backend keys a transfer by its anchor transaction, so a second
// publish of the same claim attaches to the first rather than logging it twice.
func (c *Claimer) publish(ctx context.Context, request *ClaimRequest,
	state *claimState) error {

	requestID := request.RequestID

	if state.Published {
		return nil
	}

	if state.Attempt == claimAttemptPublish {
		err := c.driver.ReconcileOnboarding(ctx, state.FinalAnchorPSBT)
		if err == nil {
			return c.markPublished(ctx, requestID, state)
		}
		if !errors.Is(err, errTransferNotRecorded) {
			return err
		}
	}

	state.Attempt = claimAttemptPublish
	if err := c.storeState(ctx, requestID, state); err != nil {
		return err
	}

	err := c.driver.PublishWithInputProofs(
		ctx, state.TransferPackage, state.FinalAnchorPSBT,
		request.inputProofs(),
	)
	if err != nil {
		var attempted *customanchor.PublishAttemptError
		if errors.As(err, &attempted) && attempted.OutcomeUnknown {
			return errors.Join(ErrReconciliationRequired, err)
		}

		state.Attempt = ""

		return errors.Join(err, c.storeResult(ctx, requestID, state))
	}

	return c.markPublished(ctx, requestID, state)
}

// markPublished journals that the asset backend recorded the claim.
func (c *Claimer) markPublished(ctx context.Context, requestID string,
	state *claimState) error {

	state.Attempt = ""
	state.Published = true

	return c.storeResult(ctx, requestID, state)
}

// loadState reads the claim journal, or starts one with fresh wallet keys.
func (c *Claimer) loadState(ctx context.Context, request *ClaimRequest) (
	*claimState, error) {

	digest := claimRequestDigest(request)
	encoded, err := c.store.Load(ctx, claimStorePrefix+request.RequestID)
	if err == nil {
		var state claimState
		if err := json.Unmarshal(encoded, &state); err != nil {
			return nil, fmt.Errorf("decode taproot asset claim "+
				"state: %w", err)
		}
		if state.Version != claimStateVersion {
			return nil, fmt.Errorf("unsupported taproot asset "+
				"claim state version %d", state.Version)
		}
		if state.RequestDigest != digest {
			return nil, fmt.Errorf("%w: claim %q",
				ErrClaimJournalConflict, request.RequestID)
		}

		return &state, nil
	}
	if !errors.Is(err, ErrStoreNotFound) {
		return nil, err
	}

	state := &claimState{
		Version:            claimStateVersion,
		RequestDigest:      digest,
		DestinationAddress: request.DestinationAddress,
	}
	if err := c.storeState(ctx, request.RequestID, state); err != nil {
		return nil, err
	}

	return state, nil
}

// storeResult journals state even if the caller was cancelled, so what the
// asset backend already sealed or recorded is never forgotten.
func (c *Claimer) storeResult(ctx context.Context, requestID string,
	state *claimState) error {

	journalCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), commitJournalWriteTimeout,
	)
	defer cancel()

	return c.storeState(journalCtx, requestID, state)
}

// storeState atomically replaces the claim journal.
func (c *Claimer) storeState(ctx context.Context, requestID string,
	state *claimState) error {

	encoded, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode taproot asset claim state: %w", err)
	}

	return c.store.Store(ctx, claimStorePrefix+requestID, encoded)
}

// validateClaimRequest checks a claim before any wallet key is derived.
func validateClaimRequest(request *ClaimRequest) error {
	switch {
	case request == nil:
		return fmt.Errorf("taproot asset claim request is required")

	case request.RequestID == "":
		return fmt.Errorf("taproot asset claim request ID is required")

	case request.Output == nil || len(request.Output.PkScript) == 0:
		return fmt.Errorf("claimed output is required")

	case request.Output.Value < int64(onboardingDustFloorSat):
		return fmt.Errorf("claimed output value %d is below the "+
			"Taproot dust floor", request.Output.Value)

	case request.ExitSpend == nil || request.ExitSpend.SpendInfo == nil:
		return fmt.Errorf("claim exit spend is required")

	case request.OwnerKey.PubKey == nil:
		return fmt.Errorf("claim owner key is required")

	case request.AssetRef == "":
		return fmt.Errorf("claimed asset ref is required")

	case request.DestinationAddress == "":
		return fmt.Errorf("claim destination address is required")

	case len(request.Inputs) == 0:
		return fmt.Errorf("claimed asset inputs are required")
	}
	for idx, claimInput := range request.Inputs {
		switch {
		case claimInput.Amount == 0:
			return fmt.Errorf("claimed asset input %d has "+
				"no amount", idx)

		case len(claimInput.ProofFile) == 0:
			return fmt.Errorf("claimed asset input %d has no "+
				"proof file", idx)

		case !claimInput.UseBackendSigner &&
			len(claimInput.OPTrueWitness) == 0:
			return fmt.Errorf("claimed asset input %d has "+
				"no witness", idx)
		}
	}
	if _, err := request.amount(); err != nil {
		return err
	}

	if err := request.ExitSpend.Validate(); err != nil {
		return fmt.Errorf("claim exit spend: %w", err)
	}

	return request.ExitSpend.VerifyBindsToPkScript(request.Output.PkScript)
}

// claimRequestDigest binds a journal entry to one claim request. It leaves
// out the proof files: they only prove the pieces, and a reorganization can
// confirm the same history in other blocks.
func claimRequestDigest(request *ClaimRequest) tapsdk.Hash {
	h := sha256.New()
	h.Write([]byte("wavelength/asset-claim-request/v1"))

	writeBytes := func(data []byte) {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(data)))
		h.Write(size[:])
		h.Write(data)
	}
	writeUint := func(value uint64) {
		var encoded [8]byte
		binary.BigEndian.PutUint64(encoded[:], value)
		h.Write(encoded[:])
	}

	h.Write(request.Outpoint.Hash[:])
	writeUint(uint64(request.Outpoint.Index))
	writeUint(uint64(request.Output.Value))
	writeBytes(request.Output.PkScript)
	writeBytes(request.ExitSpend.WitnessScript)
	writeBytes(request.ExitSpend.ControlBlock)
	writeUint(uint64(request.ExitSpend.RequiredSequence))
	// Only fold non-zero locktime / witness conditions into the v1 digest
	// so existing standard deposit and VTXO claim journals (which have
	// RequiredLockTime == 0 and no Conditions) keep byte-identical digests
	// across upgrades.
	if request.ExitSpend.RequiredLockTime != 0 ||
		len(request.ExitSpend.Conditions) > 0 {

		writeUint(uint64(request.ExitSpend.RequiredLockTime))
		writeUint(uint64(len(request.ExitSpend.Conditions)))
		for _, cond := range request.ExitSpend.Conditions {
			writeBytes(cond)
		}
	}
	writeBytes(request.OwnerKey.PubKey.SerializeCompressed())
	writeBytes([]byte(request.AssetRef))
	if request.DestinationAddress != "" {
		writeBytes([]byte("dest:" + request.DestinationAddress))
	}
	writeUint(uint64(len(request.Inputs)))
	for _, claimInput := range request.Inputs {
		writeUint(claimInput.Amount)
		if claimInput.UseBackendSigner {
			writeBytes([]byte("backend-signer"))
		}
		writeUint(uint64(len(claimInput.OPTrueWitness)))
		for _, item := range claimInput.OPTrueWitness {
			writeBytes(item)
		}
	}

	var digest tapsdk.Hash
	copy(digest[:], h.Sum(nil))

	return digest
}

// cloneTxOut returns a deep copy of an output.
func cloneTxOut(out *wire.TxOut) *wire.TxOut {
	return wire.NewTxOut(out.Value, bytes.Clone(out.PkScript))
}
