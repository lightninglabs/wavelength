package waved

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"time"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightninglabs/wavelength/internal/indexerlimits"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/lib/tx/psbtutil"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/tapassets"
	"github.com/lightninglabs/wavelength/vhtlcrecovery"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightningnetwork/lnd/keychain"
)

const recoveryTargetFetchTimeout = 30 * time.Second

// fetchIndexedRecoveryTarget authenticates as the local recovery signer for
// this exact policy. A receiver need not register the sender's funding script
// or have authored its OOR session to obtain its signed recovery material.
func (s *Server) fetchIndexedRecoveryTarget(ctx context.Context,
	job vhtlcrecovery.RecoveryJob) (*arkrpc.VTXO, error) {

	ctx, cancel := context.WithTimeout(ctx, recoveryTargetFetchTimeout)
	defer cancel()

	if s.indexer == nil {
		return nil, fmt.Errorf("recovery indexer not initialized")
	}
	policy, err := recoveryPolicy(job)
	if err != nil {
		return nil, err
	}
	if err := job.ValidateAssetMetadata(); err != nil {
		return nil, err
	}
	var script []byte
	if job.TaprootAssetRoot != nil {
		composed, err := policy.ComposeWithSiblingRoot(
			*job.TaprootAssetRoot,
		)
		if err != nil {
			return nil, fmt.Errorf("compose recovery vhtlc "+
				"pkscript: %w", err)
		}
		script, err = composed.PkScript()
		if err != nil {
			return nil, err
		}
	} else {
		script, err = policy.PkScript()
		if err != nil {
			return nil, err
		}
	}
	template, err := policy.Template.Encode()
	if err != nil {
		return nil, err
	}
	key, err := recoverySigningKey(job)
	if err != nil {
		return nil, err
	}
	factory, err := s.indexerProofSignerFactory()
	if err != nil {
		return nil, err
	}
	idx := s.indexer.WithSigner(
		factory(
			keychain.KeyDescriptor{
				PubKey: key,
				KeyLocator: keychain.KeyLocator{
					Family: keychain.KeyFamily(
						job.SignerKeyFamily,
					),
					Index: uint32(job.SignerKeyIndex),
				},
			},
		),
	)

	var cursor []byte
	var scanned uint64
	for {
		resp, err := idx.ListVTXOsByScriptsTaproot(
			ctx,
			[]indexer.TaprootScriptScope{{
				PkScript:         script,
				PolicyTemplate:   template,
				TaprootAssetRoot: job.TaprootAssetRoot,
			}},
			cursor, vtxo.DefaultIncomingAncestryIndexPageSize, nil,
		)
		if err != nil {
			return nil, fmt.Errorf("query recovery target: %w", err)
		}
		page := vtxo.FlattenListVTXOsByScriptsResponse(resp)
		for _, candidate := range page {
			scanned++
			if scanned > vtxo.DefaultIncomingAncestryMaxScan {
				return nil, fmt.Errorf("recovery index scan " +
					"limit")
			}
			op, ok := indexerVTXOOutpoint(candidate)
			if ok && op == job.VTXOOutpoint {
				return candidate, nil
			}
		}
		next := resp.GetNextCursor()
		if len(page) == 0 || len(next) == 0 ||
			bytes.Equal(next, cursor) {
			return nil, fmt.Errorf("indexed recovery target "+
				"%s missing", job.VTXOOutpoint)
		}
		if scanned >= vtxo.DefaultIncomingAncestryMaxScan {
			return nil, fmt.Errorf("recovery index scan limit")
		}
		if err := indexerlimits.ValidateVTXOsByScriptsCursor(
			next,
		); err != nil {
			return nil, fmt.Errorf("recovery index cursor: %w", err)
		}
		cursor = bytes.Clone(next)
	}
}

