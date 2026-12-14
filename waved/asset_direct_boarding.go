package waved

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/customanchor"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/tapassets"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/keychain"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// directAssetDepositPrefix keys deposits discovered on direct V2
	// boarding addresses: "direct:<txid>:<vout>".
	directAssetDepositPrefix = "direct:"

	// directBoardingAddrsKey stores the JSON list of direct boarding
	// addresses created by this daemon in the asset journal.
	directBoardingAddrsKey = "direct-boarding-addrs/v1"

	// depositClaimDestPrefix stores the external Taproot Assets V2
	// destination address chosen for a deposit claim, keyed by request ID.
	depositClaimDestPrefix = "deposit-claim-dest/"

	// vtxoClaimDestPrefix stores the external Taproot Assets V2
	// destination address chosen when Unroll is initiated for an asset
	// VTXO, keyed by VTXO outpoint.
	vtxoClaimDestPrefix = "vtxo-claim-dest/"
)

// directBoardingAddrRecord persists the Ark policy metadata paired with a
// composed Taproot Assets V2 boarding address so incoming receives can be
// verified, pre-signed with SIGHASH_NONE, and boarded across restarts.
type directBoardingAddrRecord struct {
	Address          string `json:"address"`
	AssetRef         string `json:"asset_ref"`
	ProofCourierAddr string `json:"proof_courier_addr"`
	PolicyTemplate   []byte `json:"policy_template"`
	OwnerKeyFamily   int32  `json:"owner_key_family"`
	OwnerKeyIndex    uint32 `json:"owner_key_index"`
	OwnerPubKey      []byte `json:"owner_pub_key"`
	OperatorPubKey   []byte `json:"operator_pub_key"`
	ExitDelay        uint32 `json:"exit_delay"`
}

func (r *directBoardingAddrRecord) toRPC() *waverpc.AssetBoardingAddress {
	return &waverpc.AssetBoardingAddress{
		Address:          r.Address,
		AssetRef:         r.AssetRef,
		ProofCourierAddr: r.ProofCourierAddr,
		ExitDelay:        r.ExitDelay,
	}
}

func (r *directBoardingAddrRecord) ownerKey() (keychain.KeyDescriptor, error) {
	pub, err := btcec.ParsePubKey(r.OwnerPubKey)
	if err != nil {
		return keychain.KeyDescriptor{}, fmt.Errorf("parse boarding "+
			"owner key: %w", err)
	}

	return keychain.KeyDescriptor{
		KeyLocator: keychain.KeyLocator{
			Family: keychain.KeyFamily(r.OwnerKeyFamily),
			Index:  r.OwnerKeyIndex,
		},
		PubKey: pub,
	}, nil
}

func (r *directBoardingAddrRecord) operatorKey() (*btcec.PublicKey, error) {
	pub, err := btcec.ParsePubKey(r.OperatorPubKey)
	if err != nil {
		return nil, fmt.Errorf("parse boarding operator key: %w", err)
	}

	return pub, nil
}

