package channelruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/arkchannel/unrollbridge"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/recovery"
	"github.com/lightninglabs/wavelength/lib/tx/psbtutil"
	"github.com/lightninglabs/wavelength/unroll"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightningnetwork/lnd/keychain"
)

// RecoveryArchive exports and installs the exact finalized source package.
// The channel-policy VTXO is recovery-only, so it never appears in wallet
// balance, coin selection, refresh, or ordinary VTXO actor recovery.
type RecoveryArchive = arkChannelRecoveryArchive

// NewRecoveryArchive constructs one endpoint-local recovery store.
func NewRecoveryArchive(vtxos *db.VTXOPersistenceStore,
	packages *db.OORArtifactPersistenceStore,
	backend chainsource.ChainBackend, log btclog.Logger,
	sink arkchannel.ChannelEventSink) (*RecoveryArchive, error) {

	return newArkChannelRecoveryArchive(vtxos, packages, backend, log, sink)
}

// ExportOORRecoveryPackage exports one exact sender-owned finalized OOR package
// without constructing a chain watcher.
func ExportOORRecoveryPackage(ctx context.Context,
	vtxos *db.VTXOPersistenceStore,
	packages *db.OORArtifactPersistenceStore,
	source arkchannel.OORRecoverySource,
	operatorKey *btcec.PublicKey) (arkchannel.RecoveryPackage, error) {

	exporter := &arkChannelRecoveryArchive{
		vtxos: vtxos, packages: packages,
	}

	return exporter.ExportOORRecoveryPackage(ctx, source, operatorKey)
}

// arkChannelRecoveryArchive exports and installs the exact finalized source
// package. The channel-policy VTXO is recovery-only, so it never appears in
// wallet balance, coin selection, refresh, or ordinary VTXO actor recovery.
type arkChannelRecoveryArchive struct {
	vtxos    *db.VTXOPersistenceStore
	packages *db.OORArtifactPersistenceStore
	watcher  *arkChannelSourceWatcher
	// A dedicated hub archive imports all packages. Two clients may
	// describe the same signed ancestor with opposite wallet directions.
	importOnly bool
}

// newArkChannelRecoveryArchive constructs one endpoint-local recovery store.
func newArkChannelRecoveryArchive(vtxos *db.VTXOPersistenceStore,
	packages *db.OORArtifactPersistenceStore,
	backend chainsource.ChainBackend, log btclog.Logger,
	sink arkchannel.ChannelEventSink) (*arkChannelRecoveryArchive, error) {

	switch {
	case vtxos == nil:
		return nil, fmt.Errorf("Ark channel VTXO store is required")

	case packages == nil:
		return nil, fmt.Errorf("Ark channel OOR package store is " +
			"required")

	case backend == nil:
		return nil, fmt.Errorf("Ark channel chain backend is required")
	}

	return &arkChannelRecoveryArchive{
		vtxos: vtxos, packages: packages,
		watcher: newArkChannelSourceWatcher(backend, log, sink),
	}, nil
}

// ExportRecoveryPackage builds the endpoint-neutral package only after the
// funder's finalized OOR artifacts are durable.
func (a *arkChannelRecoveryArchive) ExportRecoveryPackage(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms,
	source arkchannel.VTXOBinding) (arkchannel.RecoveryPackage, error) {

	if err := validateArkChannelRecoveryRequest(
		id, terms, source,
	); err != nil {
		return arkchannel.RecoveryPackage{}, err
	}
	recoverySource := arkchannel.OORRecoverySource{
		OutPoint: source.OutPoint, Amount: source.Amount,
		PkScript: source.PkScript,
	}
	recovery, err := a.buildRecoveryPackage(
		ctx, terms.VTXO.ArkOperatorKey, recoverySource,
	)
	if err != nil {
		return arkchannel.RecoveryPackage{}, err
	}
	desc, err := arkChannelRecoveryDescriptor(
		terms, source, recovery.Descriptor,
	)
	if err != nil {
		return arkchannel.RecoveryPackage{}, err
	}
	if err := a.vtxos.SaveRecoveryOnlyVTXO(ctx, desc); err != nil {
		return arkchannel.RecoveryPackage{}, fmt.Errorf("save Ark "+
			"channel recovery source: %w", err)
	}
	if err := a.packages.UpsertBinding(
		ctx, source.OutPoint, source.OORSessionID,
		source.OutPoint.Index, db.OORPackageLinkKindCreatedOutput,
	); err != nil {
		return arkchannel.RecoveryPackage{}, fmt.Errorf("bind Ark "+
			"channel recovery source: %w", err)
	}
	if _, err := a.verifySourceLineage(ctx, source.OutPoint); err != nil {
		return arkchannel.RecoveryPackage{}, fmt.Errorf("verify "+
			"exported Ark channel lineage: %w", err)
	}

	return recovery, nil
}