// buildIndexedRecoveryDescriptor verifies the complete signed path to the
// exact funded output and authenticates its expiry against the local chain
// before persisting any foreign artifacts. Only the recovery target becomes a
// descriptor; foreign inputs never enter wallet coin selection.
func (m *vhtlcRecoveryTargetMaterializer) buildIndexedRecoveryDescriptor(
	ctx context.Context, job vhtlcrecovery.RecoveryJob) (*vtxo.Descriptor,
	error) {

	ctx, cancel := context.WithTimeout(ctx, recoveryTargetFetchTimeout)
	defer cancel()

	if m.authenticateExpiry == nil {
		return nil, fmt.Errorf("recovery expiry authenticator missing")
	}
	candidate, err := m.fetchTarget(ctx, job)
	if err != nil {
		return nil, err
	}
	op, ok := indexerVTXOOutpoint(candidate)
	if !ok || op != job.VTXOOutpoint {
		return nil, fmt.Errorf("indexed recovery outpoint mismatch")
	}
	if _, err := recoveryPolicyTemplate(
		job, candidate.GetPkScript(),
	); err != nil {
		return nil, err
	}
	version := arkrpc.ConstructionVersion(
		candidate.GetConstructionVersion(),
	)
	if err := arkrpc.ValidateConstructionVersion(version); err != nil {
		return nil, err
	}
	meta, err := customRefreshMetadataFromRPC(candidate)
	if err != nil {
		return nil, err
	}
	evidence, err := m.authenticateExpiry(ctx, meta.Ancestry)
	if err != nil {
		return nil, fmt.Errorf("authenticate recovery expiry: %w", err)
	}
	meta.BatchExpiry = evidence.BatchExpiry
	meta.CreatedHeight = evidence.EarliestCommitmentHeight

	operatorKey, err := recoveryPubKey(job.ServerPubkey, "server")
	if err != nil {
		return nil, err
	}
	desc, err := recoveryDescriptor(job, &vtxo.Descriptor{
		Outpoint:            op,
		Amount:              btcutil.Amount(candidate.GetValueSat()),
		PkScript:            bytes.Clone(candidate.GetPkScript()),
		OperatorKey:         operatorKey,
		Ancestry:            meta.Ancestry,
		RoundID:             meta.RoundID,
		CommitmentTxID:      meta.CommitmentTxID,
		BatchExpiry:         meta.BatchExpiry,
		ChainDepth:          meta.ChainDepth,
		CreatedHeight:       meta.CreatedHeight,
		ConstructionVersion: version,
	})
	if err != nil {
		return nil, err
	}

	// Decode the entire validated graph before committing any package.
	// The indexer proof must include the creating package, not merely
	// supply unrelated ancestry plus unverified standalone OOR fields.
	packages := make(
		[]*db.OORPackageBundle, 0,
		len(
			candidate.GetAncestryPackages(),
		),
	)
	foundTarget := false
	var (
		targetArk         *psbt.Packet
		targetCheckpoints []*psbt.Packet
		targetRawTransfer []byte
		ancestorPackages  []oor.PackageArtifact
	)
	for _, pkg := range candidate.GetAncestryPackages() {
		ark, err := psbtutil.Parse(pkg.GetArkPsbt())
		if err != nil {
			return nil, fmt.Errorf("decode recovery ark: %w", err)
		}
		checkpoints := make(
			[]*psbt.Packet, 0,
			len(
				pkg.GetCheckpointPsbts(),
			),
		)
		for _, raw := range pkg.GetCheckpointPsbts() {
			checkpoint, err := psbtutil.Parse(raw)
			if err != nil {
				return nil, fmt.Errorf("decode recovery "+
					"checkpoint: %w", err)
			}
			checkpoints = append(checkpoints, checkpoint)
		}
		id := ark.UnsignedTx.TxHash()
		if id == op.Hash {
			foundTarget = true
			targetArk = ark
			targetCheckpoints = checkpoints
			targetRawTransfer = pkg.GetTaprootAssetTransfer()
		} else {
			ancestorPackages = append(
				ancestorPackages, oor.PackageArtifact{
					SessionID:            oor.SessionID(id),
					ArkPSBT:              ark,
					FinalCheckpointPSBTs: checkpoints,
				},
			)
		}
		packages = append(packages, &db.OORPackageBundle{
			SessionID: id, ArkPSBT: ark,
			FinalCheckpointPSBTs: checkpoints,
		})
	}
	if !foundTarget {
		return nil, fmt.Errorf("indexed recovery creating package " +
			"missing")
	}
	if job.IsAsset() {
		arkPkg, err := m.decodeAndVerifyIndexedAssetPackage(
			ctx, job, desc, targetArk, targetCheckpoints,
			ancestorPackages, targetRawTransfer,
		)
		if err != nil {
			return nil, err
		}
		desc.TaprootAssetSealedPackage = arkPkg
	}
	for _, pkg := range packages {
		if err := persistIndexedRecoveryPackage(
			ctx, m.packages, pkg,
		); err != nil {
			return nil, fmt.Errorf("persist recovery package: %w",
				err)
		}
	}

	return desc, nil
}