// NewBoardingAddress returns a composed Taproot Assets V2 boarding address for
// assetRef under the current operator terms and proof courier. If one already
// exists for the same (asset, operator key, exit delay, courier), it is
// reused so the embedded engine holds one mailbox stream per asset.
func (d *assetDepositService) NewBoardingAddress(ctx context.Context,
	assetRef string) (*waverpc.AssetBoardingAddress, error) {

	ref, err := tapsdk.ParseAssetRef(assetRef)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"asset_ref: %v", err)
	}
	if !d.addressesEnabled {
		return nil, status.Error(
			codes.Unimplemented, "direct Taproot Asset "+
				"boarding addresses are not available here",
		)
	}
	if d.journal == nil || d.deriveOwnerKey == nil {
		return nil, status.Error(
			codes.FailedPrecondition,
			"direct asset boarding is not initialized",
		)
	}
	if d.courierAddr == nil {
		return nil, status.Error(
			codes.FailedPrecondition, "direct asset boarding "+
				"addresses require a proof courier: set "+
				"assets.courier.addr",
		)
	}
	courier, err := d.courierAddr()
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
	}
	if courier == nil {
		return nil, status.Error(
			codes.FailedPrecondition, "direct asset boarding "+
				"addresses require a proof courier: set "+
				"assets.courier.addr",
		)
	}

	terms := d.terms()
	if terms == nil || terms.PubKey == nil || terms.BoardingExitDelay == 0 {
		return nil, status.Error(
			codes.Unavailable, "operator terms are not loaded",
		)
	}
	if !operatorAdmitsAsset(terms, ref.String()) {
		return nil, status.Errorf(codes.FailedPrecondition, "operator "+
			"does not admit asset %s into rounds", ref.String())
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	records, err := d.loadBoardingAddresses(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load boarding "+
			"addresses: %v", err)
	}
	operatorBytes := terms.PubKey.SerializeCompressed()
	for idx := range records {
		rec := &records[idx]
		recRef, err := tapsdk.ParseAssetRef(rec.AssetRef)
		if err != nil || !recRef.Equivalent(ref) {
			continue
		}
		if rec.ProofCourierAddr == courier.String() &&
			rec.ExitDelay == terms.BoardingExitDelay &&
			bytes.Equal(rec.OperatorPubKey, operatorBytes) {
			return rec.toRPC(), nil
		}
	}

	if d.trustGroup != nil {
		if err := d.trustGroup(ref.String()); err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"asset_ref: %v", err)
		}
	}

	ownerKey, err := d.deriveOwnerKey(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "derive boarding "+
			"owner key: %v", err)
	}
	if ownerKey == nil || ownerKey.PubKey == nil {
		return nil, status.Error(
			codes.Internal, "wallet returned an empty boarding key",
		)
	}

	created, err := tapassets.NewDirectBoardingAddress(
		ctx, d.backend, &tapassets.DirectBoardingAddressRequest{
			AssetRef:         ref.String(),
			OwnerKey:         *ownerKey,
			OperatorKey:      terms.PubKey,
			ExitDelay:        terms.BoardingExitDelay,
			ProofCourierAddr: courier.String(),
		},
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "create direct "+
			"boarding address: %v", err)
	}

	record := directBoardingAddrRecord{
		Address:          created.Address,
		AssetRef:         created.AssetRef,
		ProofCourierAddr: created.ProofCourierAddr,
		PolicyTemplate:   created.PolicyTemplate,
		OwnerKeyFamily:   int32(created.OwnerKey.Family),
		OwnerKeyIndex:    created.OwnerKey.Index,
		OwnerPubKey:      created.OwnerKey.PubKey.SerializeCompressed(),
		OperatorPubKey:   operatorBytes,
		ExitDelay:        created.ExitDelay,
	}
	records = append(records, record)
	if err := d.storeBoardingAddresses(ctx, records); err != nil {
		return nil, status.Errorf(codes.Internal, "persist boarding "+
			"address: %v", err)
	}

	return record.toRPC(), nil
}

// ListBoardingAddresses returns all direct Taproot Assets V2 boarding
// addresses created by this daemon, oldest first.
func (d *assetDepositService) ListBoardingAddresses(ctx context.Context) (
	[]*waverpc.AssetBoardingAddress, error) {

	if d.journal == nil {
		return nil, nil
	}
	records, err := d.loadBoardingAddresses(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load boarding "+
			"addresses: %v", err)
	}
	addrs := make([]*waverpc.AssetBoardingAddress, len(records))
	for idx := range records {
		addrs[idx] = records[idx].toRPC()
	}

	return addrs, nil
}

// SyncDirectDeposits polls proof courier mailboxes once, ingests newly
// confirmed receives on direct V2 boarding addresses (pre-signing single-input
// SIGHASH_NONE witnesses), promotes any deposits that reached boarding depth,
// and returns all tracked deposits.
func (d *assetDepositService) SyncDirectDeposits(ctx context.Context) (
	[]*db.AssetDeposit, error) {

	if !d.addressesEnabled {
		return nil, status.Error(
			codes.Unimplemented,
			"direct Taproot Asset boarding is not available here",
		)
	}
	if d.syncReceives != nil {
		if err := d.syncReceives(ctx); err != nil {
			return nil, status.Errorf(codes.Unavailable, "sync "+
				"asset receives: %v", err)
		}
	}
	if err := d.ingestDirectDeposits(ctx); err != nil {
		return nil, status.Errorf(codes.Unavailable, "ingest direct "+
			"asset deposits: %v", err)
	}

	deposits, err := d.store.ListAssetDeposits(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list asset "+
			"deposits: %v", err)
	}

	return deposits, nil
}