// ExportOORRecoveryPackage exports one exact sender-owned finalized OOR
// package. The expected operator key binds its round ancestry to the daemon's
// current Ark operator rather than to caller-provided channel terms.
func (a *arkChannelRecoveryArchive) ExportOORRecoveryPackage(
	ctx context.Context, source arkchannel.OORRecoverySource,
	operatorKey *btcec.PublicKey) (arkchannel.RecoveryPackage, error) {

	if err := source.Validate(); err != nil {
		return arkchannel.RecoveryPackage{}, err
	}
	if operatorKey == nil {
		return arkchannel.RecoveryPackage{}, fmt.Errorf("Ark " +
			"operator key is required")
	}
	var serializedOperator [33]byte
	copy(serializedOperator[:], operatorKey.SerializeCompressed())

	return a.buildRecoveryPackage(ctx, serializedOperator, source)
}

// buildRecoveryPackage resolves one sender-owned finalized OOR package and
// all locally known ancestors into endpoint-neutral recovery data.
func (a *arkChannelRecoveryArchive) buildRecoveryPackage(ctx context.Context,
	expectedOperator [33]byte, source arkchannel.OORRecoverySource) (
	arkchannel.RecoveryPackage, error) {

	target, err := a.loadSourcePackage(ctx, source)
	if err != nil {
		return arkchannel.RecoveryPackage{}, err
	}
	roots, err := a.loadSourceRoots(
		ctx, recoveryCheckpointInputs(target),
	)
	if err != nil {
		return arkchannel.RecoveryPackage{}, err
	}
	ancestry, err := recoveryAncestry(roots)
	if err != nil {
		return arkchannel.RecoveryPackage{}, err
	}
	roundID, commitmentTxID, batchExpiry, createdHeight :=
		recoveryRootMeta(roots)
	if roundID == "" || commitmentTxID == ([32]byte{}) ||
		batchExpiry == 0 || createdHeight == 0 {
		return arkchannel.RecoveryPackage{}, fmt.Errorf("Ark channel " +
			"source root metadata incomplete")
	}
	if _, err := channelOperatorKey(expectedOperator, roots); err != nil {
		return arkchannel.RecoveryPackage{}, err
	}
	// A sender persists the finalized package by session ID but does not
	// normally own or bind the output it created for the recipient. Resolve
	// from that immutable package identity before installing the output as
	// shared recovery state.
	resolved, err := a.packages.ResolveUnrollPackagesBySessionID(
		ctx, source.OutPoint, source.OutPoint.Hash,
	)
	if err != nil {
		return arkchannel.RecoveryPackage{}, fmt.Errorf("resolve Ark "+
			"channel OOR lineage: %w", err)
	}
	if err := validateRecoveryPackageRoots(
		ancestry, resolved.UnresolvedCheckpointInputs,
	); err != nil {
		return arkchannel.RecoveryPackage{}, err
	}
	constructionVersion, err := recoveryConstructionVersion(roots)
	if err != nil {
		return arkchannel.RecoveryPackage{}, err
	}
	recovery := arkchannel.RecoveryPackage{
		Descriptor: arkchannel.RecoveryDescriptor{
			RoundID: roundID, CommitmentTxID: commitmentTxID,
			BatchExpiry: batchExpiry,
			ChainDepth: recoveryChainDepth(
				roots, len(resolved.Packages),
			),
			CreatedHeight:       createdHeight,
			ConstructionVersion: int32(constructionVersion),
		},
		Packages: make(
			[]arkchannel.RecoveryOORPackage, 0,
			len(resolved.Packages),
		),
	}
	for i := range ancestry {
		treePath, err := db.SerializeTree(ancestry[i].TreePath)
		if err != nil {
			return arkchannel.RecoveryPackage{}, fmt.Errorf(
				"serialize Ark channel ancestry %d: %w", i, err)
		}
		recovery.Descriptor.Ancestry = append(
			recovery.Descriptor.Ancestry,
			arkchannel.RecoveryAncestry{
				TreePath:       treePath,
				CommitmentTxID: ancestry[i].CommitmentTxID,
				InputIndices: append(
					[]uint32(nil),
					ancestry[i].InputIndices...,
				),
				TreeDepth:        ancestry[i].TreeDepth,
				CommitmentHeight: ancestry[i].CommitmentHeight,
			},
		)
	}
	for i := range resolved.Packages {
		entry, err := recoveryOORPackage(resolved.Packages[i])
		if err != nil {
			return arkchannel.RecoveryPackage{}, fmt.Errorf(
				"serialize Ark channel OOR package %d: %w", i,
				err)
		}
		recovery.Packages = append(recovery.Packages, entry)
	}
	if err := recovery.ValidateOORSource(source); err != nil {
		return arkchannel.RecoveryPackage{}, err
	}

	return recovery, nil
}

