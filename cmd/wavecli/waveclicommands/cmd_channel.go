package waveclicommands

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	"github.com/lightninglabs/wavelength/rpc/swapclientrpc"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	channelCreateKeyPrefix = "wavecli-channel-"
	channelCreateRetryWait = 250 * time.Millisecond
)

// getArkChannelClient is replaceable by command wiring tests.
var getArkChannelClient = defaultGetArkChannelClient

// defaultGetArkChannelClient connects to the local Ark channel service.
func defaultGetArkChannelClient(cmd *cobra.Command) (
	arkchannelrpc.ArkChannelServiceClient, *grpc.ClientConn, error) {

	conn, err := getDaemonConn(cmd)
	if err != nil {
		return nil, nil, err
	}

	return arkchannelrpc.NewArkChannelServiceClient(conn), conn, nil
}

// newChannelCmd builds the daemon-development Ark channel control surface.
func newChannelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "channel",
		Short: "Manage native Ark-backed Lightning channels",
	}
	cmd.AddCommand(
		newChannelCreateCmd(), newChannelGetCmd(), newChannelListCmd(),
		newChannelPayCmd(), newChannelReceiveCmd(),
		newChannelRefreshCmd(), newChannelForceCloseCmd(),
		newChannelAutoCmd(),
	)

	return cmd
}

// newChannelAutoCmd shows or changes the automatic channel setting.
func newChannelAutoCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auto [on|off]",
		Short: "Show or change the automatic channel setting",
		Args: cobra.MatchAll(
			cobra.MaximumNArgs(1), cobra.OnlyValidArgs,
		),
		ValidArgs: []string{
			"on",
			"off",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				action := "let the wallet move up to half " +
					"its balance into a channel " +
					"and manage all its channels"
				if args[0] == "off" {
					action = "close the wallet's channels"
				}
				err := confirmMoneyMovement(cmd, action)
				if err != nil {
					return err
				}
			}
			client, conn, err := getArkChannelClient(cmd)
			if err != nil {
				return err
			}
			defer conn.Close()
			ctx, cancel := rpcContext(cmd)
			defer cancel()

			if len(args) == 0 {
				req := &arkchannelrpc.
					GetAutomaticChannelRequest{}
				resp, err := client.GetAutomaticChannel(
					ctx, req,
				)
				if err != nil {
					return err
				}

				return printJSON(resp.GetStatus())
			}

			resp, err := client.SetAutomaticChannel(
				ctx, &arkchannelrpc.SetAutomaticChannelRequest{
					Enabled: args[0] == "on",
				},
			)
			if err != nil {
				return err
			}

			return printJSON(resp.GetStatus())
		},
	}
	cmd.Flags().Bool("yes", false, "approve the change")

	return cmd
}

// newChannelCreateCmd promotes one wallet VTXO into an OOR channel.
func newChannelCreateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create <amount-sat>",
		Short: "Promote wallet value into a channel",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			amount, err := parsePositiveChannelAmount(args[0])
			if err != nil {
				return err
			}
			if err := confirmMoneyMovement(
				cmd, fmt.Sprintf("promote %d sat into an "+
					"Ark channel", amount),
			); err != nil {
				return err
			}
			idempotencyKey, _ := cmd.Flags().GetString(
				"idempotency-key",
			)
			if idempotencyKey == "" {
				idempotencyKey, err = newChannelCreateKey()
				if err != nil {
					return err
				}
				fmt.Fprintf(
					cmd.ErrOrStderr(),
					"Channel creation idempotency key: "+
						"%s\n", idempotencyKey,
				)
			}
			client, conn, err := getArkChannelClient(cmd)
			if err != nil {
				return err
			}
			defer conn.Close()
			resp, err := promoteVTXOWithRetry(
				cmd, client, &arkchannelrpc.PromoteVTXORequest{
					AmountSat:      amount,
					IdempotencyKey: idempotencyKey,
				},
			)
			if err != nil {
				return fmt.Errorf("create channel with "+
					"idempotency key %q: %w",
					idempotencyKey, err)
			}

			return printJSON(resp)
		},
	}
	cmd.Flags().String("idempotency-key", "",
		"stable key for safely retrying this creation")
	cmd.Flags().Bool("yes", false,
		"approve promoting wallet funds into a channel")

	return cmd
}

