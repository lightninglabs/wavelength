# wavewalletdk Integration Guide
Selected VTXOs can leave in one cooperative request through `ExitBatch`. See
[cooperative exit batches](cooperative-exit-batches.md) for per-input outcomes
and compatibility.


`wavewalletdk` is the wallet-facing SDK for applications that want a small API over
`waved`. `Start` embeds the daemon in-process and connects to it over private
`bufconn`; `Connect` attaches the same client API to an external daemon that
exposes `wavewalletrpc`. Advanced callers can also reach btcsuite btcwallet's
native `walletrpc.WalletService` through the same gRPC connection when the
daemon is using the `lwwallet` or `btcwallet` backend.

Build embedded wallet payment support with both wallet runtime tags:

```sh
go build -tags wavewalletrpc,swapruntime ./cmd/your-wallet
go test -tags wavewalletrpc,swapruntime ./sdk/wavewalletdk
```

Without those tags, `Start` fails with `wavewalletdk.ErrWalletRPCUnavailable`.
`Connect` can still talk to a remote daemon that was built with
`wavewalletrpc,swapruntime`.

## Runtime Flow

`wavewalletdk.DefaultConfig()` leaves `ServerAddress` and `SwapServerAddress`
empty. `Start` treats an empty value as "no explicit override", then resolves
the effective endpoint from `Network` and the matching transport through the
embedded `waved` config. Host apps that need to display or forward a concrete
address should set it explicitly. See [signet.md](signet.md) for the built-in
testnet3, testnet4, and signet endpoints.

Automatic expiry maintenance waits for the advertised free window and only
accepts zero-fee quotes. `MaxOperatorFeeSat` continues to bound manually
requested paid operations. `AutoRefreshFeeFloorSat` and `AutoRefreshFeeRatePPM`
are deprecated compatibility fields and cannot authorize automatic fees.

1. Build a `wavewalletdk.Config`.
2. Start the embedded daemon with `wavewalletdk.Start`, or connect to an external
   daemon with `wavewalletdk.Connect`.
3. Create or unlock the wallet.
4. Use `Status`, `Balance`, `Deposit`, `Receive`, `PrepareSend` /
   `SendPrepared`, `List`, and `Subscribe`.
5. Call `Stop` when the host app shuts down.

```go
ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
defer cancel()

cfg := wavewalletdk.DefaultConfig()
cfg.DataDir = "/tmp/example-wallet"
cfg.Network = "regtest"
cfg.ServerAddress = "127.0.0.1:10010"
cfg.ServerInsecure = true
cfg.WalletType = "lwwallet"
cfg.WalletEsploraURL = "http://127.0.0.1:3002"
cfg.SwapServerAddress = "127.0.0.1:11010"
cfg.SwapServerInsecure = true
cfg.LogWriter = io.Discard

client, err := wavewalletdk.Start(ctx, cfg)
if err != nil {
	panic(err)
}
defer client.Stop()
```

Remote daemon mode uses the same methods:

```go
client, err := wavewalletdk.Connect(ctx, wavewalletdk.ConnectConfig{
	Address: "127.0.0.1:10009",
})
if err != nil {
	panic(err)
}
defer client.Stop()
```

## Wallet Bootstrap

Use `GetInfo` to decide whether to create or unlock the daemon wallet:

```go
password := []byte("correct horse battery staple")

prepared, err := client.GenerateSeed(ctx, wavewalletdk.GenerateSeedRequest{})
if err != nil {
	panic(err)
}

// Show prepared.Mnemonic privately and wait for backup acknowledgment.
// Do not log, persist, copy to the clipboard, or share these words.

created, err := client.CreateWallet(ctx, wavewalletdk.CreateWalletRequest{
	Mnemonic:       prepared.Mnemonic,
	WalletPassword: password,
})
if err != nil {
	panic(err)
}

fmt.Println("identity:", created.IdentityPubKey)
```

