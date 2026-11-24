package waverpc

// IsLiveBitcoin reports whether a listed output can contribute to a Bitcoin
// payment preview. The satoshis on asset carriers are reserved for the asset.
// A live snapshot does not guarantee that a later reservation will succeed.
func (v *VTXO) IsLiveBitcoin() bool {
	return v.GetStatus() == VTXOStatus_VTXO_STATUS_LIVE &&
		v.GetAmountSat() > 0 && v.GetAssetRoot() == "" &&
		v.GetAssetRef() == ""
}
