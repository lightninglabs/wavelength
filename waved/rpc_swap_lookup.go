package waved

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/lib/tx/psbtutil"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/waverpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GetIndexedVTXOByPkScript queries the authoritative indexer for the first
// VTXO matching the given script and status filter.
func (r *RPCServer) GetIndexedVTXOByPkScript(ctx context.Context,
	req *waverpc.GetIndexedVTXOByPkScriptRequest) (
	*waverpc.GetIndexedVTXOByPkScriptResponse, error) {

	if err := r.requireWalletReady(); err != nil {
		return nil, err
	}

	return r.getIndexedVTXOByPkScript(ctx, req, 0)
}

// getIndexedVTXOByPkScript shares policy authorization, proof validation, and
// bounded confirmation lookup between indexed existence and expiry reads.
func (r *RPCServer) getIndexedVTXOByPkScript(ctx context.Context,
	req *waverpc.GetIndexedVTXOByPkScriptRequest, currentHeight int32) (
	*waverpc.GetIndexedVTXOByPkScriptResponse, error) {

	if req == nil || len(req.PkScript) == 0 {
		return nil, status.Error(
			codes.InvalidArgument, "missing pk_script",
		)
	}

	// Wallet unlock precedes mailbox and actor startup. Require their
	// published result before reading the indexer or authenticator fields;
	// the channel close also orders their initialization against this RPC.
	select {
	case <-r.server.walletServicesReady:
		if err := r.server.walletServicesReadyErr; err != nil {
			return nil, status.Errorf(codes.Unavailable, "wallet "+
				"services failed to start: %v", err)
		}

	default:
		return nil, status.Error(
			codes.Unavailable, "wallet services are starting",
		)
	}

	if r.server.indexer == nil {
		return nil, status.Error(
			codes.Internal, "indexer client not initialized",
		)
	}

	policyAuthorized := len(req.PolicyTemplate) != 0
	policy, assetRoot, err := parsePolicyAndAssetRoot(
		req.PkScript, req.PolicyTemplate, req.TaprootAssetRoot,
	)
	if err != nil {
		return nil, err
	}
	verifyParams, err := parseIndexedAssetVerifyParams(
		req, policy, assetRoot,
	)
	if err != nil {
		return nil, err
	}
	var assetVerifier oor.IncomingAssetVerifier
	if verifyParams.enabled {
		assetVerifier = r.server.incomingAssetVerifier()
		if assetVerifier == nil {
			return nil, status.Error(
				codes.FailedPrecondition,
				"asset package verifier not configured",
			)
		}
	}

	queryClient, signerScript, exitDelay, err :=
		r.configureIndexedPolicyQuery(policy, assetRoot)
	if err != nil {
		return nil, err
	}

	var statusFilter []arkrpc.VTXOStatus
	if len(req.StatusFilter) > 0 {
		var err error
		statusFilter, err = indexedExpiryStatusFilter(req.StatusFilter)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"invalid status filter: %v", err)
		}
	}

	scope := indexer.TaprootScriptScope{
		PkScript:         append([]byte(nil), req.PkScript...),
		SignerScript:     signerScript,
		PolicyTemplate:   append([]byte(nil), req.PolicyTemplate...),
		TaprootAssetRoot: assetRoot,
	}
	var (
		waitSupported bool
		vtxos         []*arkrpc.VTXO
	)
	if verifyParams.enabled {
		return r.getVerifiedIndexedAssetVTXO(
			ctx, queryClient, scope, statusFilter, exitDelay,
			currentHeight, policyAuthorized, req.WaitForMatchMs,
			assetVerifier, *assetRoot, verifyParams,
		)
	}

	var resp *arkrpc.ListVTXOsByScriptsResponse
	if req.WaitForMatchMs > 0 {
		if len(statusFilter) != 1 {
			return nil, status.Error(
				codes.InvalidArgument,
				"wait requires one LIVE or SPENT status",
			)
		}
		state := statusFilter[0]
		if state != arkrpc.VTXOStatus_VTXO_STATUS_LIVE &&
			state != arkrpc.VTXOStatus_VTXO_STATUS_SPENT {
			return nil, status.Error(
				codes.InvalidArgument,
				"wait requires one LIVE or SPENT status",
			)
		}
		resp, err = queryClient.WaitForVTXOByScriptTaproot(
			ctx, scope, statusFilter[0], req.WaitForMatchMs,
		)
	} else {
		resp, err = queryClient.ListVTXOsByScriptsTaproot(
			ctx, []indexer.TaprootScriptScope{scope}, nil, 1,
			statusFilter,
		)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			return nil, status.FromContextError(err).Err()
		}
		code := status.Code(err)
		if code == codes.Unknown {
			code = codes.Unavailable
		}

		return nil, status.Errorf(code, "indexer query failed: %v", err)
	}

	waitSupported = req.WaitForMatchMs > 0 && resp.GetWaitSupported()
	vtxos = vtxo.FlattenListVTXOsByScriptsResponse(resp)
	if len(vtxos) == 0 {
		return &waverpc.GetIndexedVTXOByPkScriptResponse{
			PolicyAuthorized: policyAuthorized,
			WaitSupported:    waitSupported,
		}, nil
	}
	if !bytes.Equal(vtxos[0].GetPkScript(), req.PkScript) {
		return nil, status.Error(
			codes.DataLoss,
			"indexed vtxo script does not match query",
		)
	}
	verified, err := authenticateIndexedExpiry(
		ctx, vtxos[0], r.server.expiryAuthenticator,
	)
	if err != nil {
		if errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			return nil, status.FromContextError(err).Err()
		}
		code := status.Code(err)
		if code == codes.Unknown {
			code = codes.Unavailable
		}
		if errors.Is(err, vtxo.ErrInvalidBatchExpiryEvidence) {
			code = codes.DataLoss
		}

		return nil, status.Errorf(code, "authenticate indexed vtxo "+
			"expiry: %v", err)
	}
	verified.exitDelay = exitDelay

	if currentHeight == 0 {
		currentHeight, err = r.currentBlockHeight(ctx)
		if err != nil {
			currentHeight = 0
		}
	}

	vtxoProto, err := indexedVTXOToProto(
		vtxos[0], verified, currentHeight, r.server.vtxoExpiryConfig(),
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "convert indexed "+
			"vtxo: %v", err)
	}

	return &waverpc.GetIndexedVTXOByPkScriptResponse{
		Vtxo:             vtxoProto,
		PolicyAuthorized: policyAuthorized,
		WaitSupported:    waitSupported,
	}, nil
}