// InstallRecoveryPackage writes every artifact, validates local resolution,
// and arms all ancestry watches before returning the activation barrier.
func (a *arkChannelRecoveryArchive) InstallRecoveryPackage(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms, source arkchannel.VTXOBinding,
	recovery arkchannel.RecoveryPackage) error {

	if err := validateArkChannelRecoveryRequest(
		id, terms, source,
	); err != nil {
		return err
	}
	if err := recovery.Validate(source); err != nil {
		return err
	}
	desc, err := arkChannelRecoveryDescriptor(
		terms, source, recovery.Descriptor,
	)
	if err != nil {
		return err
	}
	if err := validateArkChannelRecoveryProof(
		ctx, desc, recovery, a.watcher.backend,
	); err != nil {
		return fmt.Errorf("authenticate Ark channel recovery: %w", err)
	}
	for i := range recovery.Packages {
		entry := recovery.Packages[i]
		arkPSBT, checkpoints, err := parseRecoveryOORPackage(entry)
		if err != nil {
			return fmt.Errorf("parse Ark channel OOR package "+
				"%d: %w", i, err)
		}
		direction := db.OORPackageDirection(entry.Direction)
		if a.importOnly {
			direction = db.OORPackageDirectionIncoming
		}
		if err := a.packages.UpsertPackage(
			ctx, direction, entry.SessionID, arkPSBT, checkpoints,
		); err != nil {
			return fmt.Errorf("store Ark channel OOR package "+
				"%d: %w", i, err)
		}
	}
	existing, err := a.vtxos.GetVTXO(ctx, source.OutPoint)
	switch {
	case err == nil:
		// Recovery installation is replayable after a close path has
		// selected its final CSV delay. Preserve that mutable field
		// while SaveRecoveryOnlyVTXO verifies every immutable
		// descriptor field.
		desc.RelativeExpiry = existing.RelativeExpiry

	case !errors.Is(err, vtxo.ErrVTXONotFound):
		return fmt.Errorf("load Ark channel recovery source: %w", err)
	}
	if err := a.vtxos.SaveRecoveryOnlyVTXO(ctx, desc); err != nil {
		return fmt.Errorf("save Ark channel recovery source: %w", err)
	}
	if err := a.packages.UpsertBinding(
		ctx, source.OutPoint, source.OORSessionID,
		source.OutPoint.Index, db.OORPackageLinkKindCreatedOutput,
	); err != nil {
		return fmt.Errorf("bind Ark channel OOR source: %w", err)
	}
	proof, err := a.verifySourceLineage(ctx, source.OutPoint)
	if err != nil {
		return fmt.Errorf("verify installed Ark channel lineage: %w",
			err)
	}
	height, _, err := a.watcher.backend.BestBlock(ctx)
	if err != nil {
		return err
	}
	if err := validateArkChannelRecoveryWindow(
		proof, terms.VTXO.FunderDelay, height,
	); err != nil {
		return err
	}
	if err := a.watcher.Track(ctx, id, desc); err != nil {
		return fmt.Errorf("watch Ark channel source: %w", err)
	}

	return nil
}

// RestoreWatches re-arms every channel whose Ark source still secures either
// an open channel or the replacement VTXOs from an in-Ark refresh.
func (a *arkChannelRecoveryArchive) RestoreWatches(ctx context.Context,
	records []arkchannel.Record) error {

	return restoreArkChannelSourceWatches(
		ctx, records, a.vtxos.GetVTXO, a.watcher.Track,
	)
}

// SourceExpiring derives the exit deadline from authenticated, persisted
// evidence. Peer metadata and wall-clock time cannot extend a batch's life.
func (a *arkChannelRecoveryArchive) SourceExpiring(ctx context.Context,
	terms arkchannel.Terms, source arkchannel.VTXOBinding, height int32) (
	bool, error) {

	desc, err := a.vtxos.GetVTXO(ctx, source.OutPoint)
	if err != nil {
		return false, err
	}
	deadline, err := arkchannel.SourceMaterializationHeight(
		desc.BatchExpiry, terms.VTXO.FunderDelay,
	)
	if err != nil {
		return false, err
	}
	if height < 0 {
		return false, fmt.Errorf("current chain height is unavailable")
	}

	return height >= deadline, nil
}

