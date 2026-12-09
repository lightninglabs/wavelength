package vtxo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/internal/indexerlimits"
)

const (
	// DefaultIncomingAncestryIndexPageSize is the per-page cap for
	// incoming ancestry lookups.
	DefaultIncomingAncestryIndexPageSize uint32 = 128

	// DefaultIncomingAncestryMaxScan bounds how many indexer VTXOs an
	// incoming ancestry lookup may inspect before failing closed.
	DefaultIncomingAncestryMaxScan uint64 = 128
)

// ErrIncomingAncestryNotFound identifies a completed paginated indexer scan
// that never contained the target outpoint. The indexer may simply not have
// indexed the outpoint yet, so the lookup is worth retrying; it is a distinct
// sentinel so a durable caller can tell "not there yet" from "the lookup
// failed" when it decides how long to keep retrying and how to label why.
var ErrIncomingAncestryNotFound = errors.New("incoming ancestry not found")

// ErrIncomingAncestryIndexer identifies a page request that failed, or a page
// whose continuation could not be validated. Retrying is appropriate (an
// operator-side indexer can be briefly unavailable or mid-deploy), and the
// sentinel lets a durable caller bucket the wait as an indexer failure rather
// than guessing from the message.
var ErrIncomingAncestryIndexer = errors.New("incoming ancestry indexer query " +
	"failed")

// IncomingAncestryQuery pages through indexer VTXOs for one taproot
// pkScript. The caller supplies the proof-of-control and transport
// concerns; this package owns the matching, cursor, cap, and ancestry
// validation policy.
type IncomingAncestryQuery func(ctx context.Context, pkScript []byte,
	cursor []byte, limit uint32) (*arkrpc.ListVTXOsByScriptsResponse, error)

// ResolveIncomingAncestry scans indexer VTXOs for outpoint and maps the
// matching entry into the descriptor extras required for unilateral exit.
func ResolveIncomingAncestry(ctx context.Context, query IncomingAncestryQuery,
	outpoint wire.OutPoint, pkScript []byte, pageSize uint32,
	maxScanned uint64) (IncomingVTXOExtras, error) {

	if query == nil {
		return IncomingVTXOExtras{}, fmt.Errorf("incoming ancestry " +
			"query must be provided")
	}
	if pageSize == 0 {
		pageSize = DefaultIncomingAncestryIndexPageSize
	}
	if maxScanned == 0 {
		maxScanned = DefaultIncomingAncestryMaxScan
	}
	if maxScanned < uint64(pageSize) {
		pageSize = uint32(maxScanned)
	}

	script := slices.Clone(pkScript)

	var (
		cursor  []byte
		scanned uint64
	)
	for {
		resp, err := query(ctx, script, cursor, pageSize)
		if err != nil {
			return IncomingVTXOExtras{}, fmt.Errorf("%w: indexer "+
				"list vtxos by scripts: %w",
				ErrIncomingAncestryIndexer, err)
		}

		page := FlattenListVTXOsByScriptsResponse(resp)
		for _, candidate := range page {
			scanned++
			if scanned > maxScanned {
				return IncomingVTXOExtras{}, fmt.Errorf(
					"ancestry index scan exceeded limit "+
						"%d entries for outpoint %s",
					maxScanned, outpoint)
			}

			if !matchesIncomingAncestryOutpoint(
				candidate, outpoint,
			) {

				continue
			}

			ancestry, chainDepth, err :=
				IndexedAncestryAndChainDepthFromRPC(candidate)
			if err != nil {
				return IncomingVTXOExtras{}, fmt.Errorf(
					"convert ancestry paths: %w", err)
			}

			return IncomingVTXOExtras{
				Ancestry: ancestry,
				Output: &wire.TxOut{
					Value: int64(candidate.GetValueSat()),
					PkScript: bytes.Clone(
						candidate.GetPkScript(),
					),
				},
				CreatedHeight: candidate.GetCreatedHeight(),
				IndexedCommitmentTxID: bytes.Clone(
					candidate.GetCommitmentTxid(),
				),
				ChainDepth: chainDepth,
			}, nil
		}

		nextCursor := resp.GetNextCursor()
		if len(page) == 0 || len(nextCursor) == 0 ||
			bytes.Equal(nextCursor, cursor) {

			break
		}

		if scanned >= maxScanned {
			return IncomingVTXOExtras{}, fmt.Errorf("ancestry "+
				"index scan exceeded limit %d entries for "+
				"outpoint %s", maxScanned, outpoint)
		}

		if err := indexerlimits.ValidateVTXOsByScriptsCursor(
			nextCursor,
		); err != nil {
			return IncomingVTXOExtras{}, fmt.Errorf("%w: indexer "+
				"next cursor: %w", ErrIncomingAncestryIndexer,
				err)
		}

		cursor = nextCursor
	}

	return IncomingVTXOExtras{}, fmt.Errorf("%w: indexer response missing "+
		"vtxo for outpoint %s after paginated scan",
		ErrIncomingAncestryNotFound, outpoint)
}

// matchesIncomingAncestryOutpoint returns true when candidate carries
// the target outpoint.
func matchesIncomingAncestryOutpoint(candidate *arkrpc.VTXO,
	target wire.OutPoint) bool {

	if candidate == nil {
		return false
	}

	op := candidate.GetOutpoint()
	if op == nil {
		return false
	}

	if op.GetVout() != target.Index {
		return false
	}

	if len(op.GetTxid()) != chainhash.HashSize {
		return false
	}

	var hash chainhash.Hash
	copy(hash[:], op.GetTxid())

	return hash == target.Hash
}

// PrimaryCommitment selects a commitment from the validated ancestry of an
// indexed output. A single commitment is unambiguous even if several tree
// fragments share it. For cross-round transfers the indexer designates one
// of the contributing commitments as primary.
func PrimaryCommitment(ancestry []Ancestry,
	indexed []byte) (chainhash.Hash, error) {

	if len(ancestry) == 0 {
		return chainhash.Hash{}, invalidBatchExpiry(
			"missing commitment ancestry",
		)
	}

	primary := ancestry[0].CommitmentTxID
	multiple, matched := false, false
	for _, fragment := range ancestry {
		id := fragment.CommitmentTxID
		if id == (chainhash.Hash{}) {
			return chainhash.Hash{}, invalidBatchExpiry(
				"empty ancestry commitment",
			)
		}
		multiple = multiple || id != primary
		matched = matched || bytes.Equal(id[:], indexed)
	}
	if !multiple {
		return primary, nil
	}
	if !matched {
		return chainhash.Hash{}, invalidBatchExpiry(
			"indexed primary commitment missing from " +
				"cross-round ancestry",
		)
	}

	return chainhash.Hash(indexed), nil
}
