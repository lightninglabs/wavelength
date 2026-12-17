# swaprpc

## Purpose

Generated gRPC/REST/mailbox-RPC stubs for `SwapService`, the external swap
server API consumed by the client SDK: Lightning<->Ark swaps (in-swap/
out-swap), channel-ID allocation for Lightning-to-Ark receives, and durable
credit funding/redemption/listing. Proto source: `swaprpc/swap.proto`
(REST-gateway rules in `swap.yaml`).

Almost entirely generated. The exceptions are the hand-written canonical
message constructions that both client and server must agree on byte for
byte — `out_swap_ack.go` and `credit_account_auth.go` — which live here
because they are part of the wire contract, not of either side's logic.

## Key Types

- `SwapServiceClient` / `SwapServiceServer` — standard gRPC client/server
  interfaces.
- `SwapService.GetInfo` (`POST /v1/swap/get-info`) returns the Bitcoin
  `network` and `ark_channels_enabled`. Use `GetSwapRecoveryInfo` for the
  recovery signing audience.
- `SwapServiceMailboxClient` / `SwapServiceMailboxServer` — durable-mailbox
  transport bindings (`mailbox/rpc.RPCClient`/`Router`) for the same RPCs.
- `SettlementType` — which path backs a swap: `LIGHTNING`, `IN_ARK`,
  `CREDIT`, or `MIXED` (funded by both a vHTLC and reserved credit).
- `SwapMailboxEvent` — oneof wrapper for server-pushed mailbox events
  (`OutSwapHtlcEvent`, and others as added) delivered outside the
  request/response RPCs.
- `CreditOperationState` / `CreditOperationType` — externally visible FSM
  states/kinds for durable credit funding, pay, redemption, and receive
  operations.
- Request/response messages per RPC (`CreateInSwapRequest/Response`,
  `QuoteInSwapRequest/Response`, `CreateCreditRequest/Response`,
  `RedeemCreditRequest/Response`, `ListCreditsRequest/Response`,
  `AuthorizeInSwapRefundRequest/Response`,
  `AcknowledgeOutSwapHtlcRequest/Response`,
  `SignInSwapForfeitRequest/Response`,
  `SubmitOutSwapForfeitSignatureRequest/Response`,
  `RequestChannelIdRequest/Response`).
- `CreditAccountAuthorization` — per-request authorization proving the caller
  holds the wallet identity key named by an account-scoped request. Carries
  `ExpiresAtUnix`, a 32-byte `Nonce`, and a 64-byte BIP-340 `Signature`.

- `GetSwapRecoveryInfoResponse.supports_min_final_cltv_delta` advertises
  support for `RequestChannelIdRequest.min_final_cltv_delta`. It is the
  invoice creator's minimum final hop delta in blocks. Zero means unknown.
  Leave it unset when peer support is unknown to keep signed requests
  compatible across binary and JSON transports.

### Hand-written canonical constructions

- `CreditAccountRequestDigest(req)` — returns the canonical request digest and
  the account key committed by it. Clears the authorization field and marshals
  deterministically, so the signature never commits to itself, then tags
  `method || 0x00 || encoded` with `CreditAccountRequestTag`.
- `CreditAccountAuthMessage` / `CreditAccountAuthDigest` — the message and
  BIP-340 tagged digest an identity key signs over
  `accountKey || requestDigest || bigEndian(expiresAtUnix) || nonce`, tagged
  with `CreditAccountAuthTag`.
- `CreditAccountAuthorizationForRequest` / `SetCreditAccountAuthorization` —
  read/write the authorization on any of the six supported request types
  (`RequestChannelId`, `CreateInSwap`, `QuoteInSwap`, `CreateCredit`,
  `RedeemCredit`, `ListCredits`); anything else is an error.
- `CreditAccountNonceSize` (32) and `CreditAccountMaxAuthTTL` (5 min) — the
  authorization nonce length and the upper bound on signed-request validity.
- `OutSwapHTLCAckMessage` (`out_swap_ack.go`) — the same idea for the
  out-swap HTLC acknowledgement.

## Relationships

- **Depends on**: `mailbox/rpc` (mailbox-RPC runtime types used by the
  generated mailbox client/server), `google.golang.org/grpc`,
  `grpc-ecosystem/grpc-gateway/v2` (REST gateway in `swap.pb.gw.go`).
- **Depended on by**: `sdk/swaps` (`grpc_conn.go`, `out_swap_mailbox.go` —
  typed clients for the swap FSM), `rpc/restclient` (REST transport
  adapter). `swapclientserver` implements `rpc/swapclientrpc`, not this
  package — only its tests import `swaprpc`.

## Invariants

- **Never edit generated code** (`swap.pb.go`, `swap_grpc.pb.go`,
  `swap.pb.gw.go`, `swap_mailboxrpc.pb.go`) — regenerate via `make rpc` after
  editing `swap.proto` or `swap.yaml`. `credit_account_auth.go` and
  `out_swap_ack.go` are hand-written and are the exception.
- **The credit-account digest is a wire contract.** Client and server derive
  it independently, so any change to the tag strings, the method name
  constants, the field ordering, or the deterministic-marshal option is a
  breaking protocol change that invalidates every in-flight authorization.
  Adding a new account-scoped RPC means adding it to *both* switch statements
  in `unsignedCreditAccountRequest` and `SetCreditAccountAuthorization`;
  missing one makes the digest unsignable rather than wrong, which is the
  intended failure direction.
- The authorization field must be cleared before the request is marshalled
  for the digest. `unsignedCreditAccountRequest` clones the request to do
  this, so callers never see their own message mutated.
- `SettlementType.SETTLEMENT_TYPE_UNSPECIFIED` (0) is treated as Lightning
  for backward compatibility with older server responses; do not repurpose
  the zero value.
- The final hop returned by `RequestChannelId` is the reserved virtual SCID
  shared by the optional Ark-channel rail and the ordinary vHTLC rail. The
  server quote does not claim that the channel rail won; that outcome is
  reported later by the daemon's `swapclientrpc` settlement type.
- Both messages reserve the retired name `channel_backing_fee_sat`, not
  its old numbers. Keep the ordinary `owner_proof` and
  `invoice_routing_pubkey` fields on their existing numbers.
- `SwapMailboxEvent` is a proto oneof: read the populated variant, don't
  assume `OutSwapHtlcEvent` is the only case as new event kinds are added.

- Recovery listing is bounded (default 100, maximum 500) and ordered by
  direction/payment hash. Each continuation request needs an owner proof
  over its exact token and raw page size, the server's compressed identity,
  and the network genesis hash. `GetSwapRecoveryInfo` provides the audience
  over the authenticated transport; clients must validate the network.
- Listing excludes open receive intents and unfunded out-swap states.
  Invoice/ACK handshake recovery is not supported. Potential late-funded
  in-swaps remain discoverable without an expiry or age cutoff.
- The sole owner-proof tag is `wavelength-swap-recovery-owner-v1`.
  Proofs are retryable bearer credentials, not single-use tokens. The
  compressed identity encoding is mandatory. Keep proofs out of logs.

## Deep Docs

- [ARCHITECTURE.md](../ARCHITECTURE.md) — System-wide package map.
