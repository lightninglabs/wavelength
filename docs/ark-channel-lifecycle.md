# Ark channels: open first, pay on an active channel

Opening a channel and receiving a payment are separate operations. The client
can promote wallet VTXOs through the prepared out-of-round (OOR) transfer.
The funding wallet must not release that transfer until both lnd endpoints
have enforceable commitments and the signed VTXO-to-channel backing. Neither
the funding script nor its delays change.

Only the client opens the channel. It uses the authenticated hub mailbox to
register the promotion, coordinate signatures, and install the finalized
source recovery package. The separate Lightning peer transport carries lnd's
opening messages, commitment updates, and reestablishment in both directions.
After installation, either endpoint can materialize and force close using its
own durable state without a request to the other.

An invoice can use an existing channel with inbound capacity. Selecting that
channel does not reserve its balance until the payer arrives. If capacity
changes, the payment can fail; it cannot fund a new channel or switch to a
vHTLC under the same invoice. A wallet without a suitable channel can receive
through the ordinary vHTLC flow and later promote its wallet funds.

## Sending on a channel

The signed invoice fixes what a channel payment pays. The client reads the
payment hash and amount from it, and the caller supplies the fee cap. The hub
selects the channels and quotes one fee. The client compares that reply with the
invoice before it offers an HTLC:

```mermaid
sequenceDiagram
    participant C as Client
    participant H as Hub
    participant P as Payee

    C->>C: Decode invoice: hash, amount
    C->>H: PreparePayment(invoice, max fee, liquidity)
    H-->>C: hash, private amount, fee, channels
    C->>C: hash matches, fee <= max fee,<br/>private amount = amount + fee
    alt mismatch
        C->>H: CancelPayment, no HTLC offered
    else match
        C->>H: One HTLC per selected channel under the same hash
        H->>P: Pay invoice
        P-->>H: Preimage
        H-->>C: Settle with the same preimage
    end
```

Channel HTLCs carry whole satoshis, so a sub-satoshi invoice amount rounds up.
An amountless invoice cannot be paid on a channel, because the hub protocol has
no field for an amount chosen by the payer.

### Paying one invoice across channels

Use `wavecli channel pay <bolt11> --max-fee-sat 1000` or the existing
`PayLightningInvoice` RPC. With a compatible hub, the wallet offers the
spendable balances of up to 16 active links to that hub. Channel reserves
and commitment costs reduce the available amount. If the invoice plus one
fee fits a channel, it uses just that channel. Otherwise the hub prepares
a multi-part payment (MPP) on the private links.

For example, two 200,000 sat channels can pay a 300,000 sat invoice with
a 1,000 sat fee when each has at least 150,500 sat available. The wallet
checks the quote against the invoice and fee limit. Each part uses the
same payment hash, private payment address and 301,000 sat total. The hub
waits for the complete agreed set before paying the public invoice. One
preimage settles the hold across both links. The result includes every
contribution in `parts` and the first channel in `channel_id`.

The plan is fixed at preparation. A failed link can cause the payment to
fail even if other links later gain liquidity. An RPC timeout leaves the
outcome uncertain. Never send a replacement payment on another rail while
the original payment is unresolved. Receiving still uses one channel.

### Quoting before the user confirms

`QuotePayment` returns the hub's current fee for an invoice. It creates no hold
invoice, holds no liquidity, and writes nothing, so a wallet can call it for
every preview. The client checks its live links first and asks the hub only if
their combined spendable balance covers the invoice amount.

The quote is not a commitment. `PreparePayment` prices the payment again, and
the client accepts that price only within the fee cap the user confirmed. A hub
that does not know the method refuses the route. The wallet then uses a swap.

### Sending from the wallet

`WalletService` uses a channel on its own. `PrepareSend` asks for a channel
quote first and previews a swap when the channel cannot pay. There is no
separate send call.

`Send` stores a pending activity row before it pays. The row is keyed by payment
hash and marks the channel rail, so a restart finds the payment again.