const (
	// indexedSwapLookupPageLimit bounds each indexer page fetched while
	// scanning past potential decoy outputs on a composed asset script.
	indexedSwapLookupPageLimit uint32 = 32

	// indexedSwapLookupMaxPages caps total pages scanned per RPC call.
	indexedSwapLookupMaxPages = 16
)

// tryVerifiedIndexedAssetCandidates inspects one page of indexed VTXOs and
// returns the first row whose script, status, confirmed commitment, and asset
// package all verify. Non-matching or failing rows update lastDataLossErr or
// lastTransientErr so callers can distinguish decoy scans from real errors.
func (r *RPCServer) tryVerifiedIndexedAssetCandidates(ctx context.Context,
	candidates []*arkrpc.VTXO, scope indexer.TaprootScriptScope,
	statusFilter []arkrpc.VTXOStatus, exitDelay uint32, currentHeight int32,
	policyAuthorized, waitSupported bool,
	assetVerifier oor.IncomingAssetVerifier, assetRoot chainhash.Hash,
	verifyParams indexedAssetVerifyParams, lastDataLossErr,
	lastTransientErr *error) (*waverpc.GetIndexedVTXOByPkScriptResponse,
	error) {

	for _, candidate := range candidates {
		if !bytes.Equal(candidate.GetPkScript(), scope.PkScript) {
			*lastDataLossErr = status.Error(
				codes.DataLoss,
				"indexed vtxo script does not match query",
			)

			continue
		}
		if len(statusFilter) > 0 &&
			!indexedStatusAllowed(
				candidate.GetStatus(), statusFilter,
			) {

			continue
		}

		verified, err := authenticateIndexedExpiry(
			ctx, candidate, r.server.expiryAuthenticator,
		)
		if err != nil {
			if errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded) {
				return nil, status.FromContextError(err).Err()
			}
			if errors.Is(err, vtxo.ErrInvalidBatchExpiryEvidence) {
				*lastDataLossErr = status.Errorf(codes.DataLoss,
					"authenticate indexed vtxo expiry: %v",
					err)
			} else {
				*lastTransientErr = status.Errorf(
					codes.Unavailable, "authenticate "+
						"indexed vtxo expiry: %v", err)
			}

			continue
		}
		verified.exitDelay = exitDelay

		if verified.batchExpiry <= 0 {
			*lastTransientErr = status.Error(
				codes.Unavailable, "indexed asset vtxo "+
					"commitment is not yet confirmed",
			)

			continue
		}

		sealedPackage, err := verifyIndexedVTXOAssetPackage(
			ctx, assetVerifier, candidate, verified, scope.PkScript,
			assetRoot, verifyParams.ref, verifyParams.amount,
		)
		if err != nil {
			if errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded) {
				return nil, status.FromContextError(err).Err()
			}
			if errors.Is(err, oor.ErrInvalidIncomingAssetPackage) {
				*lastDataLossErr = status.Errorf(codes.DataLoss,
					"verify indexed asset package: %v", err)
			} else {
				*lastTransientErr = status.Errorf(
					codes.Unavailable, "verify indexed "+
						"asset package: %v", err)
			}

			continue
		}

		height := currentHeight
		if height == 0 {
			height, err = r.currentBlockHeight(ctx)
			if err != nil {
				height = 0
			}
		}

		vtxoProto, err := indexedVTXOToProto(
			candidate, verified, height,
			r.server.vtxoExpiryConfig(),
		)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "convert "+
				"indexed vtxo: %v", err)
		}

		return &waverpc.GetIndexedVTXOByPkScriptResponse{
			Vtxo:                      vtxoProto,
			PolicyAuthorized:          policyAuthorized,
			WaitSupported:             waitSupported,
			TaprootAssetSealedPackage: sealedPackage,
			AssetPackageVerified:      true,
		}, nil
	}

	return nil, nil
}

