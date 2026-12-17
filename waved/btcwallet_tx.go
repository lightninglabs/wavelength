package waved

import (
	"bytes"
	"context"
	"errors"
	"math"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightninglabs/wavelength/walletcore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FundTransaction returns candidate previous outputs, not a reservation.
// As in btcwallet, a zero target requests all eligible credits.
func (p *btcwalletRPCProxy) FundTransaction(ctx context.Context,
	req *btcwalletrpc.FundTransactionRequest) (
	*btcwalletrpc.FundTransactionResponse, error) {

	w, err := p.nativeWallet()
	if err != nil {
		return nil, err
	}
	if req.TargetAmount < 0 || req.RequiredConfirmations < 0 {
		return nil, status.Error(
			codes.InvalidArgument,
			"negative amount or confirmations",
		)
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}

	native := w.BtcWallet.InternalWallet()
	coins, err := native.ListUnspent(ctx, wallet.UtxoQuery{
		MinConfs: req.RequiredConfirmations,
		MaxConfs: math.MaxInt32,
	})
	if err != nil {
		return nil, historyError(err)
	}

	resp := &btcwalletrpc.FundTransactionResponse{}
	received := make(map[chainhash.Hash]int64)
	for _, coin := range coins {
		if coin.Locked || coin.HasConflictingTx {
			continue
		}

		immature := coin.IsCoinbase && coin.Confirmations <
			int32(w.ChainParams.CoinbaseMaturity)
		if !coin.Spendable &&
			!(immature && req.IncludeImmatureCoinbases) {

			continue
		}

		// Names can repeat across scopes. The legacy RPC selects a
		// BIP44 account number, not a particular script type.
		info, err := native.GetAddressInfo(
			ctx, wallet.GetAddressInfoQuery{
				Addr:        coin.Address,
				SkipBalance: true,
			},
		)
		if err != nil {
			return nil, nativeAccountError(err)
		}
		if !btcwalletTxAccount(info, req.Account) {
			continue
		}
		if !coin.Spendable {
			owned, err := btcwalletCanSignReward(ctx, w, info)
			if err != nil {
				return nil, nativeAccountError(err)
			}
			if !owned {
				continue
			}
		}

		// Avoid decoding a fanout transaction once per output.
		hash := coin.OutPoint.Hash
		if _, ok := received[hash]; !ok {
			parent, err := native.GetTx(ctx, hash)
			if err != nil {
				return nil, historyError(err)
			}
			received[hash] = parent.ReceivedTime.Unix()
		}

		prev := &btcwalletrpc.FundTransactionResponse_PreviousOutput{
			TransactionHash: coin.OutPoint.Hash[:],
			OutputIndex:     coin.OutPoint.Index,
			Amount:          int64(coin.Amount),
			PkScript:        coin.PkScript,
			ReceiveTime:     received[hash],
			FromCoinbase:    coin.IsCoinbase,
		}
		resp.SelectedOutputs = append(resp.SelectedOutputs, prev)
		resp.TotalAmount += prev.Amount
		if req.TargetAmount != 0 &&
			resp.TotalAmount > req.TargetAmount {

			break
		}
	}

	if req.IncludeChangeScript && resp.TotalAmount > req.TargetAmount {
		account := wallet.NewAccountSelectorByNumber(
			waddrmgr.KeyScopeBIP0044,
			wallet.AccountNumber(req.Account),
		)
		change, err := native.NewAddress(ctx, account, true)
		if err != nil {
			return nil, nativeAccountError(err)
		}
		p.notifyAccount(w, waddrmgr.KeyScopeBIP0044, req.Account)
		resp.ChangePkScript, err = txscript.PayToAddrScript(change.Addr)
		if err != nil {
			return nil, err
		}
	}

	return resp, nil
}

// btcwalletCanSignReward checks custody separately because ListUnspent
// marks every immature reward unspendable, including watch-only credits.
func btcwalletCanSignReward(ctx context.Context, w *walletcore.Wallet,
	info wallet.AddressInfo) (bool, error) {

	native := w.BtcWallet.InternalWallet()
	if native.IsWatchOnly() {
		return false, nil
	}
	if path := info.Derivation; path != nil {
		account, err := native.GetAccount(
			ctx,
			wallet.NewAccountSelectorByNumber(
				path.KeyScope,
				wallet.AccountNumber(path.Account),
			),
		)
		if err != nil {
			return false, err
		}

		return !account.IsWatchOnly, nil
	}

	// Imported keys and watched scripts share the imported account.
	// Check for encrypted key material without exporting the key.
	var owned bool
	err := walletdb.View(w.Database(), func(tx walletdb.ReadTx) error {
		ns := tx.ReadBucket(waddrmgr.NamespaceKey)
		if ns == nil {
			return walletdb.ErrBucketNotFound
		}
		addr, err := w.AddressStore().Address(ns, info.Addr)
		if err != nil {
			return err
		}
		key, ok := addr.(waddrmgr.ManagedPubKeyAddress)
		if !ok {
			return nil
		}
		owned, err = waddrmgr.ManagedPubKeyAddressHasPrivateKey(key)

		return err
	})

	return owned, err
}

// btcwalletTxAccount keeps numberless watch-only children out of account zero.
func btcwalletTxAccount(info wallet.AddressInfo, account uint32) bool {
	if info.Derivation != nil {
		return info.Derivation.Account == account
	}

	return info.Imported && account == waddrmgr.ImportedAddrAccount
}

// decodeBtcwalletTx requires exactly one structurally valid raw transaction.
func decodeBtcwalletTx(raw []byte) (*wire.MsgTx, error) {
	reader := bytes.NewReader(raw)
	var tx wire.MsgTx
	if err := tx.Deserialize(reader); err != nil || reader.Len() != 0 {
		return nil, status.Error(
			codes.InvalidArgument, "invalid raw transaction",
		)
	}
	err := blockchain.CheckTransactionSanity(btcutil.NewTx(&tx))
	if err != nil || blockchain.IsCoinBaseTx(&tx) {
		return nil, status.Error(
			codes.InvalidArgument, "invalid spending transaction",
		)
	}

	return &tx, nil
}

// btcwalletPrevouts resolves amounts and scripts from wallet history. Taproot
// commits to every input, including inputs the caller didn't ask us to sign.
func btcwalletPrevouts(ctx context.Context, reader wallet.TxReader,
	tx *wire.MsgTx) (*txscript.MultiPrevOutFetcher, error) {

	grouped := make(map[chainhash.Hash][]wire.OutPoint)
	for _, in := range tx.TxIn {
		op := in.PreviousOutPoint
		grouped[op.Hash] = append(grouped[op.Hash], op)
	}

	prev := txscript.NewMultiPrevOutFetcher(nil)
	for hash, points := range grouped {
		parent, err := reader.GetTx(ctx, hash)
		if errors.Is(err, wallet.ErrTxNotFound) {
			return nil, status.Errorf(codes.NotFound, "previous "+
				"transaction %v not found", hash)
		}
		if err != nil {
			return nil, historyError(err)
		}

		for _, op := range points {
			if uint64(op.Index) >= uint64(len(parent.Outputs)) {
				return nil, status.Errorf(codes.InvalidArgument,
					"invalid previous output %v", op)
			}
			out := parent.Outputs[op.Index]
			prev.AddPrevOut(
				op,
				wire.NewTxOut(
					int64(out.Amount), out.PkScript,
				),
			)
		}
	}

	return prev, nil
}

// SignTransaction checks the passphrase even when the daemon has already
// unlocked the wallet. It never changes the active wallet's lock state.
func (p *btcwalletRPCProxy) SignTransaction(ctx context.Context,
	req *btcwalletrpc.SignTransactionRequest) (
	*btcwalletrpc.SignTransactionResponse, error) {

	defer clear(req.Passphrase)

	w, err := p.nativeWallet()
	if err != nil {
		return nil, err
	}
	tx, err := decodeBtcwalletTx(req.SerializedTransaction)
	if err != nil {
		return nil, err
	}

	selected := make(map[int]bool)
	for _, index := range req.InputIndexes {
		if uint64(index) >= uint64(len(tx.TxIn)) {
			return nil, status.Errorf(codes.InvalidArgument,
				"invalid input index %d", index)
		}
		selected[int(index)] = true
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if err := checkWalletPassphrase(w, req.Passphrase); err != nil {
		return nil, err
	}

	native := w.BtcWallet.InternalWallet()
	prev, err := btcwalletPrevouts(ctx, native, tx)
	if err != nil {
		return nil, err
	}

	hashes := txscript.NewTxSigHashes(tx, prev)
	resp := &btcwalletrpc.SignTransactionResponse{}
	for i, in := range tx.TxIn {
		params := &wallet.UnlockingScriptParams{
			Tx:         tx,
			InputIndex: i,
			Output:     prev.FetchPrevOutput(in.PreviousOutPoint),
			SigHashes:  hashes,
			HashType:   txscript.SigHashAll,
		}
		if validBtcwalletInput(params, prev) {
			continue
		}

		if len(selected) == 0 || selected[i] {
			ok, err := signBtcwalletInput(ctx, native, params, prev)
			if err != nil {
				return nil, err
			}
			if ok {
				continue
			}
			if selected[i] {
				return nil, status.Errorf(
					codes.FailedPrecondition, "unable to "+
						"sign input %d", i)
			}
		}

		resp.UnsignedInputIndexes = append(
			resp.UnsignedInputIndexes, uint32(i),
		)
	}

	var buf bytes.Buffer
	if err := tx.Serialize(&buf); err != nil {
		return nil, status.Error(
			codes.Internal, "serialize transaction",
		)
	}
	resp.Transaction = buf.Bytes()

	return resp, nil
}

// validBtcwalletInput checks both native witness and legacy unlocking data.
func validBtcwalletInput(params *wallet.UnlockingScriptParams,
	prev txscript.PrevOutputFetcher) bool {

	engine, err := txscript.NewEngine(
		params.Output.PkScript, params.Tx, params.InputIndex,
		txscript.StandardVerifyFlags, nil, params.SigHashes,
		params.Output.Value, prev,
	)

	return err == nil && engine.Execute() == nil
}

// signBtcwalletInput preserves partial data if the managed signer can't
// complete the input. Wallet lifecycle and storage errors abort the request.
func signBtcwalletInput(ctx context.Context, signer wallet.Signer,
	params *wallet.UnlockingScriptParams,
	prev txscript.PrevOutputFetcher) (bool, error) {

	script, err := signer.ComputeUnlockingScript(ctx, params)
	switch {
	case errors.Is(err, wallet.ErrAddressNotFound),
		errors.Is(err, wallet.ErrNoAssocPrivateKey),
		errors.Is(err, wallet.ErrUnsupportedAddressType),
		errors.Is(err, wallet.ErrUnableToExtractAddress):
		return false, nil

	case err != nil:
		return false, btcwalletTxError(err)
	}

	in := params.Tx.TxIn[params.InputIndex]
	sig, witness := in.SignatureScript, in.Witness
	in.SignatureScript, in.Witness = script.SigScript, script.Witness
	if !validBtcwalletInput(params, prev) {
		in.SignatureScript, in.Witness = sig, witness

		return false, nil
	}

	return true, nil
}

// btcwalletTxError preserves specific signer and relay errors while mapping
// even wrapped context errors to their gRPC status.
func btcwalletTxError(err error) error {
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}

	return err
}

// PublishTransaction delegates recording, rebroadcast and relay to the active
// wallet, so the daemon observes the same history and input claims.
func (p *btcwalletRPCProxy) PublishTransaction(ctx context.Context,
	req *btcwalletrpc.PublishTransactionRequest) (
	*btcwalletrpc.PublishTransactionResponse, error) {

	w, err := p.nativeWallet()
	if err != nil {
		return nil, err
	}
	tx, err := decodeBtcwalletTx(req.SignedTransaction)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	err = w.BtcWallet.InternalWallet().Broadcast(ctx, tx, "")
	if err != nil {
		return nil, btcwalletTxError(err)
	}

	return &btcwalletrpc.PublishTransactionResponse{}, nil
}