// ingestDirectDeposits inspects confirmed receives on registered direct V2
// boarding addresses, verifies complete anchor inventory and boarding script
// composition, pre-signs 1-input SIGHASH_NONE witnesses, and records/promotes
// the corresponding AssetDeposit rows.
func (d *assetDepositService) ingestDirectDeposits(ctx context.Context) error {
	if d.journal == nil || d.signSigHashNone == nil {
		return nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	records, err := d.loadBoardingAddresses(ctx)
	if err != nil {
		return fmt.Errorf("load boarding addresses: %w", err)
	}
	if len(records) == 0 {
		return nil
	}

	byAddr := make(map[string]*directBoardingAddrRecord, len(records))
	for idx := range records {
		byAddr[records[idx].Address] = &records[idx]
	}

	events, err := d.backend.AddrReceives(
		ctx, &tapsdk.AddressReceivesQuery{
			Direction: tapsdk.SortAscending,
		},
	)
	if err != nil {
		return fmt.Errorf("list asset address receives: %w", err)
	}

	type completedReceive struct {
		outpoint wire.OutPoint
		height   uint32
		record   *directBoardingAddrRecord
	}
	completed := make(map[wire.OutPoint]*completedReceive)
	var order []wire.OutPoint
	for _, ev := range events {
		if ev == nil || ev.Address == nil ||
			ev.Status != tapsdk.AddressEventStatusCompleted {

			continue
		}
		rec, ok := byAddr[ev.Address.Encoded]
		if !ok {
			continue
		}
		op, err := parseOutpointString(ev.Outpoint)
		if err != nil {
			continue
		}
		if prev, exists := completed[op]; exists {
			if ev.ConfirmationHeight > prev.height {
				prev.height = ev.ConfirmationHeight
			}

			continue
		}
		completed[op] = &completedReceive{
			outpoint: op,
			height:   ev.ConfirmationHeight,
			record:   rec,
		}
		order = append(order, op)
	}
	if len(order) == 0 {
		return nil
	}

	info, err := d.backend.GetInfo(ctx)
	if err != nil || info == nil {
		return fmt.Errorf("read asset chain tip: %w", err)
	}
	utxos, err := d.backend.ListUtxos(ctx, &tapsdk.ListUtxosRequest{
		ScriptKeyType: &tapsdk.ScriptKeyTypeQuery{AllTypes: true},
	})
	if err != nil {
		return fmt.Errorf("list asset UTXOs: %w", err)
	}

	terms := d.terms()
	depth := uint32(wallet.MinBoardingConfs)
	if terms != nil {
		depth = max(terms.MinConfirmations, wallet.MinBoardingConfs)
	}

	for _, op := range order {
		recv := completed[op]
		requestID := directAssetDepositPrefix + op.String()

		existing, err := d.store.GetAssetDeposit(ctx, requestID)
		if err != nil && !errors.Is(err, db.ErrAssetDepositNotFound) {
			return fmt.Errorf("load deposit %s: %w", requestID, err)
		}
		if existing != nil &&
			existing.Status == db.AssetDepositConfirmed {

			continue
		}

		utxo := findManagedUtxo(utxos, op)
		if utxo == nil || len(utxo.Assets) == 0 {
			continue
		}

		if err := d.upsertDirectDeposit(
			ctx, requestID, op, recv.height, info.BlockHeight,
			depth, recv.record, utxo, existing,
		); err != nil {

			d.log.WarnS(
				ctx, "Skipping direct asset deposit during "+
					"ingest", err,
				slog.String("request_id", requestID),
			)
		}
	}

	return nil
}

// upsertDirectDeposit verifies, pre-signs, and stores or promotes a single
// direct V2 boarding output.
func (d *assetDepositService) upsertDirectDeposit(ctx context.Context,
	requestID string, op wire.OutPoint, confHeight, tipHeight, depth uint32,
	record *directBoardingAddrRecord, utxo *tapsdk.ManagedUtxo,
	existing *db.AssetDeposit) error {

	ref, err := tapsdk.ParseAssetRef(record.AssetRef)
	if err != nil {
		return fmt.Errorf("parse boarding asset ref: %w", err)
	}
	if utxo.TaprootAssetRoot == (tapsdk.Hash{}) {
		return fmt.Errorf("UTXO %s missing 32-byte taproot asset root",
			op)
	}
	if !bytes.Equal(
		utxo.InternalKey[:], arkscript.ARKNUMSKey.SerializeCompressed(),
	) {
		return fmt.Errorf("UTXO %s internal key is not ARKNUMSKey", op)
	}

	taprootAssetRoot := chainhash.Hash(utxo.TaprootAssetRoot)
	pkScript, _, combinedRoot, err := arkscript.ComposedBoardingScript(
		record.PolicyTemplate, taprootAssetRoot,
	)
	if err != nil {
		return fmt.Errorf("derive composed boarding script: %w", err)
	}
	if !bytes.Equal(utxo.MerkleRoot[:], combinedRoot[:]) {
		return fmt.Errorf("UTXO %s merkle root does not match "+
			"boarding policy composition", op)
	}

	// Collect every asset leaf on the UTXO, ensuring all belong to the
	// boarding address's asset ref with no passive assets.
	leaves := make([]db.AssetDepositLeaf, 0, len(utxo.Assets))
	proofFiles := make([][]byte, 0, len(utxo.Assets))
	var totalAmount uint64

	sortedAssets := slices.Clone(utxo.Assets)
	slices.SortFunc(sortedAssets, func(a, b *tapsdk.AssetRecord) int {
		if a == nil || b == nil {
			return 0
		}
		if c := bytes.Compare(
			a.Genesis.IssuanceID[:], b.Genesis.IssuanceID[:],
		); c != 0 {
			return c
		}

		return bytes.Compare(
			a.ScriptKey.PubKey[:], b.ScriptKey.PubKey[:],
		)
	})

	for _, held := range sortedAssets {
		if held == nil || held.Amount == 0 ||
			!held.AssetRef.Equivalent(ref) {
			return fmt.Errorf("UTXO %s contains unexpected asset",
				op)
		}
		if held.Amount > math.MaxUint64-totalAmount {
			return fmt.Errorf("UTXO %s asset amount overflow", op)
		}
		totalAmount += held.Amount

		sdkOp := tapsdk.Outpoint{Txid: op.Hash, Index: op.Index}
		exported, err := d.backend.ExportProof(
			ctx, tapsdk.AssetRefFromAssetID(
				held.Genesis.IssuanceID,
			),
			held.ScriptKey.PubKey,
			&sdkOp,
		)
		if err != nil {
			return fmt.Errorf("export proof for %s issuance %x: %w",
				op, held.Genesis.IssuanceID[:], err)
		}
		if exported == nil || len(exported.RawProofFile) == 0 {
			return fmt.Errorf("empty proof for %s issuance %x", op,
				held.Genesis.IssuanceID[:])
		}

		proofFiles = append(proofFiles, exported.RawProofFile)
		leaves = append(leaves, db.AssetDepositLeaf{
			IssuanceID: held.Genesis.IssuanceID,
			Amount:     held.Amount,
			ScriptKey:  bytes.Clone(held.ScriptKey.PubKey[:]),
			ProofFile:  bytes.Clone(exported.RawProofFile),
		})
	}

	// Verify complete anchor inventory before producing any SIGHASH_NONE
	// witness so malformed or passive-asset receives are never signed.
	inventory, err := customanchor.DeriveConfirmedAnchorInventory(
		proofFiles,
	)
	if err != nil {
		return fmt.Errorf("verify anchor inventory for %s: %w", op, err)
	}
	if !inventory.AnchorAssetInventoryComplete ||
		inventory.PassiveAssetCount != 0 {
		return fmt.Errorf("UTXO %s carries undisclosed passive assets",
			op)
	}

	for idx := range leaves {
		sigNoneWit, err := d.signSigHashNone(
			ctx, leaves[idx].ProofFile,
		)
		if err != nil {
			return fmt.Errorf("pre-sign SIGHASH_NONE witness for "+
				"%s issuance %x: %w", op,
				leaves[idx].IssuanceID[:], err)
		}
		leaves[idx].OPTrueWitness = sigNoneWit
	}

	if existing == nil {
		operatorKey, err := record.operatorKey()
		if err != nil {
			return err
		}
		_, err = d.store.CreateAssetDeposit(
			ctx, &db.AssetDepositRequest{
				RequestID:       requestID,
				AssetRef:        ref.String(),
				AssetAmount:     totalAmount,
				CarrierValueSat: uint64(utxo.AmtSat),
				OperatorKey:     operatorKey,
				ExitDelay:       record.ExitDelay,
				FundingProofs:   proofFiles,
			},
		)
		if err != nil {
			return fmt.Errorf("create direct deposit %s: %w",
				requestID, err)
		}
	}

	// Resume MarkAssetDepositPublished when a previous attempt created the
	// funding row and stopped before recording output metadata.
	if existing == nil || existing.Status == db.AssetDepositFunding ||
		existing.Output == nil {

		ownerKey, err := record.ownerKey()
		if err != nil {
			return err
		}
		err = d.store.MarkAssetDepositPublished(
			ctx, requestID, &db.AssetDepositOutput{
				Outpoint:       op,
				ValueSat:       utxo.AmtSat,
				FeeSat:         0,
				PkScript:       pkScript,
				PolicyTemplate: record.PolicyTemplate,
				OwnerKey:       ownerKey,
				Digest: tapassets.DirectBoardingAddressDigest(
					op,
				),
				ScriptKey:        leaves[0].ScriptKey,
				TaprootAssetRoot: taprootAssetRoot,
				OPTrueWitness:    leaves[0].OPTrueWitness,
				Leaves:           leaves,
			},
		)
		if err != nil {
			return fmt.Errorf("record direct deposit output %s: %w",
				requestID, err)
		}
	}

	if confHeight == 0 || tipHeight < confHeight ||
		tipHeight-confHeight+1 < depth {
		return nil
	}

	if err := d.store.MarkAssetDepositConfirmedLeaves(
		ctx, requestID, leaves, confHeight,
	); err != nil {
		return fmt.Errorf("confirm direct deposit %s: %w", requestID,
			err)
	}
	d.log.InfoS(ctx, "Direct asset deposit confirmed",
		slog.String("request_id", requestID),
		slog.String("outpoint", op.String()),
		slog.Int("height", int(confHeight)),
		slog.Int("leaves", len(leaves)),
	)

	return nil
}

// findManagedUtxo locates the ManagedUtxo matching op in a ListUtxos map.
func findManagedUtxo(utxos map[string]*tapsdk.ManagedUtxo,
	op wire.OutPoint) *tapsdk.ManagedUtxo {

	if utxo, ok := utxos[op.String()]; ok && utxo != nil {
		return utxo
	}
	want := tapsdk.Outpoint{Txid: op.Hash, Index: op.Index}
	for _, utxo := range utxos {
		if utxo != nil && utxo.OutPoint == want {
			return utxo
		}
	}

	return nil
}

// validateExternalV2Destination validates that destAddr is an external Taproot
// Assets V2 address compatible with expectedAssetRef and expectedAmount,
// carrying an authmailbox+universerpc proof courier that the embedded backend
// can deliver proofs to, and not naming one of this daemon's own boarding
// addresses.
func validateExternalV2Destination(ctx context.Context,
	decoder interface {
		DecodeAddr(context.Context, string) (*tapsdk.Address, error)
	},
	destAddr, expectedAssetRef string, expectedAmount uint64,
	ownBoardingAddrs ...string) error {

	if destAddr == "" {
		return status.Error(
			codes.InvalidArgument,
			"destination_address is required",
		)
	}
	if slices.Contains(ownBoardingAddrs, destAddr) {
		return status.Error(
			codes.InvalidArgument, "destination address cannot "+
				"be one of this daemon's own boarding "+
				"addresses",
		)
	}
	if decoder == nil {
		return status.Error(
			codes.FailedPrecondition, "asset backend is "+
				"required to decode destination address",
		)
	}

	expectedRef, err := tapsdk.ParseAssetRef(expectedAssetRef)
	if err != nil {
		return status.Errorf(codes.Internal, "parse asset ref: %v", err)
	}

	decoded, err := decoder.DecodeAddr(ctx, destAddr)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid Taproot "+
			"Assets V2 destination address: %v", err)
	}
	if decoded == nil || decoded.AddressVersion != tapsdk.AddressVersionV2 {
		return status.Error(
			codes.InvalidArgument, "destination address must "+
				"be a Taproot Assets V2 address",
		)
	}
	if err := validateDestinationCourier(
		decoded.ProofCourierAddr,
	); err != nil {
		return status.Errorf(codes.InvalidArgument, "destination "+
			"address proof courier: %v", err)
	}
	if !decoded.AssetRef.Equivalent(expectedRef) {
		return status.Errorf(codes.InvalidArgument, "destination "+
			"address asset %s does not match %s",
			decoded.AssetRef.String(), expectedRef.String())
	}
	if decoded.Amount != 0 && decoded.Amount != expectedAmount {
		return status.Errorf(codes.InvalidArgument, "destination "+
			"address amount %d does not match %d", decoded.Amount,
			expectedAmount)
	}

	return nil
}