// getVerifiedIndexedAssetVTXO pages through indexed rows at scope.PkScript,
// skipping rows that do not match the requested status or fail asset package
// verification (such as plain decoy outputs at the same script), requires a
// confirmed commitment, and classifies transient backend failures as
// Unavailable rather than DataLoss.
func (r *RPCServer) getVerifiedIndexedAssetVTXO(ctx context.Context,
	queryClient *indexer.Client, scope indexer.TaprootScriptScope,
	statusFilter []arkrpc.VTXOStatus, exitDelay uint32, currentHeight int32,
	policyAuthorized bool, waitForMatchMs uint32,
	assetVerifier oor.IncomingAssetVerifier, assetRoot chainhash.Hash,
	verifyParams indexedAssetVerifyParams) (
	*waverpc.GetIndexedVTXOByPkScriptResponse, error) {

	var (
		waitSupported    bool
		lastDataLossErr  error
		lastTransientErr error
	)

	if waitForMatchMs > 0 {
		if len(statusFilter) != 1 {
			return nil, status.Error(
				codes.InvalidArgument,
				"wait requires one LIVE or SPENT status",
			)
		}
		state := statusFilter[0]
		if state != arkrpc.VTXOStatus_VTXO_STATUS_LIVE &&
			state != arkrpc.VTXOStatus_VTXO_STATUS_SPENT {
			return nil, status.Error(
				codes.InvalidArgument,
				"wait requires one LIVE or SPENT status",
			)
		}
		resp, err := queryClient.WaitForVTXOByScriptTaproot(
			ctx, scope, statusFilter[0], waitForMatchMs,
		)
		if err != nil {
			if errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded) {
				return nil, status.FromContextError(err).Err()
			}

			return nil, status.Errorf(codes.Unavailable, "indexer "+
				"query failed: %v", err)
		}

		waitSupported = resp.GetWaitSupported()
		waited := vtxo.FlattenListVTXOsByScriptsResponse(resp)
		if len(waited) == 0 {
			return &waverpc.GetIndexedVTXOByPkScriptResponse{
				PolicyAuthorized: policyAuthorized,
				WaitSupported:    waitSupported,
			}, nil
		}

		matched, err := r.tryVerifiedIndexedAssetCandidates(
			ctx, waited, scope, statusFilter, exitDelay,
			currentHeight, policyAuthorized, waitSupported,
			assetVerifier, assetRoot, verifyParams,
			&lastDataLossErr, &lastTransientErr,
		)
		if err != nil || matched != nil {
			return matched, err
		}

		// The wait returned a non-verifying candidate (for example, a
		// decoy output sorting first at the composed script). Fall
		// through to a paged scan to check subsequent rows.
	}

	var cursor []byte
	for page := 0; page < indexedSwapLookupMaxPages; page++ {
		resp, err := queryClient.ListVTXOsByScriptsTaproot(
			ctx, []indexer.TaprootScriptScope{scope}, cursor,
			indexedSwapLookupPageLimit, statusFilter,
		)
		if err != nil {
			if errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded) {
				return nil, status.FromContextError(err).Err()
			}

			return nil, status.Errorf(codes.Unavailable, "indexer "+
				"query failed: %v", err)
		}

		pageVTXOs := vtxo.FlattenListVTXOsByScriptsResponse(resp)
		if len(pageVTXOs) == 0 {
			break
		}

		matched, err := r.tryVerifiedIndexedAssetCandidates(
			ctx, pageVTXOs, scope, statusFilter, exitDelay,
			currentHeight, policyAuthorized, waitSupported,
			assetVerifier, assetRoot, verifyParams,
			&lastDataLossErr, &lastTransientErr,
		)
		if err != nil || matched != nil {
			return matched, err
		}

		nextCursor := resp.GetNextCursor()
		if len(nextCursor) == 0 {
			break
		}
		cursor = nextCursor
	}

	if lastTransientErr != nil {
		return nil, lastTransientErr
	}
	if lastDataLossErr != nil {
		return nil, lastDataLossErr
	}

	return &waverpc.GetIndexedVTXOByPkScriptResponse{
		PolicyAuthorized: policyAuthorized,
		WaitSupported:    waitSupported,
	}, nil
}