// arkChannelSourceWatchTracker arms source watches for one durable channel.
type arkChannelSourceWatchTracker func(context.Context, arkchannel.ID,
	*vtxo.Descriptor) error

// restoreArkChannelSourceWatches restores every eligible source independently
// so one damaged record cannot suppress protection for healthy channels.
func restoreArkChannelSourceWatches(ctx context.Context,
	records []arkchannel.Record,
	load func(context.Context, wire.OutPoint) (*vtxo.Descriptor, error),
	track arkChannelSourceWatchTracker) error {

	failures := make([]arkchannel.ResumeFailure, 0)
	for i := range records {
		snapshot := records[i].Snapshot
		if !shouldRestoreArkChannelSourceWatch(snapshot) {
			continue
		}
		desc, err := load(ctx, snapshot.Source.OutPoint)
		if err != nil {
			failures = append(failures, arkchannel.ResumeFailure{
				ChannelID: snapshot.Terms.ID,
				Err: fmt.Errorf(
					"load recovery source: %w", err,
				),
			})

			continue
		}
		if err := track(
			ctx, snapshot.Terms.ID, desc,
		); err != nil {

			failures = append(failures, arkchannel.ResumeFailure{
				ChannelID: snapshot.Terms.ID,
				Err: fmt.Errorf(
					"restore source watch: %w", err,
				),
			})
		}
	}
	if len(failures) > 0 {
		return &arkchannel.ResumeFailures{Failures: failures}
	}

	return nil
}

// shouldRestoreArkChannelSourceWatch reports whether confirmed ancestry can
// still require a durable channel action. Once conflict evidence is stored,
// Service.Resume owns retries and another chain registration is unnecessary.
func shouldRestoreArkChannelSourceWatch(snapshot arkchannel.Snapshot) bool {
	if (!snapshot.ClientRecoveryReady && !snapshot.HubRecoveryReady) ||
		snapshot.Source == nil ||
		snapshot.SourceConflict != nil {
		return false
	}
	if !snapshot.Phase.IsTerminal() {
		return true
	}

	return snapshot.Phase == arkchannel.PhaseClosed &&
		snapshot.CooperativeClose != nil
}

// EnsureChannelSource selects the final-spend delay and verifies that the
// pre-activation recovery package remains complete for the common unroller.
func (a *arkChannelRecoveryArchive) EnsureChannelSource(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms, source arkchannel.VTXOBinding,
	kind unroll.ExitPolicyKind) error {

	if err := validateArkChannelRecoveryRequest(
		id, terms, source,
	); err != nil {
		return err
	}
	csvDelay, err := channelSourceCSVDelay(terms, kind)
	if err != nil {
		return err
	}
	if err := a.vtxos.SetRecoveryOnlyVTXORelativeExpiry(
		ctx, source.OutPoint, csvDelay,
	); err != nil {
		return fmt.Errorf("set Ark channel recovery delay: %w", err)
	}
	if _, err := a.verifySourceLineage(ctx, source.OutPoint); err != nil {
		return fmt.Errorf("verify Ark channel lineage: %w", err)
	}

	return nil
}

// verifySourceLineage runs the common production resolver against the exact
// recovery-only descriptor that a later unroll job will consume.
func (a *arkChannelRecoveryArchive) verifySourceLineage(ctx context.Context,
	outpoint wire.OutPoint) (*recovery.Proof, error) {

	resolver := unroll.DescriptorLineageResolver{
		VTXOStore:     a.vtxos,
		ArtifactStore: a.packages,
	}
	material, err := resolver.ResolveLineage(ctx, outpoint)
	if err != nil {
		return nil, err
	}

	return unroll.BuildProofFromMaterial(material)
}

// sourceScanFloor bounds channel watches by the earliest authenticated
// commitment. The OOR creation height can be later than an ancestor spend.
// Legacy descriptors with incomplete heights need the first non-genesis
// block: lnd rejects zero, and today's tip could miss an offline resolution.
func sourceScanFloor(desc *vtxo.Descriptor) uint32 {
	var floor int32
	for _, fragment := range desc.Ancestry {
		if fragment.CommitmentHeight <= 0 {
			return 1
		}
		if floor == 0 || fragment.CommitmentHeight < floor {
			floor = fragment.CommitmentHeight
		}
	}

	return uint32(max(1, floor))
}

// sourceHeightHint reloads the durable scan floor after restart without
// relying on an outstanding source watch, which may have already fired.
func (a *arkChannelRecoveryArchive) sourceHeightHint(ctx context.Context,
	point wire.OutPoint) (uint32, error) {

	if a.vtxos == nil {
		return 1, nil
	}
	desc, err := a.vtxos.GetVTXO(ctx, point)
	if err != nil {
		return 0, fmt.Errorf("load channel source height: %w", err)
	}

	return sourceScanFloor(desc), nil
}