// validateDestinationCourier checks that a V2 destination address names a
// reachable authmailbox+universerpc proof courier with both host and numeric
// port, matching the embedded backend's delivery validator so an undeliverable
// address is rejected at RPC or startup time rather than failing after a claim
// is pinned and signed.
func validateDestinationCourier(raw string) error {
	if raw == "" {
		return fmt.Errorf("proof courier address is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if parsed.Scheme != assetCourierScheme {
		return fmt.Errorf("scheme %q must be %q", parsed.Scheme,
			assetCourierScheme)
	}
	if parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return fmt.Errorf("unexpected userinfo, path, query, or "+
			"fragment in courier %q", raw)
	}
	host, portStr, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		return fmt.Errorf("host:port required: %w", err)
	}
	if host == "" {
		return fmt.Errorf("host is required")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid port %q", portStr)
	}

	return nil
}

// validateDefaultAssetExitAddresses validates every configured
// assets.defaultexitaddress entry at startup once the asset engine is ready,
// failing fast on malformed, non-V2, fixed-amount, undeliverable, own-boarding,
// or duplicate-asset entries instead of silently skipping them at exit time.
func (s *Server) validateDefaultAssetExitAddresses(ctx context.Context) error {
	if s.cfg == nil || s.cfg.Assets == nil ||
		len(s.cfg.Assets.DefaultExitAddresses) == 0 {
		return nil
	}
	if s.assetClient == nil {
		return fmt.Errorf("assets.defaultexitaddress requires an " +
			"initialized asset backend")
	}

	ownAddrs, err := loadBoardingAddrStrings(ctx, s.assetJournal)
	if err != nil {
		return fmt.Errorf("assets.defaultexitaddress: load boarding "+
			"addresses: %w", err)
	}

	seenRefs := make(
		[]tapsdk.AssetRef, 0, len(s.cfg.Assets.DefaultExitAddresses),
	)
	for _, rawAddr := range s.cfg.Assets.DefaultExitAddresses {
		addr := strings.TrimSpace(rawAddr)
		if addr == "" {
			return fmt.Errorf("assets.defaultexitaddress: empty " +
				"address is not allowed")
		}
		if slices.Contains(ownAddrs, addr) {
			return fmt.Errorf("assets.defaultexitaddress %q "+
				"cannot be one of this daemon's own boarding "+
				"addresses", addr)
		}

		decoded, err := s.assetClient.DecodeAddr(ctx, addr)
		if err != nil {
			return fmt.Errorf("assets.defaultexitaddress %q: %w",
				addr, err)
		}
		if decoded == nil ||
			decoded.AddressVersion != tapsdk.AddressVersionV2 {
			return fmt.Errorf("assets.defaultexitaddress %q: must "+
				"be a Taproot Assets V2 address", addr)
		}
		if decoded.Amount != 0 {
			return fmt.Errorf("assets.defaultexitaddress %q: must "+
				"be a reusable amount=0 address (got %d)", addr,
				decoded.Amount)
		}
		if err := validateDestinationCourier(
			decoded.ProofCourierAddr,
		); err != nil {
			return fmt.Errorf("assets.defaultexitaddress %q: "+
				"proof courier: %w", addr, err)
		}
		for _, prev := range seenRefs {
			if decoded.AssetRef.Equivalent(prev) {
				return fmt.Errorf("assets.defaultexitaddress: "+
					"duplicate default exit address for "+
					"asset %s", decoded.AssetRef.String())
			}
		}
		seenRefs = append(seenRefs, decoded.AssetRef)
	}

	return nil
}