// recoveryDescriptor retains trusted funding metadata while deriving policy,
// signing key, and CSV from the current recovery obligation on every retry.
func recoveryDescriptor(job vhtlcrecovery.RecoveryJob,
	meta *vtxo.Descriptor) (*vtxo.Descriptor, error) {

	if meta.Outpoint != job.VTXOOutpoint || meta.Amount <= 0 ||
		(job.VTXOAmountSat > 0 &&
			int64(meta.Amount) != job.VTXOAmountSat) {
		return nil, fmt.Errorf("recovery target amount or outpoint " +
			"mismatch")
	}
	if len(meta.Ancestry) == 0 || meta.RoundID == "" ||
		meta.CommitmentTxID == (chainhash.Hash{}) ||
		meta.BatchExpiry <= 0 || meta.CreatedHeight <= 0 ||
		meta.ChainDepth < 0 {
		return nil, fmt.Errorf("recovery target metadata incomplete")
	}
	operator, err := recoveryPubKey(job.ServerPubkey, "server")
	if err != nil {
		return nil, err
	}
	// Taproot commits to x-only keys. Stored round metadata may normalize
	// the key's parity while the recovery tuple retains its original key.
	if meta.OperatorKey == nil || !bytes.Equal(
		schnorr.SerializePubKey(operator),
		schnorr.SerializePubKey(meta.OperatorKey),
	) {
		return nil, fmt.Errorf("recovery operator key mismatch")
	}
	template, err := recoveryPolicyTemplate(job, meta.PkScript)
	if err != nil {
		return nil, err
	}
	key, err := recoverySigningKey(job)
	if err != nil {
		return nil, err
	}
	delay, err := recoveryCSVDelay(job)
	if err != nil {
		return nil, err
	}
	desc := *meta
	if err := applyRecoveryAssetMetadata(job, &desc); err != nil {
		return nil, err
	}
	desc.PolicyTemplate = template
	desc.RelativeExpiry = delay
	desc.Status = vtxo.VTXOStatusUnilateralExit
	desc.ClientKey = keychain.KeyDescriptor{
		PubKey: key,
		KeyLocator: keychain.KeyLocator{
			Family: keychain.KeyFamily(job.SignerKeyFamily),
			Index:  uint32(job.SignerKeyIndex),
		},
	}

	return &desc, nil
}

// applyRecoveryAssetMetadata ensures the materialized recovery descriptor's
// Taproot Asset fields match the recovery job, preventing a plain Bitcoin
// recovery from touching an asset VTXO or an asset recovery from accepting
// mismatched asset metadata.
func applyRecoveryAssetMetadata(job vhtlcrecovery.RecoveryJob,
	desc *vtxo.Descriptor) error {

	if err := job.ValidateAssetMetadata(); err != nil {
		return err
	}
	if !job.IsAsset() {
		if desc.TaprootAssetRoot != nil {
			return vtxo.ErrAssetVTXORequiresTransition
		}

		return nil
	}

	parsedJobRef, err := tapsdk.ParseAssetRef(job.TaprootAssetRef)
	if err != nil {
		return fmt.Errorf("invalid recovery job asset ref: %w", err)
	}
	if desc.TaprootAssetRoot != nil &&
		*desc.TaprootAssetRoot != *job.TaprootAssetRoot {
		return fmt.Errorf("recovery target asset root mismatch")
	}
	if desc.TaprootAssetRef != "" {
		parsedDescRef, err := tapsdk.ParseAssetRef(desc.TaprootAssetRef)
		if err != nil || !parsedDescRef.Equivalent(parsedJobRef) {
			return fmt.Errorf("recovery target asset ref mismatch")
		}
	}
	if desc.TaprootAssetAmount != 0 &&
		desc.TaprootAssetAmount != job.TaprootAssetAmount {
		return fmt.Errorf("recovery target asset amount mismatch")
	}

	root := *job.TaprootAssetRoot
	desc.TaprootAssetRoot = &root
	desc.TaprootAssetRef = parsedJobRef.String()
	desc.TaprootAssetAmount = job.TaprootAssetAmount

	return nil
}