```mermaid
stateDiagram-v2
    [*] --> Pending: Send stores the row
    Pending --> Complete: preimage returned
    Pending --> Asking: error or restart
    Asking --> Asking: HTLC still in flight
    Asking --> Complete: lnd says settled
    Asking --> Swap: lnd says no money moved
    Swap --> Complete: swap runtime owns the row
    Swap --> Failed: refused, or the swap failed
```

An error from the payment call decides nothing, because the HTLC may still be
in flight. Only lnd's payment record does. The wallet starts a swap after that
record shows that no money left the channel, so an invoice is never paid from
both.

The swap can take over only while the hub has not registered the payment, for
example because the price moved or the channel is short of money. A hub that has
registered it keeps the payment hash and refuses a swap. The row then fails, no
money has moved, and the sender needs a new invoice.

Without an explicit cap, the fee the user confirmed is the most the channel
payment may cost.

## Channel money in the wallet balance

`GetBalance` reports channel money in its own fields, next to the VTXO balance.
Swaps and on-chain sends select VTXOs, so the VTXO balance must not include it.

| Field | Meaning |
| --- | --- |
| `ark_channel_sat` | What an in-Ark close would return now: the channel VTXO minus the hub's balance and any payment in flight. |
| `ark_channel_spendable_sat` | The part active channels can send now, after lnd's reserve and commitment fee. |
| `ark_channel_incomplete` | A channel could not be read, so the two amounts are too low. |

A sat is counted once as it moves through a channel's life:

```mermaid
flowchart LR
    A["Requested to BackingReady<br/>inputs count as vtxo_pending_sat"]
    B["Activating<br/>ark_channel_sat"]
    C["Active<br/>ark_channel_sat,<br/>part of it spendable"]
    D["Closing in Ark<br/>ark_channel_sat"]
    E["Closed<br/>payout counts as vtxo_balance_sat"]
    F["Going on chain<br/>ark_channel_sat until lnd<br/>resolves the channel"]
    A -->|funding transfer commits| B --> C --> D -->|transfer finalizes| E
    C -->|force close| F
```

The amounts come from lnd's stored commitment, not from a live link. They stay
correct while the hub is offline.

There is one gap. After a close completes, the payout is in neither amount until
the wallet has received its new VTXO, usually a moment later.

## Cooperative settlement

1. The client asks for the hub's payout destination and saves both destinations.
   This first query does not stop either link.
2. The client quiesces its lnd link and proposes the payout from its clean
   commitment. The hub checks its own clean lnd balances, commitment height,
   source, and destination. It saves the exact signed authorization before
   returning it. A lost signing reply is not permission to reopen the link.
3. The client saves the authorization and returns a digest of the two hub
   signatures. The unsigned transaction ID would not prove receipt. Only
   then may the client submit the 3-of-3 spend through the usual OOR flow.
4. The client records the completed OOR and reports its ID. A hub with a
   payout checks the wallet's completed OOR session for its exact output,
   not today's list of spendable VTXOs. A hub without a payout needs the
   authenticated client report. Each endpoint archives its own lnd record.
   No subsequent acknowledgment of local archival is needed.

The operator refuses VTXOs below its minimum. A channel that sent only a few
hundred satoshis leaves the hub with less than that, so the client tops the
hub's payout up to the minimum. The money comes from the backing reserve, the
part of the source VTXO above the Lightning capacity, and never from the
client's channel balance. It is still the client's money: once the hub has its
payout, and before it records the close, `CloseSettled` gets the exact
difference, and a hub that runs a swap server returns it as credit. The client
stores the minimum with the request, so a replay builds the same payout even if
the operator's terms have changed. If the reserve cannot cover the difference,
both sides refuse the close and the channel stays open. The reported balance
does not deduct the difference in advance.

This close unrolls nothing. The wallets retain their replacement VTXOs and
ancestry watches. On a force close, Ark instead materializes the pre-agreed
funding outpoint. lnd's chain arbitrator and sweeper resolve the channel.

## The automatic channel

A user can turn one setting on and let the daemon keep a channel open.
`SetAutomaticChannel` stores the choice and `GetAutomaticChannel` reports the
current state. The setting is off by default, and while it is off the daemon
never opens or closes anything on its own.