// WaitForChannelBacking distinguishes publication from a winning chain spend.
// An authorized refresh may still beat an unconfirmed backing, so native close
// and archival must not infer the winner from mempool presence alone.
func (a *arkChannelRecoveryArchive) WaitForChannelBacking(ctx context.Context,
	id arkchannel.ID, backing arkchannel.Backing) error {

	tx := wire.NewMsgTx(2)
	if err := tx.Deserialize(
		bytes.NewReader(backing.Transaction),
	); err != nil {
		return err
	}
	if uint64(backing.ChannelPoint.Index) >= uint64(len(tx.TxOut)) {
		return fmt.Errorf("channel backing output is missing")
	}
	if len(tx.TxIn) != 1 {
		return fmt.Errorf("channel backing must spend one source")
	}
	hint, err := a.sourceHeightHint(ctx, tx.TxIn[0].PreviousOutPoint)
	if err != nil {
		return err
	}
	registration, err := a.watcher.backend.RegisterConf(
		ctx, &backing.ChannelPoint.Hash,
		tx.TxOut[backing.ChannelPoint.Index].PkScript, 1, hint, false,
	)
	if err != nil {
		return err
	}
	defer registration.Cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case confirmation, ok := <-registration.Confirmed:
			if !ok || confirmation == nil ||
				confirmation.Tx == nil ||
				confirmation.BlockHeight == 0 ||
				confirmation.Tx.TxHash() != backing.
					ChannelPoint.
					Hash {
				return fmt.Errorf("channel backing " +
					"confirmation is unavailable")
			}

			return nil

		case <-ctx.Done():
			return ctx.Err()

		case <-ticker.C:
			a.watcher.mu.Lock()
			sink := a.watcher.sink
			a.watcher.mu.Unlock()
			reader, ok := sink.(interface {
				GetChannel(context.Context,
					arkchannel.ID) (
					arkchannel.Record,
					error,
				)
			})
			if !ok {
				return fmt.Errorf("channel resolution reader " +
					"is unavailable")
			}
			record, err := reader.GetChannel(ctx, id)
			if err != nil {
				return err
			}
			phase := record.Snapshot.Phase
			if phase == arkchannel.PhaseCoopClosePublished ||
				phase == arkchannel.PhaseClosed {
				return fmt.Errorf("channel already resolved " +
					"through its cooperative payout")
			}
		}
	}
}

// validateRecoveryPackageRoots accepts package traversal endpoints only when
// the transported round ancestry supplies the transaction they spend.
func validateRecoveryPackageRoots(ancestry []vtxo.Ancestry,
	unresolved []wire.OutPoint) error {

	if len(unresolved) == 0 {
		return nil
	}
	treeOutputs := make(map[wire.OutPoint]struct{})
	for i := range ancestry {
		fragment := ancestry[i]
		if fragment.TreePath == nil || fragment.TreePath.Root == nil {
			return fmt.Errorf("Ark channel ancestry %d has no tree",
				i)
		}
		for node := range fragment.TreePath.Root.NodesIter() {
			tx, err := node.ToTx()
			if err != nil {
				return fmt.Errorf("build Ark channel ancestry "+
					"%d: %w", i, err)
			}
			txID := tx.TxHash()
			for outputIndex := range tx.TxOut {
				treeOutputs[wire.OutPoint{
					Hash: txID, Index: uint32(outputIndex),
				}] = struct{}{}
			}
		}
	}
	for _, outpoint := range unresolved {
		if _, ok := treeOutputs[outpoint]; !ok {
			return fmt.Errorf("Ark channel OOR lineage is "+
				"missing root %s", outpoint)
		}
	}

	return nil
}

// Stop releases all passive source watches.
func (a *arkChannelRecoveryArchive) Stop() {
	if a != nil && a.watcher != nil {
		a.watcher.Stop()
	}
}

