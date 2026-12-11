package vtxo

import (
	"fmt"
	"math"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkrpc"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/lib/tx/psbtutil"
)

// IndexedAncestryFromRPC converts indexed ancestry only after proving that its
// signed paths fund the indexed target outpoint, value, and script. This is the
// shared ingress boundary for incoming, recovered, and custom-refresh VTXOs.
// Sweep expiry still requires the separate local confirmation check.
func IndexedAncestryFromRPC(candidate *arkrpc.VTXO) ([]Ancestry, error) {
	ancestry, err := AncestryFromRPC(candidate.GetAncestryPaths())
	if err != nil {
		return nil, invalidBatchExpiry(
			"decode indexed ancestry: %v", err,
		)
	}
	op := candidate.GetOutpoint()
	if len(op.GetTxid()) != chainhash.HashSize ||
		candidate.GetValueSat() > math.MaxInt64 {
		return nil, invalidBatchExpiry(
			"invalid target outpoint or value",
		)
	}
	var txid chainhash.Hash
	copy(txid[:], op.GetTxid())
	target := expiryTarget{
		Outpoint: wire.OutPoint{
			Hash:  txid,
			Index: op.GetVout(),
		},
		Output: &wire.TxOut{
			Value:    int64(candidate.GetValueSat()),
			PkScript: candidate.GetPkScript(),
		},
	}
	for i, pkg := range candidate.GetAncestryPackages() {
		if pkg == nil {
			return nil, invalidBatchExpiry(
				"nil ancestry package %d", i,
			)
		}
		arkTx, err := expiryPackageTransaction(pkg.GetArkPsbt())
		if err != nil {
			return nil, invalidBatchExpiry(
				"package %d ark transaction: %v", i, err,
			)
		}
		target.Transactions = append(target.Transactions, arkTx)
		arkParents := make(map[chainhash.Hash]struct{}, len(arkTx.TxIn))
		for _, in := range arkTx.TxIn {
			arkParents[in.PreviousOutPoint.Hash] = struct{}{}
		}
		for j, raw := range pkg.GetCheckpointPsbts() {
			tx, err := expiryPackageTransaction(raw)
			if err != nil {
				return nil, invalidBatchExpiry(
					"package %d checkpoint %d: %v", i, j,
					err,
				)
			}
			if _, ok := arkParents[tx.TxHash()]; !ok {
				return nil, invalidBatchExpiry(
					"package %d checkpoint %d is not an "+
						"ark input", i, j,
				)
			}
			target.Transactions = append(target.Transactions, tx)
		}
	}
	if err := validateExpiryTarget(target, ancestry); err != nil {
		return nil, invalidBatchExpiry("target proof: %v", err)
	}

	return ancestry, nil
}

// IndexedAncestryAndChainDepthFromRPC authenticates an indexed target and
// returns a conservative OOR chain depth for local persistence. Each validated
// ancestry package contributes at most one sequential OOR hop. Counting every
// package can overstate a branched graph, which only reserves more exit time.
// A larger advertised depth remains a conservative reserve for an OOR target,
// but it cannot decrease the authenticated floor. A target proven without
// packages is a round tree output, so its depth is zero.
func IndexedAncestryAndChainDepthFromRPC(candidate *arkrpc.VTXO) ([]Ancestry,
	uint32, error) {

	ancestry, err := IndexedAncestryFromRPC(candidate)
	if err != nil {
		return nil, 0, err
	}

	packages := uint32(len(candidate.GetAncestryPackages()))
	if packages == 0 {
		return ancestry, 0, nil
	}

	return ancestry, max(candidate.GetChainDepth(), packages), nil
}

// expiryPackageTransaction reconstructs the signed wire transaction without
// trusting PSBT prevout metadata. The target proof supplies actual parent
// outputs to the script engine, so a forged WitnessUtxo cannot authenticate a
// spend.
func expiryPackageTransaction(raw []byte) (*wire.MsgTx, error) {
	pkt, err := psbtutil.Parse(raw)
	if err != nil {
		return nil, err
	}
	if len(pkt.Inputs) != len(pkt.UnsignedTx.TxIn) {
		return nil, fmt.Errorf("PSBT input count mismatch")
	}
	tx := pkt.UnsignedTx.Copy()
	for i, in := range pkt.Inputs {
		witness, err := oortx.BuildTaprootWitness(in)
		if err != nil {
			return nil, err
		}
		tx.TxIn[i].Witness = witness
	}

	return tx, nil
}