// resolveDefaultAssetExitAddress looks up a configured reusable (amount=0)
// external Taproot Assets V2 exit destination matching assetRef. Returns empty
// string, nil when no default address is configured for assetRef.
func (s *Server) resolveDefaultAssetExitAddress(ctx context.Context,
	assetRef string) (string, error) {

	if s.cfg == nil || s.cfg.Assets == nil ||
		len(s.cfg.Assets.DefaultExitAddresses) == 0 {
		return "", nil
	}
	if s.assetClient == nil {
		return "", nil
	}
	wantRef, err := tapsdk.ParseAssetRef(assetRef)
	if err != nil {
		return "", fmt.Errorf("parse asset ref: %w", err)
	}
	ownAddrs, err := loadBoardingAddrStrings(ctx, s.assetJournal)
	if err != nil {
		return "", err
	}

	for _, rawAddr := range s.cfg.Assets.DefaultExitAddresses {
		addr := strings.TrimSpace(rawAddr)
		if addr == "" {
			continue
		}
		if slices.Contains(ownAddrs, addr) {
			continue
		}
		decoded, err := s.assetClient.DecodeAddr(ctx, addr)
		if err != nil || decoded == nil ||
			decoded.AddressVersion != tapsdk.AddressVersionV2 ||
			decoded.Amount != 0 {

			continue
		}
		if err := validateDestinationCourier(
			decoded.ProofCourierAddr,
		); err != nil {

			continue
		}
		if decoded.AssetRef.Equivalent(wantRef) {
			return addr, nil
		}
	}

	return "", nil
}