// newChannelCreateKey returns the retry identity used for one CLI invocation.
func newChannelCreateKey() (string, error) {
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", fmt.Errorf("generate channel creation key: %w", err)
	}

	return channelCreateKeyPrefix + hex.EncodeToString(entropy[:]), nil
}

// promoteVTXOWithRetry keeps one logical channel creation alive across finite
// RPC attempt deadlines and transient transport loss. The command context
// remains the overall cancellation boundary.
func promoteVTXOWithRetry(cmd *cobra.Command,
	client arkchannelrpc.ArkChannelServiceClient,
	req *arkchannelrpc.PromoteVTXORequest) (
	*arkchannelrpc.PromoteVTXOResponse, error) {

	ctx := commandContext(cmd)
	for {
		attemptCtx, cancel := rpcContextFrom(cmd, ctx)
		response, err := client.PromoteVTXO(attemptCtx, req)
		cancel()
		if err == nil {
			return response, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !retryChannelCreateError(err) {
			return nil, err
		}
		if err := waitChannelCreateRetry(ctx); err != nil {
			return nil, err
		}
	}
}

// retryChannelCreateError reports transport outcomes that can be retried with
// the same mandatory idempotency key.
func retryChannelCreateError(err error) bool {
	switch status.Code(err) {
	case codes.Aborted, codes.DeadlineExceeded, codes.ResourceExhausted,
		codes.Unavailable:
		return true

	default:
		return false
	}
}

// waitChannelCreateRetry applies bounded backoff without obscuring command
// cancellation.
func waitChannelCreateRetry(ctx context.Context) error {
	timer := time.NewTimer(channelCreateRetryWait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()

	case <-timer.C:
		return nil
	}
}

// newChannelGetCmd returns one durable channel snapshot.
func newChannelGetCmd() *cobra.Command {
	return channelIDCommand(
		"get <channel-id>", "Show one channel", "",
		func(cmd *cobra.Command,
			client arkchannelrpc.ArkChannelServiceClient,
			channelID []byte) error {

			ctx, cancel := rpcContext(cmd)
			defer cancel()
			resp, err := client.GetChannel(
				ctx, &arkchannelrpc.GetChannelRequest{
					ChannelId: channelID,
				},
			)
			if err != nil {
				return err
			}

			return printJSON(resp)
		},
	)
}

// newChannelListCmd returns every channel that still needs daemon recovery or
// operator action.
func newChannelListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List recoverable channels and live balances",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, conn, err := getArkChannelClient(cmd)
			if err != nil {
				return err
			}
			defer conn.Close()
			ctx, cancel := rpcContext(cmd)
			defer cancel()
			response, err := client.ListChannels(
				ctx, &arkchannelrpc.ListChannelsRequest{},
			)
			if err != nil {
				return err
			}

			return printJSON(response)
		},
	}
}

// newChannelPayCmd bridges a private source HTLC to a public invoice.
func newChannelPayCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pay <bolt11>",
		Short: "Pay a public Lightning invoice through a channel",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			maxFee, _ := cmd.Flags().GetUint64("max-fee-sat")
			if err := confirmMoneyMovement(
				cmd, fmt.Sprintf("pay a public invoice with "+
					"a maximum %d sat fee", maxFee),
			); err != nil {
				return err
			}
			client, conn, err := getArkChannelClient(cmd)
			if err != nil {
				return err
			}
			defer conn.Close()
			ctx, cancel := rpcContext(cmd)
			defer cancel()
			resp, err := client.PayLightningInvoice(
				ctx, &arkchannelrpc.PayLightningInvoiceRequest{
					PaymentRequest: args[0],
					MaxFeeSat:      maxFee,
				},
			)
			if err != nil {
				return err
			}

			return printJSON(resp)
		},
	}
	cmd.Flags().Uint64("max-fee-sat", 1_000,
		"maximum fee added to the invoice amount")
	cmd.Flags().Bool("yes", false,
		"approve paying the public invoice")

	return cmd
}