`GenerateSeed` leaves the wallet uninitialized. If the host exits before
backup acknowledgment, discard the words and return to setup. Once backed up,
pass those exact words to `CreateWallet`; a later startup failure can leave a
wallet database behind, so reconcile `GetInfo` and unlock that wallet instead
of generating a replacement. Empty-mnemonic `CreateWallet` remains supported
for existing callers, but only returns its words after initialization succeeds.
No stored recovery-word copy or schema migration is added.

For an existing wallet:

```go
unlocked, err := client.UnlockWallet(ctx, wavewalletdk.UnlockWalletRequest{
	WalletPassword: password,
})
if err != nil {
	panic(err)
}

fmt.Println("identity:", unlocked.IdentityPubKey)
```

### Externally derived wallet entropy

`StartExternalSeedWallet` imports or unlocks a self-managed wallet from exactly
16 bytes of already-derived aezeed entropy. The host owns mnemonic, derivation,
account, and directory conventions and must pass the final `Config.DataDir`.
Legacy startup and its data-directory behavior are unchanged.

```go
cfg.DataDir = finalWalletDataDir
defer clear(derivedEntropy)

openReq := wavewalletdk.ExternalSeedWalletRequest{
	SeedEntropy:           derivedEntropy, // exactly 16 bytes
	ExpectedIdentityPubKey: previouslyPinnedIdentity,
}

client, opened, err := wavewalletdk.StartExternalSeedWallet(
	ctx, cfg, openReq,
)
if err != nil {
	panic(err)
}
defer client.Stop()

fmt.Println("identity:", opened.IdentityPubKey)
```

The method supports `lwwallet` and `btcwallet`. It rejects custom state, log,
and password-file paths that could escape the selected directory. It returns
after wallet-dependent services are ready and stops the daemon if startup
fails.

The result contains the wallet identity and recovery counters, never an
internal mnemonic. Persist the identity and supply it as
`ExpectedIdentityPubKey` when reopening the directory. `RecoverState` is a
per-start request that runs only after this identity check; a partial scan is
safe to retry but may scan from Bitcoin genesis.

`Client.Deposit` returns a Wavelength boarding address. It is not a BIP84
address; expose a separately named Bitcoin-address API if the host also needs
that conventional account model.

## Wallet Operations

Fetch readiness and balances:

```go
status, err := client.Status(ctx)
if err != nil {
	panic(err)
}

balance, err := client.Balance(ctx)
if err != nil {
	panic(err)
}

fmt.Println("ready:", status.Ready)
fmt.Println("confirmed:", balance.ConfirmedSat)
fmt.Println("pending in:", balance.PendingInSat)
fmt.Println("pending out:", balance.PendingOutSat)
```

Create a boarding deposit address:

```go
deposit, err := client.Deposit(ctx, wavewalletdk.DepositRequest{
	AmountSatHint: 50_000,
})
if err != nil {
	panic(err)
}

fmt.Println("address:", deposit.Address)
fmt.Println("entry:", deposit.Entry.ID, deposit.Entry.Status)
```

Create a Lightning invoice payable into the wallet:

```go
receive, err := client.Receive(ctx, wavewalletdk.ReceiveRequest{
	AmountSat: 50_000,
	Memo:      "demo receive",
})
if err != nil {
	panic(err)
}

fmt.Println("invoice:", receive.Invoice)
fmt.Println("entry:", receive.Entry.ID, receive.Entry.Status)
```

Send to a Lightning invoice or on-chain address. Sending is a two-step flow:
`PrepareSend` validates and quotes the payment and returns a single-use
`SendIntentID`; `SendPrepared` then dispatches that intent. This lets a UI show
the fee/rail quote before the user commits.

For a complete invoice quote, `PrepareSend` checks whether the wallet can
cover the payment, fees and any credit top-up while meeting the minimum
change requirement. If `errors.Is(err, wavewalletdk.ErrInsufficientFunds)`,
keep confirmation disabled. No intent was created. For example, a 2,500 sat
balance can cover a 2,492 sat invoice with an 8 sat fee exactly.

A successful preview reserves no inputs. The balance can change before
dispatch. A local-only preview has no final quote and skips this check.

