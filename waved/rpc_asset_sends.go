package waved

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// assetSendLabelPrefix marks the asset engine transfers that SendAsset
	// records. A fingerprint of the payment and the request ID of the send
	// follow it.
	assetSendLabelPrefix = "asset-send/"

	// maxAssetSendRequestIDLen bounds a request ID, which the transfer's
	// label carries.
	maxAssetSendRequestIDLen = 64
)

// assetSendWallet returns the asset engine of a backend that pays Taproot
// Asset addresses, and the backend's SDK wallet.
func (r *RPCServer) assetSendWallet() (assetSender, *tapsdk.Wallet, error) {
	wallet, err := r.assetWallet()
	if err != nil {
		return nil, nil, err
	}

	sender := r.server.assetSender
	if sender == nil {
		return nil, nil, status.Error(
			codes.Unimplemented,
			"Taproot Asset sends are not available here",
		)
	}

	return sender, wallet, nil
}

// EstimateAssetSend reports what paying a Taproot Asset address costs the
// daemon wallet, or how much the wallet lacks and an address to fund.
func (r *RPCServer) EstimateAssetSend(ctx context.Context,
	req *waverpc.EstimateAssetSendRequest) (*waverpc.AssetSendEstimate,
	error) {

	sendReq, _, err := assetSendRequest(
		req.GetAddress(), req.GetAmount(), req.GetSatPerVbyte(),
	)
	if err != nil {
		return nil, err
	}
	sender, wallet, err := r.assetSendWallet()
	if err != nil {
		return nil, err
	}
	if err := r.refuseOwnAssetAddress(
		ctx, wallet, req.GetAddress(),
	); err != nil {
		return nil, err
	}

	estimate, err := sender.EstimateSend(ctx, sendReq)

	var short *anchorFundsError
	switch {
	// Only a wallet that holds too little gets a new address, which the
	// caller funds before it sends.
	case errors.As(err, &short):
		addr, err := r.server.NewWalletAddress(ctx)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "derive "+
				"asset funding address: %v", err)
		}

		return &waverpc.AssetSendEstimate{
			SatPerVbyte:         satPerVByteCeil(short.feeRate),
			FundingShortfallSat: int64(short.shortfall()),
			FundingAddress:      addr,
		}, nil

	case err != nil:
		return nil, assetSendError("estimate asset send", err)
	}

	return &waverpc.AssetSendEstimate{
		SatPerVbyte:        estimate.FeeRate.SatPerVByteCeil(),
		ChainFeeSat:        estimate.ChainFee,
		RecipientAnchorSat: estimate.RecipientAnchorValue,
	}, nil
}

// SendAsset pays a Taproot Asset address from the asset wallet, once per
// request ID.
func (r *RPCServer) SendAsset(ctx context.Context,
	req *waverpc.SendAssetRequest) (*waverpc.AssetSend, error) {

	requestID := req.GetRequestId()
	switch {
	case requestID == "":
		return nil, status.Error(
			codes.InvalidArgument, "request_id is required",
		)

	case len(requestID) > maxAssetSendRequestIDLen:
		return nil, status.Errorf(codes.InvalidArgument, "request_id "+
			"is longer than %d bytes", maxAssetSendRequestIDLen)
	}

	sendReq, amount, err := assetSendRequest(
		req.GetAddress(), req.GetAmount(), req.GetSatPerVbyte(),
	)
	if err != nil {
		return nil, err
	}
	sender, wallet, err := r.assetSendWallet()
	if err != nil {
		return nil, err
	}
	if err := r.refuseOwnAssetAddress(
		ctx, wallet, req.GetAddress(),
	); err != nil {
		return nil, err
	}

	// The engine records a send under its label before it broadcasts the
	// transfer. Sends run one at a time, so a retry finds the send of the
	// first call or makes the only one. The label names the payment, so
	// the ID of a send cannot be reused for another one.
	r.assetSendMu.Lock()
	defer r.assetSendMu.Unlock()

	label := assetSendLabel(requestID, req.GetAddress(), amount)
	sends, err := listAssetSends(ctx, wallet)
	if err != nil {
		return nil, err
	}
	for _, sent := range sends {
		if sent.send.GetRequestId() != requestID {
			continue
		}
		if sent.label != label {
			return nil, status.Errorf(codes.AlreadyExists,
				"request_id %q paid another address or amount",
				requestID)
		}

		return sent.send, nil
	}

	sendReq.Label = label
	transfer, err := sender.SendAsset(ctx, sendReq)
	if err != nil {
		return nil, assetSendError("send asset", err)
	}

	return assetSendToProto(requestID, transfer), nil
}

// ListAssetSends returns the sends of the asset wallet, oldest first.
func (r *RPCServer) ListAssetSends(ctx context.Context,
	_ *waverpc.ListAssetSendsRequest) (*waverpc.ListAssetSendsResponse,
	error) {

	resp := &waverpc.ListAssetSendsResponse{}
	if r.server.assetClient == nil {
		return resp, nil
	}

	_, wallet, err := r.assetSendWallet()
	if err != nil {
		return nil, err
	}
	sends, err := listAssetSends(ctx, wallet)
	if err != nil {
		return nil, err
	}
	for _, sent := range sends {
		resp.Sends = append(resp.Sends, sent.send)
	}

	return resp, nil
}