// indexedStatusAllowed reports whether got is present in allowed.
func indexedStatusAllowed(got arkrpc.VTXOStatus,
	allowed []arkrpc.VTXOStatus) bool {

	for _, s := range allowed {
		if got == s {
			return true
		}
	}

	return false
}

// GetIndexedOORSessionByTxid queries the authoritative indexer for one OOR
// session using a spent script proof and deterministic session txid.
func (r *RPCServer) GetIndexedOORSessionByTxid(ctx context.Context,
	req *waverpc.GetIndexedOORSessionByTxidRequest) (
	*waverpc.GetIndexedOORSessionByTxidResponse, error) {

	if err := r.requireWalletReady(); err != nil {
		return nil, err
	}

	switch {
	case req == nil:
		return nil, status.Error(
			codes.InvalidArgument, "request is required",
		)

	case len(req.PkScript) == 0:
		return nil, status.Error(
			codes.InvalidArgument, "missing pk_script",
		)

	case len(req.SessionTxid) != chainhash.HashSize:
		return nil, status.Error(
			codes.InvalidArgument, "session_txid must be 32 bytes",
		)
	}

	if r.server.indexer == nil {
		return nil, status.Error(
			codes.Internal, "indexer client not initialized",
		)
	}

	var resp *arkrpc.GetOORSessionByTxidResponse
	if len(req.PolicyTemplate) > 0 || len(req.TaprootAssetRoot) > 0 {
		policy, assetRoot, err := parsePolicyAndAssetRoot(
			req.PkScript, req.PolicyTemplate, req.TaprootAssetRoot,
		)
		if err != nil {
			return nil, err
		}
		queryClient, signerScript, _, err :=
			r.configureIndexedPolicyQuery(policy, assetRoot)
		if err != nil {
			return nil, err
		}
		// The operator accepts policy proofs only for
		// ListVTXOsByScripts; for an already-materialized spent
		// session, a standard script_scope proof signed by our
		// participant key authorizes the lookup against the persisted
		// VTXO policy.
		scope := indexer.TaprootScriptScope{
			PkScript:     append([]byte(nil), req.PkScript...),
			SignerScript: signerScript,
		}
		resp, err = queryClient.GetOORSessionByTxidTaprootScope(
			ctx, scope, req.SessionTxid,
		)
		if err != nil {
			return nil, mapIndexedOORSessionErr(err)
		}
	} else {
		var err error
		resp, err = r.server.indexer.GetOORSessionByTxidTaproot(
			ctx, req.PkScript, req.SessionTxid,
		)
		if err != nil {
			return nil, mapIndexedOORSessionErr(err)
		}
	}

	return &waverpc.GetIndexedOORSessionByTxidResponse{
		ArkPsbt: append([]byte(nil), resp.GetArkPsbt()...),
		CheckpointPsbts: deepCopyByteSlices(
			resp.GetCheckpointPsbts(),
		),
	}, nil
}

// mapIndexedOORSessionErr preserves context cancellation and NotFound codes
// from indexer OOR session lookups and maps other failures to Unavailable.
func mapIndexedOORSessionErr(err error) error {
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	if status.Code(err) == codes.NotFound {
		return status.Errorf(codes.NotFound, "indexer query failed: %v",
			err)
	}

	return status.Errorf(codes.Unavailable, "indexer query failed: %v", err)
}

// daemonStatusToIndexerStatus converts waverpc VTXO status enums to their
// arkrpc counterparts.
func daemonStatusToIndexerStatus(status waverpc.VTXOStatus) (arkrpc.VTXOStatus,
	error) {

	switch status {
	case waverpc.VTXOStatus_VTXO_STATUS_UNSPECIFIED:
		return arkrpc.VTXOStatus_VTXO_STATUS_UNSPECIFIED, nil

	case waverpc.VTXOStatus_VTXO_STATUS_LIVE:
		return arkrpc.VTXOStatus_VTXO_STATUS_LIVE, nil

	case waverpc.VTXOStatus_VTXO_STATUS_PENDING_ROUND:
		return arkrpc.VTXOStatus_VTXO_STATUS_UNCONFIRMED, nil

	case waverpc.VTXOStatus_VTXO_STATUS_PENDING_FORFEIT:
		return arkrpc.VTXOStatus_VTXO_STATUS_PENDING_FORFEIT, nil

	case waverpc.VTXOStatus_VTXO_STATUS_FORFEITING:
		return arkrpc.VTXOStatus_VTXO_STATUS_FORFEITING, nil

	case waverpc.VTXOStatus_VTXO_STATUS_FORFEITED:
		return arkrpc.VTXOStatus_VTXO_STATUS_FORFEITED, nil

	case waverpc.VTXOStatus_VTXO_STATUS_SPENT:
		return arkrpc.VTXOStatus_VTXO_STATUS_SPENT, nil

	case waverpc.VTXOStatus_VTXO_STATUS_UNILATERAL_EXIT:
		return arkrpc.VTXOStatus_VTXO_STATUS_UNILATERAL_EXIT, nil

	case waverpc.VTXOStatus_VTXO_STATUS_FAILED:
		return arkrpc.VTXOStatus_VTXO_STATUS_FAILED, nil

	case waverpc.VTXOStatus_VTXO_STATUS_SPENDING:
		return 0, fmt.Errorf("indexer does not expose spending status")

	default:
		return 0, fmt.Errorf("unknown VTXO status: %v", status)
	}
}