// validateAssetVTXOUnrollDestination resolves and validates the external
// Taproot Assets V2 destination address for an asset VTXO exit. It does not
// persist anything so callers can run preflight checks first; callers then
// call persistAssetVTXOUnrollDestination once ready.
func (r *RPCServer) validateAssetVTXOUnrollDestination(ctx context.Context,
	outpoint wire.OutPoint, desc *vtxo.Descriptor, destAddr string) (string,
	error) {

	destAddr = strings.TrimSpace(destAddr)
	if destAddr == "" {
		fallback, err := r.server.resolveDefaultAssetExitAddress(
			ctx, desc.TaprootAssetRef,
		)
		if err != nil {
			return "", status.Errorf(codes.Internal, "resolve "+
				"default asset exit address: %v", err)
		}
		if fallback == "" {
			return "", status.Error(
				codes.InvalidArgument, "unrolling an asset "+
					"VTXO requires a Taproot Assets V2 "+
					"destination address (or "+
					"assets.defaultexitaddress)",
			)
		}
		destAddr = fallback
	}

	ownAddrs, err := loadBoardingAddrStrings(ctx, r.server.assetJournal)
	if err != nil {
		return "", status.Errorf(codes.Internal, "load boarding "+
			"addresses: %v", err)
	}
	if err := validateExternalV2Destination(
		ctx, r.server.assetClient, destAddr, desc.TaprootAssetRef,
		desc.TaprootAssetAmount, ownAddrs...,
	); err != nil {
		return "", err
	}
	if r.server.assetJournal == nil {
		return "", status.Error(
			codes.FailedPrecondition,
			"asset backend is required to unroll an asset VTXO",
		)
	}

	// Only lock the destination once a claim transaction has actually been
	// journaled; a previously refused or aborted exit attempt can still be
	// retried with another address.
	if err := r.ensureVTXODestinationMutable(
		ctx, outpoint, destAddr,
	); err != nil {
		return "", err
	}

	return destAddr, nil
}