Only the setting is stored, in `ark_channel_mode`. Every 15 seconds the manager
reads the wallet's channels and VTXOs, and `planAutoChannel` picks at most one
step. A restart needs no recovery of its own, because the next pass reaches the
same decision.

```mermaid
stateDiagram-v2
    [*] --> Off
    Off --> NeedsBalance: turned on
    NeedsBalance --> WaitingForFunds: deposit seen
    WaitingForFunds --> SettingUp: deposit confirmed
    NeedsBalance --> SettingUp: enough fresh VTXOs
    WaitingForRefresh --> SettingUp: VTXOs refreshed
    SettingUp --> Ready: channel active
    Ready --> Refreshing: near the forced exit, or used up
    Refreshing --> WaitingForRefresh: old VTXO is back in the wallet
    Refreshing --> SettingUp: other VTXOs are fresh
    Ready --> TurningOff: turned off
    TurningOff --> Off: last channel closed
```

| Rule | Value | Why |
|---|---|---|
| Share of the balance | all of it | The user has one balance and does not decide what goes where. |
| Smallest channel | 20,000 sat | Reserves take a fixed share, so a smaller channel can send little. |
| Smallest balance | 21,000 sat | The smallest channel and its 1,000 sat backing fee. |
| Largest channel | operator VTXO maximum less the backing fee | One VTXO funds the channel. The rest stays next to it. |
| Close | 144 blocks before the forced exit | A phone runs in the background only now and then. |
| Life left when opening | 144 blocks before that close | A channel should not close right after it opens. Older VTXOs stay out until they are refreshed. |
| History when opening | room for the opening and the closing transfer | The operator refuses a transfer whose history is too long. |
| Operator key when opening | every VTXO under the channel's own key | Recovery accepts one operator key per channel. After a key rotation, older VTXOs stay out until they are refreshed. |
| Replace a used-up channel | less than a tenth is spendable | Only when the wallet can fund the next one. |
| Retry after a failure | 10 minutes | A hub that refuses is not asked at every pass. |

The setting covers all of the wallet's channels. Once it is on, the manager also
refreshes channels that were opened by hand, and turning it off closes them.

The exit height of a new channel follows from the operator's VTXO exit delay, so
the wallet never opens a channel that it would have to close right away.
The setting is unavailable if the operator's minimum VTXO is above the backing
fee, because that fee has to cover a small hub payout at a close.

Closing early has a cost. The money returns as an ordinary VTXO, and the wallet
refreshes it when the operator's free window opens. Until then there may be no
channel, and sends go through swaps.

The history of a VTXO is every off-chain transaction since the round it came
from, because all of them would go on chain in a unilateral exit. Opening and
closing a channel each add one transfer, and a refresh starts over. The wallet
adds up the history the way the operator does before it opens. If only the
opening fit, the operator would refuse the close and the whole channel would go
on chain. A VTXO whose history is too long stays next to the channel until its
next refresh. The wallet checks again when it reserves the VTXOs, because
another one may have arrived meanwhile.

The transfers that fund and close a channel move the wallet's own money. The
activity feed hides them.

### Sends that need the channel's money

The channel holds the whole balance, so a send that the channel cannot carry has
no other coins to use. That is every on-chain send, and a Lightning payment that
is larger than what the channel can send. The wallet then closes the channel
first. The user sees one balance and one fee, and waits a few seconds longer.

```mermaid
sequenceDiagram
    participant U as User
    participant W as Wallet
    participant M as Channel manager
    participant H as Hub
    U->>W: PrepareSend
    W->>M: ListArkChannelPayouts
    M-->>W: what a close would give back
    W-->>U: amount, fee, total
    U->>W: Send
    W->>M: FreeWalletFunds(amount)
    alt other coins cover it
        M-->>W: go on
    else
        M->>H: close in Ark
        H-->>M: payout VTXO
        M-->>W: go on
    end
    W->>W: swap or on-chain send
    Note over M: a minute later: open the next channel
```

- `ListArkChannelPayouts` only reads. A preview looks at it when the other coins
  are not enough, and for a send of the whole balance.
- `FreeWalletFunds` decides again from the state at that moment, because a
  preview can be minutes old. It waits for a channel that is still opening and
  for a payout that is on its way. It never waits for money that is going on
  chain, because that takes days.