```go
prepared, err := client.PrepareSend(ctx, wavewalletdk.PrepareSendRequest{
	Invoice:   bolt11Invoice,
	MaxFeeSat: 1_000,
	Note:      "demo payment",
})
if err != nil {
	panic(err)
}

// Inspect the quote before committing: prepared.AmountSat,
// prepared.ExpectedFeeSat / prepared.FeeKnown, prepared.Rail,
// prepared.QuoteStatus, and prepared.ExpiresAtUnix.
send, err := client.SendPrepared(ctx, wavewalletdk.SendPreparedRequest{
	SendIntentID: prepared.SendIntentID,
})
if err != nil {
	panic(err)
}

// ActualAmountSat equals the requested amount for a bounded send; for a
// sweep-all send it is the swept total. Echo it before treating the send
// as confirmed.
fmt.Println("entry:", send.Entry.ID, send.Entry.Status)
fmt.Println("actual outflow:", send.ActualAmountSat)
```

## Payments on an existing Ark channel

Set `cfg.ArkChannelsEnabled = true` **before** `Start`. This mode needs
`lwwallet` and a channel-capable swap hub. With `HostDrivenIngress`, channels
start at the first foreground session. For runtime builds, see the
[downstream dependency gate](wavewalletdk_mobile.md#ark-channel-operations).
Create or unlock the wallet and wait for
readiness. The daemon authenticates its operator and swap mailbox requests
with wallet-owned keys; the application does not supply a channel signer.

Opening, paying and receiving on a channel each query the swap server's
`SwapService.GetInfo`. If the server disables channels, lacks this RPC
or advertises a different network, the request fails with
`FailedPrecondition`. Check the wallet and server configuration before
retrying.

1. **Fund outbound capacity.** Persist a distinct idempotency key for the
   promotion, then call
   `client.PromoteVTXO(ctx, wavewalletdk.PromoteVTXORequest{AmountSat: 50000, IdempotencyKey: key})`.
   The wallet selects its VTXOs. The result identifies the channel by hex
   `ChannelID`. After an uncertain result, use the **same** key and amount;
   a fresh key asks for a second channel.
2. **Spend from the channel.** Call
   `client.PayOnActiveChannel(ctx, wavewalletdk.PayOnActiveChannelRequest{Invoice: bolt11, MaxFeeSat: 10})`.
   Success returns the payment hash, preimage, channel ID, private amount and
   fee. For a larger payment the wallet can combine up to 16 active
   channels to the same hub. The fee cap applies to the whole payment.
   When `Parts` is present, use each part's `ChannelID` and `AmountSat`
   for accounting. The top-level ID identifies the first part.
   Spending shifts balance to the hub side, creating inbound capacity.
   `PrepareSend` also prefers the channel and reports rail `channel` when it
   can pay the invoice. If that payment moves no money, the wallet continues it
   as a swap. `PayOnActiveChannel` never falls back.
3. **Receive into the channel.** Call
   `client.ReceiveOnActiveChannel(ctx, wavewalletdk.ReceiveRequest{AmountSat: 1000, Memo: "refund"})`.
   Hand out the returned `Invoice` only on success. The hub needs an existing
   active channel with sufficient inbound capacity; selection at invoice
   creation does not reserve liquidity until payment. A rejection does not
   create a channel, issue a vHTLC invoice, or start a credit receive.

An ordinary `client.Receive` keeps the wallet's vHTLC and sub-floor credit
routing even with the channel runtime enabled. The distinct wallet RPC
`RecvOnActiveChannel` fails on an older daemon instead of silently creating
an ordinary invoice. Its HTTP route is `POST /v1/wallet/recv-on-active-channel`.
Promotion and channel pay use `ArkChannelService`, which is available over
embedded or remote gRPC, not remote HTTP. An embedded WASM wallet uses local
gRPC for these calls even though its operator and hub transports are REST.

See [mobile binding requests](wavewalletdk_mobile.md#ark-channel-operations)
and the [channel lifecycle](ark-channel-lifecycle.md) for liquidity and
recovery semantics.

## Native btcwallet RPC

`BtcwalletRPC` exposes btcsuite btcwallet's native `walletrpc.WalletService`
for lower-level on-chain wallet operations such as fresh external addresses,
funding PSBTs, signing, and publishing. The service uses wavewalletdk's existing
private `bufconn` when started with `Start`, so host apps do not need a second
listener.

```go
btcw := client.BtcwalletRPC()
addr, err := btcw.NextAddress(ctx, &walletrpc.NextAddressRequest{
	Account: 0,
	Kind:    walletrpc.NextAddressRequest_BIP0044_EXTERNAL,
})
if err != nil {
	panic(err)
}

fmt.Println("on-chain address:", addr.Address)
```

The native service is only backed by self-managed wallet modes. It returns a
gRPC failed-precondition error when the daemon is using the `lnd` backend or
before the self-managed wallet has been created or unlocked.

## Wallet Activity

`List` returns a `ListResult` tagged union: read the variant named by `View`
(`Activity`, `VTXOs`, or `Onchain`) and treat the others as `nil`. The default
view is `ListViewActivity`, whose `Activity.Entries` are normalized `Entry` rows
for sends, receives, deposits, and exits.

```go
history, err := client.List(ctx, wavewalletdk.ListRequest{
	View: wavewalletdk.ListViewActivity,
})
if err != nil {
	panic(err)
}

for _, entry := range history.Activity.Entries {
	fmt.Println(entry.Kind, entry.ID, entry.Status, entry.AmountSat)
}
```

Use `Subscribe` to drive live UI updates:

```go
subCtx, stopSub := context.WithCancel(context.Background())
defer stopSub()

updates, errs, err := client.Subscribe(subCtx, wavewalletdk.SubscribeRequest{
	IncludeExisting: true,
})
if err != nil {
	panic(err)
}

go func() {
	for {
		select {
		case update, ok := <-updates:
			if !ok {
				return
			}

			fmt.Println("wallet update:", update.ID, update.Status)

		case err, ok := <-errs:
			if ok && err != nil {
				fmt.Println("wallet subscription error:", err)
			}

			return
		}
	}
}()
```

## Wrapper Guidance

Keep host-language bindings thin:

- Own one `*wavewalletdk.Client` per wallet runtime.
- Expose explicit `Start` or `Connect`, `Stop`, `CreateWallet`,
  `UnlockWallet`, `Status`, `Balance`, `Deposit`, `Receive`, `PrepareSend`,
  `SendPrepared`, `List`, and `Subscribe` methods.
- Expose `StartExternalSeedWallet` when the host owns wallet derivation.
- Convert SDK structs into plain host DTOs. Do not expose protobuf messages to
  mobile or JavaScript callers.
- Accept caller-provided timeouts or cancellation handles for every operation.
- Route `Config.LogWriter` into the host logging system or a UI log buffer.
- Treat `DataDir`, wallet password handling, and mnemonic display as product
  security decisions owned by the host app.

For gomobile or React Native bridges, prefer a small manager object with string
or JSON DTO methods. For browser WASM, route lifecycle calls through a Worker
so blocking Go calls do not run on the application thread.

## LLM Integration Checklist

When generating wallet code against `wavewalletdk`, follow this checklist:

1. Import `github.com/lightninglabs/wavelength/sdk/wavewalletdk`.
2. Build embedded wallets with `-tags wavewalletrpc,swapruntime`.
3. Use `wavewalletdk.DefaultConfig()` and override only deployment-specific fields.
4. Set a durable `DataDir`.
5. Set `Network`, Ark operator connection fields, wallet backend fields, and
   swap server fields.
6. Start with `wavewalletdk.Start(ctx, cfg)`.
7. Create or unlock the wallet before balance, address, receive, or send
   operations.
8. Display `ReceiveResult.Invoice` as the canonical BOLT-11 value.
9. Use `List` and `Subscribe` for payment accounting.
10. Call `Stop` during app shutdown.
11. Never log wallet passwords, seed passphrases, mnemonics, or full invoices
    unless the product explicitly asks for that debug behavior.
12. Never log external seed entropy.
