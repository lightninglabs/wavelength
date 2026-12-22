//go:build js && wasm

package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall/js"
	"testing"

	"github.com/stretchr/testify/require"
)

// callWalletJS invokes the registered function from JS and waits for its
// Promise, retaining both callbacks until the Promise settles.
func callWalletJS(method string, body map[string]any) (js.Value, error) {
	type result struct {
		value js.Value
		err   error
	}
	done := make(chan result, 1)
	resolve := js.FuncOf(func(_ js.Value, args []js.Value) any {
		done <- result{value: args[0]}

		return nil
	})
	defer resolve.Release()
	reject := js.FuncOf(func(_ js.Value, args []js.Value) any {
		done <- result{err: errors.New(args[0].Get("message").String())}

		return nil
	})
	defer reject.Release()
	js.Global().Call("wavewalletdkCall", method, body).Call(
		"then", resolve, reject,
	)
	res := <-done

	return res.value, res.err
}

// TestWASMArkChannelDispatch runs the JS -> mobile -> embedded RPC path on a
// fresh wallet. Specific handler rejections prove that valid request fields
// reached a registered RPC; unknown verbs or generic failures do not suffice.
func TestWASMArkChannelDispatch(t *testing.T) {
	call := installWalletCall()
	defer call.Release()

	// Exercise the real discovery path on the Node test network before
	// checking the unfunded wallet's local runtime errors.
	var enabled atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/swap/get-info", func(w http.ResponseWriter,
		_ *http.Request) {

		_, _ = fmt.Fprintf(
			w, `{"network":"regtest","ark_channels_enabled":%t}`,
			enabled.Load(),
		)
	})
	hub := httptest.NewServer(mux)
	defer hub.Close()

	cfg := map[string]any{
		"data_dir":              t.TempDir(),
		"network":               "regtest",
		"wallet_type":           "lwwallet",
		"wallet_esplora_url":    "http://127.0.0.1:1",
		"server_address":        "http://127.0.0.1:1",
		"server_transport":      "rest",
		"server_insecure":       true,
		"swap_server_address":   hub.URL,
		"swap_server_transport": "rest",
		"swap_server_insecure":  true,
	}
	_, err := callWalletJS("start", cfg)
	require.NoError(t, err)
	_, err = callWalletJS("promoteVTXO", map[string]any{
		"AmountSat": 5000, "IdempotencyKey": "not-admitted",
	})
	require.ErrorContains(t, err, "operations are disabled")
	_, err = callWalletJS("payOnActiveChannel", map[string]any{
		"Invoice": "ln-pay",
	})
	require.ErrorContains(t, err, "operations are disabled")
	_, err = callWalletJS("setAutomaticChannel", map[string]any{
		"Enabled": false,
	})
	require.ErrorContains(t, err, "not ready")
	automatic, err := callWalletJS("automaticChannel", nil)
	require.NoError(t, err)
	require.False(t, automatic.Get("Available").Bool())
	require.Equal(t, "off", automatic.Get("State").String())
	_, err = callWalletJS("stop", nil)
	require.NoError(t, err)
	cfg["ark_channels_enabled"] = true
	_, err = callWalletJS("start", cfg)
	require.NoError(t, err)
	defer func() {
		_, err := callWalletJS("stop", nil)
		require.NoError(t, err)
	}()

	_, err = callWalletJS("promoteVTXO", map[string]any{
		"AmountSat": 5000, "IdempotencyKey": "disabled-hub",
	})
	require.ErrorContains(t, err, "disabled on the swap server")
	enabled.Store(true)

	for _, tc := range []struct {
		method string
		req    map[string]any
		want   string
	}{
		{
			"promoteVTXO",
			map[string]any{
				"AmountSat": 5000,
			},
			"idempotency key is required",
		},
		{
			"promoteVTXO",
			map[string]any{
				"AmountSat":      5000,
				"IdempotencyKey": "one",
			},
			"runtime is not ready",
		},
		{
			"payOnActiveChannel",
			map[string]any{},
			"payment request is required",
		},
		{
			"payOnActiveChannel",
			map[string]any{
				"Invoice":   "ln-pay",
				"MaxFeeSat": 1,
			},
			"runtime is not ready",
		},
		{
			"receiveOnActiveChannel",
			map[string]any{
				"AmountSat": 5000,
			},
			"create active-channel receive invoice:",
		},
		{
			"receive",
			map[string]any{
				"AmountSat": 5000,
			},
			"create receive invoice:",
		},
	} {
		t.Run(tc.method, func(t *testing.T) {
			_, err := callWalletJS(tc.method, tc.req)
			require.ErrorContains(t, err, tc.want)
			if tc.method == "receive" || tc.method == "receiveOnActiveChannel" {
				require.ErrorContains(
					t, err, "wallet is not ready",
				)
			}
		})
	}
}
