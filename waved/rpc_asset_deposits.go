package waved

import (
	"context"

	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/waverpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// NewAssetBoardingAddress returns a composed Taproot Assets V2 boarding
// address whose anchor output embeds the Ark boarding policy beside the asset
// commitment.
func (r *RPCServer) NewAssetBoardingAddress(ctx context.Context,
	req *waverpc.NewAssetBoardingAddressRequest) (
	*waverpc.AssetBoardingAddress, error) {

	deposits := r.server.assetDeposits
	if deposits == nil {
		return nil, status.Error(
			codes.FailedPrecondition,
			"asset boarding addresses require an asset backend",
		)
	}
	if err := r.requireWalletReady(); err != nil {
		return nil, err
	}

	return deposits.NewBoardingAddress(ctx, req.GetAssetRef())
}

// ListAssetBoardingAddresses returns all direct Taproot Assets V2 boarding
// addresses created by this daemon, oldest first.
func (r *RPCServer) ListAssetBoardingAddresses(ctx context.Context,
	_ *waverpc.ListAssetBoardingAddressesRequest) (
	*waverpc.ListAssetBoardingAddressesResponse, error) {

	resp := &waverpc.ListAssetBoardingAddressesResponse{}
	deposits := r.server.assetDeposits
	if deposits == nil {
		return resp, nil
	}
	if err := r.requireWalletReady(); err != nil {
		return nil, err
	}

	addrs, err := deposits.ListBoardingAddresses(ctx)
	if err != nil {
		return nil, err
	}
	resp.Addresses = addrs

	return resp, nil
}

// SyncAssetDeposits polls proof courier mailboxes for direct boarding
// addresses, verifies and pre-signs newly confirmed deposits, and returns all
// tracked deposits.
func (r *RPCServer) SyncAssetDeposits(ctx context.Context,
	_ *waverpc.SyncAssetDepositsRequest) (
	*waverpc.SyncAssetDepositsResponse, error) {

	deposits := r.server.assetDeposits
	if deposits == nil {
		return nil, status.Error(
			codes.FailedPrecondition,
			"asset deposits require an asset backend",
		)
	}
	if err := r.requireWalletReady(); err != nil {
		return nil, err
	}

	stored, err := deposits.SyncDirectDeposits(ctx)
	if err != nil {
		return nil, err
	}

	projected, err := projectAssetDeposits(ctx, deposits, stored)
	if err != nil {
		return nil, err
	}

	return &waverpc.SyncAssetDepositsResponse{
		Deposits: projected,
	}, nil
}

// BoardAssetDeposit joins the next round with a confirmed asset deposit.
func (r *RPCServer) BoardAssetDeposit(ctx context.Context,
	req *waverpc.BoardAssetDepositRequest) (*waverpc.AssetDeposit, error) {

	deposits := r.server.assetDeposits
	if deposits == nil {
		return nil, status.Error(
			codes.FailedPrecondition,
			"asset deposits require an asset backend",
		)
	}
	if err := r.requireWalletReady(); err != nil {
		return nil, err
	}

	deposit, err := deposits.Board(ctx, req.GetRequestId())
	if err != nil {
		return nil, err
	}

	return assetDepositToRPC(deposit, ""), nil
}

// ClaimAssetDeposit claims a confirmed asset deposit that no round holds
// directly to an external Taproot Assets V2 destination address through the
// owner's exit path.
func (r *RPCServer) ClaimAssetDeposit(ctx context.Context,
	req *waverpc.ClaimAssetDepositRequest) (*waverpc.AssetDeposit, error) {

	deposits := r.server.assetDeposits
	if deposits == nil {
		return nil, status.Error(
			codes.FailedPrecondition,
			"asset deposits require an asset backend",
		)
	}
	if err := r.requireWalletReady(); err != nil {
		return nil, err
	}

	deposit, err := deposits.Claim(
		ctx, req.GetRequestId(), req.GetDestinationAddress(),
	)
	if err != nil {
		return nil, err
	}
	claim, err := deposits.ClaimOf(ctx, req.GetRequestId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load asset deposit "+
			"claim: %v", err)
	}

	return applyAssetDepositClaim(assetDepositToRPC(deposit, ""), claim),
		nil
}

// ListAssetDeposits returns the asset deposits of this daemon.
func (r *RPCServer) ListAssetDeposits(ctx context.Context,
	_ *waverpc.ListAssetDepositsRequest) (
	*waverpc.ListAssetDepositsResponse, error) {

	resp := &waverpc.ListAssetDepositsResponse{}
	deposits := r.server.assetDeposits
	if deposits == nil {
		return resp, nil
	}

	stored, err := deposits.List(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list asset "+
			"deposits: %v", err)
	}
	for _, deposit := range stored {
		roundID, err := deposits.Round(ctx, deposit.Request.RequestID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "load asset "+
				"deposit round: %v", err)
		}
		claim, err := deposits.ClaimOf(ctx, deposit.Request.RequestID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "load asset "+
				"deposit claim: %v", err)
		}
		resp.Deposits = append(
			resp.Deposits,
			applyAssetDepositClaim(
				assetDepositToRPC(deposit, roundID), claim,
			),
		)
	}

	return resp, nil
}

func projectAssetDeposits(ctx context.Context, deposits *assetDepositService,
	stored []*db.AssetDeposit) ([]*waverpc.AssetDeposit, error) {

	out := make([]*waverpc.AssetDeposit, 0, len(stored))
	for _, deposit := range stored {
		roundID, err := deposits.Round(ctx, deposit.Request.RequestID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "load asset "+
				"deposit round: %v", err)
		}
		claim, err := deposits.ClaimOf(ctx, deposit.Request.RequestID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "load asset "+
				"deposit claim: %v", err)
		}
		out = append(
			out,
			applyAssetDepositClaim(
				assetDepositToRPC(deposit, roundID), claim,
			),
		)
	}

	return out, nil
}