// loadSourcePackage verifies that the finalized target package creates the
// exact channel-policy output committed by the FSM.
func (a *arkChannelRecoveryArchive) loadSourcePackage(ctx context.Context,
	source arkchannel.OORRecoverySource) (*db.OORPackageBundle, error) {

	pkg, err := a.packages.GetPackage(ctx, source.OutPoint.Hash)
	if err != nil {
		return nil, fmt.Errorf("load Ark channel OOR package: %w", err)
	}
	if pkg.ArkPSBT == nil || pkg.ArkPSBT.UnsignedTx == nil {
		return nil, fmt.Errorf("Ark channel OOR package has no " +
			"transaction")
	}
	tx := pkg.ArkPSBT.UnsignedTx
	if pkg.SessionID != source.OutPoint.Hash ||
		tx.TxHash() != source.OutPoint.Hash {
		return nil, fmt.Errorf("Ark channel OOR package ID mismatch")
	}
	if int(source.OutPoint.Index) >= len(tx.TxOut) {
		return nil, fmt.Errorf("Ark channel OOR output is out of range")
	}
	output := tx.TxOut[source.OutPoint.Index]
	if output.Value != int64(source.Amount) ||
		!bytes.Equal(output.PkScript, source.PkScript) {
		return nil, fmt.Errorf("Ark channel OOR output mismatch")
	}
	if len(pkg.FinalCheckpointPSBTs) == 0 {
		return nil, fmt.Errorf("Ark channel OOR package has no " +
			"checkpoints")
	}

	return pkg, nil
}

// loadSourceRoots loads the wallet VTXOs consumed by the channel OOR package.
func (a *arkChannelRecoveryArchive) loadSourceRoots(ctx context.Context,
	outpoints []wire.OutPoint) ([]*vtxo.Descriptor, error) {

	if len(outpoints) == 0 {
		return nil, fmt.Errorf("Ark channel OOR package has no roots")
	}
	roots := make([]*vtxo.Descriptor, 0, len(outpoints))
	for _, outpoint := range outpoints {
		desc, err := a.vtxos.GetVTXO(ctx, outpoint)
		if err != nil {
			return nil, fmt.Errorf("load Ark channel root %s: %w",
				outpoint, err)
		}
		if len(desc.Ancestry) == 0 {
			return nil, fmt.Errorf("Ark channel root %s has no "+
				"ancestry", outpoint)
		}
		roots = append(roots, desc)
	}

	return roots, nil
}

// channelOperatorKey verifies that the channel and all roots share one Ark
// operator under BIP-340 x-only key semantics.
func channelOperatorKey(expectedOperator [33]byte,
	roots []*vtxo.Descriptor) (*btcec.PublicKey, error) {

	operatorKey, err := btcec.ParsePubKey(expectedOperator[:])
	if err != nil {
		return nil, fmt.Errorf("parse Ark channel operator key: %w",
			err)
	}
	rootOperatorKey, err := recoveryOperatorKey(roots)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(
		schnorr.SerializePubKey(operatorKey),
		schnorr.SerializePubKey(rootOperatorKey),
	) {
		return nil, fmt.Errorf("Ark channel operator does not match " +
			"roots")
	}

	return operatorKey, nil
}

// RecoveryConstructionVersion requires every contributing root to use the
// same VTXO construction version.
func RecoveryConstructionVersion(roots []*vtxo.Descriptor) (
	arkrpc.ConstructionVersion, error) {

	return recoveryConstructionVersion(roots)
}

func recoveryConstructionVersion(roots []*vtxo.Descriptor) (
	arkrpc.ConstructionVersion, error) {

	if len(roots) == 0 || roots[0] == nil {
		return 0, fmt.Errorf("Ark channel recovery roots are empty")
	}
	version := roots[0].ConstructionVersion
	for i := 1; i < len(roots); i++ {
		if roots[i] == nil || roots[i].ConstructionVersion != version {
			return 0, fmt.Errorf("Ark channel roots use multiple " +
				"construction versions")
		}
	}

	return version, nil
}

// recoveryOORPackage serializes one persisted OOR package for transport.
func recoveryOORPackage(pkg *db.OORPackageBundle) (
	arkchannel.RecoveryOORPackage, error) {

	if pkg == nil || pkg.ArkPSBT == nil {
		return arkchannel.RecoveryOORPackage{}, fmt.Errorf("package " +
			"is nil")
	}
	arkPSBT, err := psbtutil.Serialize(pkg.ArkPSBT)
	if err != nil {
		return arkchannel.RecoveryOORPackage{}, err
	}
	entry := arkchannel.RecoveryOORPackage{
		SessionID: pkg.SessionID, Direction: int32(pkg.Direction),
		ArkPSBT:     arkPSBT,
		Checkpoints: make([][]byte, len(pkg.FinalCheckpointPSBTs)),
	}
	for i := range pkg.FinalCheckpointPSBTs {
		entry.Checkpoints[i], err = psbtutil.Serialize(
			pkg.FinalCheckpointPSBTs[i],
		)
		if err != nil {
			return arkchannel.RecoveryOORPackage{}, err
		}
	}

	return entry, nil
}