// persistAssetVTXOUnrollDestination writes the validated V2 destination
// address for an asset VTXO exit into the asset journal.
func (r *RPCServer) persistAssetVTXOUnrollDestination(ctx context.Context,
	outpoint wire.OutPoint, destAddr string) error {

	if r.server.assetJournal == nil {
		return status.Error(
			codes.FailedPrecondition,
			"asset backend is required to unroll an asset VTXO",
		)
	}
	if err := r.ensureVTXODestinationMutable(
		ctx, outpoint, destAddr,
	); err != nil {
		return err
	}
	key := vtxoClaimDestPrefix + outpoint.String()
	if err := r.server.assetJournal.Store(
		ctx, key, []byte(destAddr),
	); err != nil {
		return status.Errorf(codes.Internal, "persist asset VTXO "+
			"destination address: %v", err)
	}

	return nil
}

// ensureVTXODestinationMutable rejects overwriting a VTXO's exit destination
// with a different address once the claimer has journaled a claim transaction.
func (r *RPCServer) ensureVTXODestinationMutable(ctx context.Context,
	outpoint wire.OutPoint, destAddr string) error {

	if r.server.assetClaimer == nil {
		return nil
	}
	hasJournal, err := r.server.assetClaimer.HasJournal(
		ctx, assetVTXOClaimJournalPrefix+outpoint.String(),
	)
	if err != nil {
		return status.Errorf(codes.Internal, "check asset VTXO claim "+
			"journal: %v", err)
	}
	if !hasJournal {
		return nil
	}
	existing, err := r.server.assetJournal.Load(
		ctx, vtxoClaimDestPrefix+outpoint.String(),
	)
	if err != nil && !errors.Is(err, tapassets.ErrStoreNotFound) {
		return status.Errorf(codes.Internal, "load asset VTXO "+
			"destination address: %v", err)
	}
	if len(existing) != 0 && string(existing) != destAddr {
		return status.Errorf(codes.AlreadyExists, "asset VTXO %s "+
			"claim already started for a different "+
			"destination address", outpoint)
	}

	return nil
}

