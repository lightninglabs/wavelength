package swaps

import (
	"context"
	"fmt"
	"time"

	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// IndexedVTXOWaiter optionally supplies bounded, proof-gated remote waits.
// The bool confirms that an empty result consumed the requested wait. A false
// bit requires the existing polling fallback. Returned rows remain subject to
// the swap's amount, script, expiry and preimage validation.
type IndexedVTXOWaiter interface {
	// WaitIndexedVTXO waits for one live or spent indexed output.
	WaitIndexedVTXO(ctx context.Context, pkScript, policy []byte,
		state waverpc.VTXOStatus, wait time.Duration) (*VTXOInfo, bool,
		error)
}

// findVTXOWithWait uses the optional remote wait without requiring older
// daemon adapters to implement it. Immediate fallback reads keep their pacing.
func (c *SwapClient) findVTXOWithWait(ctx context.Context, script,
	policy []byte, state waverpc.VTXOStatus, wait time.Duration) (*VTXOInfo,
	bool, error) {

	if waiter, ok := c.daemon.(IndexedVTXOWaiter); ok && wait > 0 {
		info, waited, err := waiter.WaitIndexedVTXO(
			ctx, script, policy, state, wait,
		)
		switch status.Code(err) {
		case codes.Unimplemented, codes.Unauthenticated,
			codes.PermissionDenied:

			// Older peers may only authorize the legacy script
			// scope. Discard the rejected policy result and
			// independently run that existing proof-gated read,
			// with polling fallback.

		default:
			return info, waited, err
		}
	}
	var info *VTXOInfo
	var err error
	if state == waverpc.VTXOStatus_VTXO_STATUS_SPENT {
		info, err = c.daemon.FindSpentVTXOByPkScript(ctx, script)
	} else {
		info, err = c.daemon.FindLiveVTXOByPkScript(ctx, script)
	}

	return info, false, err
}

// indexedWaitBudget preserves the existing retry cadence and expiry boundary.
func (c *SwapClient) indexedWaitBudget(expiry time.Time) time.Duration {
	wait := c.waitPollInterval
	if !expiry.IsZero() {
		wait = min(wait, expiry.Sub(c.currentTime()))
	}

	return max(wait, 0)
}

// waitForIndexedClaim waits only on the first spent-row lookup. A visible row
// still uses the existing bounded checkpoint catch-up reads and validation.
func (s *paySession) waitForIndexedClaim(ctx context.Context) (
	*lntypes.Preimage, *VTXOInfo, bool, error) {

	if s.isAsset() {
		return s.waitForIndexedAssetClaim(ctx)
	}

	waited := false
	firstLookup := true
	preimage, spent, err := s.client.waitForClaimObservation(
		ctx, s.cfg.PaymentHash, s.vhtlcPkScript,
		func(ctx context.Context) (*VTXOInfo, error) {
			if !firstLookup {
				return s.client.daemon.FindSpentVTXOByPkScript(
					ctx, s.vhtlcPkScript,
				)
			}
			firstLookup = false
			info, supported, err := s.client.findVTXOWithWait(
				ctx, s.vhtlcPkScript, s.vhtlcPolicyTemplate,
				waverpc.VTXOStatus_VTXO_STATUS_SPENT,
				s.client.indexedWaitBudget(s.cfg.Expiry),
			)
			waited = supported && err == nil && info == nil

			return info, err
		},
		s.client.daemon.GetIndexedOORSession,
	)

	return preimage, spent, waited, err
}

// waitForIndexedAssetClaim waits for a composed asset vHTLC spend and fetches
// its finalized checkpoints using the composed policy scope.
func (s *paySession) waitForIndexedAssetClaim(ctx context.Context) (
	*lntypes.Preimage, *VTXOInfo, bool, error) {

	assetDaemon, ok := s.client.daemon.(AssetDaemonConn)
	if !ok {
		return nil, nil, false, fmt.Errorf("daemon connection does " +
			"not support Taproot Asset swaps")
	}

	waited := false
	firstLookup := true
	spentStatus := waverpc.VTXOStatus_VTXO_STATUS_SPENT

	lookupSpent := func(ctx context.Context) (*VTXOInfo, error) {
		wait := time.Duration(0)
		if firstLookup {
			firstLookup = false
			wait = s.client.indexedWaitBudget(s.cfg.Expiry)
		}
		info, supported, err := assetDaemon.
			WaitIndexedVTXOWithAssetRoot(
				ctx, s.vhtlcPkScript, s.vhtlcPolicyTemplate,
				s.taprootAssetRoot, spentStatus, wait,
			)
		if wait > 0 {
			waited = supported && err == nil && info == nil
		}

		return info, err
	}

	lookupSession := func(ctx context.Context, pkScript []byte,
		txid string) (*OORPackageInfo, error) {

		return assetDaemon.GetIndexedOORSessionWithPolicy(
			ctx, pkScript, s.vhtlcPolicyTemplate,
			s.taprootAssetRoot, txid,
		)
	}

	preimage, spent, err := s.client.waitForClaimObservation(
		ctx, s.cfg.PaymentHash, s.vhtlcPkScript, lookupSpent,
		lookupSession,
	)

	return preimage, spent, waited, err
}