// newChannelReceiveCmd obtains an invoice bound to an existing active channel.
func newChannelReceiveCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "receive <amount-sat>",
		Short: "Receive Lightning over an active channel",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			amount, err := parsePositiveChannelAmount(args[0])
			if err != nil {
				return err
			}
			conn, err := getDaemonConn(cmd)
			if err != nil {
				return err
			}
			defer conn.Close()
			ctx, cancel := rpcContext(cmd)
			defer cancel()
			memo, _ := cmd.Flags().GetString("memo")
			client := swapclientrpc.NewSwapClientServiceClient(conn)
			resp, err := client.StartReceive(
				ctx, &swapclientrpc.StartReceiveRequest{
					AmountSat:         amount,
					Memo:              memo,
					ActiveChannelOnly: true,
				},
			)
			if err != nil {
				return err
			}
			// Older daemons ignore the request flag. Do not publish
			// a swap invoice if the daemon did not reserve a
			// channel.
			if len(resp.GetSwap().GetChannelId()) != 32 {
				return fmt.Errorf("daemon did not reserve an " +
					"active channel")
			}

			return printJSON(resp)
		},
	}
	cmd.Flags().String("memo", "", "invoice description")

	return cmd
}

// newChannelRefreshCmd settles one clean channel into replacement VTXOs.
func newChannelRefreshCmd() *cobra.Command {
	return channelIDCommand(
		"refresh <channel-id>", "Refresh one channel inside Ark",
		"refresh Ark channel", func(cmd *cobra.Command,
			client arkchannelrpc.ArkChannelServiceClient,
			channelID []byte) error {

			ctx, cancel := rpcContext(cmd)
			defer cancel()
			resp, err := client.RefreshChannel(
				ctx,
				&arkchannelrpc.RefreshChannelRequest{
					ChannelId: channelID,
				},
			)
			if err != nil {
				return err
			}

			return printJSON(resp)
		},
	)
}

// newChannelForceCloseCmd materializes and force closes one channel.
func newChannelForceCloseCmd() *cobra.Command {
	return channelIDCommand(
		"force-close <channel-id>", "Materialize and force close a "+
			"channel", "materialize and force close Ark channel",
		func(cmd *cobra.Command,
			client arkchannelrpc.ArkChannelServiceClient,
			channelID []byte) error {

			ctx, cancel := rpcContext(cmd)
			defer cancel()
			resp, err := client.MaterializeAndForceClose(
				ctx,
				&arkchannelrpc.MaterializeAndForceCloseRequest{
					ChannelId: channelID,
				},
			)
			if err != nil {
				return err
			}

			return printJSON(resp)
		},
	)
}

// channelIDDispatch executes one channel-ID-bearing RPC.
type channelIDDispatch func(
	*cobra.Command, arkchannelrpc.ArkChannelServiceClient, []byte,
) error

// channelIDCommand builds a command whose sole argument is a channel ID.
func channelIDCommand(use, short, action string,
	dispatch channelIDDispatch) *cobra.Command {

	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			channelID, err := parseChannelID(args[0])
			if err != nil {
				return err
			}
			if action != "" {
				err := confirmMoneyMovement(
					cmd, fmt.Sprintf("%s %x", action,
						channelID[:4]),
				)
				if err != nil {
					return err
				}
			}
			client, conn, err := getArkChannelClient(cmd)
			if err != nil {
				return err
			}
			defer conn.Close()

			return dispatch(cmd, client, channelID)
		},
	}
	if action != "" {
		cmd.Flags().Bool("yes", false, "approve the channel action")
	}

	return cmd
}

// parsePositiveChannelAmount parses one positive signed RPC amount.
func parsePositiveChannelAmount(value string) (int64, error) {
	amount, err := strconv.ParseInt(value, 10, 64)
	if err != nil || amount <= 0 {
		return 0, fmt.Errorf("amount-sat must be a positive integer")
	}

	return amount, nil
}

// parseChannelID accepts either canonical hex or protobuf JSON base64.
func parseChannelID(value string) ([]byte, error) {
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != 32 {
		decoded, err = base64.StdEncoding.DecodeString(value)
	}
	if err != nil || len(decoded) != 32 {
		return nil, fmt.Errorf("channel-id must encode exactly 32 " +
			"bytes")
	}

	return decoded, nil
}
