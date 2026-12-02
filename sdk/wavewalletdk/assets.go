package wavewalletdk

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/lightninglabs/wavelength/waverpc"
)

// AssetUnits is a number of asset units. It is a decimal string in JSON,
// because an asset amount can exceed the largest integer JavaScript reads
// exactly from a JSON number.
type AssetUnits uint64

// MarshalJSON encodes the units as a decimal string.
func (u AssetUnits) MarshalJSON() ([]byte, error) {
	return json.Marshal(strconv.FormatUint(uint64(u), 10))
}

// UnmarshalJSON decodes the units from a decimal string. A JSON number is
// refused, since it may have lost precision on the way.
func (u *AssetUnits) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return fmt.Errorf("asset units must be a decimal string: %w",
			err)
	}

	units, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return fmt.Errorf("asset units %q: %w", text, err)
	}
	*u = AssetUnits(units)

	return nil
}

// NewAssetBoardingAddressRequest names the asset to board directly into Ark.
type NewAssetBoardingAddressRequest struct {
	// AssetRef is the asset ID, or the group key of a grouped asset.
	AssetRef string
}

// AssetBoardingAddress is a composed Taproot Assets V2 address whose anchor
// output directly enters the Ark boarding policy.
type AssetBoardingAddress struct {
	// Address is the encoded Taproot Assets V2 address a sender pays.
	Address string

	// AssetRef is the group key of a grouped asset, else the asset ID.
	AssetRef string

	// ProofCourierAddr is the proof courier in whose mailbox a sender
	// announces a transfer to the address.
	ProofCourierAddr string

	// ExitDelay is the CSV relative timelock (in blocks) of the unilateral
	// exit leaf embedded in the address.
	ExitDelay uint32
}

// BoardAssetDepositRequest joins the next round with a confirmed deposit.
type BoardAssetDepositRequest struct {
	// RequestID names a confirmed deposit.
	RequestID string
}

// ClaimAssetDepositRequest claims an unboarded confirmed asset deposit
// directly to an external Taproot Assets V2 address.
type ClaimAssetDepositRequest struct {
	// RequestID names a confirmed deposit.
	RequestID string

	// DestinationAddress is the external Taproot Assets V2 address that
	// receives the claimed asset.
	DestinationAddress string
}

// AssetDeposit is one asset deposit and its lifecycle stage.
type AssetDeposit struct {
	RequestID string

	// Status is "funding", "published" or "confirmed".
	Status      string
	AssetRef    string
	AssetAmount AssetUnits

	// Outpoint is the deposit output, empty while funding.
	Outpoint string
	ValueSat int64
	FeeSat   uint64

	// ConfirmedHeight is the height of the confirmed proof, zero before.
	ConfirmedHeight uint32

	// Error is the latest failure, empty when none.
	Error string

	// RoundID is the round that spends the deposit, empty until one does.
	RoundID string

	// ClaimTxid is the transaction that claims the deposit to an external
	// Taproot Assets V2 address, empty unless a claim was signed. A
	// deposit with a claim does not board.
	ClaimTxid string

	// Claimed is set once the asset backend records the claim as final.
	Claimed bool
}

