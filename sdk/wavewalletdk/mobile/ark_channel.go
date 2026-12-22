//go:build mobile && wavewalletrpc && swapruntime

package mobile

import (
	"context"
	"fmt"
	"time"

	"github.com/lightninglabs/wavelength/sdk/wavewalletdk"
)

// PromoteVTXO promotes wallet liquidity using a caller-owned idempotency key.
// The JSON types are wavewalletdk.PromoteVTXORequest and PromoteVTXOResult.
func PromoteVTXO(reqJSON []byte) ([]byte, error) {
	client, ctx, err := activeClient()
	if err != nil {
		return nil, err
	}
	var req wavewalletdk.PromoteVTXORequest
	if err := decode(reqJSON, &req); err != nil {
		return nil, err
	}
	result, err := client.PromoteVTXO(ctx, req)
	if err != nil {
		return nil, err
	}

	return marshal(result)
}

// PayOnActiveChannel pays an invoice directly using outbound channel balance.
// JSON is wavewalletdk.PayOnActiveChannelRequest and PayOnActiveChannelResult.
func PayOnActiveChannel(reqJSON []byte) ([]byte, error) {
	client, ctx, err := activeClient()
	if err != nil {
		return nil, err
	}
	var req wavewalletdk.PayOnActiveChannelRequest
	if err := decode(reqJSON, &req); err != nil {
		return nil, err
	}
	result, err := client.PayOnActiveChannel(ctx, req)
	if err != nil {
		return nil, err
	}

	return marshal(result)
}

// SetAutomaticChannel turns the automatic channel on or off. JSON is
// wavewalletdk.SetAutomaticChannelRequest and AutomaticChannelStatus. A request
// must name Enabled, because turning channels off closes them.
func SetAutomaticChannel(reqJSON []byte) ([]byte, error) {
	client, ctx, err := activeClient()
	if err != nil {
		return nil, err
	}
	var req struct {
		Enabled *bool
	}
	if err := decode(reqJSON, &req); err != nil {
		return nil, err
	}
	if req.Enabled == nil {
		return nil, fmt.Errorf("Enabled is required")
	}
	result, err := client.SetAutomaticChannel(
		ctx, wavewalletdk.SetAutomaticChannelRequest{
			Enabled: *req.Enabled,
		},
	)
	if err != nil {
		return nil, err
	}

	return marshal(result)
}

// AutomaticChannel returns a wavewalletdk.AutomaticChannelStatus as JSON.
func AutomaticChannel() ([]byte, error) {
	client, parentCtx, err := activeClient()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	defer cancel()
	result, err := client.AutomaticChannel(ctx)
	if err != nil {
		return nil, err
	}

	return marshal(result)
}