func loadBoardingAddrStrings(ctx context.Context,
	journal tapassets.Store) ([]string, error) {

	if journal == nil {
		return nil, nil
	}
	records, err := loadBoardingAddressesFromStore(ctx, journal)
	if err != nil {
		return nil, err
	}
	addrs := make([]string, len(records))
	for idx := range records {
		addrs[idx] = records[idx].Address
	}

	return addrs, nil
}

func loadBoardingAddressesFromStore(ctx context.Context,
	journal tapassets.Store) ([]directBoardingAddrRecord, error) {

	raw, err := journal.Load(ctx, directBoardingAddrsKey)
	if errors.Is(err, tapassets.ErrStoreNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}

	var records []directBoardingAddrRecord
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil, fmt.Errorf("decode direct boarding addresses: %w",
			err)
	}

	return records, nil
}

func (d *assetDepositService) loadBoardingAddresses(ctx context.Context) (
	[]directBoardingAddrRecord, error) {

	return loadBoardingAddressesFromStore(ctx, d.journal)
}

func (d *assetDepositService) storeBoardingAddresses(ctx context.Context,
	records []directBoardingAddrRecord) error {

	raw, err := json.Marshal(records)
	if err != nil {
		return fmt.Errorf("encode direct boarding addresses: %w", err)
	}

	return d.journal.Store(ctx, directBoardingAddrsKey, raw)
}