// NewAssetBoardingAddress returns the wallet's direct Taproot Assets V2
// boarding address for an asset under the current operator terms and courier.
func (c *Client) NewAssetBoardingAddress(ctx context.Context,
	req NewAssetBoardingAddressRequest) (*AssetBoardingAddress, error) {

	resp, err := c.daemon.NewAssetBoardingAddress(
		ctx, &waverpc.NewAssetBoardingAddressRequest{
			AssetRef: req.AssetRef,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("create asset boarding address: %w", err)
	}

	return assetBoardingAddressFromProto(resp), nil
}

// ListAssetBoardingAddresses returns the wallet's direct Taproot Assets V2
// boarding addresses, oldest first.
func (c *Client) ListAssetBoardingAddresses(ctx context.Context) (
	[]AssetBoardingAddress, error) {

	resp, err := c.daemon.ListAssetBoardingAddresses(
		ctx, &waverpc.ListAssetBoardingAddressesRequest{},
	)
	if err != nil {
		return nil, fmt.Errorf("list asset boarding addresses: %w", err)
	}

	addrs := make([]AssetBoardingAddress, 0, len(resp.GetAddresses()))
	for _, addr := range resp.GetAddresses() {
		addrs = append(addrs, *assetBoardingAddressFromProto(addr))
	}

	return addrs, nil
}

// SyncAssetDeposits polls proof courier mailboxes for direct boarding
// addresses, verifies and pre-signs newly confirmed deposits, and returns all
// tracked deposits.
func (c *Client) SyncAssetDeposits(ctx context.Context) ([]AssetDeposit,
	error) {

	resp, err := c.daemon.SyncAssetDeposits(
		ctx, &waverpc.SyncAssetDepositsRequest{},
	)
	if err != nil {
		return nil, fmt.Errorf("sync asset deposits: %w", err)
	}

	deposits := make([]AssetDeposit, 0, len(resp.GetDeposits()))
	for _, deposit := range resp.GetDeposits() {
		deposits = append(deposits, *assetDepositFromProto(deposit))
	}

	return deposits, nil
}

// ListAssetDeposits returns the asset deposits of the wallet.
func (c *Client) ListAssetDeposits(ctx context.Context) ([]AssetDeposit,
	error) {

	resp, err := c.daemon.ListAssetDeposits(
		ctx, &waverpc.ListAssetDepositsRequest{},
	)
	if err != nil {
		return nil, fmt.Errorf("list asset deposits: %w", err)
	}

	deposits := make([]AssetDeposit, 0, len(resp.GetDeposits()))
	for _, deposit := range resp.GetDeposits() {
		deposits = append(deposits, *assetDepositFromProto(deposit))
	}

	return deposits, nil
}

// BoardAssetDeposit joins the next round with a confirmed asset deposit.
func (c *Client) BoardAssetDeposit(ctx context.Context,
	req BoardAssetDepositRequest) (*AssetDeposit, error) {

	resp, err := c.daemon.BoardAssetDeposit(
		ctx, &waverpc.BoardAssetDepositRequest{
			RequestId: req.RequestID,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("board asset deposit: %w", err)
	}

	return assetDepositFromProto(resp), nil
}

// ClaimAssetDeposit claims an unboarded confirmed asset deposit directly to an
// external Taproot Assets V2 address.
func (c *Client) ClaimAssetDeposit(ctx context.Context,
	req ClaimAssetDepositRequest) (*AssetDeposit, error) {

	resp, err := c.daemon.ClaimAssetDeposit(
		ctx, &waverpc.ClaimAssetDepositRequest{
			RequestId:          req.RequestID,
			DestinationAddress: req.DestinationAddress,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("claim asset deposit: %w", err)
	}

	return assetDepositFromProto(resp), nil
}

// assetBoardingAddressFromProto converts a boarding address to its wrapper.
func assetBoardingAddressFromProto(
	addr *waverpc.AssetBoardingAddress) *AssetBoardingAddress {

	return &AssetBoardingAddress{
		Address:          addr.GetAddress(),
		AssetRef:         addr.GetAssetRef(),
		ProofCourierAddr: addr.GetProofCourierAddr(),
		ExitDelay:        addr.GetExitDelay(),
	}
}

// assetDepositFromProto converts an asset deposit to its wrapper type.
func assetDepositFromProto(deposit *waverpc.AssetDeposit) *AssetDeposit {
	var status string
	switch deposit.GetStatus() {
	case waverpc.AssetDepositStatus_ASSET_DEPOSIT_STATUS_FUNDING:
		status = "funding"

	case waverpc.AssetDepositStatus_ASSET_DEPOSIT_STATUS_PUBLISHED:
		status = "published"

	case waverpc.AssetDepositStatus_ASSET_DEPOSIT_STATUS_CONFIRMED:
		status = "confirmed"

	default:
		status = "unspecified"
	}

	return &AssetDeposit{
		RequestID:       deposit.GetRequestId(),
		Status:          status,
		AssetRef:        deposit.GetAssetRef(),
		AssetAmount:     AssetUnits(deposit.GetAssetAmount()),
		Outpoint:        deposit.GetOutpoint(),
		ValueSat:        deposit.GetValueSat(),
		FeeSat:          deposit.GetFeeSat(),
		ConfirmedHeight: deposit.GetConfirmedHeight(),
		Error:           deposit.GetError(),
		RoundID:         deposit.GetRoundId(),
		ClaimTxid:       deposit.GetClaimTxid(),
		Claimed:         deposit.GetClaimed(),
	}
}