// refuseOwnAssetAddress refuses a send to an address of the asset wallet,
// whose outputs the wallet would keep as change.
func (r *RPCServer) refuseOwnAssetAddress(ctx context.Context,
	wallet *tapsdk.Wallet, addr string) error {

	if !r.server.assetAddresses {
		return nil
	}

	addrs, err := wallet.Client().QueryAddrs(ctx, &tapsdk.AddressQuery{})
	if err != nil {
		return status.Errorf(codes.Internal, "list asset addresses: %v",
			err)
	}
	for _, own := range addrs {
		if own != nil && strings.EqualFold(own.Encoded, addr) {
			return status.Error(
				codes.InvalidArgument,
				"the address belongs to this wallet",
			)
		}
	}

	return nil
}

// assetSendLabel returns the label of the engine transfer of a send. It names
// a fingerprint of the address and amount the send pays, then the request ID.
func assetSendLabel(requestID, addr string, amount uint64) string {
	payment := fmt.Sprintf("%s/%d", strings.ToLower(addr), amount)
	digest := sha256.Sum256([]byte(payment))

	return assetSendLabelPrefix + hex.EncodeToString(digest[:8]) + "/" +
		requestID
}

// recordedAssetSend is a send of the asset wallet and the label it was
// recorded under.
type recordedAssetSend struct {
	send  *waverpc.AssetSend
	label string
}

// listAssetSends reads the sends of the asset wallet from the transfers the
// engine recorded under a send label, oldest first.
func listAssetSends(ctx context.Context,
	wallet *tapsdk.Wallet) ([]recordedAssetSend, error) {

	transfers, err := wallet.Client().ListTransfers(
		ctx, &tapsdk.ListTransfersRequest{},
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list asset "+
			"sends: %v", err)
	}

	var sends []recordedAssetSend
	for _, transfer := range transfers {
		if transfer == nil {
			continue
		}
		payment, ok := strings.CutPrefix(
			transfer.Label, assetSendLabelPrefix,
		)
		if !ok {
			continue
		}
		_, requestID, ok := strings.Cut(payment, "/")
		if !ok {
			continue
		}

		sends = append(sends, recordedAssetSend{
			send:  assetSendToProto(requestID, transfer),
			label: transfer.Label,
		})
	}
	sort.SliceStable(sends, func(i, j int) bool {
		return sends[i].send.GetTimestamp() <
			sends[j].send.GetTimestamp()
	})

	return sends, nil
}

// assetSendRequest validates the address and amount of a send and returns
// the engine's request with the amount the address takes. An address that
// names an amount takes zero or that amount.
func assetSendRequest(addr string, amount, satPerVByte uint64) (
	*tapsdk.SendAssetRequest, uint64, error) {

	if addr == "" {
		return nil, 0, status.Error(
			codes.InvalidArgument, "address is required",
		)
	}
	decoded, err := tapsdk.DecodeAddress(addr)
	if err != nil {
		return nil, 0, status.Errorf(codes.InvalidArgument,
			"address: %v", err)
	}
	if decoded.AddressVersion != tapsdk.AddressVersionV2 {
		return nil, 0, status.Error(
			codes.InvalidArgument,
			"the asset wallet pays version 2 addresses only",
		)
	}

	switch {
	case decoded.Amount == 0 && amount == 0:
		return nil, 0, status.Error(
			codes.InvalidArgument,
			"amount is required for an address that names none",
		)

	case decoded.Amount != 0 && amount != 0 && amount != decoded.Amount:
		return nil, 0, status.Errorf(codes.InvalidArgument, "the "+
			"address names %d units, not %d", decoded.Amount,
			amount)

	case amount == 0:
		amount = decoded.Amount
	}

	feeRate, err := tapsdk.NewFeeRateSatPerVByte(satPerVByte)
	if err != nil {
		return nil, 0, status.Errorf(codes.InvalidArgument,
			"sat_per_vbyte: %v", err)
	}

	return &tapsdk.SendAssetRequest{
		Recipients: []tapsdk.Recipient{
			tapsdk.RecipientWithAmount(addr, amount),
		},
		FeeRate: feeRate,
	}, amount, nil
}

// assetSendToProto converts an engine transfer of a send to its RPC form. The
// units sent are those of the outputs whose script key the wallet does not
// hold, so the change is left out.
func assetSendToProto(requestID string,
	transfer *tapsdk.AssetTransfer) *waverpc.AssetSend {

	send := &waverpc.AssetSend{
		RequestId:          requestID,
		AnchorTxid:         transfer.AnchorTxid,
		ChainFeeSat:        transfer.AnchorTxChainFees,
		ConfirmationHeight: transfer.AnchorTxBlockHeight,
		Timestamp:          transfer.TransferTimestamp,
	}
	for _, output := range transfer.Outputs {
		if !output.ScriptKeyIsLocal {
			send.Amount += output.Amount
		}
	}
	if len(transfer.Inputs) > 0 {
		input := transfer.Inputs[0]
		send.AssetRef = tapsdk.AssetRefFromTypedAsset(
			input.IssuanceID, input.GroupKey, input.AssetType,
		).String()
	}

	return send
}

// assetSendError maps an error of the asset engine's send to a status. A
// daemon wallet that holds too little fails the precondition of the send.
func assetSendError(op string, err error) error {
	var short *anchorFundsError
	if errors.As(err, &short) {
		return status.Errorf(codes.FailedPrecondition, "%s: %v", op,
			short)
	}
	if code := status.Code(err); code != codes.Unknown {
		return status.Errorf(code, "%s: %v", op, err)
	}

	return status.Errorf(codes.Internal, "%s: %v", op, err)
}

// satPerVByteCeil returns a fee rate in sat/vB, rounded up.
func satPerVByteCeil(rate chainfee.SatPerKWeight) uint64 {
	return tapsdk.NewFeeRateSatPerKVByte(
		uint64(rate.FeePerKVByte()),
	).SatPerVByteCeil()
}
