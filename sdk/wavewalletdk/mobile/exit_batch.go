//go:build mobile && wavewalletrpc && swapruntime

package mobile

import "github.com/lightninglabs/wavelength/sdk/wavewalletdk"

// ExitBatch submits one cooperative selection. The request includes
// Outpoints, Destination and an optional RequestID. AcceptedAmountSat
// reports the gross value admitted before fees. Inspect each input even
// when the call succeeds. Resolve uncertain submissions before retrying.
func ExitBatch(reqJSON []byte) ([]byte, error) {
	client, ctx, err := activeClient()
	if err != nil {
		return nil, err
	}

	var req wavewalletdk.ExitBatchRequest
	if err := decode(reqJSON, &req); err != nil {
		return nil, err
	}

	result, err := client.ExitBatch(ctx, req)
	if err != nil {
		return nil, err
	}

	return marshal(result)
}

// ResolveExitBatch closes an unused request ID or returns its original
// admission. Only a successful Closed response releases inputs.
func ResolveExitBatch(reqJSON []byte) ([]byte, error) {
	client, ctx, err := activeClient()
	if err != nil {
		return nil, err
	}
	var req struct{ RequestID string }
	if err := decode(reqJSON, &req); err != nil {
		return nil, err
	}
	result, err := client.ResolveExitBatch(ctx, req.RequestID)
	if err != nil {
		return nil, err
	}

	return marshalExitResolution(result)
}

// marshalExitResolution distinguishes a sealed ID from a recovered receipt.
func marshalExitResolution(result *wavewalletdk.ExitBatchResult) ([]byte,
	error) {

	return marshal(struct {
		Closed    bool
		Admission *wavewalletdk.ExitBatchResult
	}{result == nil, result})
}
