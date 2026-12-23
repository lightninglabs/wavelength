package waved

import (
	"context"
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/vtxo"
)

// coinHistory holds the off-chain transactions that a unilateral exit of a coin
// would publish, with their sizes in virtual bytes. Every off-chain transfer
// makes it longer and a refresh starts it over. The operator refuses transfers
// whose history is too long.
type coinHistory map[chainhash.Hash]int64

// add records one transaction.
func (h coinHistory) add(tx *wire.MsgTx) {
	weight := blockchain.GetTransactionWeight(btcutil.NewTx(tx))
	h[tx.TxHash()] = (weight + blockchain.WitnessScaleFactor - 1) /
		blockchain.WitnessScaleFactor
}

// channelCoins lists the wallet's VTXOs that could fund a channel, with their
// histories if asked.
func (s *Server) channelCoins(ctx context.Context, withHistory bool) (
	[]autoCoin, error) {

	list := s.vtxoStore.ListVTXOsByStatusLight
	if withHistory {
		list = s.vtxoStore.ListVTXOsByStatus
	}
	live, err := list(ctx, vtxo.VTXOStatusLive)
	if err != nil {
		return nil, err
	}
	coins := make([]autoCoin, 0, len(live))
	for _, desc := range live {
		if desc.TaprootAssetRoot != nil {
			continue
		}
		coin := autoCoin{
			outpoint: desc.Outpoint, amount: desc.Amount,
			expiry:   desc.BatchExpiry,
			operator: newOperatorID(desc.OperatorKey),
		}
		if withHistory {
			// A coin that cannot tell its history waits for a
			// refresh. It must not hide the rest of the wallet.
			coin.history, err = s.coinHistory(ctx, desc)
			if err != nil {
				s.log.DebugS(ctx, "Cannot read VTXO history",
					"outpoint", desc.Outpoint,
					"err", err,
				)
			}
		}
		coins = append(coins, coin)
	}

	return coins, nil
}

// coinHistory collects a coin's history the way the operator does: signed
// transactions of the round's tree, and transfers without their witnesses.
func (s *Server) coinHistory(ctx context.Context, coin *vtxo.Descriptor) (
	coinHistory, error) {

	history := make(coinHistory)
	for _, fragment := range coin.Ancestry {
		if fragment.TreePath == nil || fragment.TreePath.Root == nil {
			continue
		}
		for node := range fragment.TreePath.Root.NodesIter() {
			// The operator skips transactions without a signature.
			if tx, err := node.ToSignedTx(); err == nil {
				history.add(tx)
			}
		}
	}
	if coin.ChainDepth == 0 {
		return history, nil
	}

	rpcServer := &RPCServer{server: s}
	store := rpcServer.newLocalOORArtifactStore()
	if store == nil {
		return nil, fmt.Errorf("transfer store is not ready")
	}
	resolved, err := store.ResolveUnrollPackages(ctx, coin.Outpoint)
	if err != nil {
		return nil, fmt.Errorf("read transfers of %v: %w",
			coin.Outpoint, err)
	}
	for _, transfer := range resolved.Packages {
		history.add(transfer.ArkPSBT.UnsignedTx)
		for _, checkpoint := range transfer.FinalCheckpointPSBTs {
			history.add(checkpoint.UnsignedTx)
		}
	}

	return history, nil
}