// parseRecoveryOORPackage decodes and verifies one transported package.
func parseRecoveryOORPackage(entry arkchannel.RecoveryOORPackage) (*psbt.Packet,
	[]*psbt.Packet, error) {

	arkPSBT, err := psbt.NewFromRawBytes(
		bytes.NewReader(entry.ArkPSBT), false,
	)
	if err != nil {
		return nil, nil, err
	}
	if arkPSBT.UnsignedTx == nil ||
		arkPSBT.UnsignedTx.TxHash() != entry.SessionID {
		return nil, nil, fmt.Errorf("OOR session ID does not match " +
			"Ark tx")
	}
	checkpoints := make([]*psbt.Packet, len(entry.Checkpoints))
	for i := range entry.Checkpoints {
		checkpoints[i], err = psbt.NewFromRawBytes(
			bytes.NewReader(entry.Checkpoints[i]), false,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("checkpoint %d: %w", i, err)
		}
		if checkpoints[i].UnsignedTx == nil {
			return nil, nil, fmt.Errorf("checkpoint %d has no tx",
				i)
		}
	}

	return arkPSBT, checkpoints, nil
}

// arkChannelRecoveryDescriptor reconstructs a channel recovery-only VTXO.
func arkChannelRecoveryDescriptor(terms arkchannel.Terms,
	source arkchannel.VTXOBinding,
	recovery arkchannel.RecoveryDescriptor) (*vtxo.Descriptor, error) {

	clientKey, err := btcec.ParsePubKey(terms.VTXO.ClientArkKey[:])
	if err != nil {
		return nil, err
	}
	operatorKey, err := btcec.ParsePubKey(terms.VTXO.ArkOperatorKey[:])
	if err != nil {
		return nil, err
	}
	ancestry := make([]vtxo.Ancestry, len(recovery.Ancestry))
	for i := range recovery.Ancestry {
		entry := recovery.Ancestry[i]
		treePath, err := db.DeserializeTree(
			recovery.Ancestry[i].TreePath,
		)
		if err != nil {
			return nil, fmt.Errorf("decode Ark channel ancestry "+
				"%d: %w", i, err)
		}
		ancestry[i] = vtxo.Ancestry{
			TreePath:       treePath,
			CommitmentTxID: entry.CommitmentTxID,
			InputIndices: append(
				[]uint32(nil),
				recovery.Ancestry[i].InputIndices...,
			),
			TreeDepth:            entry.TreeDepth,
			CommitmentHeight:     entry.CommitmentHeight,
			CommitmentSweepDelay: treePath.SweepDelay,
			CommitmentSweepKey:   treePath.SweepKey,
		}
	}

	return &vtxo.Descriptor{
		Outpoint: source.OutPoint, Amount: source.Amount,
		PolicyTemplate: append([]byte(nil), source.PolicyTemplate...),
		PkScript:       append([]byte(nil), source.PkScript...),
		ClientKey: keychain.KeyDescriptor{
			PubKey: clientKey,
		},
		OperatorKey: operatorKey, Ancestry: ancestry,
		RoundID:        recovery.RoundID,
		CommitmentTxID: recovery.CommitmentTxID,
		BatchExpiry:    recovery.BatchExpiry,
		// The non-interactive fallback is the pre-signed client+hub
		// channel path. Persist its delay before watches are armed so a
		// confirmed ancestor cannot race proof assembly against a later
		// mutable update. In-Ark refresh uses the ordinary OOR actor
		// and never enters the unroller.
		RelativeExpiry: terms.VTXO.ChannelDelay,
		ChainDepth:     recovery.ChainDepth,
		CreatedHeight:  recovery.CreatedHeight,
		Status:         vtxo.VTXOStatusRecoveryOnly,
		ConstructionVersion: arkrpc.ConstructionVersion(
			recovery.ConstructionVersion,
		),
	}, nil
}

// validateArkChannelRecoveryRequest binds all archive operations to one FSM.
func validateArkChannelRecoveryRequest(id arkchannel.ID, terms arkchannel.Terms,
	source arkchannel.VTXOBinding) error {

	if id != terms.ID {
		return fmt.Errorf("Ark channel ID does not match terms")
	}
	if err := terms.Validate(); err != nil {
		return err
	}

	return source.Validate(terms)
}

// channelSourceCSVDelay selects the delay of the exact final spend policy.
func channelSourceCSVDelay(terms arkchannel.Terms,
	kind unroll.ExitPolicyKind) (uint32, error) {

	if kind != unrollbridge.ExitPolicyKind {
		return 0, fmt.Errorf("unsupported Ark channel exit policy %q",
			kind)
	}

	return terms.VTXO.ChannelDelay, nil
}

var _ unrollbridge.SourcePreparer = (*arkChannelRecoveryArchive)(nil)

