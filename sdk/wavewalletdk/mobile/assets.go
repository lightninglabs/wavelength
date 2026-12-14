//go:build mobile && wavewalletrpc && swapruntime

package mobile

import (
	"context"
	"time"

	"github.com/lightninglabs/wavelength/sdk/wavewalletdk"
)

// assetWriteTimeout bounds an asset call that fetches or verifies proofs, or
// boards/claims a deposit.
const assetWriteTimeout = 2 * time.Minute

// NewAssetBoardingAddress returns the wallet's direct Taproot Assets V2
// boarding address for an asset. reqJSON decodes to
// wavewalletdk.NewAssetBoardingAddressRequest; the response is
// wavewalletdk.AssetBoardingAddress.
func NewAssetBoardingAddress(reqJSON []byte) ([]byte, error) {
	client, parentCtx, err := activeClient()
	if err != nil {
		return nil, err
	}

	var req wavewalletdk.NewAssetBoardingAddressRequest
	if err := decode(reqJSON, &req); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(parentCtx, assetWriteTimeout)
	defer cancel()

	addr, err := client.NewAssetBoardingAddress(ctx, req)
	if err != nil {
		return nil, err
	}

	return marshal(addr)
}

// ListAssetBoardingAddresses returns the wallet's direct Taproot Assets V2
// boarding addresses, as a JSON array of wavewalletdk.AssetBoardingAddress.
func ListAssetBoardingAddresses() ([]byte, error) {
	client, parentCtx, err := activeClient()
	if err != nil {
		return nil, err
	}
	ctx, cancel := readContext(parentCtx)
	defer cancel()

	addrs, err := client.ListAssetBoardingAddresses(ctx)
	if err != nil {
		return nil, err
	}

	return marshal(addrs)
}

// SyncAssetDeposits polls proof courier mailboxes once for direct boarding
// addresses, verifies and pre-signs newly confirmed deposits, and returns the
// wallet's asset deposits as a JSON array of wavewalletdk.AssetDeposit.
func SyncAssetDeposits() ([]byte, error) {
	client, parentCtx, err := activeClient()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(parentCtx, assetWriteTimeout)
	defer cancel()

	deposits, err := client.SyncAssetDeposits(ctx)
	if err != nil {
		return nil, err
	}

	return marshal(deposits)
}

// ListAssetDeposits returns the wallet's asset deposits, as a JSON array of
// wavewalletdk.AssetDeposit.
func ListAssetDeposits() ([]byte, error) {
	client, parentCtx, err := activeClient()
	if err != nil {
		return nil, err
	}
	ctx, cancel := readContext(parentCtx)
	defer cancel()

	deposits, err := client.ListAssetDeposits(ctx)
	if err != nil {
		return nil, err
	}

	return marshal(deposits)
}

// BoardAssetDeposit joins the next round with a confirmed asset deposit.
// reqJSON decodes to wavewalletdk.BoardAssetDepositRequest; the response is
// wavewalletdk.AssetDeposit.
func BoardAssetDeposit(reqJSON []byte) ([]byte, error) {
	client, parentCtx, err := activeClient()
	if err != nil {
		return nil, err
	}

	var req wavewalletdk.BoardAssetDepositRequest
	if err := decode(reqJSON, &req); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(parentCtx, assetWriteTimeout)
	defer cancel()

	deposit, err := client.BoardAssetDeposit(ctx, req)
	if err != nil {
		return nil, err
	}

	return marshal(deposit)
}

// ClaimAssetDeposit claims an unboarded confirmed asset deposit directly to an
// external Taproot Assets V2 address. reqJSON decodes to
// wavewalletdk.ClaimAssetDepositRequest; the response is
// wavewalletdk.AssetDeposit.
func ClaimAssetDeposit(reqJSON []byte) ([]byte, error) {
	client, parentCtx, err := activeClient()
	if err != nil {
		return nil, err
	}

	var req wavewalletdk.ClaimAssetDepositRequest
	if err := decode(reqJSON, &req); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(parentCtx, assetWriteTimeout)
	defer cancel()

	deposit, err := client.ClaimAssetDeposit(ctx, req)
	if err != nil {
		return nil, err
	}

	return marshal(deposit)
}