- While the daemon has no manager yet, `FreeWalletFunds` returns `Unavailable` in
  automatic mode. A payment that continues as a swap after a cold start in the
  background then waits for the app.
- The manager then takes no step for a minute. A swap reserves its coins a few
  seconds after it was accepted, and the next channel must not take them first.
- If the hub does not answer within a minute, the send fails and nothing was
  spent. A send that the other coins can pay does not depend on the hub. If an
  open or close hangs, it goes on after ten seconds.

The balance does not dip meanwhile. A payout counts as channel money from the
signed close until its VTXO is in the wallet. In manual mode none of this
happens: a channel that was opened by hand never closes for a send.

## Channels in a mobile app

A mobile app sets `HostDrivenIngress`: mailbox intake stays paused until the app
calls `SetHostForeground(true)`. Channels need the operator, so they follow it.

```mermaid
sequenceDiagram
    participant App
    participant Daemon as waved
    participant Channel as Channel process
    App->>Daemon: start, unlock
    Note over Daemon: intake paused, only recovery on chain
    App->>Daemon: SetHostForeground(true)
    Daemon->>Channel: start once, recover open channels
    Daemon->>Channel: look at the automatic channel now
    App->>Daemon: SetHostForeground(false)
    Note over Channel: open channels stay up, nothing new opens or closes
    Note over App: the system wakes the app in the background
    App->>Daemon: RunWorkWindow
    Daemon->>Channel: close it if its forced exit is near
    App->>Daemon: SetHostForeground(true)
    Daemon->>Channel: look at the automatic channel now, open the next one
```

A channel that is already going on chain does not wait for the foreground. The
daemon restores its unroll jobs and chain watches at every launch, before it
contacts the operator.

The channel holds the whole balance, so it must not depend on the user opening
the app. `RunWorkWindow` and `RunMaintenanceWindow` close a channel that has
reached the last 144 blocks before its forced exit. This also works right after
the system started the app in the background.

- A window reads the plan first, which needs no running channel. If nothing has
  to close, it starts nothing.
- The close runs next to the window's mailbox pump, which brings in the
  operator's answers. The window stops waiting for it when it ends. What is left
  continues in the next window or in the app.
- Once a window or the app started channels, their workers belong to the daemon
  and not to the window. They run until the system suspends the app, as they do
  after the app was shown.
- A window never opens a channel. The balance stays in ordinary VTXOs, which
  background maintenance refreshes, until the app is shown again.
- The wallet registers the payout address before it opens a channel, for 30
  days. It registers again for the next channel, but at most once a day. A
  window refuses the operator's answer to a new registration, so it never asks
  for one. If the registration is missing, for example because the operator
  changed its key, the close waits for the app and the window returns
  `needs_foreground`.

The system decides when an app gets a window, so this is not a guarantee. If no
window and no session comes in that day, the money goes on chain and stays the
user's. `BlocksUntilOnChain` counts down to that point.

## Two boundaries to keep

**Transport.** Ark commands still need authenticated, durable delivery. A
retry of an exact close proposal, signature receipt, or OOR result goes to
the channel FSM, not a second execution journal. An unsigned abort is
different: a delayed duplicate must not abort a later attempt.

A live connection for Lightning frames is a separate transport change.
The current sender promises durable admission; a WebSocket write cannot
satisfy that promise. A replacement could carry ordered binary frames over
an outbound authenticated connection, bind it to one peer, fence its old
connection on resume, and start with lnd's channel reestablishment. Only
then could it replace the per-frame mailbox and ingress receipts. It would
not replace durable Ark commands, lnd's circuit database, or chain watches
while a device sleeps.

**Forwarding.** The swap server reaches its public lnd through RPC. Its
private Ark links share a different in-process lnd switch. The payment
bridge owns the relationship between the two legs, including their hash, nested
deadlines, and settlement after restart. To remove the bridge, the operator
would need to host its public and Ark links in the same switch and circuit
database, with consistent peer identities, channel aliases, fees, and
onion forwarding. That experiment belongs on the operator. It needs no
second switch, public graph, or pathfinder in the client.