// decodeAndVerifyIndexedAssetPackage unmarshals the versioned Wavelength OOR
// Taproot Asset transfer container from the indexer package, validates its
// embedded tap-sdk sealed Ark package for job.VTXOOutpoint, and runs the
// daemon's full incoming asset proof verifier when wired.
func (m *vhtlcRecoveryTargetMaterializer) decodeAndVerifyIndexedAssetPackage(
	ctx context.Context, job vhtlcrecovery.RecoveryJob,
	desc *vtxo.Descriptor, targetArk *psbt.Packet,
	targetCheckpoints []*psbt.Packet,
	ancestorPackages []oor.PackageArtifact, rawTransfer []byte) ([]byte,
	error) {

	if len(rawTransfer) == 0 {
		return nil, fmt.Errorf("indexed asset recovery target %s "+
			"missing taproot asset transfer container",
			job.VTXOOutpoint)
	}
	if len(rawTransfer) > oortx.MaxTaprootAssetTransferBytes {
		return nil, fmt.Errorf("indexed asset recovery transfer "+
			"container exceeds %d bytes",
			oortx.MaxTaprootAssetTransferBytes)
	}

	var xfer oortx.TaprootAssetTransfer
	if err := xfer.UnmarshalBinary(rawTransfer); err != nil {
		return nil, fmt.Errorf("decode indexed asset transfer "+
			"container: %w", err)
	}
	if err := xfer.Validate(len(targetCheckpoints)); err != nil {
		return nil, fmt.Errorf("validate indexed asset transfer "+
			"container: %w", err)
	}

	arkPkg := bytes.Clone(xfer.ArkPackage)
	if err := m.validateAssetPackageBytes(
		arkPkg, job.VTXOOutpoint, job.TaprootAssetAmount,
	); err != nil {
		return nil, err
	}

	if m.verifyAssetPackage == nil {
		return nil, fmt.Errorf("asset recovery package verifier not " +
			"configured")
	}

	verifyReq := oor.IncomingAssetVerification{
		SessionID: oor.SessionID(targetArk.UnsignedTx.TxHash()),
		Recipient: oor.ArkRecipientOutput{
			OutputIndex: job.VTXOOutpoint.Index,
			PkScript:    bytes.Clone(desc.PkScript),
			Value:       desc.Amount,
			Asset: &oortx.RecipientAsset{
				Ref:    desc.TaprootAssetRef,
				Amount: job.TaprootAssetAmount,
				Root:   *job.TaprootAssetRoot,
			},
		},
		ArkPSBT:              targetArk,
		FinalCheckpointPSBTs: targetCheckpoints,
		AncestorPackages:     ancestorPackages,
		Metadata: oor.IncomingVTXOMetadata{
			Ancestry:       desc.Ancestry,
			RoundID:        desc.RoundID,
			CommitmentTxID: desc.CommitmentTxID,
			BatchExpiry:    desc.BatchExpiry,
			ChainDepth:     desc.ChainDepth,
			CreatedHeight:  desc.CreatedHeight,
		},
		TaprootAssetTransfer: &xfer,
	}
	if err := m.verifyAssetPackage(ctx, verifyReq); err != nil {
		return nil, fmt.Errorf("verify indexed asset recovery "+
			"package: %w", err)
	}

	return arkPkg, nil
}

// validateRecoveryAssetSealedPackage ensures an asset recovery descriptor
// carries a decodable sealed tap-sdk package matching job.TaprootAssetAmount
// before SaveVTXO or ForceExit runs.
func (m *vhtlcRecoveryTargetMaterializer) validateRecoveryAssetSealedPackage(
	desc *vtxo.Descriptor, job vhtlcrecovery.RecoveryJob) error {

	if desc == nil {
		return fmt.Errorf("asset recovery descriptor is nil")
	}
	if len(desc.TaprootAssetSealedPackage) == 0 {
		return fmt.Errorf("asset recovery target %s missing "+
			"sealed package", desc.Outpoint)
	}

	return m.validateAssetPackageBytes(
		desc.TaprootAssetSealedPackage, desc.Outpoint,
		job.TaprootAssetAmount,
	)
}

func (m *vhtlcRecoveryTargetMaterializer) validateAssetPackageBytes(
	arkPkg []byte, outpoint wire.OutPoint, expectedAmount uint64) error {

	decode := m.decodeAssetPackage
	if decode == nil {
		decode = validateRecoveryAssetPackageBytes
	}

	return decode(arkPkg, outpoint, expectedAmount)
}

func validateRecoveryAssetPackageBytes(arkPkg []byte, outpoint wire.OutPoint,
	expectedAmount uint64) error {

	if len(arkPkg) == 0 {
		return fmt.Errorf("asset recovery target %s missing "+
			"sealed package", outpoint)
	}
	sources, err := tapassets.DecodeAssetVTXOClaimInputs(arkPkg, outpoint)
	if err != nil {
		return fmt.Errorf("decode asset recovery sealed package for "+
			"%s: %w", outpoint, err)
	}
	var total uint64
	for _, src := range sources {
		if src.Amount > math.MaxUint64-total {
			return fmt.Errorf("asset recovery package amount "+
				"overflow for %s", outpoint)
		}
		total += src.Amount
	}
	if total != expectedAmount {
		return fmt.Errorf("asset recovery package holds %d units, job "+
			"expects %d", total, expectedAmount)
	}

	return nil
}