// authenticatedIndexedExpiry contains the timing facts proved by signed
// ancestry. A positive batchExpiry additionally requires local confirmation;
// zero preserves the output lookup without claiming a usable deadline.
type authenticatedIndexedExpiry struct {
	batchExpiry int32
	treeDepth   uint32
	chainDepth  uint32
	exitDelay   uint32
}

// indexedAssetVerifyParams captures validated incoming asset verification
// parameters requested on GetIndexedVTXOByPkScriptRequest.
type indexedAssetVerifyParams struct {
	enabled bool
	ref     string
	amount  uint64
}

// parseIndexedAssetVerifyParams validates optional incoming asset package
// verification fields on GetIndexedVTXOByPkScriptRequest.
func parseIndexedAssetVerifyParams(req *waverpc.GetIndexedVTXOByPkScriptRequest,
	policy *arkscript.PolicyTemplate,
	assetRoot *chainhash.Hash) (indexedAssetVerifyParams, error) {

	hasRef := req.GetVerifyAssetRef() != ""
	hasAmount := req.GetVerifyAssetAmount() > 0
	if !hasRef && !hasAmount {
		return indexedAssetVerifyParams{}, nil
	}
	if !hasRef || !hasAmount {
		return indexedAssetVerifyParams{}, status.Error(
			codes.InvalidArgument, "verify_asset_ref and "+
				"verify_asset_amount must both be set",
		)
	}
	if policy == nil || assetRoot == nil {
		return indexedAssetVerifyParams{}, status.Error(
			codes.InvalidArgument, "asset package verification "+
				"requires policy_template and "+
				"taproot_asset_root",
		)
	}
	parsedRef, err := tapsdk.ParseAssetRef(req.GetVerifyAssetRef())
	if err != nil {
		return indexedAssetVerifyParams{}, status.Errorf(
			codes.InvalidArgument, "invalid verify_asset_ref: %v",
			err)
	}

	return indexedAssetVerifyParams{
		enabled: true,
		ref:     parsedRef.String(),
		amount:  req.GetVerifyAssetAmount(),
	}, nil
}

// configureIndexedPolicyQuery selects the indexer signer and optional
// SignerScript for a validated policy template and asset root.
func (r *RPCServer) configureIndexedPolicyQuery(
	policy *arkscript.PolicyTemplate, assetRoot *chainhash.Hash) (
	*indexer.Client, []byte, uint32, error) {

	queryClient := r.server.indexer
	if policy == nil {
		return queryClient, nil, 0, nil
	}

	// Standard outputs use the persisted receive-script signer. Its owner
	// may differ from the daemon identity. Custom queries use the identity
	// participant, as in the existing policy API.
	exitDelay := indexedPolicyExitDelay(policy)
	if exitDelay == 0 {
		factory, err := r.server.indexerProofSignerFactory()
		if err != nil {
			return nil, nil, 0, status.Error(
				codes.Unavailable, err.Error(),
			)
		}
		key := r.server.loadClientKeyDesc()
		if key.PubKey == nil {
			return nil, nil, 0, status.Error(
				codes.Unavailable,
				"identity key not initialized",
			)
		}

		return queryClient.WithSigner(factory(key)), nil, 0, nil
	}

	var signerScript []byte
	if assetRoot != nil {
		// Owned receive scripts are keyed by the uncomposed policy
		// script, while the query and proof commit to the composed
		// asset output script.
		var err error
		signerScript, err = policy.PkScript()
		if err != nil {
			return nil, nil, 0, status.Errorf(codes.Internal,
				"derive uncomposed policy script: %v", err)
		}
	}

	return queryClient, signerScript, exitDelay, nil
}

