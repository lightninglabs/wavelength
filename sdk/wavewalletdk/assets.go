package wavewalletdk

import (
	"context"
	"encoding/hex"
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

// AssetFundingAddress is a backing-wallet address. Bitcoin sent to it pays
// for asset deposits.
type AssetFundingAddress struct {
	Address string
}

// OwnedAsset is one asset output the asset wallet holds on chain.
type OwnedAsset struct {
	// AssetRef is the group key of a grouped asset, else the asset ID.
	AssetRef string

	// AssetID is the ID of the issuance the units belong to.
	AssetID string

	// Amount is the number of asset units in the output.
	Amount AssetUnits

	// Outpoint is the anchor output that carries the asset.
	Outpoint string

	// ScriptKey is the hex compressed key the asset is locked to.
	ScriptKey string

	// AnchorValueSat is the Bitcoin value of the anchor output.
	AnchorValueSat int64

	// Name is the name the issuance of AssetID gave the asset.
	Name string

	// DecimalDisplay is the number of decimal places a wallet shows for
	// Amount, as the issuance of AssetID declares it.
	DecimalDisplay uint32
}

// NewAssetAddressRequest names the asset an address receives.
type NewAssetAddressRequest struct {
	// AssetRef is the asset ID, or the group key of a grouped asset.
	AssetRef string
}

// AssetAddress is a Taproot Asset address of the asset wallet. A sender
// pays it any number of times and chooses each amount.
type AssetAddress struct {
	// Address is the encoded address a sender pays.
	Address string

	// AssetRef is the group key of a grouped asset, else the asset ID.
	AssetRef string

	// ProofCourierAddr is the proof courier in whose mailbox a sender
	// announces a transfer to the address.
	ProofCourierAddr string
}

// AssetReceive is what one anchor output paid to an address of the asset
// wallet. A confirmed output has one entry per asset ID it carries.
type AssetReceive struct {
	// Outpoint is the anchor output that carries the transfer.
	Outpoint string

	// Address is the encoded address the transfer pays.
	Address string

	// Status is "detected" once a sender announced the transfer,
	// "confirmed" once the wallet took its assets, or "failed" when the
	// wallet took none.
	Status string

	// AssetRef is the asset of the address.
	AssetRef string

	// AssetID is the ID of the issuance the received units belong to,
	// empty unless the receive is confirmed.
	AssetID string

	// Amount is the number of received units, zero unless the receive is
	// confirmed. It still counts units the wallet has spent since.
	Amount AssetUnits

	// ConfirmationHeight is the height of the block that confirms the
	// anchor output.
	ConfirmationHeight uint32

	// Name is the name the issuance of AssetID gave the asset, empty
	// unless the receive is confirmed.
	Name string

	// DecimalDisplay is the number of decimal places a wallet shows for
	// Amount, as the issuance of AssetID declares it. It is zero unless
	// the receive is confirmed.
	DecimalDisplay uint32

	// BlockTimestamp is the time of the block that confirms the anchor
	// output, in Unix seconds, zero unless the receive is confirmed.
	BlockTimestamp int64
}

// EstimateAssetSendRequest names a payment to a Taproot Asset address whose
// cost to estimate.
type EstimateAssetSendRequest struct {
	// Address is the version 2 Taproot Asset address to pay.
	Address string

	// Amount is the number of asset units to send. An address that names
	// an amount takes zero or that amount.
	Amount AssetUnits

	// SatPerVByte is the fee rate of the anchor transaction. Zero uses
	// the chain backend's estimate for confirmation within 6 blocks.
	SatPerVByte uint64
}

// AssetSendEstimate is what paying a Taproot Asset address costs the backing
// wallet: the miner fee of the anchor transaction and the satoshis that the
// recipient's anchor output holds. A backing wallet that holds too little
// reports its shortfall instead, with an address to fund.
type AssetSendEstimate struct {
	// SatPerVByte is the fee rate of the anchor transaction, rounded up.
	SatPerVByte uint64

	// ChainFeeSat is the miner fee of the anchor transaction, zero when
	// the backing wallet holds too little.
	ChainFeeSat int64

	// RecipientAnchorSat is the satoshis that the recipient's anchor
	// output holds, zero when the backing wallet holds too little.
	RecipientAnchorSat int64

	// FundingShortfallSat is how many more satoshis the backing wallet
	// needs for the send, zero when it can pay.
	FundingShortfallSat int64

	// FundingAddress is a backing-wallet address that takes the
	// shortfall, empty when there is none.
	FundingAddress string
}

// SendAssetRequest pays a Taproot Asset address from the asset wallet.
type SendAssetRequest struct {
	// RequestID identifies the send and is required. A retry with the
	// same ID returns the first send instead of paying again, and another
	// address or amount under it fails.
	RequestID string

	// Address is the version 2 Taproot Asset address to pay.
	Address string

	// Amount is the number of asset units to send. An address that names
	// an amount takes zero or that amount.
	Amount AssetUnits

	// SatPerVByte is the fee rate of the anchor transaction. Zero uses
	// the chain backend's estimate for confirmation within 6 blocks.
	SatPerVByte uint64
}

// AssetSend is a payment of the asset wallet to a Taproot Asset address.
type AssetSend struct {
	// RequestID is the ID the send was made under.
	RequestID string

	// AnchorTxid is the ID of the transaction that anchors the send.
	AnchorTxid string

	// AssetRef is the group key of a grouped asset, else the asset ID.
	AssetRef string

	// Amount is the number of asset units sent.
	Amount AssetUnits

	// ChainFeeSat is the miner fee of the anchor transaction.
	ChainFeeSat int64

	// ConfirmationHeight is the height of the block that confirms the
	// anchor transaction, zero while it is unconfirmed.
	ConfirmationHeight uint32

	// Timestamp is when the wallet recorded the send, in Unix seconds.
	Timestamp int64
}

// DepositAssetRequest funds a boarding output holding a Taproot Asset.
type DepositAssetRequest struct {
	// RequestID identifies the deposit; a retry with the same ID resumes
	// it.
	RequestID string

	// AssetRef is the asset ID, or the group key of a grouped asset.
	AssetRef string

	// AssetAmount is the number of asset units to deposit.
	AssetAmount AssetUnits

	// SatPerVByte is the funding fee rate. Zero uses TargetConf.
	SatPerVByte uint64

	// TargetConf is the confirmation target used when SatPerVByte is
	// zero.
	TargetConf uint32

	// MaxFeeSat bounds the funding fee and is required.
	MaxFeeSat uint64
}

// BoardAssetDepositRequest joins the next round with a confirmed deposit.
type BoardAssetDepositRequest struct {
	// RequestID names a confirmed deposit.
	RequestID string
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

	// ClaimTxid is the transaction that claims the deposit back to the
	// asset backend's wallet, empty unless a claim was signed. A deposit
	// with a claim does not board.
	ClaimTxid string

	// Claimed is set once the asset backend records the claim as final.
	Claimed bool
}

// NewAssetFundingAddress returns a new backing-wallet address. Bitcoin sent
// to it pays for asset deposits: the deposit output's value and the miner
// fee.
func (c *Client) NewAssetFundingAddress(ctx context.Context) (
	*AssetFundingAddress, error) {

	resp, err := c.daemon.NewAssetFundingAddress(
		ctx, &waverpc.NewAssetFundingAddressRequest{},
	)
	if err != nil {
		return nil, fmt.Errorf("derive asset funding address: %w", err)
	}

	return &AssetFundingAddress{Address: resp.GetAddress()}, nil
}

// ListOwnedAssets returns the assets the asset wallet holds on chain.
func (c *Client) ListOwnedAssets(ctx context.Context) ([]OwnedAsset, error) {
	resp, err := c.daemon.ListOwnedAssets(
		ctx, &waverpc.ListOwnedAssetsRequest{},
	)
	if err != nil {
		return nil, fmt.Errorf("list owned assets: %w", err)
	}

	assets := make([]OwnedAsset, 0, len(resp.GetAssets()))
	for _, held := range resp.GetAssets() {
		assets = append(assets, *ownedAssetFromProto(held))
	}

	return assets, nil
}

// NewAssetAddress returns the wallet's Taproot Asset address for an asset.
// The first call for an asset creates the address, and later calls return
// the same one.
func (c *Client) NewAssetAddress(ctx context.Context,
	req NewAssetAddressRequest) (*AssetAddress, error) {

	resp, err := c.daemon.NewAssetAddress(
		ctx, &waverpc.NewAssetAddressRequest{
			AssetRef: req.AssetRef,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("create asset address: %w", err)
	}

	return assetAddressFromProto(resp), nil
}

// ListAssetAddresses returns the wallet's Taproot Asset addresses, oldest
// first.
func (c *Client) ListAssetAddresses(ctx context.Context) ([]AssetAddress,
	error) {

	resp, err := c.daemon.ListAssetAddresses(
		ctx, &waverpc.ListAssetAddressesRequest{},
	)
	if err != nil {
		return nil, fmt.Errorf("list asset addresses: %w", err)
	}

	addrs := make([]AssetAddress, 0, len(resp.GetAddresses()))
	for _, addr := range resp.GetAddresses() {
		addrs = append(addrs, *assetAddressFromProto(addr))
	}

	return addrs, nil
}

// ListAssetReceives returns the transfers sent to the wallet's Taproot
// Asset addresses, oldest first.
func (c *Client) ListAssetReceives(ctx context.Context) ([]AssetReceive,
	error) {

	resp, err := c.daemon.ListAssetReceives(
		ctx, &waverpc.ListAssetReceivesRequest{},
	)
	if err != nil {
		return nil, fmt.Errorf("list asset receives: %w", err)
	}

	receives := make([]AssetReceive, 0, len(resp.GetReceives()))
	for _, receive := range resp.GetReceives() {
		receives = append(receives, *assetReceiveFromProto(receive))
	}

	return receives, nil
}

// SyncAssetReceives reads the proof courier mailbox of every address once
// and works once on every unfinished receive. A host that cannot keep a
// connection open calls it when it returns to the foreground.
func (c *Client) SyncAssetReceives(ctx context.Context) error {
	_, err := c.daemon.SyncAssetReceives(
		ctx, &waverpc.SyncAssetReceivesRequest{},
	)
	if err != nil {
		return fmt.Errorf("sync asset receives: %w", err)
	}

	return nil
}

// EstimateAssetSend reports what paying a Taproot Asset address costs the
// backing wallet, and sends nothing.
func (c *Client) EstimateAssetSend(ctx context.Context,
	req EstimateAssetSendRequest) (*AssetSendEstimate, error) {

	resp, err := c.daemon.EstimateAssetSend(
		ctx, &waverpc.EstimateAssetSendRequest{
			Address:     req.Address,
			Amount:      uint64(req.Amount),
			SatPerVbyte: req.SatPerVByte,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("estimate asset send: %w", err)
	}

	return &AssetSendEstimate{
		SatPerVByte:         resp.GetSatPerVbyte(),
		ChainFeeSat:         resp.GetChainFeeSat(),
		RecipientAnchorSat:  resp.GetRecipientAnchorSat(),
		FundingShortfallSat: resp.GetFundingShortfallSat(),
		FundingAddress:      resp.GetFundingAddress(),
	}, nil
}

// SendAsset pays a Taproot Asset address from the asset wallet, once per
// request ID. The backing wallet pays for the anchor transaction.
func (c *Client) SendAsset(ctx context.Context, req SendAssetRequest) (
	*AssetSend, error) {

	resp, err := c.daemon.SendAsset(ctx, &waverpc.SendAssetRequest{
		RequestId:   req.RequestID,
		Address:     req.Address,
		Amount:      uint64(req.Amount),
		SatPerVbyte: req.SatPerVByte,
	})
	if err != nil {
		return nil, fmt.Errorf("send asset: %w", err)
	}

	return assetSendFromProto(resp), nil
}

// ListAssetSends returns the sends of the asset wallet, oldest first.
func (c *Client) ListAssetSends(ctx context.Context) ([]AssetSend, error) {
	resp, err := c.daemon.ListAssetSends(
		ctx, &waverpc.ListAssetSendsRequest{},
	)
	if err != nil {
		return nil, fmt.Errorf("list asset sends: %w", err)
	}

	sends := make([]AssetSend, 0, len(resp.GetSends()))
	for _, send := range resp.GetSends() {
		sends = append(sends, *assetSendFromProto(send))
	}

	return sends, nil
}

// DepositAsset funds a boarding output holding a Taproot Asset, or resumes
// the deposit with the same request ID.
func (c *Client) DepositAsset(ctx context.Context, req DepositAssetRequest) (
	*AssetDeposit, error) {

	resp, err := c.daemon.DepositAsset(ctx, &waverpc.DepositAssetRequest{
		RequestId:   req.RequestID,
		AssetRef:    req.AssetRef,
		AssetAmount: uint64(req.AssetAmount),
		SatPerVbyte: req.SatPerVByte,
		TargetConf:  req.TargetConf,
		MaxFeeSat:   req.MaxFeeSat,
	})
	if err != nil {
		return nil, fmt.Errorf("deposit asset: %w", err)
	}

	return assetDepositFromProto(resp), nil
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

// ownedAssetFromProto converts an owned asset to its wrapper type.
func ownedAssetFromProto(held *waverpc.OwnedAsset) *OwnedAsset {
	return &OwnedAsset{
		AssetRef:       held.GetAssetRef(),
		AssetID:        held.GetAssetId(),
		Amount:         AssetUnits(held.GetAmount()),
		Outpoint:       held.GetOutpoint(),
		ScriptKey:      hex.EncodeToString(held.GetScriptKey()),
		AnchorValueSat: held.GetAnchorValueSat(),
		Name:           held.GetName(),
		DecimalDisplay: held.GetDecimalDisplay(),
	}
}

// assetAddressFromProto converts an asset address to its wrapper type.
func assetAddressFromProto(addr *waverpc.AssetAddress) *AssetAddress {
	return &AssetAddress{
		Address:          addr.GetAddress(),
		AssetRef:         addr.GetAssetRef(),
		ProofCourierAddr: addr.GetProofCourierAddr(),
	}
}

// assetReceiveFromProto converts an asset receive to its wrapper type.
func assetReceiveFromProto(receive *waverpc.AssetReceive) *AssetReceive {
	var status string
	switch receive.GetStatus() {
	case waverpc.AssetReceiveStatus_ASSET_RECEIVE_STATUS_DETECTED:
		status = "detected"

	case waverpc.AssetReceiveStatus_ASSET_RECEIVE_STATUS_CONFIRMED:
		status = "confirmed"

	case waverpc.AssetReceiveStatus_ASSET_RECEIVE_STATUS_FAILED:
		status = "failed"

	default:
		status = "unspecified"
	}

	return &AssetReceive{
		Outpoint:           receive.GetOutpoint(),
		Address:            receive.GetAddress(),
		Status:             status,
		AssetRef:           receive.GetAssetRef(),
		AssetID:            receive.GetAssetId(),
		Amount:             AssetUnits(receive.GetAmount()),
		ConfirmationHeight: receive.GetConfirmationHeight(),
		Name:               receive.GetName(),
		DecimalDisplay:     receive.GetDecimalDisplay(),
		BlockTimestamp:     receive.GetBlockTimestamp(),
	}
}

// assetSendFromProto converts an asset send to its wrapper type.
func assetSendFromProto(send *waverpc.AssetSend) *AssetSend {
	return &AssetSend{
		RequestID:          send.GetRequestId(),
		AnchorTxid:         send.GetAnchorTxid(),
		AssetRef:           send.GetAssetRef(),
		Amount:             AssetUnits(send.GetAmount()),
		ChainFeeSat:        send.GetChainFeeSat(),
		ConfirmationHeight: send.GetConfirmationHeight(),
		Timestamp:          send.GetTimestamp(),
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