// RecoveryCheckpointInputs returns the unique checkpoint inputs referenced by
// the target package.
func RecoveryCheckpointInputs(pkg *db.OORPackageBundle) []wire.OutPoint {
	if pkg == nil {
		return nil
	}

	seen := make(map[wire.OutPoint]struct{})
	var outpoints []wire.OutPoint
	for _, checkpoint := range pkg.FinalCheckpointPSBTs {
		if checkpoint == nil || checkpoint.UnsignedTx == nil {
			continue
		}
		for _, txIn := range checkpoint.UnsignedTx.TxIn {
			outpoint := txIn.PreviousOutPoint
			if _, ok := seen[outpoint]; ok {
				continue
			}
			seen[outpoint] = struct{}{}
			outpoints = append(outpoints, outpoint)
		}
	}

	return outpoints
}

func recoveryCheckpointInputs(pkg *db.OORPackageBundle) []wire.OutPoint {
	return RecoveryCheckpointInputs(pkg)
}

// RecoveryOperatorKey derives the Ark operator key for the synthesized recovery
// descriptor from the local root VTXOs. It compares x-only keys, because a VTXO
// from a round and one from a transfer store the same operator key with
// different parity.
func RecoveryOperatorKey(roots []*vtxo.Descriptor) (*btcec.PublicKey, error) {
	var operatorKey *btcec.PublicKey
	for _, root := range roots {
		if root == nil || root.OperatorKey == nil {
			continue
		}
		if operatorKey == nil {
			operatorKey = root.OperatorKey
			continue
		}
		if !bytes.Equal(
			schnorr.SerializePubKey(operatorKey),
			schnorr.SerializePubKey(root.OperatorKey),
		) {
			return nil, fmt.Errorf("recovery roots use multiple " +
				"operator keys")
		}
	}
	if operatorKey == nil {
		return nil, fmt.Errorf("recovery roots have no operator key")
	}

	return operatorKey, nil
}

func recoveryOperatorKey(roots []*vtxo.Descriptor) (*btcec.PublicKey, error) {
	return RecoveryOperatorKey(roots)
}

// RecoveryAncestry merges deduplicated ancestry fragments across roots.
func RecoveryAncestry(roots []*vtxo.Descriptor) ([]vtxo.Ancestry, error) {
	seen := make(map[[sha256.Size]byte]struct{})
	var ancestry []vtxo.Ancestry
	for _, root := range roots {
		if root == nil {
			continue
		}
		for _, fragment := range root.Ancestry {
			key, err := db.AncestryFragmentKey(fragment)
			if err != nil {
				return nil, fmt.Errorf("recovery ancestry "+
					"fragment key: %w", err)
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			ancestry = append(ancestry, fragment)
		}
	}

	return ancestry, nil
}

func recoveryAncestry(roots []*vtxo.Descriptor) ([]vtxo.Ancestry, error) {
	return RecoveryAncestry(roots)
}

// RecoveryRootMeta derives conservative scalar descriptor metadata from roots.
func RecoveryRootMeta(roots []*vtxo.Descriptor) (string, chainhash.Hash, int32,
	int32) {

	var (
		roundID        string
		commitmentTxID chainhash.Hash
		batchExpiry    int32
		createdHeight  int32
	)
	for _, root := range roots {
		if root == nil {
			continue
		}
		if roundID == "" {
			roundID = root.RoundID
		}
		if commitmentTxID == (chainhash.Hash{}) {
			commitmentTxID = root.CommitmentTxID
		}
		if root.BatchExpiry > 0 &&
			(batchExpiry == 0 || root.BatchExpiry < batchExpiry) {

			batchExpiry = root.BatchExpiry
		}
		if root.CreatedHeight > 0 &&
			(createdHeight == 0 ||
				root.CreatedHeight < createdHeight) {

			createdHeight = root.CreatedHeight
		}
	}

	return roundID, commitmentTxID, batchExpiry, createdHeight
}

func recoveryRootMeta(roots []*vtxo.Descriptor) (string, chainhash.Hash, int32,
	int32) {

	return RecoveryRootMeta(roots)
}

// RecoveryChainDepth computes a conservative OOR hop depth for the synthesized
// target descriptor.
func RecoveryChainDepth(roots []*vtxo.Descriptor, packageCount int) int {
	var maxRootDepth int
	for _, root := range roots {
		if root != nil && root.ChainDepth > maxRootDepth {
			maxRootDepth = root.ChainDepth
		}
	}
	if packageCount <= 0 {
		packageCount = 1
	}

	return maxRootDepth + packageCount
}

func recoveryChainDepth(roots []*vtxo.Descriptor, packageCount int) int {
	return RecoveryChainDepth(roots, packageCount)
}