// verifyIndexedVTXOAssetPackage extracts the creating OOR package's
// TaprootAssetTransfer from indexed.AncestryPackages, runs the daemon's
// incoming asset verifier against the authenticated Bitcoin lineage and
// expected asset commitment, and returns the verified sealed Ark package.
func verifyIndexedVTXOAssetPackage(ctx context.Context,
	verifier oor.IncomingAssetVerifier, indexed *arkrpc.VTXO,
	verified authenticatedIndexedExpiry, pkScript []byte,
	assetRoot chainhash.Hash, assetRef string,
	assetAmount uint64) ([]byte, error) {

	if verifier == nil {
		return nil, fmt.Errorf("asset package verifier not configured")
	}
	if indexed == nil || indexed.GetOutpoint() == nil {
		return nil, fmt.Errorf("%w: indexed vtxo missing outpoint",
			oor.ErrInvalidIncomingAssetPackage)
	}

	txid, err := chainhash.NewHash(indexed.GetOutpoint().GetTxid())
	if err != nil {
		return nil, fmt.Errorf("%w: parse indexed outpoint txid: %w",
			oor.ErrInvalidIncomingAssetPackage, err)
	}
	op := wire.OutPoint{
		Hash:  *txid,
		Index: indexed.GetOutpoint().GetVout(),
	}

	ancestry, chainDepth, err :=
		vtxo.IndexedAncestryAndChainDepthFromRPC(indexed)
	if err != nil {
		return nil, fmt.Errorf("%w: parse indexed ancestry: %w",
			oor.ErrInvalidIncomingAssetPackage, err)
	}

	var commitmentTxID chainhash.Hash
	if len(indexed.GetCommitmentTxid()) > 0 {
		h, err := chainhash.NewHash(indexed.GetCommitmentTxid())
		if err != nil {
			return nil, fmt.Errorf("%w: parse indexed commitment "+
				"txid: %w", oor.ErrInvalidIncomingAssetPackage,
				err)
		}
		commitmentTxID = *h
	}

	var (
		foundTarget       bool
		targetArk         *psbt.Packet
		targetCheckpoints []*psbt.Packet
		targetRawTransfer []byte
		ancestorPackages  []oor.PackageArtifact
	)
	for _, pkg := range indexed.GetAncestryPackages() {
		ark, err := psbtutil.Parse(pkg.GetArkPsbt())
		if err != nil {
			return nil, fmt.Errorf("%w: decode indexed ark "+
				"psbt: %w", oor.ErrInvalidIncomingAssetPackage,
				err)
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
				return nil, fmt.Errorf("%w: decode indexed "+
					"checkpoint psbt: %w",
					oor.ErrInvalidIncomingAssetPackage, err)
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
	}
	if !foundTarget {
		return nil, fmt.Errorf("%w: indexed creating OOR package for "+
			"%s missing", oor.ErrInvalidIncomingAssetPackage, op)
	}
	if len(targetRawTransfer) == 0 {
		return nil, fmt.Errorf("%w: indexed asset VTXO %s missing "+
			"taproot asset transfer container",
			oor.ErrInvalidIncomingAssetPackage, op)
	}
	if len(targetRawTransfer) > oortx.MaxTaprootAssetTransferBytes {
		return nil, fmt.Errorf("%w: indexed asset transfer container "+
			"exceeds %d bytes", oor.ErrInvalidIncomingAssetPackage,
			oortx.MaxTaprootAssetTransferBytes)
	}

	var xfer oortx.TaprootAssetTransfer
	if err := xfer.UnmarshalBinary(targetRawTransfer); err != nil {
		return nil, fmt.Errorf("%w: decode indexed asset transfer "+
			"container: %w", oor.ErrInvalidIncomingAssetPackage,
			err)
	}
	if err := xfer.Validate(len(targetCheckpoints)); err != nil {
		return nil, fmt.Errorf("%w: validate indexed asset transfer "+
			"container: %w", oor.ErrInvalidIncomingAssetPackage,
			err)
	}

	verifyReq := oor.IncomingAssetVerification{
		SessionID: oor.SessionID(targetArk.UnsignedTx.TxHash()),
		Recipient: oor.ArkRecipientOutput{
			OutputIndex: op.Index,
			PkScript:    bytes.Clone(pkScript),
			Value:       btcutil.Amount(indexed.GetValueSat()),
			Asset: &oortx.RecipientAsset{
				Ref:    assetRef,
				Amount: assetAmount,
				Root:   assetRoot,
			},
		},
		ArkPSBT:              targetArk,
		FinalCheckpointPSBTs: targetCheckpoints,
		AncestorPackages:     ancestorPackages,
		Metadata: oor.IncomingVTXOMetadata{
			Ancestry:       ancestry,
			RoundID:        indexed.GetRoundId(),
			CommitmentTxID: commitmentTxID,
			BatchExpiry:    verified.batchExpiry,
			ChainDepth:     int(chainDepth),
			CreatedHeight:  indexed.GetCreatedHeight(),
		},
		TaprootAssetTransfer: &xfer,
	}
	if err := verifier(ctx, verifyReq); err != nil {
		return nil, err
	}

	return bytes.Clone(xfer.ArkPackage), nil
}

// parsePolicyAndAssetRoot validates optional policy_template and
// taproot_asset_root fields and checks that the decoded policy matches
// pkScript (composed with assetRoot when set).
func parsePolicyAndAssetRoot(pkScript, policyTemplate,
	taprootAssetRoot []byte) (*arkscript.PolicyTemplate, *chainhash.Hash,
	error) {

	if len(policyTemplate) == 0 {
		if len(taprootAssetRoot) > 0 {
			return nil, nil, status.Error(
				codes.InvalidArgument,
				"taproot_asset_root requires policy_template",
			)
		}

		return nil, nil, nil
	}

	assetRoot, err := parseOptionalTaprootAssetRoot(taprootAssetRoot)
	if err != nil {
		return nil, nil, err
	}

	policy, err := arkscript.DecodePolicyTemplate(policyTemplate)
	if err != nil {
		return nil, nil, status.Error(
			codes.InvalidArgument,
			"policy does not match pk_script",
		)
	}

	matched := policy.MatchesPkScript(pkScript)
	if assetRoot != nil {
		matched = policy.MatchesComposedPkScript(
			pkScript, *assetRoot,
		)
	}
	if !matched {
		return nil, nil, status.Error(
			codes.InvalidArgument,
			"policy does not match pk_script",
		)
	}

	return policy, assetRoot, nil
}

// indexedPolicyExitDelay returns the script-bound VTXO exit delay when the
// caller supplied a matching standard policy. Without one, zero means that
// indexed expiry posture cannot be classified.
func indexedPolicyExitDelay(policy *arkscript.PolicyTemplate) uint32 {
	if policy == nil {
		return 0
	}
	params, err := arkscript.DecodeStandardVTXOParams(policy)
	if err == nil {
		return params.ExitDelay
	}

	// A matching nonstandard policy still authorizes the lookup, but it
	// does not supply a standard exit delay for expiry classification.
	return 0
}

// authenticateIndexedExpiry binds the indexed output to its signed ancestry,
// then attempts a bounded local confirmation lookup. Valid targets survive
// missing confirmation with a zero deadline; malformed evidence is an error.
func authenticateIndexedExpiry(ctx context.Context, indexed *arkrpc.VTXO,
	authenticate oor.IncomingExpiryAuthenticator) (
	authenticatedIndexedExpiry, error) {

	if err := ctx.Err(); err != nil {
		return authenticatedIndexedExpiry{}, err
	}
	ancestry, chainDepth, err :=
		vtxo.IndexedAncestryAndChainDepthFromRPC(indexed)
	if err != nil {
		return authenticatedIndexedExpiry{}, fmt.Errorf("validate "+
			"indexed ancestry: %w", err)
	}
	if authenticate == nil {
		return authenticatedIndexedExpiry{}, status.Error(
			codes.Internal, "expiry authenticator not initialized",
		)
	}
	verified := authenticatedIndexedExpiry{}
	for _, fragment := range ancestry {
		verified.treeDepth = max(
			verified.treeDepth, fragment.TreeDepth,
		)
	}
	verified.chainDepth = chainDepth

	// An explicitly unconfirmed candidate needs no confirmation watch.
	// A zero height hint alone can also describe a confirmed legacy output,
	// so live candidates still get the bounded local lookup below.
	if indexed.GetStatus() == arkrpc.VTXOStatus_VTXO_STATUS_UNCONFIRMED {
		return verified, nil
	}
	lookupCtx, cancel := context.WithTimeout(
		ctx, indexedExpiryAuthenticationTimeout,
	)
	defer cancel()
	evidence, err := authenticate(lookupCtx, ancestry)
	if err != nil {
		if ctx.Err() != nil {
			return authenticatedIndexedExpiry{}, ctx.Err()
		}
		if errors.Is(err, vtxo.ErrInvalidBatchExpiryEvidence) {
			return authenticatedIndexedExpiry{}, err
		}

		// A valid signed target remains observable during confirmation
		// lag or a chain-backend outage. No deadline is claimed.
		return verified, nil
	}
	if evidence.BatchExpiry > 0 {
		verified.batchExpiry = evidence.BatchExpiry
	}

	return verified, nil
}

// indexedExpiryAuthenticationTimeout bounds chain work for a read. Durable
// acceptance paths retain their separate confirmation-wait budget.
const indexedExpiryAuthenticationTimeout = 2 * time.Second

// indexedVTXOToProto converts a proved indexed VTXO into the daemon's
// simplified VTXO response shape.
func indexedVTXOToProto(vtxo *arkrpc.VTXO, verified authenticatedIndexedExpiry,
	currentHeight int32, cfg *vtxo.ExpiryConfig) (*waverpc.VTXO, error) {

	if vtxo == nil {
		return nil, fmt.Errorf("vtxo must be provided")
	}

	outpoint := vtxo.GetOutpoint()
	if outpoint == nil {
		return nil, fmt.Errorf("indexer vtxo missing outpoint")
	}

	txid, err := chainhash.NewHash(outpoint.GetTxid())
	if err != nil {
		return nil, fmt.Errorf("parse outpoint txid: %w", err)
	}

	status, err := indexerStatusToDaemonStatus(vtxo.GetStatus())
	if err != nil {
		return nil, err
	}

	commitmentTxid := ""
	if len(vtxo.GetCommitmentTxid()) > 0 {
		commitmentHash, err := chainhash.NewHash(
			vtxo.GetCommitmentTxid(),
		)
		if err != nil {
			return nil, fmt.Errorf("parse commitment txid: %w", err)
		}

		commitmentTxid = commitmentHash.String()
	}

	spentByTxid := ""
	if len(vtxo.GetSpentByTxid()) > 0 {
		spentHash, err := chainhash.NewHash(vtxo.GetSpentByTxid())
		if err != nil {
			return nil, fmt.Errorf("parse spent_by_txid: %w", err)
		}

		spentByTxid = spentHash.String()
	}

	// The indexer's relative expiry describes the batch, and is not proof
	// of this output's unilateral exit delay. Only a policy template that
	// matches the output script can supply that delay for classification.
	var expiryInfo *waverpc.VTXOExpiryInfo
	if verified.exitDelay > 0 {
		expiryInfo = expiryInfoFromTiming(
			verified.batchExpiry, verified.exitDelay,
			verified.treeDepth, verified.chainDepth, currentHeight,
			cfg,
		)
	} else {
		expiryInfo = &waverpc.VTXOExpiryInfo{
			Status: waverpc.
				VTXOExpiryStatus_VTXO_EXPIRY_STATUS_UNKNOWN,
			CurrentHeight: currentHeight,
			BatchExpiry:   verified.batchExpiry,
			MaxTreeDepth:  verified.treeDepth,
			ChainDepth:    verified.chainDepth,
		}
		if currentHeight > 0 && verified.batchExpiry > 0 {
			expiryInfo.BlocksRemaining = verified.batchExpiry -
				currentHeight
		}
	}

	var assetRootHex string
	if rawRoot := vtxo.GetTaprootAssetRoot(); len(rawRoot) > 0 {
		assetRootHex = fmt.Sprintf("%x", rawRoot)
	}

	return &waverpc.VTXO{
		Outpoint:       fmt.Sprintf("%s:%d", txid, outpoint.GetVout()),
		AmountSat:      int64(vtxo.GetValueSat()),
		Status:         status,
		BatchExpiry:    verified.batchExpiry,
		RoundId:        vtxo.GetRoundId(),
		CreatedHeight:  vtxo.GetCreatedHeight(),
		RelativeExpiry: verified.exitDelay,
		PkScript:       fmt.Sprintf("%x", vtxo.GetPkScript()),
		CommitmentTxid: commitmentTxid,
		ChainDepth:     verified.chainDepth,
		OorFinalCheckpointPsbts: deepCopyByteSlices(
			vtxo.GetOorFinalCheckpointPsbts(),
		),
		SpentByTxid: spentByTxid,
		ExpiryInfo:  expiryInfo,
		AssetRef:    vtxo.GetTaprootAssetRef(),
		AssetAmount: vtxo.GetTaprootAssetAmount(),
		AssetRoot:   assetRootHex,
	}, nil
}

// indexerStatusToDaemonStatus converts arkrpc VTXO status enums to waverpc.
func indexerStatusToDaemonStatus(status arkrpc.VTXOStatus) (waverpc.VTXOStatus,
	error) {

	switch status {
	case arkrpc.VTXOStatus_VTXO_STATUS_UNSPECIFIED:
		return waverpc.VTXOStatus_VTXO_STATUS_UNSPECIFIED, nil

	case arkrpc.VTXOStatus_VTXO_STATUS_LIVE:
		return waverpc.VTXOStatus_VTXO_STATUS_LIVE, nil

	case arkrpc.VTXOStatus_VTXO_STATUS_UNCONFIRMED:
		return waverpc.VTXOStatus_VTXO_STATUS_PENDING_ROUND, nil

	case arkrpc.VTXOStatus_VTXO_STATUS_PENDING_FORFEIT:
		return waverpc.VTXOStatus_VTXO_STATUS_PENDING_FORFEIT, nil

	case arkrpc.VTXOStatus_VTXO_STATUS_FORFEITING:
		return waverpc.VTXOStatus_VTXO_STATUS_FORFEITING, nil

	case arkrpc.VTXOStatus_VTXO_STATUS_FORFEITED:
		return waverpc.VTXOStatus_VTXO_STATUS_FORFEITED, nil

	case arkrpc.VTXOStatus_VTXO_STATUS_SPENT:
		return waverpc.VTXOStatus_VTXO_STATUS_SPENT, nil

	case arkrpc.VTXOStatus_VTXO_STATUS_UNILATERAL_EXIT:
		return waverpc.VTXOStatus_VTXO_STATUS_UNILATERAL_EXIT, nil

	case arkrpc.VTXOStatus_VTXO_STATUS_FAILED:
		return waverpc.VTXOStatus_VTXO_STATUS_FAILED, nil

	default:
		return 0, fmt.Errorf("unknown indexer VTXO status: %v", status)
	}
}

// deepCopyByteSlices clones each byte slice in src.
func deepCopyByteSlices(src [][]byte) [][]byte {
	out := make([][]byte, 0, len(src))
	for i := range src {
		out = append(out, append([]byte(nil), src[i]...))
	}

	return out
}
