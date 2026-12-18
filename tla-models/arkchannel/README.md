# Ark Channel Protocol Model

`ArkChannel.tla` is a PlusCal model of one Ark channel between the client
endpoint and the hub (the operator's channel peer). The PlusCal algorithm is
in the module's comment block, and the TLA+ translation below it is generated
by the PlusCal translator. Edit the algorithm, then regenerate:

```shell
java -cp "$TLA2TOOLS_JAR" pcal.trans -nocfg tla-models/arkchannel/ArkChannel.tla
```

The model covers the whole channel lifecycle:

1. Promotion: the client registers the promotion with the hub, prepares the
   funding OOR transfer without submitting it, and binds the prepared source
   at both endpoints.
2. Funding: lnd's PSBT flow, the authorized backing signatures, and the
   barrier where both lnd databases hold the pending channel.
3. The OOR commit, which crosses the operator's point of no return (PONR).
4. The recovery-package exchange and activation barrier.
5. Cooperative close: the client requests, the hub signs once and stores
   the authorization, and the client submits the 3-of-3 OOR spend.
6. Force close: the unroller publishes the ancestry and the backing, and
   lnd publishes the commitment.
7. The source watcher, the batch expiry guard, and the client's pre-PONR
   reaper.

Every model step is one durable write, or one remote call that performs one
durable write on the other endpoint. A crash can occur after any step. A
crash loses the call stacks, the resume workers, and lnd's uncommitted
funding reservation; the `ark_channels` rows, lnd's pending and open
channels, the OOR sessions, and the inbound peer mailbox survive.

## Versions

The `Version` constant selects the behavior being checked.

`Current` follows the code as it is. Its notable properties:

- An action that returns an error is retried only by a resume worker, and
  resume workers start at process startup, from the expiry guard, and before
  a commitment publication. A user call that fails leaves its row for the
  next restart.
- The hub learns `OORFinalized`, and both endpoints record `ChannelActive`,
  only on the tail of `finishFunding`, which runs only from
  `NegotiateChannel` while the client row is in `Negotiating`.
- A funding OOR that fails after PONR returns `ErrOORPostPONRFailure` and
  records nothing. The row stays in `BackingReady`.
- A cooperative close OOR that fails replays the same failed session under
  its fixed idempotency key. `CoopCloseSigned` refuses `Materialize`.
- The client keeps both links quiesced after any error from the hub's
  `CompleteCooperativeClose`, including a definitive rejection.
- A resume worker runs `NegotiateCooperativeClose` without the per-channel
  close lock that `RequestCooperativeClose` holds.

`Proposed` is the smallest set of changes under which every property holds:

- A failed action schedules a resume worker (`ClientRetry`, `HubRetry`),
  which retries until the action succeeds.
- `ActivateChannel` on the client re-sends `OORFinalized` to the hub and
  waits for both links, instead of relying on the `finishFunding` frame.
- A post-PONR funding failure records an unknown outcome. The client
  resolves it from the operator's indexer: the channel output exists
  (`OORFinalized`) or it does not (`OORAborted`).
- A failed cooperative close OOR is resolved the same way. If the close
  output exists the client publishes it; otherwise the row falls back to
  materialization.
- A definitive hub rejection before signing aborts the close.
- Every cooperative close path takes the per-channel close lock.
- The hub expires its own `Requested` and `Negotiating` rows after the
  pre-PONR lease. This is safe because the client commits only after the
  hub reached `BackingReady`. The client's reaper expires its own lease
  without first replaying the remote binding, treats a failed hub row as
  cancelled, expires a row whose preparation never started, and aborts a
  prepared OOR session whose row already failed.
- The hub watches its pending channel from `BackingReady`, since a
  published backing proves the funding OOR finalized.

## Configurations

Each version has three configurations. They share every transition and
differ only in the enabled faults:

| Configuration | Faults |
| --- | --- |
| `*Funding.cfg` | Operator rejection before PONR, failure after PONR, a lost hub reply, call deadlines, one crash. |
| `*Close.cfg` | Close OOR failure, hub rejection, a transient local quiesce failure, a lost hub reply, call deadlines, one crash, one close attempt. |
| `*Chain.cfg` | A third-party spend of a source parent, batch expiry, one close attempt. No crash and no call deadline. |

Every configuration sets `HubPayout = FALSE`, so a cooperative close that
pays the hub is not explored.

`Spec` gives weak fairness to both endpoints' workers, the hub's peer lane,
the operator, call deadlines, the wall clock, and restarts. It does not make
batch expiry happen, so its liveness properties ask whether the protocol
resolves without waiting for the batch to expire. `ExpirySpec` adds weak
fairness for expiry and is checked on the `Chain` configurations.

A further set of `Current*.cfg` files enables one fault at a time. They
exist so that each Current gap below keeps its own short counterexample;
with every fault enabled TLC reports whichever violation it reaches first.

## Properties

Each TLC run checks one property. `expected.txt` lists every run and its
expected outcome.

Safety (invariants):

| Property | Meaning |
| --- | --- |
| `TypeOK` | Every variable stays in its domain. |
| `ActivationNeedsRecovery` | No endpoint activates before both recovery packages are installed. |
| `ExitPathAfterPONR` | Once the operator co-signed and the channel output exists, each endpoint holds a durable path to an exit. |
| `CoopForceExclusive` | The cooperative close and the backing never both spend the channel VTXO, and the endpoints never archive the channel differently. |
| `SingleHubAuthorization` | The hub never signs two different cooperative closes. |
| `OORFactsConsistent` | `OORFinalized` and `OORAborted` agree with the operator's outcome. |

Liveness:

| Property | Meaning |
| --- | --- |
| `ChannelSettles` | Both rows eventually stay in `Active`, `OnChain`, `Closed`, or `Failed`. |
| `FinalizedActivates` | Once the funding OOR completed, both endpoints leave `BackingReady` and `Activating`. |
| `CommitGateResolves` | The client never stays in `BackingReady`. |
| `PreparedResolves` | A prepared OOR session is eventually committed or released. |
| `CoopResolves` | Every cooperative close finishes, aborts before signing, or falls back to force close. |
| `ClosePropagates` | Once one endpoint is `Closed`, the other eventually holds no pending or open lnd channel. |
| `ExitInstalled` | Once the channel output exists, the client eventually holds its recovery package or has closed. |

The `Never*` invariants are reachability canaries. Each one forbids an
outcome the model must reach (both endpoints active, a cooperative close, a
force close, a cancellation, a fallback from a signed close), so each run is
expected to be violated.

## Results

Every `Proposed` run holds. The `Current` runs violate one safety property
and six liveness properties; the gaps behind them follow. Traces are TLC
counterexamples with unchanged variables omitted. Each line is the process
that stepped and the variables it changed. A trace that ends in
`Stuttering` stays in its last state forever while every fair process is
disabled.

### Funding: activation depends on one call frame

Configurations: `CurrentClientRestart.cfg` and `CurrentCallDeadline.cfg`,
property `FinalizedActivates`.

```text
24 Operator      vtxo=TRUE, fOOR="completed"
25 ClientCall    cStep="rec1", cOF=TRUE
26 Crash         cStep="idle", cUp=FALSE, crashes=1, cFin=FALSE
27 Restart       cDrive=TRUE, cUp=TRUE
28 ClientResume  cRStep="rec1"
29 ClientResume  cCR=TRUE, cRStep="rec2"
30 ClientResume  cRStep="rec3", hCR=TRUE, hHR=TRUE
31 ClientResume  cPh="Activating", cRStep="act", cHR=TRUE
32 ClientResume  cRStep="ok", cLnd="open", crSt="queued"
33 HubLane       crSt="done"
34 ClientResume  cRStep="idle", cDrive=FALSE
35: Stuttering
```

The client crashes after recording `OORFinalized`. On restart the resume
worker installs both recovery packages and runs `ActivateChannel`, which only
confirms the backing. The hub learns `OORFinalized` only from the tail of
`finishFunding` (`lnruntime/negotiator.go`, the remote `OORFinalized` after
the local `FundingFinalized`), and `NegotiateChannel` reaches that tail only
while the client row is `Negotiating`. Both endpoints record `ChannelActive`
only in `waitForChannelActive`, on the same frame. The client stays in
`Activating` and the hub in `BackingReady` with a pending lnd channel. The
same state follows when the user's `PromoteVTXO` call returns at its deadline
while the commit is in flight (`CurrentCallDeadline.cfg`: step 25 is
`Deadline cStep="idle"`), since nothing resumes the row until the next
restart, and the restart then takes the path above.

Under `ExpirySpec` the client escapes at batch expiry through the expiry
guard, but the hub cannot: without `OORFinalized` it neither protects the
source nor watches its pending lnd channel (`needsSourceExpiryProtection`
and `shouldWatchOnChain`), so `ClosePropagates` fails as well.

Classification: production liveness bug. Proposed: `ActivateChannel`
re-sends `OORFinalized` and waits for both links, and a failed action
schedules a resume worker.

### Funding: post-PONR OOR failure

Configuration: `CurrentPostPONR.cfg`, invariant `ExitPathAfterPONR` and
property `CommitGateResolves`.

```text
21 ClientCall    cStep="commitWait", fOOR="submitted"
22 Operator      fOOR="cosigned"
23 Operator      vtxo=TRUE, fOOR="failedPost"
```

A session that fails after the operator co-signed the checkpoints
(`oor/transitions.go`, `failsBeforePONR`) maps to `ErrOORPostPONRFailure`
in `terminalResult` (`arkchannel/oorbridge/controller.go`). No channel event
is recorded, so the row stays in `BackingReady` and every replay returns the
same error. If the operator did finalize (the failure happened while the
client updated its own VTXO set), the channel output exists but no endpoint
can build a recovery package: `PrepareRecovery` needs `OORFinalized`. The
client's funds then sit in a channel VTXO that neither endpoint can unroll,
until the operator resolves the session or the batch expires. The error's
own comment names this as a state left for explicit intervention.

Classification: safety gap by design (no automatic exit after a post-PONR
failure). Proposed: record the unknown outcome and resolve it from the
operator's indexer into `OORFinalized` or `OORAborted`.

### Promotion: the reaper races `PromoteVTXO`

Configuration: `CurrentNoFault.cfg`, property `PreparedResolves`.

```text
2 ClientCall    cStep="local", hPh="Requested"
3 Clock         preExpired=TRUE
4 ClientCall    cPh="Requested", cStep="prep"
5 ClientCall    cPrep=TRUE, cStep="oorprep"
6 ClientReaper  cPh="Failed"
7 ClientCall    cStep="bindHub", fOOR="prepared"
8 ClientCall    hSrc=TRUE, cStep="bindLocal", hPh="Negotiating"
9 ClientCall    cStep="idle"
10: Stuttering
```

`PromoteVTXO` records `OORPreparationStarted` before it asks the OOR actor to
prepare the transfer. If the pre-PONR lease elapses in between (a suspended
client process is enough), the reaper's lookup finds no session and records
`ExpirePrePONR{PreparationAbsent}`, which fails the row. The preparation
then succeeds anyway, the hub binds the source, and the local bind is
refused from `Failed`. The prepared session keeps its inputs reserved and
the hub row stays in `Negotiating`; nothing on either side expires them.
Two related leaks have the same shape: a crash between the local
`RegisterPromotion` and `StartOORPreparation` leaves a `Requested` row that
the reaper skips (`waved/ark_channel_expiry.go`, the
`OORPreparationStarted` check), and the hub has no pre-PONR expiry for its
own `Requested` or `Negotiating` rows.

Classification: production bug, low likelihood. Proposed: the reaper aborts
a prepared session whose row failed and expires unprepared rows, and the hub
expires its own pre-PONR rows.

### Cooperative close: hub rejection keeps both links quiesced

Configuration: `CurrentHubReject.cfg`, property `CoopResolves`.

```text
39 ClientCall    cPh="CoopClosing", cStep="coopQ", cReq=1
40 ClientCall    cStep="coopComplete"
41 ClientCall    cStep="idle", hReq=1, hPh="CoopClosing"
42: Stuttering
```

`NegotiateCooperativeClose` returns any error from the hub's
`CompleteCooperativeClose` without aborting, because the hub may have signed
before its reply was lost (`lnruntime/cooperative_close.go`). A definitive
rejection before signing is treated the same way, so both rows stay in
`CoopClosing` with quiesced links until a restart replays the request, which
the hub rejects again.

Classification: production liveness bug. Proposed: a definitive rejection
before signing aborts the close.

### Cooperative close: a failed close OOR has no exit

Configuration: `CurrentCloseOOR.cfg`, property `CoopResolves`.

```text
44 ClientCall    cPh="CoopCloseSigned", cStep="coopSettle"
45 ClientCall    cStep="coopWait", kOOR="submitted"
46 Operator      kOOR="failedPre"
47 ClientCall    cStep="idle"
48: Stuttering
```

`SettleCooperativeClose` uses the fixed idempotency key
`ark-channel-close:<id>`, so every replay finds the same failed session and
`waitForOORCompletion` returns the same error. `Materialize` refuses
`CoopCloseSigned` (`arkchannel/state.go`, "cannot materialize channel"), and
the hub waits in `CoopCloseSigned`. Only the expiry guard or a source spend
moves the rows.

Classification: production liveness bug. Proposed: resolve the failed close
from the operator's indexer; publish if the close output exists, otherwise
fall back to materialization.

### Cooperative close: an unlocked resume races the user's request

Configuration: `CurrentCloseRace.cfg`, property `CoopResolves`.

```text
37 Crash         cStep="idle", cUp=FALSE, crashes=1
38 Restart       cDrive=TRUE, cUp=TRUE
39 Env           cStep="coopReq", coops=1
40 ClientCall    cPh="CoopClosing", cStep="coopQ", cReq=1
41 ClientResume  cRStep="coopQ"
42 ClientCall    cStep="coopComplete"
43 ClientResume  cRStep="coopAbort", localFailed=TRUE
44 ClientResume  cRStep="coopAbort2"
45 ClientCall    cStep="coopSigned", hSig=1, hubSigned={1}, hReq=1, hPh="CoopClosing"
46 ClientResume  cPh="Active", cRStep="ok", cReq=0
47 ClientResume  cRStep="idle", cDrive=FALSE
48 ClientCall    cStep="idle"
49: Stuttering
```

`RequestCooperativeClose` holds the per-channel close lock while it runs the
close action, but a resume worker runs the same `NegotiateCooperativeClose`
without the lock. Here the startup resume worker reads the row after the
user's request moved it to `CoopClosing`, fails its own quiesce, and aborts
the close at the hub (not yet signed) and locally. The user's call then
reaches the hub, which records the request again and signs. The client is
back in `Active` with no signature; the hub holds a signed authorization
with its link quiesced and refuses to abort it.

Classification: production race, low likelihood (it needs a resume worker
for the channel at the moment the request lands). Proposed: every close
path takes the per-channel lock.

### Chain: a source spend before the hub learns `OORFinalized`

Configuration: `CurrentSourceSpend.cfg`, property `ClosePropagates`.

```text
26 ClientCall    cStep="rec1", cOF=TRUE
27 ClientCall    cCR=TRUE, cStep="rec2"
28 ClientWatch   cConf=TRUE, cPh="Materializing", cDrive=TRUE
29 ClientCall    cStep="rec3", hCR=TRUE, hHR=TRUE
30 ClientCall    cHR=TRUE, cStep="idle", cFin=FALSE
31 ClientResume  cRStep="mat1"
32 ClientResume  cRStep="mat2", unrolled=TRUE, cLnd="open"
33 ClientResume  chanSpend="backing", cPh="OnChain", cRStep="fc"
34 ClientResume  cRStep="ok", commitPub=TRUE
35 ClientWatch   cPh="Closed", cKind="force", cLnd="closed"
36 ClientResume  cRStep="idle", cDrive=FALSE
37: Stuttering
```

A third party spends a source parent while the client installs recovery.
The client's watcher moves it to `Materializing`, and it publishes the
backing and its commitment. The hub never received `OORFinalized`, so its
row stays in `BackingReady`, which lnd does not watch on chain, and its lnd
keeps a pending channel whose funding output is already spent. The hub has
no balance at stake before activation, so this is a resource leak.

Classification: production liveness bug (hub-side leak). Proposed: the hub
watches its pending channel from `BackingReady` once its backing is
installed, since a published backing proves the OOR finalized.

### Properties that hold in Current

`ActivationNeedsRecovery`, `CoopForceExclusive`, `SingleHubAuthorization`,
and `OORFactsConsistent` hold in every Current configuration. In
particular, the hub signs at most one close per channel: it replays a stored
authorization and refuses to abort once signed.

## Action map

Model steps are named by the variable they drive. The client's call stack
(`cStep`), its resume worker (`cRStep`), and its reaper (`cXStep`) run the
same steps, because all three run the same `arkchannel.Service` action
handlers.

| Model step | Go code |
| --- | --- |
| `reg`, `local`, `prep` | `ClientArkChannelController.PromoteVTXO`: remote `RegisterPromotion`, `Service.RegisterPromotion`, `Service.StartOORPreparation` |
| `oorprep` | `Server.prepareArkChannelOOR` and `oorbridge` `PrepareChannel` (a `PrepareOnly` transfer) |
| `bindHub`, `bindLocal` | remote `BindPreparedOOR` (hub `BindVTXO`), local `Service.BindPreparedOOR` |
| `neg` | `ChannelNegotiator.NegotiateChannel`, including the lost-reservation `Fail` and `FundingRuntime.OpenChannel` |
| `auth`, `sign`, `instHub`, `instLocal` | `submitFunding`: backing authorization, `PeerRPCServer.syncFundingSignBacking`, `syncFundingInstallBacking`, local `InstallBacking` |
| `fcSend`, `waitFS` | lnd sends `funding_created` and stores the pending channel after `funding_signed` |
| `fin1`, `fin2` | `waitForFundingFinalized` (hub `GetChannelState` records `FundingFinalized`) |
| `fin3`, `fin4` | `finishFunding`: remote `FundingFinalized{Client}`, local `FundingFinalized{Hub}` with `CommitOOR` inline |
| `commit`, `commitWait` | `oorbridge.Controller.CommitPreparedOOR`, `waitForTerminal`, `terminalResult`, `applyTerminalResult` |
| `resolve` | Proposed only: resolve a post-PONR failure from the operator's indexer |
| `rec1`, `rec2`, `rec3` | `ChannelNegotiator.PrepareChannelRecovery`: export and install locally, `syncFundingInstallRecovery` at the hub, local `RecoveryPackageInstalled{Hub}` |
| `act` | `ActivateChannel` action: `ConfirmBacking` |
| `fin5` | `finishFunding`: remote `OORFinalized` |
| `fin6`, `fin7` | `waitForChannelActive` |
| `abort` | `AbortOOR` action, `Controller.AbortPreparedOOR` |
| `cancel1`, `cancel2`, `cancel3` | `ChannelNegotiator.CancelChannel`: `cancelBacking`, remote `OORAborted`, `FundingCanceled` |
| `mat1`, `mat2`, `fc` | `PublishChannel` action: `ConfirmBacking`, `HandoffChannel`, `MaterializeChannel`, `BackingPublished`; then `ForceCloseChannel` |
| `coopReq` | `ClientCooperativeCloseProcess.RequestCooperativeClose` |
| `coopQ`, `coopAbort`, `coopAbort2` | `NegotiateCooperativeClose` quiesce; `abort` with the hub's `AbortCooperativeClose` |
| `coopComplete` | hub `HubCooperativeCloseProcess.CompleteCooperativeClose` |
| `coopSigned`, `coopConfirm`, `coopReady` | local `CooperativeCloseSigned`, hub `ConfirmCooperativeClose`, local `CooperativeCloseReady` |
| `coopSettle`, `coopWait`, `coopPub` | `publishAndFinalize`: `Controller.SettleCooperativeClose`, `waitForOORCompletion`, `CooperativeClosePublished` |
| `coopNotify`, `coopFin` | hub `HandlePublishCooperativeClose` and `resumeSettlement`; `finalizePublishedClose` |
| `hact`, `hcancel`, `hmat1`, `hmat2`, `hfc` | hub `ActivateChannel`, `NativeFundingEndpoint.CancelChannel`, `PublishChannel`, `ForceCloseChannel` |
| `hsettle`, `hfinal` | hub `PublishCooperativeClose` (resume) and `FinalizeCooperativeClose` |

| Model process | Go code |
| --- | --- |
| `ClientResume`, `HubResume` | `Endpoint.StartResume`, `resumeChannel`, `Service.ResumeChannelAction` |
| `ClientReaper` | `ClientArkChannelController.maintainPrePONRChannel` |
| `ClientWatch`, `HubWatch` | the source watch (`SourceSpent`), `protectExpiringSources`, `watchExpiringPayout`, and lnd's chain arbitrator (`BackingObserved`, `ChannelClosed`) |
| `HubLane` | `peerMessageIngressBehavior.Receive`, `Runtime.missingFundingReservation`, `parkPeerMessageRetryPolicy` |
| `Operator` | the OOR session actor and `failsBeforePONR` |
| `Crash`, `Restart` | process exit; startup `Service.Resume` through `StartResume` |
| `ClientRetry`, `HubRetry` | Proposed only |

## Abstractions

- One channel, so cross-channel startup isolation is out of scope.
- A remote call is atomic at the hub. A lost reply is modeled only where the
  caller's recovery depends on it (`fin5`, `coopComplete`).
- A crash during a peer message's dispatch redelivers the message after its
  lease. Without a live reservation, `funding_created` is retried until the
  hub row is terminal; the model does not distinguish a blocked lane from
  one that is retrying.
- The pre-PONR lease is one shared boolean that may elapse at any time.
- The model does not track balances. The hub has no balance before
  activation.

## Running

```shell
./tla-models/scripts/check.sh
```

The full suite is about one hundred TLC runs. With `TLC_WORKERS=6` it takes
about ten minutes on a 16-core laptop; one worker takes several times
longer.
