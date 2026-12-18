----------------------------- MODULE ArkChannel -----------------------------
(***************************************************************************)
(* Two-endpoint Ark channel protocol: promotion of a client VTXO into a    *)
(* channel-policy VTXO through a prepared OOR transfer, the lnd funding    *)
(* barrier, the OOR point of no return (PONR), the recovery-package        *)
(* barrier, activation, cooperative close through a 3-of-3 OOR spend, and *)
(* force close through materialization of the backing transaction.         *)
(*                                                                         *)
(* One channel, one client endpoint, one hub endpoint, the Ark operator,  *)
(* and the chain. Every action is one durable write (or one atomic        *)
(* remote call that performs one durable write on the other endpoint), so *)
(* a crash can interleave after any durable write. Volatile state (call    *)
(* stacks, resume workers, lnd funding reservations) is lost on crash.     *)
(*                                                                         *)
(* The Version constant selects the code behavior being modeled:           *)
(*                                                                         *)
(*   Current   the behavior at commit 2c483cfd.                            *)
(*   Proposed  the smallest set of changes that restores liveness.         *)
(*                                                                         *)
(* See README.md for the action to Go function mapping.                    *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS Version,      \* "Current" or "Proposed".
          Faults,       \* Enabled environment faults, see FaultNames.
          Crashable,    \* Endpoints that may crash: subset of {"client", "hub"}.
          MaxCrashes,   \* Total crash budget across both endpoints.
          MaxCoop,      \* Cooperative close attempts the user may start.
          HubPayout     \* Whether the cooperative close pays the hub.

FaultNames == {
    "PrePONRFail",      \* The operator rejects the funding OOR before PONR.
    "PostPONRFail",     \* The funding OOR fails after the operator co-signed.
    "CoopOORFail",      \* The cooperative close OOR fails (either side of PONR).
    "HubRejectsClose",  \* The hub definitively rejects a close proposal.
    "LocalCloseFail",   \* The client's local quiesce fails before signing.
    "LostReply",        \* A hub reply is lost after the hub applied it.
    "ThirdPartySpend",  \* A third party confirms a spend of a source parent.
    "Expiry",           \* The source batch reaches its expiry guard height.
    "CallTimeout"       \* A blocked user call returns at its deadline.
}

ASSUME Version \in {"Current", "Proposed"}
ASSUME Faults \subseteq FaultNames
ASSUME Crashable \subseteq {"client", "hub"}
ASSUME MaxCrashes \in Nat /\ MaxCoop \in Nat
ASSUME HubPayout \in BOOLEAN

(* --algorithm ArkChannel {

variables
    \* Client ark_channels row. Durable.
    cPh = "None",           \* Snapshot.Phase ("None" = no row yet).
    cPrep = FALSE,          \* OORPreparationStarted.
    cSrc = FALSE,           \* Source binding (BindVTXO).
    cAuth = FALSE,          \* authorized_backing_txid side column.
    cBk = FALSE,            \* Backing (BackingSigned).
    cCF = FALSE,            \* ClientFinalized.
    cHF = FALSE,            \* HubFinalized.
    cOF = FALSE,            \* OORFinalized.
    cOA = FALSE,            \* OORAborted.
    cCR = FALSE,            \* ClientRecoveryReady (local package installed).
    cHR = FALSE,            \* HubRecoveryReady (peer acknowledgement).
    cConf = FALSE,          \* SourceConflict.
    cUnk = FALSE,           \* Proposed: post-PONR outcome unknown.
    cReq = 0,               \* CooperativeCloseRequest (attempt number).
    cSig = 0,               \* CooperativeClose (hub authorization stored).
    cLnd = "none",          \* Client lnd: none, flow, sent, pending, open, closed.
    cKind = "none",         \* How the client archived lnd: none, coop, force.

    \* Client volatile state.
    cUp = TRUE,
    cStep = "reg",          \* User call stack (PromoteVTXO, close request).
    cFin = FALSE,           \* finishFunding frame is on the call stack.
    cRStep = "idle",        \* Resume worker or watcher-driven execution.
    cRFin = FALSE,
    cXStep = "idle",        \* The reaper's synchronous ResumeChannelAction.
    cXFin = FALSE,
    cDrive = FALSE,         \* A resume worker is running for the channel.
    cAgain = FALSE,         \* StartResume coalesced while a worker ran.

    \* Hub ark_channels row. Durable.
    hPh = "None",
    hSrc = FALSE,
    hAuth = FALSE,
    hBk = FALSE,
    hCF = FALSE,
    hHF = FALSE,
    hOF = FALSE,
    hOA = FALSE,
    hCR = FALSE,
    hHR = FALSE,
    hConf = FALSE,
    hReq = 0,
    hSig = 0,
    hLnd = "none",          \* Hub lnd: none, rsv, pending, open, closed.
    hKind = "none",

    \* Hub volatile state.
    hUp = TRUE,
    hRStep = "idle",
    hDrive = FALSE,
    hAgain = FALSE,

    \* Peer frames. The mailbox and dispatch receipts are durable.
    fcSt = "none",          \* funding_created: none, queued, dispatching, done.
    crSt = "none",          \* client channel_ready at the hub: none, queued, done.
    fsRecv = FALSE,         \* funding_signed reached the client.
    hrRecv = FALSE,         \* hub channel_ready reached the client.

    \* Ark operator.
    fOOR = "none",          \* Funding OOR: none, prepared, submitted, cosigned,
                            \* completed, failedPre, failedPost.
    vtxo = FALSE,           \* The channel-policy VTXO exists.
    kOOR = "none",          \* Cooperative close OOR, same states.
    kFinal = FALSE,         \* The operator finalized the 3-of-3 close spend.

    \* Chain.
    unrolled = FALSE,       \* Channel VTXO ancestry published on chain.
    srcSpent = FALSE,       \* An on-path source parent was spent on chain.
    chanSpend = "none",     \* Spender of the on-chain channel VTXO: none,
                            \* backing, checkpoint.
    commitPub = FALSE,      \* An lnd commitment transaction was published.
    expiring = FALSE,       \* Tip reached the source expiry guard height.
    preExpired = FALSE,     \* The client pre-PONR lease elapsed.

    \* Bounds and history.
    crashes = 0,
    coops = 0,
    localFailed = FALSE,
    hubSigned = {};         \* Every close proposal the hub ever signed.

define {
    Proposed == Version = "Proposed"

    NonTerminal(ph) == ph \notin {"None", "Closed", "Failed"}

    CReady == cBk /\ cCF /\ cHF
    HReady == hBk /\ hCF /\ hHF
    CRecAvail == cCR \/ cHR
    HRecAvail == hCR \/ hHR

    \* Phases from which SourceSpent and SourceExpiring materialize.
    ProtectPhases == {"BackingReady", "Activating", "Active", "CoopClosing",
                      "CoopCloseSigned"}

    \* Phases in which SourceSpent is accepted without changing phase.
    SpentKeepPhases == {"Materializing", "OnChain", "CoopClosePublished",
                        "Closed"}

    \* Phases in which lnd owns the chain watch (shouldWatchOnChain) and in
    \* which BackingObserved is accepted (applyBackingObserved).
    ObservePhases == {"Activating", "Active", "Materializing", "OnChain",
                      "CoopClosing", "CoopCloseSigned"}

    \* Remote calls that fail when the hub is down.
    RemoteSteps == {"reg", "bindHub", "neg", "sign", "instHub", "fin2",
                    "fin3", "rec2", "fin5", "fin6", "cancel2", "coopReq",
                    "coopComplete", "coopConfirm", "coopNotify",
                    "coopAbort"}

    \* Steps in which the user call blocks waiting on another party.
    WaitSteps == {"waitFS", "fin2", "commitWait", "fin6", "fin7",
                  "coopWait", "coopNotify", "mat2"}

    \* Client steps of NegotiateCooperativeClose and its settlement.
    CoopSteps == {"coopReq", "coopQ", "coopComplete", "coopSigned",
                  "coopConfirm", "coopReady", "coopSettle", "coopWait",
                  "coopPub", "coopNotify", "coopFin", "coopAbort",
                  "coopAbort2"}

    \* Current: RequestCooperativeClose holds the per-channel close lock,
    \* but a resume worker runs NegotiateCooperativeClose without it.
    \* Proposed: every close path takes the lock.
    CoopLockFree(other) == ~Proposed \/ other \notin CoopSteps

    \* CEntry is the first step of the client's PendingAction.
    CEntry ==
        IF cPh = "Negotiating" THEN "neg"
        ELSE IF cPh = "BackingReady" /\ cUnk THEN "resolve"
        ELSE IF cPh = "BackingReady" /\ cOF THEN "rec1"
        ELSE IF cPh = "BackingReady" THEN "commit"
        ELSE IF cPh = "Activating" THEN "act"
        ELSE IF cPh = "Cancelling" /\ cSrc /\ ~cOA THEN "abort"
        ELSE IF cPh = "Cancelling" /\ cOA THEN "cancel1"
        ELSE IF cPh = "Materializing" THEN "mat1"
        ELSE IF cPh = "OnChain" /\ cConf THEN "fc"
        ELSE IF cPh = "CoopClosing" THEN "coopQ"
        ELSE IF cPh = "CoopCloseSigned" THEN "coopSettle"
        ELSE IF cPh = "CoopClosePublished" THEN "coopNotify"
        ELSE "ok"

    \* HEntry is the first step of the hub's PendingAction. The hub's
    \* NegotiateFunding, CommitOOR, AbortOOR and PrepareRecovery handlers
    \* are no-ops, so those phases have no hub step.
    HEntry ==
        IF hPh = "Activating" THEN "hact"
        ELSE IF hPh = "Cancelling" /\ hOA THEN "hcancel"
        ELSE IF hPh = "Materializing" THEN "hmat1"
        ELSE IF hPh = "OnChain" /\ hConf THEN "hfc"
        ELSE IF hPh = "CoopCloseSigned" THEN "hsettle"
        ELSE IF hPh = "CoopClosePublished" THEN "hfinal"
        ELSE "ok"

    \* The funding OOR left the operator with a co-signed checkpoint.
    PONRCrossed == fOOR \in {"cosigned", "completed", "failedPost"}

    \* The client's durable state carries a deterministic path to a recovery
    \* package: the package is installed, or the OOR actor holds a completed
    \* session that the CommitOOR replay maps to OORFinalized, or (Proposed)
    \* a post-PONR failure that the operator's indexer resolves.
    ClientExitPath ==
        \/ cCR
        \/ cKind # "none"
        \/ fOOR = "completed"
        \/ Proposed /\ fOOR = "failedPost"

    \* The hub has funds at stake only after activation; the client funds
    \* the whole capacity and the initial non-funder balance is zero.
    HubExitPath ==
        \/ hHR
        \/ hKind # "none"
        \/ hPh \notin {"Active", "CoopClosing", "CoopCloseSigned",
                       "CoopClosePublished"}
}

\* ClientStep runs one durable step of a client action on the call stack
\* named by st, with fin marking a finishFunding frame on that stack. The
\* user call stack and the resume worker share these steps because both run
\* the same Service action handlers. A step that returns an error sets st
\* to "idle"; a step that completes the action sets it to "ok".
macro ClientStep(st, fin) {
    either {
        \* PromoteVTXO: remote RegisterPromotion (hub Coordinator.Request).
        await cUp /\ st = "reg" /\ hUp;
        hPh := IF hPh = "None" THEN "Requested" ELSE hPh;
        st := "local";
    } or {
        \* PromoteVTXO: local Service.RegisterPromotion.
        await cUp /\ st = "local";
        cPh := IF cPh = "None" THEN "Requested" ELSE cPh;
        st := "prep";
    } or {
        \* PromoteVTXO: Service.StartOORPreparation.
        await cUp /\ st = "prep";
        if (cPh = "Requested") {
            cPrep := TRUE;
            st := "oorprep";
        } else {
            st := "idle";
        };
    } or {
        \* PromoteVTXO: PrepareOOR. The OOR actor reserves the inputs under
        \* the channel idempotency key without checking channel state.
        await cUp /\ st = "oorprep";
        fOOR := IF fOOR = "none" THEN "prepared" ELSE fOOR;
        st := "bindHub";
    } or {
        \* PromoteVTXO: remote BindPreparedOOR (hub BindVTXO).
        await cUp /\ st = "bindHub" /\ hUp;
        hSrc := TRUE;
        hPh := IF hPh = "Requested" THEN "Negotiating" ELSE hPh;
        st := "bindLocal";
    } or {
        \* PromoteVTXO: local BindPreparedOOR, then NegotiateFunding inline.
        await cUp /\ st = "bindLocal";
        if (cPh \in {"Requested", "Negotiating", "Cancelling"}) {
            cSrc := TRUE;
            cPh := IF cPh = "Requested" THEN "Negotiating" ELSE cPh;
            st := "neg";
            fin := TRUE;
        } else {
            \* applyBinding refuses a Failed row.
            st := "idle";
        };
    } or {
        \* ChannelNegotiator.NegotiateChannel entry.
        await cUp /\ st = "neg";
        if (cPh # "Negotiating") {
            st := "idle" || fin := FALSE;
        } else if (cBk /\ cLnd = "pending") {
            st := "fin1";
        } else if (cBk /\ cCF) {
            st := "idle" || fin := FALSE;
        } else if (cLnd \notin {"flow", "sent"} /\ cAuth) {
            \* Lost native funding reservation: Fail, then AbortOOR inline.
            cPh := "Cancelling" || st := "abort" || fin := FALSE;
        } else if (cLnd = "sent") {
            st := "waitFS";
        } else if (cLnd = "flow") {
            st := "auth";
        } else {
            \* FundingRuntime.OpenChannel: open and accept exchanged.
            await hUp;
            cLnd := "flow";
            hLnd := IF hLnd = "none" THEN "rsv" ELSE hLnd;
            st := "auth";
        };
    } or {
        \* AuthorizeFundingBacking and SignAuthorizedBacking (local).
        await cUp /\ st = "auth";
        if (cPh = "Negotiating") {
            cAuth := TRUE;
            st := "sign";
        } else {
            st := "idle" || fin := FALSE;
        };
    } or {
        \* Remote SignBacking: the hub re-verifies its live reservation.
        await cUp /\ st = "sign" /\ hUp;
        if (hPh = "Negotiating" /\ hLnd = "rsv") {
            hAuth := TRUE;
            st := "instHub";
        } else {
            st := "idle" || fin := FALSE;
        };
    } or {
        \* Remote InstallBacking (hub BackingSigned).
        await cUp /\ st = "instHub" /\ hUp;
        if (hPh = "Negotiating" /\ hAuth) {
            hBk := TRUE;
            st := "instLocal";
        } else {
            st := "idle" || fin := FALSE;
        };
    } or {
        \* Local InstallBacking (client BackingSigned).
        await cUp /\ st = "instLocal";
        if (cPh = "Negotiating") {
            cBk := TRUE;
            st := "fcSend";
        } else {
            st := "idle" || fin := FALSE;
        };
    } or {
        \* FundingRuntime.FinalizeBacking: lnd sends funding_created.
        await cUp /\ st = "fcSend" /\ cLnd = "flow";
        cLnd := "sent";
        fcSt := IF fcSt = "none" THEN "queued" ELSE fcSt;
        st := "waitFS";
    } or {
        \* funding_signed arrives: the client's lnd stores the pending channel.
        await cUp /\ st = "waitFS" /\ (fsRecv \/ cLnd # "sent");
        if (cLnd = "sent") {
            cLnd := "pending" || st := "fin1";
        } else {
            \* cancelBacking closed the flow under the waiting call.
            st := "idle" || fin := FALSE;
        };
    } or {
        \* waitForFundingFinalized, local half: record ClientFinalized.
        await cUp /\ st = "fin1" /\ cLnd = "pending";
        if (cPh \in {"Cancelling", "Failed"}) {
            st := "idle" || fin := FALSE;
        } else {
            cCF := TRUE;
            st := "fin2";
        };
    } or {
        \* waitForFundingFinalized, remote half: the hub records HubFinalized
        \* once its lnd holds the pending channel (polled).
        await cUp /\ st = "fin2" /\ hUp /\ hLnd = "pending";
        if (hPh \in {"Cancelling", "Failed"}) {
            st := "idle" || fin := FALSE;
        } else {
            hHF := TRUE;
            st := "fin3";
        };
    } or {
        \* finishFunding: remote FundingFinalized{Client}; hub may advance.
        await cUp /\ st = "fin3" /\ hUp;
        if (hPh \in {"Cancelling", "Failed"}) {
            st := "idle" || fin := FALSE;
        } else {
            hCF := TRUE;
            hPh := IF hPh = "Negotiating" /\ hBk /\ hHF
                   THEN "BackingReady" ELSE hPh;
            st := "fin4";
        };
    } or {
        \* finishFunding: local FundingFinalized{Hub}. advance reaches
        \* BackingReady and executes CommitOOR inline.
        await cUp /\ st = "fin4";
        if (cPh \in {"Cancelling", "Failed"}) {
            st := "idle" || fin := FALSE;
        } else if (cPh = "Negotiating" /\ cBk /\ cCF) {
            cHF := TRUE || cPh := "BackingReady" || st := "commit";
        } else {
            \* No phase change, so no action; OORFinalized is false.
            cHF := TRUE || st := "idle" || fin := FALSE;
        };
    } or {
        \* oorbridge CommitPreparedOOR: re-check source admissibility, then
        \* CommitPreparedEvent. An inadmissible source aborts instead.
        await cUp /\ st = "commit";
        if (cPh # "BackingReady" \/ cOF) {
            st := "idle" || fin := FALSE;
        } else if (fOOR = "prepared") {
            fOOR := IF expiring THEN "failedPre" ELSE "submitted";
            st := "commitWait";
        } else {
            st := "commitWait";
        };
    } or {
        \* waitForTerminal and applyTerminalResult.
        await cUp /\ st = "commitWait" /\
              fOOR \in {"completed", "failedPre", "failedPost"};
        if (cPh # "BackingReady") {
            st := "idle" || fin := FALSE;
        } else if (fOOR = "completed") {
            \* OORFinalized; PrepareRecovery executes inline.
            cOF := TRUE || st := "rec1";
        } else if (fOOR = "failedPre") {
            \* OORAborted; CancelFunding executes inline.
            cOA := TRUE || cPh := "Cancelling" || st := "cancel1";
        } else if (Proposed) {
            \* Proposed: persist the unknown outcome and stop replaying.
            cUnk := TRUE || st := "resolve";
        } else {
            \* Current: ErrOORPostPONRFailure, no channel event.
            st := "idle" || fin := FALSE;
        };
    } or {
        \* Proposed: resolve a post-PONR failure from the operator indexer.
        await cUp /\ st = "resolve" /\ Proposed;
        if (cPh # "BackingReady" \/ ~cUnk) {
            st := "idle" || fin := FALSE;
        } else if (vtxo) {
            cOF := TRUE || cUnk := FALSE || st := "rec1";
        } else {
            cOA := TRUE || cUnk := FALSE || cPh := "Cancelling" ||
                st := "cancel1";
        };
    } or {
        \* PrepareChannelRecovery: export, install locally, record.
        await cUp /\ st = "rec1";
        if (cPh = "BackingReady" /\ cOF) {
            cCR := TRUE;
            st := "rec2";
        } else {
            st := "idle" || fin := FALSE;
        };
    } or {
        \* Remote RecoveryPackageInstalled{Client} and InstallRecoveryPackage.
        await cUp /\ st = "rec2" /\ hUp;
        if (HReady /\ ~hOA /\ hPh \notin {"Cancelling", "Failed"}) {
            hCR := TRUE;
            hHR := TRUE;
            if (hPh = "BackingReady" /\ hOF) {
                hPh := "Activating";
                if (hRStep = "idle") { hDrive := TRUE }
                else { hAgain := TRUE };
            };
            st := "rec3";
        } else {
            st := "idle" || fin := FALSE;
        };
    } or {
        \* Local RecoveryPackageInstalled{Hub}; ActivateChannel inline.
        await cUp /\ st = "rec3";
        cHR := TRUE;
        if (cPh = "BackingReady" /\ cOF /\ cCR) {
            cPh := "Activating" || st := "act";
        } else {
            st := "idle" || fin := FALSE;
        };
    } or {
        \* ActivateChannel: ConfirmBacking (virtual confirmation). lnd opens
        \* the channel and queues channel_ready to the hub.
        await cUp /\ st = "act";
        if (cPh # "Activating") {
            st := "idle" || fin := FALSE;
        } else {
            cLnd := IF cLnd = "pending" THEN "open" ELSE cLnd;
            crSt := IF crSt = "none" THEN "queued" ELSE crSt;
            \* Current: only a finishFunding frame continues to tell the
            \* hub. Proposed: ActivateChannel replays the hub barrier.
            st := IF fin \/ Proposed THEN "fin5" ELSE "ok";
        };
    } or {
        \* finishFunding: remote OORFinalized (hub ActivateChannel inline).
        await cUp /\ st = "fin5" /\ hUp;
        if (hOF) {
            st := "fin6";
        } else if (hPh = "BackingReady" /\ HReady) {
            hOF := TRUE;
            if (hCR /\ hHR) {
                hPh := "Activating";
                if (hRStep = "idle") { hDrive := TRUE }
                else { hAgain := TRUE };
            };
            if ("LostReply" \in Faults) {
                either { st := "fin6" } or { st := "idle" || fin := FALSE };
            } else {
                st := "fin6";
            };
        } else {
            st := "idle" || fin := FALSE;
        };
    } or {
        \* waitForChannelActive, remote half: the hub link is eligible once
        \* its lnd is open and it processed the client's channel_ready.
        await cUp /\ st = "fin6" /\ hUp /\ hLnd = "open" /\ crSt = "done";
        hPh := IF hPh = "Activating" THEN "Active" ELSE hPh;
        st := "fin7";
    } or {
        \* waitForChannelActive, local half: record ChannelActive.
        await cUp /\ st = "fin7" /\ cLnd = "open" /\ hrRecv;
        cPh := IF cPh = "Activating" THEN "Active" ELSE cPh;
        st := "ok" || fin := FALSE;
    } or {
        \* AbortOOR (funder only): abort a prepared session or observe it.
        await cUp /\ st = "abort" /\ fOOR \notin {"submitted", "cosigned"};
        if (cPh # "Cancelling" \/ cOA) {
            st := "idle" || fin := FALSE;
        } else if (fOOR \in {"prepared", "failedPre"}) {
            fOOR := "failedPre" || cOA := TRUE || st := "cancel1";
        } else {
            \* A commit that won (or failed after PONR) cannot be aborted.
            st := "idle" || fin := FALSE;
        };
    } or {
        \* CancelChannel: cancelBacking abandons the local lnd reservation.
        await cUp /\ st = "cancel1";
        cLnd := IF cLnd \in {"flow", "sent"} THEN "none"
                ELSE IF cLnd = "pending" THEN "closed" ELSE cLnd;
        st := "cancel2";
    } or {
        \* CancelChannel: remote OORAborted (hub CancelFunding inline).
        await cUp /\ st = "cancel2" /\ hUp;
        if (Proposed /\ hPh = "Failed") {
            \* Proposed: the hub's own pre-PONR expiry already failed it.
            st := "cancel3";
        } else if (hOA \/ (hSrc /\ ~hOF /\
                    hPh \in {"Negotiating", "Cancelling", "BackingReady"})) {
            hOA := TRUE;
            hPh := IF hPh = "Failed" THEN hPh ELSE "Cancelling";
            if (hRStep = "idle") { hDrive := TRUE } else { hAgain := TRUE };
            st := "cancel3";
        } else {
            st := "idle" || fin := FALSE;
        };
    } or {
        \* CancelChannel: local FundingCanceled.
        await cUp /\ st = "cancel3";
        cPh := IF cPh = "Cancelling" THEN "Failed" ELSE cPh;
        st := "ok";
    } or {
        \* PublishChannel: ConfirmBacking, HandoffChannel, then the unroller
        \* publishes the source ancestry (MaterializeChannel).
        await cUp /\ st = "mat1";
        if (cPh # "Materializing") {
            st := "idle";
        } else {
            cLnd := IF cLnd = "pending" THEN "open" ELSE cLnd;
            unrolled := TRUE;
            srcSpent := TRUE;
            st := "mat2";
        };
    } or {
        \* The unroller's final spend is the backing (after ChannelDelay,
        \* which gives the operator's checkpoint priority), then
        \* BackingPublished moves the row on chain.
        await cUp /\ st = "mat2" /\ (chanSpend # "none" \/ ~kFinal);
        if (cPh # "Materializing") {
            st := "idle";
        } else if (chanSpend = "checkpoint") {
            \* SweepTxid does not match the backing: retried.
            st := "idle";
        } else {
            chanSpend := "backing";
            cPh := "OnChain";
            st := IF cConf THEN "fc" ELSE "ok";
        };
    } or {
        \* ForceCloseChannel: lnd publishes the latest commitment.
        await cUp /\ st = "fc";
        if (cPh = "OnChain") {
            commitPub := TRUE;
        };
        st := "ok";
    } or {
        \* ClientCooperativeCloseProcess: RequestCooperativeClose, after the
        \* hub quoted delivery terms (GetCooperativeCloseTerms).
        await cUp /\ st = "coopReq" /\ hUp;
        if (cPh = "Active") {
            cReq := coops || cPh := "CoopClosing" || st := "coopQ";
        } else {
            st := "idle";
        };
    } or {
        \* NegotiateCooperativeClose: quiesce the local link.
        await cUp /\ st = "coopQ";
        if (cPh # "CoopClosing") {
            st := "idle";
        } else if (cSig # 0) {
            st := "coopConfirm";
        } else {
            either {
                st := "coopComplete";
            } or {
                \* A transient local failure, injected at most once.
                await "LocalCloseFail" \in Faults /\ ~localFailed;
                localFailed := TRUE || st := "coopAbort";
            };
        };
    } or {
        \* Remote CompleteCooperativeClose: the hub records the request,
        \* quiesces, signs once, and stores the authorization.
        await cUp /\ st = "coopComplete" /\ hUp;
        if (hSig # 0) {
            \* Replay of a stored authorization.
            if (hSig = cReq) {
                cSig := hSig || st := "coopConfirm";
            } else {
                st := "idle";
            };
        } else if (hPh = "Active" \/
                   (hPh = "CoopClosing" /\ hReq = cReq)) {
            either {
                hPh := "CoopClosing" || hReq := cReq || hSig := cReq ||
                    hubSigned := hubSigned \union {cReq};
                if ("LostReply" \in Faults) {
                    either { st := "coopSigned" } or { st := "idle" };
                } else {
                    st := "coopSigned";
                };
            } or {
                \* Definitive rejection before signing.
                await "HubRejectsClose" \in Faults;
                hPh := "CoopClosing" || hReq := cReq;
                \* Current: any hub error keeps both links quiesced.
                \* Proposed: a definitive pre-signature rejection aborts.
                st := IF Proposed THEN "coopAbort" ELSE "idle";
            };
        } else {
            st := "idle";
        };
    } or {
        \* Local CooperativeCloseSigned.
        await cUp /\ st = "coopSigned";
        if (cPh = "CoopClosing") {
            cSig := cReq;
            st := "coopConfirm";
        } else {
            st := "idle";
        };
    } or {
        \* Remote ConfirmCooperativeClose (hub CooperativeCloseReady).
        await cUp /\ st = "coopConfirm" /\ hUp;
        if (hSig = cSig /\ hPh = "CoopClosing") {
            hPh := "CoopCloseSigned";
            st := "coopReady";
        } else if (hSig = cSig /\
                   hPh \in {"CoopCloseSigned", "CoopClosePublished",
                            "Closed"}) {
            st := "coopReady";
        } else {
            st := "idle";
        };
    } or {
        \* Local CooperativeCloseReady; publishAndFinalize runs inline.
        await cUp /\ st = "coopReady";
        if (cPh = "CoopClosing" /\ cSig # 0) {
            cPh := "CoopCloseSigned";
            st := "coopSettle";
        } else {
            st := "idle";
        };
    } or {
        \* SettleCooperativeClose: prepare and commit the close OOR under
        \* the fixed key "ark-channel-close:<id>".
        await cUp /\ st = "coopSettle";
        if (cPh # "CoopCloseSigned") {
            st := "idle";
        } else {
            kOOR := IF kOOR = "none" THEN "submitted" ELSE kOOR;
            st := "coopWait";
        };
    } or {
        \* waitForOORCompletion.
        await cUp /\ st = "coopWait" /\
              kOOR \in {"completed", "failedPre", "failedPost"};
        if (cPh # "CoopCloseSigned") {
            st := "idle";
        } else if (kOOR = "completed") {
            st := "coopPub";
        } else if (~Proposed) {
            \* Current: the failed session replays the same error forever.
            st := "idle";
        } else if (kOOR = "failedPost" /\ kFinal) {
            \* Proposed: the indexer shows the close output exists.
            st := "coopPub";
        } else {
            \* Proposed: the close provably did not land; fall back to
            \* materialization instead of waiting for batch expiry.
            cPh := "Materializing" || st := "mat1";
        };
    } or {
        \* Local CooperativeClosePublished.
        await cUp /\ st = "coopPub";
        if (cPh \in {"CoopCloseSigned", "CoopClosePublished"}) {
            cPh := "CoopClosePublished";
            st := "coopNotify";
        } else {
            st := "idle";
        };
    } or {
        \* Remote PublishCooperativeClose: hub resumeSettlement(notified)
        \* polls until the hub archives.
        await cUp /\ st = "coopNotify" /\ hUp /\
              (hPh # "CoopCloseSigned" \/ ~HubPayout \/ kFinal);
        if (cPh # "CoopClosePublished") {
            st := "idle";
        } else if (hSig # cSig) {
            st := "idle";
        } else if (hPh \in {"CoopCloseSigned", "CoopClosePublished"}) {
            hPh := "Closed" || hLnd := "closed" || hKind := "coop" ||
                st := "coopFin";
        } else if (hPh = "Closed") {
            st := "coopFin";
        } else {
            \* The hub moved to materialization.
            st := "idle";
        };
    } or {
        \* FinalizeExternalCooperativeClose, then CooperativeCloseFinalized.
        await cUp /\ st = "coopFin";
        if (cPh = "CoopClosePublished") {
            cLnd := "closed" || cPh := "Closed" || cKind := "coop" ||
                st := "ok";
        } else {
            st := "idle";
        };
    } or {
        \* abort: remote AbortCooperativeClose.
        await cUp /\ st = "coopAbort" /\ hUp;
        if (hSig # 0) {
            st := "idle";
        } else if (hPh = "CoopClosing") {
            hPh := "Active" || hReq := 0 || st := "coopAbort2";
        } else if (hPh = "Active") {
            st := "coopAbort2";
        } else {
            st := "idle";
        };
    } or {
        \* abort: local CooperativeCloseAborted.
        await cUp /\ st = "coopAbort2";
        if (cPh = "CoopClosing" /\ cSig = 0) {
            cPh := "Active" || cReq := 0 || st := "ok";
        } else {
            st := "idle";
        };
    } or {
        \* A remote call to a hub that is down returns an error.
        await cUp /\ st \in RemoteSteps /\ ~hUp;
        st := "idle" || fin := FALSE;
    }
}

\* The client call stack: PromoteVTXO and user close requests.
fair process (ClientCall = "clientCall") {
cc: while (TRUE) {
        either {
            ClientStep(cStep, cFin);
        } or {
            await cStep = "ok";
            cStep := "idle";
        }
    }
}

\* The client resume worker started by StartResume.
fair process (ClientResume = "clientResume") {
cr: while (TRUE) {
        either {
            await cUp /\ cRStep = "idle" /\ cDrive /\
                  (CEntry \notin CoopSteps \/ CoopLockFree(cStep));
            if (CEntry = "ok") {
                cDrive := cAgain || cAgain := FALSE;
            } else {
                cRStep := CEntry || cRFin := (cPh = "Negotiating");
            };
        } or {
            ClientStep(cRStep, cRFin);
        } or {
            await cRStep = "ok";
            cRStep := "idle" || cDrive := cAgain || cAgain := FALSE;
        }
    }
}

\* The client pre-PONR reaper (maintainPrePONRChannel). Its final
\* ResumeChannelAction runs on the reaper's own goroutine, so it has its own
\* call stack.
fair process (ClientReaper = "clientReaper") {
cp: while (TRUE) {
        either {
            \* An absent preparation past its lease fails directly. Current
            \* skips a row whose preparation never started; Proposed
            \* expires it too.
            await cUp /\ (cPrep \/ Proposed) /\ ~cSrc /\ preExpired /\
                  cPh \in {"Requested", "Cancelling"} /\
                  fOOR \in {"none", "failedPre"};
            cPh := "Failed";
        } or {
            \* A prepared session found by key is bound locally.
            await cUp /\ cPrep /\ ~cSrc /\ fOOR = "prepared" /\
                  cPh \in {"Requested", "Cancelling"};
            cSrc := TRUE;
            cPh := IF cPh = "Requested" THEN "Negotiating" ELSE cPh;
        } or {
            \* Replay the idempotent remote binding.
            await cUp /\ cSrc /\ cPh = "Negotiating" /\ ~hSrc /\ hUp /\
                  hPh \in {"Requested", "Negotiating"};
            hSrc := TRUE;
            hPh := IF hPh = "Requested" THEN "Negotiating" ELSE hPh;
        } or {
            \* ExpirePrePONR. Current returns on a failed remote binding
            \* before reaching expiry; Proposed expires its own lease
            \* without waiting on the peer.
            await cUp /\ cSrc /\ preExpired /\
                  (Proposed \/ (hUp /\ hSrc)) /\
                  cPh \in {"Requested", "Negotiating"};
            cPh := "Cancelling";
        } or {
            \* AbortPreparedOORResult, OORAborted, then ResumeChannelAction.
            await cUp /\ cXStep = "idle" /\ cSrc /\ cPh = "Cancelling" /\
                  fOOR \in {"prepared", "failedPre"};
            fOOR := "failedPre";
            cOA := TRUE;
            cXStep := "cancel1";
        } or {
            \* Proposed: a prepared session whose row already failed is
            \* aborted, which releases the reserved inputs.
            await cUp /\ Proposed /\ cPh = "Failed" /\ fOOR = "prepared";
            fOOR := "failedPre";
        } or {
            ClientStep(cXStep, cXFin);
        } or {
            await cXStep = "ok";
            cXStep := "idle";
        }
    }
}

\* Client chain observers: the source watcher, the expiry guard, the
\* expiring payout observer, and lnd's chain arbitrator.
fair process (ClientWatch = "clientWatch") {
cw: while (TRUE) {
        either {
            \* Source watcher: the first confirmed parent spend.
            await cUp /\ srcSpent /\ CRecAvail /\ cSrc /\ ~cConf /\ cOF /\
                  (cPh \in ProtectPhases \/ cPh \in SpentKeepPhases) /\
                  (cPh # "Closed" \/ cSig # 0);
            cConf := TRUE;
            if (cPh \in ProtectPhases) {
                cPh := "Materializing";
                cReq := IF cSig = 0 THEN 0 ELSE cReq;
            };
            if (cRStep = "idle") { cDrive := TRUE } else { cAgain := TRUE };
        } or {
            \* Expiry guard: SourceExpiring, then StartResume.
            await cUp /\ expiring /\ cSrc /\ cOF /\ CRecAvail /\
                  cPh \in ProtectPhases;
            cPh := "Materializing";
            cReq := IF cSig = 0 THEN 0 ELSE cReq;
            if (cRStep = "idle") { cDrive := TRUE } else { cAgain := TRUE };
        } or {
            \* Expiring payout observer: CooperativeCloseObserved.
            await cUp /\ cSig # 0 /\ chanSpend = "checkpoint" /\
                  cPh \in {"Materializing", "OnChain"};
            cPh := "CoopClosePublished";
            if (cRStep = "idle") { cDrive := TRUE } else { cAgain := TRUE };
        } or {
            \* lnd observes the backing on chain: BackingObserved.
            await cUp /\ chanSpend = "backing" /\
                  cLnd \in {"pending", "open"} /\
                  cPh \in ObservePhases \ {"OnChain"};
            cPh := "OnChain";
            cReq := 0;
            cSig := 0;
        } or {
            \* lnd resolves a published commitment: BackingObserved and
            \* ChannelClosed.
            await cUp /\ commitPub /\ cLnd \in {"pending", "open"} /\
                  cPh \in ObservePhases;
            cLnd := "closed";
            cPh := "Closed";
            cKind := "force";
        }
    }
}

\* Proposed: an action that returned an error is retried by a resume
\* worker instead of waiting for the next restart.
fair process (ClientRetry = "clientRetry") {
ct: while (TRUE) {
        await cUp /\ Proposed /\ cStep = "idle" /\ cRStep = "idle" /\
              ~cDrive /\ CEntry # "ok";
        cDrive := TRUE;
    }
}

\* The hub resume worker and inline action execution.
fair process (HubResume = "hubResume") {
hr: while (TRUE) {
        either {
            await hUp /\ hRStep = "idle" /\ hDrive;
            if (HEntry = "ok") {
                hDrive := hAgain || hAgain := FALSE;
            } else {
                hRStep := HEntry;
            };
        } or {
            \* ActivateChannel: ConfirmBacking; channel_ready to the client.
            await hUp /\ hRStep = "hact";
            if (hPh = "Activating") {
                hLnd := IF hLnd = "pending" THEN "open" ELSE hLnd;
                hrRecv := TRUE;
            };
            hRStep := "ok";
        } or {
            \* CancelChannel: cancelBacking and FundingCanceled.
            await hUp /\ hRStep = "hcancel";
            if (hPh = "Cancelling") {
                hLnd := IF hLnd = "rsv" THEN "none"
                        ELSE IF hLnd = "pending" THEN "closed" ELSE hLnd;
                hPh := "Failed";
            };
            hRStep := "ok";
        } or {
            \* PublishChannel: ConfirmBacking, HandoffChannel, unroll.
            await hUp /\ hRStep = "hmat1";
            if (hPh = "Materializing") {
                hLnd := IF hLnd = "pending" THEN "open" ELSE hLnd;
                unrolled := TRUE;
                srcSpent := TRUE;
                hRStep := "hmat2";
            } else {
                hRStep := "idle";
            };
        } or {
            \* Backing published, BackingPublished.
            await hUp /\ hRStep = "hmat2" /\ (chanSpend # "none" \/ ~kFinal);
            if (hPh # "Materializing" \/ chanSpend = "checkpoint") {
                hRStep := "idle";
            } else {
                chanSpend := "backing";
                hPh := "OnChain";
                hRStep := IF hConf THEN "hfc" ELSE "ok";
            };
        } or {
            \* ForceCloseChannel.
            await hUp /\ hRStep = "hfc";
            if (hPh = "OnChain") {
                commitPub := TRUE;
            };
            hRStep := "ok";
        } or {
            \* PublishCooperativeClose on resume: resumeSettlement with
            \* notified false archives only when the hub observes its own
            \* replacement VTXO.
            await hUp /\ hRStep = "hsettle";
            if (hPh = "CoopCloseSigned" /\ HubPayout /\ kFinal) {
                hPh := "Closed" || hLnd := "closed" || hKind := "coop";
            };
            hRStep := "ok";
        } or {
            \* FinalizeCooperativeClose.
            await hUp /\ hRStep = "hfinal";
            if (hPh = "CoopClosePublished") {
                hPh := "Closed" || hLnd := "closed" || hKind := "coop";
            };
            hRStep := "ok";
        } or {
            await hRStep = "ok";
            hRStep := "idle" || hDrive := hAgain || hAgain := FALSE;
        }
    }
}

\* The hub's ordered inbound BOLT lane for this client.
fair process (HubLane = "hubLane") {
hl: while (TRUE) {
        either {
            \* peerMessageIngressBehavior.Receive leases funding_created and
            \* lnd stores the pending channel. Without a live reservation,
            \* missingFundingReservation returns an error and the lane
            \* retries the message until the row is terminal or the hub's
            \* lnd finalized; nothing changes until then.
            await hUp /\ fcSt = "queued" /\
                  (hLnd = "rsv" \/ hPh \in {"Closed", "Failed"} \/ hHF);
            if (hLnd = "rsv") {
                hLnd := "pending" || fcSt := "dispatching";
            } else {
                fcSt := "done";
            };
        } or {
            \* lnd sends funding_signed and the mailbox row is consumed.
            await hUp /\ fcSt = "dispatching";
            fsRecv := TRUE || fcSt := "done";
        } or {
            \* The ordered lane processes the client's channel_ready.
            await hUp /\ fcSt = "done" /\ crSt = "queued";
            crSt := "done";
        }
    }
}

\* Hub chain observers.
fair process (HubWatch = "hubWatch") {
hw: while (TRUE) {
        either {
            \* Source watcher.
            await hUp /\ srcSpent /\ HRecAvail /\ hSrc /\ ~hConf /\ hOF /\
                  (hPh \in ProtectPhases \/ hPh \in SpentKeepPhases) /\
                  (hPh # "Closed" \/ hSig # 0);
            hConf := TRUE;
            if (hPh \in ProtectPhases) {
                hPh := "Materializing";
                hReq := IF hSig = 0 THEN 0 ELSE hReq;
            };
            if (hRStep = "idle") { hDrive := TRUE } else { hAgain := TRUE };
        } or {
            \* Expiry guard.
            await hUp /\ expiring /\ hSrc /\ hOF /\ HRecAvail /\
                  hPh \in ProtectPhases;
            hPh := "Materializing";
            hReq := IF hSig = 0 THEN 0 ELSE hReq;
            if (hRStep = "idle") { hDrive := TRUE } else { hAgain := TRUE };
        } or {
            \* Expiring payout observer.
            await hUp /\ hSig # 0 /\ chanSpend = "checkpoint" /\
                  hPh \in {"Materializing", "OnChain"};
            hPh := "CoopClosePublished";
            if (hRStep = "idle") { hDrive := TRUE } else { hAgain := TRUE };
        } or {
            \* lnd observes the backing on chain: BackingObserved. In
            \* Proposed the hub also watches its pending channel from
            \* BackingReady, since a published backing proves that the
            \* funding OOR finalized.
            await hUp /\ chanSpend = "backing" /\
                  hLnd \in {"pending", "open"} /\
                  (hPh \in ObservePhases \ {"OnChain"} \/
                   (Proposed /\ hPh = "BackingReady" /\ HReady));
            hOF := TRUE;
            hPh := "OnChain";
            hReq := 0;
            hSig := 0;
        } or {
            \* lnd resolves a published commitment.
            await hUp /\ commitPub /\ hLnd \in {"pending", "open"} /\
                  (hPh \in ObservePhases \/
                   (Proposed /\ hPh = "BackingReady" /\ HReady));
            hLnd := "closed";
            hPh := "Closed";
            hKind := "force";
        }
    }
}

\* Proposed: hub-side retries and a hub pre-PONR lease.
fair process (HubRetry = "hubRetry") {
ht: while (TRUE) {
        either {
            \* Hub pre-PONR expiry. Safe because the client commits only
            \* after the hub reached BackingReady.
            await hUp /\ Proposed /\ preExpired /\
                  hPh \in {"Requested", "Negotiating"};
            hPh := "Failed";
            hLnd := IF hLnd = "rsv" THEN "none"
                    ELSE IF hLnd = "pending" THEN "closed" ELSE hLnd;
        } or {
            \* An action that returned an error is retried.
            await hUp /\ Proposed /\ hRStep = "idle" /\ ~hDrive /\
                  HEntry # "ok";
            hDrive := TRUE;
        }
    }
}

\* The Ark operator eventually answers every submitted transfer.
fair process (Operator = "operator") {
op: while (TRUE) {
        either {
            await fOOR = "submitted";
            either {
                fOOR := "cosigned";
            } or {
                await "PrePONRFail" \in Faults;
                fOOR := "failedPre";
            };
        } or {
            await fOOR = "cosigned";
            either {
                fOOR := "completed" || vtxo := TRUE;
            } or {
                \* A post-PONR failure does not prove either outcome.
                await "PostPONRFail" \in Faults;
                with (v \in BOOLEAN) {
                    fOOR := "failedPost" || vtxo := v;
                };
            };
        } or {
            await kOOR = "submitted";
            either {
                kOOR := "cosigned";
            } or {
                await "CoopOORFail" \in Faults;
                kOOR := "failedPre";
            };
        } or {
            await kOOR = "cosigned" /\ chanSpend = "none";
            either {
                kOOR := "completed" || kFinal := TRUE;
            } or {
                await "CoopOORFail" \in Faults;
                with (v \in BOOLEAN) {
                    kOOR := "failedPost" || kFinal := v;
                };
            };
        } or {
            \* The channel VTXO was spent on chain first; finalize fails.
            await kOOR = "cosigned" /\ chanSpend # "none";
            kOOR := "failedPost";
        } or {
            \* The operator defends its finalized checkpoint inside the
            \* ChannelDelay window once the channel VTXO is on chain.
            await unrolled /\ kFinal /\ chanSpend = "none";
            chanSpend := "checkpoint";
        }
    }
}

\* Wall clock: the pre-PONR lease always elapses eventually.
fair process (Clock = "clock") {
ck: while (TRUE) {
        await (cPrep \/ hPh # "None") /\ ~preExpired;
        preExpired := TRUE;
    }
}

\* Every user call carries a deadline.
fair process (Deadline = "deadline") {
dl: while (TRUE) {
        await "CallTimeout" \in Faults /\ cUp /\ cStep \in WaitSteps;
        cStep := "idle" || cFin := FALSE;
    }
}

\* Batch expiry approaching. Its fairness is added only by ExpirySpec.
process (Expiry = "expiry") {
ex: while (TRUE) {
        await "Expiry" \in Faults /\ ~expiring;
        expiring := TRUE;
    }
}

\* Unfair environment: user close requests and third-party chain spends.
process (Env = "env") {
en: while (TRUE) {
        either {
            await cUp /\ cStep = "idle" /\ cPh = "Active" /\ coops < MaxCoop /\
                  CoopLockFree(cRStep);
            coops := coops + 1 || cStep := "coopReq";
        } or {
            await "ThirdPartySpend" \in Faults /\ ~srcSpent;
            srcSpent := TRUE;
        }
    }
}

\* Crashes lose volatile state after any durable write.
process (Crash = "crash") {
cx: while (TRUE) {
        either {
            await "client" \in Crashable /\ cUp /\ crashes < MaxCrashes;
            crashes := crashes + 1;
            cUp := FALSE;
            cStep := "idle";
            cFin := FALSE;
            cRStep := "idle";
            cRFin := FALSE;
            cXStep := "idle";
            cXFin := FALSE;
            cDrive := FALSE;
            cAgain := FALSE;
            \* lnd does not persist uncommitted PSBT reservations.
            cLnd := IF cLnd \in {"flow", "sent"} THEN "none" ELSE cLnd;
        } or {
            await "hub" \in Crashable /\ hUp /\ crashes < MaxCrashes;
            crashes := crashes + 1;
            hUp := FALSE;
            hRStep := "idle";
            hDrive := FALSE;
            hAgain := FALSE;
            hLnd := IF hLnd = "rsv" THEN "none" ELSE hLnd;
            \* An unconsumed message is redelivered after its lease.
            if (fcSt = "dispatching") {
                fcSt := "queued";
            };
        }
    }
}

\* A crashed endpoint restarts and resumes every non-terminal channel.
fair process (Restart = "restart") {
rs: while (TRUE) {
        either {
            await ~cUp;
            cUp := TRUE;
            cDrive := NonTerminal(cPh);
        } or {
            await ~hUp;
            hUp := TRUE;
            hDrive := NonTerminal(hPh);
        }
    }
}

} *)
\* BEGIN TRANSLATION
VARIABLES cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cConf, 
          cUnk, cReq, cSig, cLnd, cKind, cUp, cStep, cFin, cRStep, cRFin, 
          cXStep, cXFin, cDrive, cAgain, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, 
          hOA, hCR, hHR, hConf, hReq, hSig, hLnd, hKind, hUp, hRStep, hDrive, 
          hAgain, fcSt, crSt, fsRecv, hrRecv, fOOR, vtxo, kOOR, kFinal, 
          unrolled, srcSpent, chanSpend, commitPub, expiring, preExpired, 
          crashes, coops, localFailed, hubSigned

(* define statement *)
Proposed == Version = "Proposed"

NonTerminal(ph) == ph \notin {"None", "Closed", "Failed"}

CReady == cBk /\ cCF /\ cHF
HReady == hBk /\ hCF /\ hHF
CRecAvail == cCR \/ cHR
HRecAvail == hCR \/ hHR


ProtectPhases == {"BackingReady", "Activating", "Active", "CoopClosing",
                  "CoopCloseSigned"}


SpentKeepPhases == {"Materializing", "OnChain", "CoopClosePublished",
                    "Closed"}



ObservePhases == {"Activating", "Active", "Materializing", "OnChain",
                  "CoopClosing", "CoopCloseSigned"}


RemoteSteps == {"reg", "bindHub", "neg", "sign", "instHub", "fin2",
                "fin3", "rec2", "fin5", "fin6", "cancel2", "coopReq",
                "coopComplete", "coopConfirm", "coopNotify",
                "coopAbort"}


WaitSteps == {"waitFS", "fin2", "commitWait", "fin6", "fin7",
              "coopWait", "coopNotify", "mat2"}


CoopSteps == {"coopReq", "coopQ", "coopComplete", "coopSigned",
              "coopConfirm", "coopReady", "coopSettle", "coopWait",
              "coopPub", "coopNotify", "coopFin", "coopAbort",
              "coopAbort2"}




CoopLockFree(other) == ~Proposed \/ other \notin CoopSteps


CEntry ==
    IF cPh = "Negotiating" THEN "neg"
    ELSE IF cPh = "BackingReady" /\ cUnk THEN "resolve"
    ELSE IF cPh = "BackingReady" /\ cOF THEN "rec1"
    ELSE IF cPh = "BackingReady" THEN "commit"
    ELSE IF cPh = "Activating" THEN "act"
    ELSE IF cPh = "Cancelling" /\ cSrc /\ ~cOA THEN "abort"
    ELSE IF cPh = "Cancelling" /\ cOA THEN "cancel1"
    ELSE IF cPh = "Materializing" THEN "mat1"
    ELSE IF cPh = "OnChain" /\ cConf THEN "fc"
    ELSE IF cPh = "CoopClosing" THEN "coopQ"
    ELSE IF cPh = "CoopCloseSigned" THEN "coopSettle"
    ELSE IF cPh = "CoopClosePublished" THEN "coopNotify"
    ELSE "ok"




HEntry ==
    IF hPh = "Activating" THEN "hact"
    ELSE IF hPh = "Cancelling" /\ hOA THEN "hcancel"
    ELSE IF hPh = "Materializing" THEN "hmat1"
    ELSE IF hPh = "OnChain" /\ hConf THEN "hfc"
    ELSE IF hPh = "CoopCloseSigned" THEN "hsettle"
    ELSE IF hPh = "CoopClosePublished" THEN "hfinal"
    ELSE "ok"


PONRCrossed == fOOR \in {"cosigned", "completed", "failedPost"}





ClientExitPath ==
    \/ cCR
    \/ cKind # "none"
    \/ fOOR = "completed"
    \/ Proposed /\ fOOR = "failedPost"



HubExitPath ==
    \/ hHR
    \/ hKind # "none"
    \/ hPh \notin {"Active", "CoopClosing", "CoopCloseSigned",
                   "CoopClosePublished"}


vars == << cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cConf, 
           cUnk, cReq, cSig, cLnd, cKind, cUp, cStep, cFin, cRStep, cRFin, 
           cXStep, cXFin, cDrive, cAgain, hPh, hSrc, hAuth, hBk, hCF, hHF, 
           hOF, hOA, hCR, hHR, hConf, hReq, hSig, hLnd, hKind, hUp, hRStep, 
           hDrive, hAgain, fcSt, crSt, fsRecv, hrRecv, fOOR, vtxo, kOOR, 
           kFinal, unrolled, srcSpent, chanSpend, commitPub, expiring, 
           preExpired, crashes, coops, localFailed, hubSigned >>

ProcSet == {"clientCall"} \cup {"clientResume"} \cup {"clientReaper"} \cup {"clientWatch"} \cup {"clientRetry"} \cup {"hubResume"} \cup {"hubLane"} \cup {"hubWatch"} \cup {"hubRetry"} \cup {"operator"} \cup {"clock"} \cup {"deadline"} \cup {"expiry"} \cup {"env"} \cup {"crash"} \cup {"restart"}

Init == (* Global variables *)
        /\ cPh = "None"
        /\ cPrep = FALSE
        /\ cSrc = FALSE
        /\ cAuth = FALSE
        /\ cBk = FALSE
        /\ cCF = FALSE
        /\ cHF = FALSE
        /\ cOF = FALSE
        /\ cOA = FALSE
        /\ cCR = FALSE
        /\ cHR = FALSE
        /\ cConf = FALSE
        /\ cUnk = FALSE
        /\ cReq = 0
        /\ cSig = 0
        /\ cLnd = "none"
        /\ cKind = "none"
        /\ cUp = TRUE
        /\ cStep = "reg"
        /\ cFin = FALSE
        /\ cRStep = "idle"
        /\ cRFin = FALSE
        /\ cXStep = "idle"
        /\ cXFin = FALSE
        /\ cDrive = FALSE
        /\ cAgain = FALSE
        /\ hPh = "None"
        /\ hSrc = FALSE
        /\ hAuth = FALSE
        /\ hBk = FALSE
        /\ hCF = FALSE
        /\ hHF = FALSE
        /\ hOF = FALSE
        /\ hOA = FALSE
        /\ hCR = FALSE
        /\ hHR = FALSE
        /\ hConf = FALSE
        /\ hReq = 0
        /\ hSig = 0
        /\ hLnd = "none"
        /\ hKind = "none"
        /\ hUp = TRUE
        /\ hRStep = "idle"
        /\ hDrive = FALSE
        /\ hAgain = FALSE
        /\ fcSt = "none"
        /\ crSt = "none"
        /\ fsRecv = FALSE
        /\ hrRecv = FALSE
        /\ fOOR = "none"
        /\ vtxo = FALSE
        /\ kOOR = "none"
        /\ kFinal = FALSE
        /\ unrolled = FALSE
        /\ srcSpent = FALSE
        /\ chanSpend = "none"
        /\ commitPub = FALSE
        /\ expiring = FALSE
        /\ preExpired = FALSE
        /\ crashes = 0
        /\ coops = 0
        /\ localFailed = FALSE
        /\ hubSigned = {}

ClientCall == /\ \/ /\ \/ /\ cUp /\ cStep = "reg" /\ hUp
                          /\ hPh' = (IF hPh = "None" THEN "Requested" ELSE hPh)
                          /\ cStep' = "local"
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "local"
                          /\ cPh' = (IF cPh = "None" THEN "Requested" ELSE cPh)
                          /\ cStep' = "prep"
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "prep"
                          /\ IF cPh = "Requested"
                                THEN /\ cPrep' = TRUE
                                     /\ cStep' = "oorprep"
                                ELSE /\ cStep' = "idle"
                                     /\ cPrep' = cPrep
                          /\ UNCHANGED <<cPh, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "oorprep"
                          /\ fOOR' = (IF fOOR = "none" THEN "prepared" ELSE fOOR)
                          /\ cStep' = "bindHub"
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "bindHub" /\ hUp
                          /\ hSrc' = TRUE
                          /\ hPh' = (IF hPh = "Requested" THEN "Negotiating" ELSE hPh)
                          /\ cStep' = "bindLocal"
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "bindLocal"
                          /\ IF cPh \in {"Requested", "Negotiating", "Cancelling"}
                                THEN /\ cSrc' = TRUE
                                     /\ cPh' = (IF cPh = "Requested" THEN "Negotiating" ELSE cPh)
                                     /\ cStep' = "neg"
                                     /\ cFin' = TRUE
                                ELSE /\ cStep' = "idle"
                                     /\ UNCHANGED << cPh, cSrc, cFin >>
                          /\ UNCHANGED <<cPrep, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "neg"
                          /\ IF cPh # "Negotiating"
                                THEN /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ UNCHANGED << cPh, cLnd, hLnd >>
                                ELSE /\ IF cBk /\ cLnd = "pending"
                                           THEN /\ cStep' = "fin1"
                                                /\ UNCHANGED << cPh, cLnd, 
                                                                cFin, hLnd >>
                                           ELSE /\ IF cBk /\ cCF
                                                      THEN /\ /\ cFin' = FALSE
                                                              /\ cStep' = "idle"
                                                           /\ UNCHANGED << cPh, 
                                                                           cLnd, 
                                                                           hLnd >>
                                                      ELSE /\ IF cLnd \notin {"flow", "sent"} /\ cAuth
                                                                 THEN /\ /\ cFin' = FALSE
                                                                         /\ cPh' = "Cancelling"
                                                                         /\ cStep' = "abort"
                                                                      /\ UNCHANGED << cLnd, 
                                                                                      hLnd >>
                                                                 ELSE /\ IF cLnd = "sent"
                                                                            THEN /\ cStep' = "waitFS"
                                                                                 /\ UNCHANGED << cLnd, 
                                                                                                 hLnd >>
                                                                            ELSE /\ IF cLnd = "flow"
                                                                                       THEN /\ cStep' = "auth"
                                                                                            /\ UNCHANGED << cLnd, 
                                                                                                            hLnd >>
                                                                                       ELSE /\ hUp
                                                                                            /\ cLnd' = "flow"
                                                                                            /\ hLnd' = (IF hLnd = "none" THEN "rsv" ELSE hLnd)
                                                                                            /\ cStep' = "auth"
                                                                      /\ UNCHANGED << cPh, 
                                                                                      cFin >>
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "auth"
                          /\ IF cPh = "Negotiating"
                                THEN /\ cAuth' = TRUE
                                     /\ cStep' = "sign"
                                     /\ cFin' = cFin
                                ELSE /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ cAuth' = cAuth
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "sign" /\ hUp
                          /\ IF hPh = "Negotiating" /\ hLnd = "rsv"
                                THEN /\ hAuth' = TRUE
                                     /\ cStep' = "instHub"
                                     /\ cFin' = cFin
                                ELSE /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ hAuth' = hAuth
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "instHub" /\ hUp
                          /\ IF hPh = "Negotiating" /\ hAuth
                                THEN /\ hBk' = TRUE
                                     /\ cStep' = "instLocal"
                                     /\ cFin' = cFin
                                ELSE /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ hBk' = hBk
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "instLocal"
                          /\ IF cPh = "Negotiating"
                                THEN /\ cBk' = TRUE
                                     /\ cStep' = "fcSend"
                                     /\ cFin' = cFin
                                ELSE /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ cBk' = cBk
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "fcSend" /\ cLnd = "flow"
                          /\ cLnd' = "sent"
                          /\ fcSt' = (IF fcSt = "none" THEN "queued" ELSE fcSt)
                          /\ cStep' = "waitFS"
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "waitFS" /\ (fsRecv \/ cLnd # "sent")
                          /\ IF cLnd = "sent"
                                THEN /\ /\ cLnd' = "pending"
                                        /\ cStep' = "fin1"
                                     /\ cFin' = cFin
                                ELSE /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ cLnd' = cLnd
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "fin1" /\ cLnd = "pending"
                          /\ IF cPh \in {"Cancelling", "Failed"}
                                THEN /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ cCF' = cCF
                                ELSE /\ cCF' = TRUE
                                     /\ cStep' = "fin2"
                                     /\ cFin' = cFin
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "fin2" /\ hUp /\ hLnd = "pending"
                          /\ IF hPh \in {"Cancelling", "Failed"}
                                THEN /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ hHF' = hHF
                                ELSE /\ hHF' = TRUE
                                     /\ cStep' = "fin3"
                                     /\ cFin' = cFin
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "fin3" /\ hUp
                          /\ IF hPh \in {"Cancelling", "Failed"}
                                THEN /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ UNCHANGED << hPh, hCF >>
                                ELSE /\ hCF' = TRUE
                                     /\ hPh' = (IF hPh = "Negotiating" /\ hBk /\ hHF
                                                THEN "BackingReady" ELSE hPh)
                                     /\ cStep' = "fin4"
                                     /\ cFin' = cFin
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hSrc, hAuth, hBk, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "fin4"
                          /\ IF cPh \in {"Cancelling", "Failed"}
                                THEN /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ UNCHANGED << cPh, cHF >>
                                ELSE /\ IF cPh = "Negotiating" /\ cBk /\ cCF
                                           THEN /\ /\ cHF' = TRUE
                                                   /\ cPh' = "BackingReady"
                                                   /\ cStep' = "commit"
                                                /\ cFin' = cFin
                                           ELSE /\ /\ cFin' = FALSE
                                                   /\ cHF' = TRUE
                                                   /\ cStep' = "idle"
                                                /\ cPh' = cPh
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "commit"
                          /\ IF cPh # "BackingReady" \/ cOF
                                THEN /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ fOOR' = fOOR
                                ELSE /\ IF fOOR = "prepared"
                                           THEN /\ fOOR' = IF expiring THEN "failedPre" ELSE "submitted"
                                                /\ cStep' = "commitWait"
                                           ELSE /\ cStep' = "commitWait"
                                                /\ fOOR' = fOOR
                                     /\ cFin' = cFin
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "commitWait" /\
                             fOOR \in {"completed", "failedPre", "failedPost"}
                          /\ IF cPh # "BackingReady"
                                THEN /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ UNCHANGED << cPh, cOF, cOA, cUnk >>
                                ELSE /\ IF fOOR = "completed"
                                           THEN /\ /\ cOF' = TRUE
                                                   /\ cStep' = "rec1"
                                                /\ UNCHANGED << cPh, cOA, cUnk, 
                                                                cFin >>
                                           ELSE /\ IF fOOR = "failedPre"
                                                      THEN /\ /\ cOA' = TRUE
                                                              /\ cPh' = "Cancelling"
                                                              /\ cStep' = "cancel1"
                                                           /\ UNCHANGED << cUnk, 
                                                                           cFin >>
                                                      ELSE /\ IF Proposed
                                                                 THEN /\ /\ cStep' = "resolve"
                                                                         /\ cUnk' = TRUE
                                                                      /\ cFin' = cFin
                                                                 ELSE /\ /\ cFin' = FALSE
                                                                         /\ cStep' = "idle"
                                                                      /\ cUnk' = cUnk
                                                           /\ UNCHANGED << cPh, 
                                                                           cOA >>
                                                /\ cOF' = cOF
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cCR, cHR, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "resolve" /\ Proposed
                          /\ IF cPh # "BackingReady" \/ ~cUnk
                                THEN /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ UNCHANGED << cPh, cOF, cOA, cUnk >>
                                ELSE /\ IF vtxo
                                           THEN /\ /\ cOF' = TRUE
                                                   /\ cStep' = "rec1"
                                                   /\ cUnk' = FALSE
                                                /\ UNCHANGED << cPh, cOA >>
                                           ELSE /\ /\ cOA' = TRUE
                                                   /\ cPh' = "Cancelling"
                                                   /\ cStep' = "cancel1"
                                                   /\ cUnk' = FALSE
                                                /\ cOF' = cOF
                                     /\ cFin' = cFin
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cCR, cHR, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "rec1"
                          /\ IF cPh = "BackingReady" /\ cOF
                                THEN /\ cCR' = TRUE
                                     /\ cStep' = "rec2"
                                     /\ cFin' = cFin
                                ELSE /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ cCR' = cCR
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "rec2" /\ hUp
                          /\ IF HReady /\ ~hOA /\ hPh \notin {"Cancelling", "Failed"}
                                THEN /\ hCR' = TRUE
                                     /\ hHR' = TRUE
                                     /\ IF hPh = "BackingReady" /\ hOF
                                           THEN /\ hPh' = "Activating"
                                                /\ IF hRStep = "idle"
                                                      THEN /\ hDrive' = TRUE
                                                           /\ UNCHANGED hAgain
                                                      ELSE /\ hAgain' = TRUE
                                                           /\ UNCHANGED hDrive
                                           ELSE /\ TRUE
                                                /\ UNCHANGED << hPh, hDrive, 
                                                                hAgain >>
                                     /\ cStep' = "rec3"
                                     /\ cFin' = cFin
                                ELSE /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ UNCHANGED << hPh, hCR, hHR, hDrive, 
                                                     hAgain >>
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hReq, hSig, hLnd, hKind, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "rec3"
                          /\ cHR' = TRUE
                          /\ IF cPh = "BackingReady" /\ cOF /\ cCR
                                THEN /\ /\ cPh' = "Activating"
                                        /\ cStep' = "act"
                                     /\ cFin' = cFin
                                ELSE /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ cPh' = cPh
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "act"
                          /\ IF cPh # "Activating"
                                THEN /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ UNCHANGED << cLnd, crSt >>
                                ELSE /\ cLnd' = (IF cLnd = "pending" THEN "open" ELSE cLnd)
                                     /\ crSt' = (IF crSt = "none" THEN "queued" ELSE crSt)
                                     /\ cStep' = (IF cFin \/ Proposed THEN "fin5" ELSE "ok")
                                     /\ cFin' = cFin
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "fin5" /\ hUp
                          /\ IF hOF
                                THEN /\ cStep' = "fin6"
                                     /\ UNCHANGED << cFin, hPh, hOF, hDrive, 
                                                     hAgain >>
                                ELSE /\ IF hPh = "BackingReady" /\ HReady
                                           THEN /\ hOF' = TRUE
                                                /\ IF hCR /\ hHR
                                                      THEN /\ hPh' = "Activating"
                                                           /\ IF hRStep = "idle"
                                                                 THEN /\ hDrive' = TRUE
                                                                      /\ UNCHANGED hAgain
                                                                 ELSE /\ hAgain' = TRUE
                                                                      /\ UNCHANGED hDrive
                                                      ELSE /\ TRUE
                                                           /\ UNCHANGED << hPh, 
                                                                           hDrive, 
                                                                           hAgain >>
                                                /\ IF "LostReply" \in Faults
                                                      THEN /\ \/ /\ cStep' = "fin6"
                                                                 /\ cFin' = cFin
                                                              \/ /\ /\ cFin' = FALSE
                                                                    /\ cStep' = "idle"
                                                      ELSE /\ cStep' = "fin6"
                                                           /\ cFin' = cFin
                                           ELSE /\ /\ cFin' = FALSE
                                                   /\ cStep' = "idle"
                                                /\ UNCHANGED << hPh, hOF, 
                                                                hDrive, hAgain >>
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hSrc, hAuth, hBk, hCF, hHF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "fin6" /\ hUp /\ hLnd = "open" /\ crSt = "done"
                          /\ hPh' = (IF hPh = "Activating" THEN "Active" ELSE hPh)
                          /\ cStep' = "fin7"
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "fin7" /\ cLnd = "open" /\ hrRecv
                          /\ cPh' = (IF cPh = "Activating" THEN "Active" ELSE cPh)
                          /\ /\ cFin' = FALSE
                             /\ cStep' = "ok"
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "abort" /\ fOOR \notin {"submitted", "cosigned"}
                          /\ IF cPh # "Cancelling" \/ cOA
                                THEN /\ /\ cFin' = FALSE
                                        /\ cStep' = "idle"
                                     /\ UNCHANGED << cOA, fOOR >>
                                ELSE /\ IF fOOR \in {"prepared", "failedPre"}
                                           THEN /\ /\ cOA' = TRUE
                                                   /\ cStep' = "cancel1"
                                                   /\ fOOR' = "failedPre"
                                                /\ cFin' = cFin
                                           ELSE /\ /\ cFin' = FALSE
                                                   /\ cStep' = "idle"
                                                /\ UNCHANGED << cOA, fOOR >>
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "cancel1"
                          /\ cLnd' = (IF cLnd \in {"flow", "sent"} THEN "none"
                                      ELSE IF cLnd = "pending" THEN "closed" ELSE cLnd)
                          /\ cStep' = "cancel2"
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "cancel2" /\ hUp
                          /\ IF Proposed /\ hPh = "Failed"
                                THEN /\ cStep' = "cancel3"
                                     /\ UNCHANGED << cFin, hPh, hOA, hDrive, 
                                                     hAgain >>
                                ELSE /\ IF hOA \/ (hSrc /\ ~hOF /\
                                            hPh \in {"Negotiating", "Cancelling", "BackingReady"})
                                           THEN /\ hOA' = TRUE
                                                /\ hPh' = (IF hPh = "Failed" THEN hPh ELSE "Cancelling")
                                                /\ IF hRStep = "idle"
                                                      THEN /\ hDrive' = TRUE
                                                           /\ UNCHANGED hAgain
                                                      ELSE /\ hAgain' = TRUE
                                                           /\ UNCHANGED hDrive
                                                /\ cStep' = "cancel3"
                                                /\ cFin' = cFin
                                           ELSE /\ /\ cFin' = FALSE
                                                   /\ cStep' = "idle"
                                                /\ UNCHANGED << hPh, hOA, 
                                                                hDrive, hAgain >>
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hSrc, hAuth, hBk, hCF, hHF, hOF, hCR, hHR, hReq, hSig, hLnd, hKind, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "cancel3"
                          /\ cPh' = (IF cPh = "Cancelling" THEN "Failed" ELSE cPh)
                          /\ cStep' = "ok"
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "mat1"
                          /\ IF cPh # "Materializing"
                                THEN /\ cStep' = "idle"
                                     /\ UNCHANGED << cLnd, unrolled, srcSpent >>
                                ELSE /\ cLnd' = (IF cLnd = "pending" THEN "open" ELSE cLnd)
                                     /\ unrolled' = TRUE
                                     /\ srcSpent' = TRUE
                                     /\ cStep' = "mat2"
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "mat2" /\ (chanSpend # "none" \/ ~kFinal)
                          /\ IF cPh # "Materializing"
                                THEN /\ cStep' = "idle"
                                     /\ UNCHANGED << cPh, chanSpend >>
                                ELSE /\ IF chanSpend = "checkpoint"
                                           THEN /\ cStep' = "idle"
                                                /\ UNCHANGED << cPh, chanSpend >>
                                           ELSE /\ chanSpend' = "backing"
                                                /\ cPh' = "OnChain"
                                                /\ cStep' = IF cConf THEN "fc" ELSE "ok"
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "fc"
                          /\ IF cPh = "OnChain"
                                THEN /\ commitPub' = TRUE
                                ELSE /\ TRUE
                                     /\ UNCHANGED commitPub
                          /\ cStep' = "ok"
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "coopReq" /\ hUp
                          /\ IF cPh = "Active"
                                THEN /\ /\ cPh' = "CoopClosing"
                                        /\ cReq' = coops
                                        /\ cStep' = "coopQ"
                                ELSE /\ cStep' = "idle"
                                     /\ UNCHANGED << cPh, cReq >>
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "coopQ"
                          /\ IF cPh # "CoopClosing"
                                THEN /\ cStep' = "idle"
                                     /\ UNCHANGED localFailed
                                ELSE /\ IF cSig # 0
                                           THEN /\ cStep' = "coopConfirm"
                                                /\ UNCHANGED localFailed
                                           ELSE /\ \/ /\ cStep' = "coopComplete"
                                                      /\ UNCHANGED localFailed
                                                   \/ /\ "LocalCloseFail" \in Faults /\ ~localFailed
                                                      /\ /\ cStep' = "coopAbort"
                                                         /\ localFailed' = TRUE
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, hubSigned>>
                       \/ /\ cUp /\ cStep = "coopComplete" /\ hUp
                          /\ IF hSig # 0
                                THEN /\ IF hSig = cReq
                                           THEN /\ /\ cSig' = hSig
                                                   /\ cStep' = "coopConfirm"
                                           ELSE /\ cStep' = "idle"
                                                /\ cSig' = cSig
                                     /\ UNCHANGED << hPh, hReq, hSig, 
                                                     hubSigned >>
                                ELSE /\ IF hPh = "Active" \/
                                           (hPh = "CoopClosing" /\ hReq = cReq)
                                           THEN /\ \/ /\ /\ hPh' = "CoopClosing"
                                                         /\ hReq' = cReq
                                                         /\ hSig' = cReq
                                                         /\ hubSigned' = (hubSigned \union {cReq})
                                                      /\ IF "LostReply" \in Faults
                                                            THEN /\ \/ /\ cStep' = "coopSigned"
                                                                    \/ /\ cStep' = "idle"
                                                            ELSE /\ cStep' = "coopSigned"
                                                   \/ /\ "HubRejectsClose" \in Faults
                                                      /\ /\ hPh' = "CoopClosing"
                                                         /\ hReq' = cReq
                                                      /\ cStep' = IF Proposed THEN "coopAbort" ELSE "idle"
                                                      /\ UNCHANGED <<hSig, hubSigned>>
                                           ELSE /\ cStep' = "idle"
                                                /\ UNCHANGED << hPh, hReq, 
                                                                hSig, 
                                                                hubSigned >>
                                     /\ cSig' = cSig
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cLnd, cKind, cFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed>>
                       \/ /\ cUp /\ cStep = "coopSigned"
                          /\ IF cPh = "CoopClosing"
                                THEN /\ cSig' = cReq
                                     /\ cStep' = "coopConfirm"
                                ELSE /\ cStep' = "idle"
                                     /\ cSig' = cSig
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "coopConfirm" /\ hUp
                          /\ IF hSig = cSig /\ hPh = "CoopClosing"
                                THEN /\ hPh' = "CoopCloseSigned"
                                     /\ cStep' = "coopReady"
                                ELSE /\ IF hSig = cSig /\
                                           hPh \in {"CoopCloseSigned", "CoopClosePublished",
                                                    "Closed"}
                                           THEN /\ cStep' = "coopReady"
                                           ELSE /\ cStep' = "idle"
                                     /\ hPh' = hPh
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "coopReady"
                          /\ IF cPh = "CoopClosing" /\ cSig # 0
                                THEN /\ cPh' = "CoopCloseSigned"
                                     /\ cStep' = "coopSettle"
                                ELSE /\ cStep' = "idle"
                                     /\ cPh' = cPh
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "coopSettle"
                          /\ IF cPh # "CoopCloseSigned"
                                THEN /\ cStep' = "idle"
                                     /\ kOOR' = kOOR
                                ELSE /\ kOOR' = (IF kOOR = "none" THEN "submitted" ELSE kOOR)
                                     /\ cStep' = "coopWait"
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "coopWait" /\
                             kOOR \in {"completed", "failedPre", "failedPost"}
                          /\ IF cPh # "CoopCloseSigned"
                                THEN /\ cStep' = "idle"
                                     /\ cPh' = cPh
                                ELSE /\ IF kOOR = "completed"
                                           THEN /\ cStep' = "coopPub"
                                                /\ cPh' = cPh
                                           ELSE /\ IF ~Proposed
                                                      THEN /\ cStep' = "idle"
                                                           /\ cPh' = cPh
                                                      ELSE /\ IF kOOR = "failedPost" /\ kFinal
                                                                 THEN /\ cStep' = "coopPub"
                                                                      /\ cPh' = cPh
                                                                 ELSE /\ /\ cPh' = "Materializing"
                                                                         /\ cStep' = "mat1"
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "coopPub"
                          /\ IF cPh \in {"CoopCloseSigned", "CoopClosePublished"}
                                THEN /\ cPh' = "CoopClosePublished"
                                     /\ cStep' = "coopNotify"
                                ELSE /\ cStep' = "idle"
                                     /\ cPh' = cPh
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "coopNotify" /\ hUp /\
                             (hPh # "CoopCloseSigned" \/ ~HubPayout \/ kFinal)
                          /\ IF cPh # "CoopClosePublished"
                                THEN /\ cStep' = "idle"
                                     /\ UNCHANGED << hPh, hLnd, hKind >>
                                ELSE /\ IF hSig # cSig
                                           THEN /\ cStep' = "idle"
                                                /\ UNCHANGED << hPh, hLnd, 
                                                                hKind >>
                                           ELSE /\ IF hPh \in {"CoopCloseSigned", "CoopClosePublished"}
                                                      THEN /\ /\ cStep' = "coopFin"
                                                              /\ hKind' = "coop"
                                                              /\ hLnd' = "closed"
                                                              /\ hPh' = "Closed"
                                                      ELSE /\ IF hPh = "Closed"
                                                                 THEN /\ cStep' = "coopFin"
                                                                 ELSE /\ cStep' = "idle"
                                                           /\ UNCHANGED << hPh, 
                                                                           hLnd, 
                                                                           hKind >>
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "coopFin"
                          /\ IF cPh = "CoopClosePublished"
                                THEN /\ /\ cKind' = "coop"
                                        /\ cLnd' = "closed"
                                        /\ cPh' = "Closed"
                                        /\ cStep' = "ok"
                                ELSE /\ cStep' = "idle"
                                     /\ UNCHANGED << cPh, cLnd, cKind >>
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "coopAbort" /\ hUp
                          /\ IF hSig # 0
                                THEN /\ cStep' = "idle"
                                     /\ UNCHANGED << hPh, hReq >>
                                ELSE /\ IF hPh = "CoopClosing"
                                           THEN /\ /\ cStep' = "coopAbort2"
                                                   /\ hPh' = "Active"
                                                   /\ hReq' = 0
                                           ELSE /\ IF hPh = "Active"
                                                      THEN /\ cStep' = "coopAbort2"
                                                      ELSE /\ cStep' = "idle"
                                                /\ UNCHANGED << hPh, hReq >>
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep = "coopAbort2"
                          /\ IF cPh = "CoopClosing" /\ cSig = 0
                                THEN /\ /\ cPh' = "Active"
                                        /\ cReq' = 0
                                        /\ cStep' = "ok"
                                ELSE /\ cStep' = "idle"
                                     /\ UNCHANGED << cPh, cReq >>
                          /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                       \/ /\ cUp /\ cStep \in RemoteSteps /\ ~hUp
                          /\ /\ cFin' = FALSE
                             /\ cStep' = "idle"
                          /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                 \/ /\ cStep = "ok"
                    /\ cStep' = "idle"
                    /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
              /\ UNCHANGED << cConf, cUp, cRStep, cRFin, cXStep, cXFin, cDrive, 
                              cAgain, hConf, hUp, hRStep, fsRecv, hrRecv, vtxo, 
                              kFinal, expiring, preExpired, crashes, coops >>

ClientResume == /\ \/ /\ cUp /\ cRStep = "idle" /\ cDrive /\
                         (CEntry \notin CoopSteps \/ CoopLockFree(cStep))
                      /\ IF CEntry = "ok"
                            THEN /\ /\ cAgain' = FALSE
                                    /\ cDrive' = cAgain
                                 /\ UNCHANGED << cRStep, cRFin >>
                            ELSE /\ /\ cRFin' = (cPh = "Negotiating")
                                    /\ cRStep' = CEntry
                                 /\ UNCHANGED << cDrive, cAgain >>
                      /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                   \/ /\ \/ /\ cUp /\ cRStep = "reg" /\ hUp
                            /\ hPh' = (IF hPh = "None" THEN "Requested" ELSE hPh)
                            /\ cRStep' = "local"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "local"
                            /\ cPh' = (IF cPh = "None" THEN "Requested" ELSE cPh)
                            /\ cRStep' = "prep"
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "prep"
                            /\ IF cPh = "Requested"
                                  THEN /\ cPrep' = TRUE
                                       /\ cRStep' = "oorprep"
                                  ELSE /\ cRStep' = "idle"
                                       /\ cPrep' = cPrep
                            /\ UNCHANGED <<cPh, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "oorprep"
                            /\ fOOR' = (IF fOOR = "none" THEN "prepared" ELSE fOOR)
                            /\ cRStep' = "bindHub"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "bindHub" /\ hUp
                            /\ hSrc' = TRUE
                            /\ hPh' = (IF hPh = "Requested" THEN "Negotiating" ELSE hPh)
                            /\ cRStep' = "bindLocal"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "bindLocal"
                            /\ IF cPh \in {"Requested", "Negotiating", "Cancelling"}
                                  THEN /\ cSrc' = TRUE
                                       /\ cPh' = (IF cPh = "Requested" THEN "Negotiating" ELSE cPh)
                                       /\ cRStep' = "neg"
                                       /\ cRFin' = TRUE
                                  ELSE /\ cRStep' = "idle"
                                       /\ UNCHANGED << cPh, cSrc, cRFin >>
                            /\ UNCHANGED <<cPrep, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "neg"
                            /\ IF cPh # "Negotiating"
                                  THEN /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ UNCHANGED << cPh, cLnd, hLnd >>
                                  ELSE /\ IF cBk /\ cLnd = "pending"
                                             THEN /\ cRStep' = "fin1"
                                                  /\ UNCHANGED << cPh, cLnd, 
                                                                  cRFin, hLnd >>
                                             ELSE /\ IF cBk /\ cCF
                                                        THEN /\ /\ cRFin' = FALSE
                                                                /\ cRStep' = "idle"
                                                             /\ UNCHANGED << cPh, 
                                                                             cLnd, 
                                                                             hLnd >>
                                                        ELSE /\ IF cLnd \notin {"flow", "sent"} /\ cAuth
                                                                   THEN /\ /\ cPh' = "Cancelling"
                                                                           /\ cRFin' = FALSE
                                                                           /\ cRStep' = "abort"
                                                                        /\ UNCHANGED << cLnd, 
                                                                                        hLnd >>
                                                                   ELSE /\ IF cLnd = "sent"
                                                                              THEN /\ cRStep' = "waitFS"
                                                                                   /\ UNCHANGED << cLnd, 
                                                                                                   hLnd >>
                                                                              ELSE /\ IF cLnd = "flow"
                                                                                         THEN /\ cRStep' = "auth"
                                                                                              /\ UNCHANGED << cLnd, 
                                                                                                              hLnd >>
                                                                                         ELSE /\ hUp
                                                                                              /\ cLnd' = "flow"
                                                                                              /\ hLnd' = (IF hLnd = "none" THEN "rsv" ELSE hLnd)
                                                                                              /\ cRStep' = "auth"
                                                                        /\ UNCHANGED << cPh, 
                                                                                        cRFin >>
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "auth"
                            /\ IF cPh = "Negotiating"
                                  THEN /\ cAuth' = TRUE
                                       /\ cRStep' = "sign"
                                       /\ cRFin' = cRFin
                                  ELSE /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ cAuth' = cAuth
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "sign" /\ hUp
                            /\ IF hPh = "Negotiating" /\ hLnd = "rsv"
                                  THEN /\ hAuth' = TRUE
                                       /\ cRStep' = "instHub"
                                       /\ cRFin' = cRFin
                                  ELSE /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ hAuth' = hAuth
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "instHub" /\ hUp
                            /\ IF hPh = "Negotiating" /\ hAuth
                                  THEN /\ hBk' = TRUE
                                       /\ cRStep' = "instLocal"
                                       /\ cRFin' = cRFin
                                  ELSE /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ hBk' = hBk
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "instLocal"
                            /\ IF cPh = "Negotiating"
                                  THEN /\ cBk' = TRUE
                                       /\ cRStep' = "fcSend"
                                       /\ cRFin' = cRFin
                                  ELSE /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ cBk' = cBk
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "fcSend" /\ cLnd = "flow"
                            /\ cLnd' = "sent"
                            /\ fcSt' = (IF fcSt = "none" THEN "queued" ELSE fcSt)
                            /\ cRStep' = "waitFS"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "waitFS" /\ (fsRecv \/ cLnd # "sent")
                            /\ IF cLnd = "sent"
                                  THEN /\ /\ cLnd' = "pending"
                                          /\ cRStep' = "fin1"
                                       /\ cRFin' = cRFin
                                  ELSE /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ cLnd' = cLnd
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "fin1" /\ cLnd = "pending"
                            /\ IF cPh \in {"Cancelling", "Failed"}
                                  THEN /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ cCF' = cCF
                                  ELSE /\ cCF' = TRUE
                                       /\ cRStep' = "fin2"
                                       /\ cRFin' = cRFin
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "fin2" /\ hUp /\ hLnd = "pending"
                            /\ IF hPh \in {"Cancelling", "Failed"}
                                  THEN /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ hHF' = hHF
                                  ELSE /\ hHF' = TRUE
                                       /\ cRStep' = "fin3"
                                       /\ cRFin' = cRFin
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "fin3" /\ hUp
                            /\ IF hPh \in {"Cancelling", "Failed"}
                                  THEN /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ UNCHANGED << hPh, hCF >>
                                  ELSE /\ hCF' = TRUE
                                       /\ hPh' = (IF hPh = "Negotiating" /\ hBk /\ hHF
                                                  THEN "BackingReady" ELSE hPh)
                                       /\ cRStep' = "fin4"
                                       /\ cRFin' = cRFin
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hSrc, hAuth, hBk, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "fin4"
                            /\ IF cPh \in {"Cancelling", "Failed"}
                                  THEN /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ UNCHANGED << cPh, cHF >>
                                  ELSE /\ IF cPh = "Negotiating" /\ cBk /\ cCF
                                             THEN /\ /\ cHF' = TRUE
                                                     /\ cPh' = "BackingReady"
                                                     /\ cRStep' = "commit"
                                                  /\ cRFin' = cRFin
                                             ELSE /\ /\ cHF' = TRUE
                                                     /\ cRFin' = FALSE
                                                     /\ cRStep' = "idle"
                                                  /\ cPh' = cPh
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "commit"
                            /\ IF cPh # "BackingReady" \/ cOF
                                  THEN /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ fOOR' = fOOR
                                  ELSE /\ IF fOOR = "prepared"
                                             THEN /\ fOOR' = IF expiring THEN "failedPre" ELSE "submitted"
                                                  /\ cRStep' = "commitWait"
                                             ELSE /\ cRStep' = "commitWait"
                                                  /\ fOOR' = fOOR
                                       /\ cRFin' = cRFin
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "commitWait" /\
                               fOOR \in {"completed", "failedPre", "failedPost"}
                            /\ IF cPh # "BackingReady"
                                  THEN /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ UNCHANGED << cPh, cOF, cOA, cUnk >>
                                  ELSE /\ IF fOOR = "completed"
                                             THEN /\ /\ cOF' = TRUE
                                                     /\ cRStep' = "rec1"
                                                  /\ UNCHANGED << cPh, cOA, 
                                                                  cUnk, cRFin >>
                                             ELSE /\ IF fOOR = "failedPre"
                                                        THEN /\ /\ cOA' = TRUE
                                                                /\ cPh' = "Cancelling"
                                                                /\ cRStep' = "cancel1"
                                                             /\ UNCHANGED << cUnk, 
                                                                             cRFin >>
                                                        ELSE /\ IF Proposed
                                                                   THEN /\ /\ cRStep' = "resolve"
                                                                           /\ cUnk' = TRUE
                                                                        /\ cRFin' = cRFin
                                                                   ELSE /\ /\ cRFin' = FALSE
                                                                           /\ cRStep' = "idle"
                                                                        /\ cUnk' = cUnk
                                                             /\ UNCHANGED << cPh, 
                                                                             cOA >>
                                                  /\ cOF' = cOF
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cCR, cHR, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "resolve" /\ Proposed
                            /\ IF cPh # "BackingReady" \/ ~cUnk
                                  THEN /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ UNCHANGED << cPh, cOF, cOA, cUnk >>
                                  ELSE /\ IF vtxo
                                             THEN /\ /\ cOF' = TRUE
                                                     /\ cRStep' = "rec1"
                                                     /\ cUnk' = FALSE
                                                  /\ UNCHANGED << cPh, cOA >>
                                             ELSE /\ /\ cOA' = TRUE
                                                     /\ cPh' = "Cancelling"
                                                     /\ cRStep' = "cancel1"
                                                     /\ cUnk' = FALSE
                                                  /\ cOF' = cOF
                                       /\ cRFin' = cRFin
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cCR, cHR, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "rec1"
                            /\ IF cPh = "BackingReady" /\ cOF
                                  THEN /\ cCR' = TRUE
                                       /\ cRStep' = "rec2"
                                       /\ cRFin' = cRFin
                                  ELSE /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ cCR' = cCR
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "rec2" /\ hUp
                            /\ IF HReady /\ ~hOA /\ hPh \notin {"Cancelling", "Failed"}
                                  THEN /\ hCR' = TRUE
                                       /\ hHR' = TRUE
                                       /\ IF hPh = "BackingReady" /\ hOF
                                             THEN /\ hPh' = "Activating"
                                                  /\ IF hRStep = "idle"
                                                        THEN /\ hDrive' = TRUE
                                                             /\ UNCHANGED hAgain
                                                        ELSE /\ hAgain' = TRUE
                                                             /\ UNCHANGED hDrive
                                             ELSE /\ TRUE
                                                  /\ UNCHANGED << hPh, hDrive, 
                                                                  hAgain >>
                                       /\ cRStep' = "rec3"
                                       /\ cRFin' = cRFin
                                  ELSE /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ UNCHANGED << hPh, hCR, hHR, hDrive, 
                                                       hAgain >>
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hReq, hSig, hLnd, hKind, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "rec3"
                            /\ cHR' = TRUE
                            /\ IF cPh = "BackingReady" /\ cOF /\ cCR
                                  THEN /\ /\ cPh' = "Activating"
                                          /\ cRStep' = "act"
                                       /\ cRFin' = cRFin
                                  ELSE /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ cPh' = cPh
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "act"
                            /\ IF cPh # "Activating"
                                  THEN /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ UNCHANGED << cLnd, crSt >>
                                  ELSE /\ cLnd' = (IF cLnd = "pending" THEN "open" ELSE cLnd)
                                       /\ crSt' = (IF crSt = "none" THEN "queued" ELSE crSt)
                                       /\ cRStep' = (IF cRFin \/ Proposed THEN "fin5" ELSE "ok")
                                       /\ cRFin' = cRFin
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "fin5" /\ hUp
                            /\ IF hOF
                                  THEN /\ cRStep' = "fin6"
                                       /\ UNCHANGED << cRFin, hPh, hOF, hDrive, 
                                                       hAgain >>
                                  ELSE /\ IF hPh = "BackingReady" /\ HReady
                                             THEN /\ hOF' = TRUE
                                                  /\ IF hCR /\ hHR
                                                        THEN /\ hPh' = "Activating"
                                                             /\ IF hRStep = "idle"
                                                                   THEN /\ hDrive' = TRUE
                                                                        /\ UNCHANGED hAgain
                                                                   ELSE /\ hAgain' = TRUE
                                                                        /\ UNCHANGED hDrive
                                                        ELSE /\ TRUE
                                                             /\ UNCHANGED << hPh, 
                                                                             hDrive, 
                                                                             hAgain >>
                                                  /\ IF "LostReply" \in Faults
                                                        THEN /\ \/ /\ cRStep' = "fin6"
                                                                   /\ cRFin' = cRFin
                                                                \/ /\ /\ cRFin' = FALSE
                                                                      /\ cRStep' = "idle"
                                                        ELSE /\ cRStep' = "fin6"
                                                             /\ cRFin' = cRFin
                                             ELSE /\ /\ cRFin' = FALSE
                                                     /\ cRStep' = "idle"
                                                  /\ UNCHANGED << hPh, hOF, 
                                                                  hDrive, 
                                                                  hAgain >>
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hSrc, hAuth, hBk, hCF, hHF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "fin6" /\ hUp /\ hLnd = "open" /\ crSt = "done"
                            /\ hPh' = (IF hPh = "Activating" THEN "Active" ELSE hPh)
                            /\ cRStep' = "fin7"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "fin7" /\ cLnd = "open" /\ hrRecv
                            /\ cPh' = (IF cPh = "Activating" THEN "Active" ELSE cPh)
                            /\ /\ cRFin' = FALSE
                               /\ cRStep' = "ok"
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "abort" /\ fOOR \notin {"submitted", "cosigned"}
                            /\ IF cPh # "Cancelling" \/ cOA
                                  THEN /\ /\ cRFin' = FALSE
                                          /\ cRStep' = "idle"
                                       /\ UNCHANGED << cOA, fOOR >>
                                  ELSE /\ IF fOOR \in {"prepared", "failedPre"}
                                             THEN /\ /\ cOA' = TRUE
                                                     /\ cRStep' = "cancel1"
                                                     /\ fOOR' = "failedPre"
                                                  /\ cRFin' = cRFin
                                             ELSE /\ /\ cRFin' = FALSE
                                                     /\ cRStep' = "idle"
                                                  /\ UNCHANGED << cOA, fOOR >>
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "cancel1"
                            /\ cLnd' = (IF cLnd \in {"flow", "sent"} THEN "none"
                                        ELSE IF cLnd = "pending" THEN "closed" ELSE cLnd)
                            /\ cRStep' = "cancel2"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "cancel2" /\ hUp
                            /\ IF Proposed /\ hPh = "Failed"
                                  THEN /\ cRStep' = "cancel3"
                                       /\ UNCHANGED << cRFin, hPh, hOA, hDrive, 
                                                       hAgain >>
                                  ELSE /\ IF hOA \/ (hSrc /\ ~hOF /\
                                              hPh \in {"Negotiating", "Cancelling", "BackingReady"})
                                             THEN /\ hOA' = TRUE
                                                  /\ hPh' = (IF hPh = "Failed" THEN hPh ELSE "Cancelling")
                                                  /\ IF hRStep = "idle"
                                                        THEN /\ hDrive' = TRUE
                                                             /\ UNCHANGED hAgain
                                                        ELSE /\ hAgain' = TRUE
                                                             /\ UNCHANGED hDrive
                                                  /\ cRStep' = "cancel3"
                                                  /\ cRFin' = cRFin
                                             ELSE /\ /\ cRFin' = FALSE
                                                     /\ cRStep' = "idle"
                                                  /\ UNCHANGED << hPh, hOA, 
                                                                  hDrive, 
                                                                  hAgain >>
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hSrc, hAuth, hBk, hCF, hHF, hOF, hCR, hHR, hReq, hSig, hLnd, hKind, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "cancel3"
                            /\ cPh' = (IF cPh = "Cancelling" THEN "Failed" ELSE cPh)
                            /\ cRStep' = "ok"
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "mat1"
                            /\ IF cPh # "Materializing"
                                  THEN /\ cRStep' = "idle"
                                       /\ UNCHANGED << cLnd, unrolled, 
                                                       srcSpent >>
                                  ELSE /\ cLnd' = (IF cLnd = "pending" THEN "open" ELSE cLnd)
                                       /\ unrolled' = TRUE
                                       /\ srcSpent' = TRUE
                                       /\ cRStep' = "mat2"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "mat2" /\ (chanSpend # "none" \/ ~kFinal)
                            /\ IF cPh # "Materializing"
                                  THEN /\ cRStep' = "idle"
                                       /\ UNCHANGED << cPh, chanSpend >>
                                  ELSE /\ IF chanSpend = "checkpoint"
                                             THEN /\ cRStep' = "idle"
                                                  /\ UNCHANGED << cPh, 
                                                                  chanSpend >>
                                             ELSE /\ chanSpend' = "backing"
                                                  /\ cPh' = "OnChain"
                                                  /\ cRStep' = IF cConf THEN "fc" ELSE "ok"
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "fc"
                            /\ IF cPh = "OnChain"
                                  THEN /\ commitPub' = TRUE
                                  ELSE /\ TRUE
                                       /\ UNCHANGED commitPub
                            /\ cRStep' = "ok"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "coopReq" /\ hUp
                            /\ IF cPh = "Active"
                                  THEN /\ /\ cPh' = "CoopClosing"
                                          /\ cRStep' = "coopQ"
                                          /\ cReq' = coops
                                  ELSE /\ cRStep' = "idle"
                                       /\ UNCHANGED << cPh, cReq >>
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "coopQ"
                            /\ IF cPh # "CoopClosing"
                                  THEN /\ cRStep' = "idle"
                                       /\ UNCHANGED localFailed
                                  ELSE /\ IF cSig # 0
                                             THEN /\ cRStep' = "coopConfirm"
                                                  /\ UNCHANGED localFailed
                                             ELSE /\ \/ /\ cRStep' = "coopComplete"
                                                        /\ UNCHANGED localFailed
                                                     \/ /\ "LocalCloseFail" \in Faults /\ ~localFailed
                                                        /\ /\ cRStep' = "coopAbort"
                                                           /\ localFailed' = TRUE
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, hubSigned>>
                         \/ /\ cUp /\ cRStep = "coopComplete" /\ hUp
                            /\ IF hSig # 0
                                  THEN /\ IF hSig = cReq
                                             THEN /\ /\ cRStep' = "coopConfirm"
                                                     /\ cSig' = hSig
                                             ELSE /\ cRStep' = "idle"
                                                  /\ cSig' = cSig
                                       /\ UNCHANGED << hPh, hReq, hSig, 
                                                       hubSigned >>
                                  ELSE /\ IF hPh = "Active" \/
                                             (hPh = "CoopClosing" /\ hReq = cReq)
                                             THEN /\ \/ /\ /\ hPh' = "CoopClosing"
                                                           /\ hReq' = cReq
                                                           /\ hSig' = cReq
                                                           /\ hubSigned' = (hubSigned \union {cReq})
                                                        /\ IF "LostReply" \in Faults
                                                              THEN /\ \/ /\ cRStep' = "coopSigned"
                                                                      \/ /\ cRStep' = "idle"
                                                              ELSE /\ cRStep' = "coopSigned"
                                                     \/ /\ "HubRejectsClose" \in Faults
                                                        /\ /\ hPh' = "CoopClosing"
                                                           /\ hReq' = cReq
                                                        /\ cRStep' = IF Proposed THEN "coopAbort" ELSE "idle"
                                                        /\ UNCHANGED <<hSig, hubSigned>>
                                             ELSE /\ cRStep' = "idle"
                                                  /\ UNCHANGED << hPh, hReq, 
                                                                  hSig, 
                                                                  hubSigned >>
                                       /\ cSig' = cSig
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cLnd, cKind, cRFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed>>
                         \/ /\ cUp /\ cRStep = "coopSigned"
                            /\ IF cPh = "CoopClosing"
                                  THEN /\ cSig' = cReq
                                       /\ cRStep' = "coopConfirm"
                                  ELSE /\ cRStep' = "idle"
                                       /\ cSig' = cSig
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "coopConfirm" /\ hUp
                            /\ IF hSig = cSig /\ hPh = "CoopClosing"
                                  THEN /\ hPh' = "CoopCloseSigned"
                                       /\ cRStep' = "coopReady"
                                  ELSE /\ IF hSig = cSig /\
                                             hPh \in {"CoopCloseSigned", "CoopClosePublished",
                                                      "Closed"}
                                             THEN /\ cRStep' = "coopReady"
                                             ELSE /\ cRStep' = "idle"
                                       /\ hPh' = hPh
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "coopReady"
                            /\ IF cPh = "CoopClosing" /\ cSig # 0
                                  THEN /\ cPh' = "CoopCloseSigned"
                                       /\ cRStep' = "coopSettle"
                                  ELSE /\ cRStep' = "idle"
                                       /\ cPh' = cPh
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "coopSettle"
                            /\ IF cPh # "CoopCloseSigned"
                                  THEN /\ cRStep' = "idle"
                                       /\ kOOR' = kOOR
                                  ELSE /\ kOOR' = (IF kOOR = "none" THEN "submitted" ELSE kOOR)
                                       /\ cRStep' = "coopWait"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "coopWait" /\
                               kOOR \in {"completed", "failedPre", "failedPost"}
                            /\ IF cPh # "CoopCloseSigned"
                                  THEN /\ cRStep' = "idle"
                                       /\ cPh' = cPh
                                  ELSE /\ IF kOOR = "completed"
                                             THEN /\ cRStep' = "coopPub"
                                                  /\ cPh' = cPh
                                             ELSE /\ IF ~Proposed
                                                        THEN /\ cRStep' = "idle"
                                                             /\ cPh' = cPh
                                                        ELSE /\ IF kOOR = "failedPost" /\ kFinal
                                                                   THEN /\ cRStep' = "coopPub"
                                                                        /\ cPh' = cPh
                                                                   ELSE /\ /\ cPh' = "Materializing"
                                                                           /\ cRStep' = "mat1"
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "coopPub"
                            /\ IF cPh \in {"CoopCloseSigned", "CoopClosePublished"}
                                  THEN /\ cPh' = "CoopClosePublished"
                                       /\ cRStep' = "coopNotify"
                                  ELSE /\ cRStep' = "idle"
                                       /\ cPh' = cPh
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "coopNotify" /\ hUp /\
                               (hPh # "CoopCloseSigned" \/ ~HubPayout \/ kFinal)
                            /\ IF cPh # "CoopClosePublished"
                                  THEN /\ cRStep' = "idle"
                                       /\ UNCHANGED << hPh, hLnd, hKind >>
                                  ELSE /\ IF hSig # cSig
                                             THEN /\ cRStep' = "idle"
                                                  /\ UNCHANGED << hPh, hLnd, 
                                                                  hKind >>
                                             ELSE /\ IF hPh \in {"CoopCloseSigned", "CoopClosePublished"}
                                                        THEN /\ /\ cRStep' = "coopFin"
                                                                /\ hKind' = "coop"
                                                                /\ hLnd' = "closed"
                                                                /\ hPh' = "Closed"
                                                        ELSE /\ IF hPh = "Closed"
                                                                   THEN /\ cRStep' = "coopFin"
                                                                   ELSE /\ cRStep' = "idle"
                                                             /\ UNCHANGED << hPh, 
                                                                             hLnd, 
                                                                             hKind >>
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "coopFin"
                            /\ IF cPh = "CoopClosePublished"
                                  THEN /\ /\ cKind' = "coop"
                                          /\ cLnd' = "closed"
                                          /\ cPh' = "Closed"
                                          /\ cRStep' = "ok"
                                  ELSE /\ cRStep' = "idle"
                                       /\ UNCHANGED << cPh, cLnd, cKind >>
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "coopAbort" /\ hUp
                            /\ IF hSig # 0
                                  THEN /\ cRStep' = "idle"
                                       /\ UNCHANGED << hPh, hReq >>
                                  ELSE /\ IF hPh = "CoopClosing"
                                             THEN /\ /\ cRStep' = "coopAbort2"
                                                     /\ hPh' = "Active"
                                                     /\ hReq' = 0
                                             ELSE /\ IF hPh = "Active"
                                                        THEN /\ cRStep' = "coopAbort2"
                                                        ELSE /\ cRStep' = "idle"
                                                  /\ UNCHANGED << hPh, hReq >>
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep = "coopAbort2"
                            /\ IF cPh = "CoopClosing" /\ cSig = 0
                                  THEN /\ /\ cPh' = "Active"
                                          /\ cRStep' = "ok"
                                          /\ cReq' = 0
                                  ELSE /\ cRStep' = "idle"
                                       /\ UNCHANGED << cPh, cReq >>
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cRStep \in RemoteSteps /\ ~hUp
                            /\ /\ cRFin' = FALSE
                               /\ cRStep' = "idle"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                      /\ UNCHANGED <<cDrive, cAgain>>
                   \/ /\ cRStep = "ok"
                      /\ /\ cAgain' = FALSE
                         /\ cDrive' = cAgain
                         /\ cRStep' = "idle"
                      /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cRFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                /\ UNCHANGED << cConf, cUp, cStep, cFin, cXStep, cXFin, hConf, 
                                hUp, hRStep, fsRecv, hrRecv, vtxo, kFinal, 
                                expiring, preExpired, crashes, coops >>

ClientReaper == /\ \/ /\ cUp /\ (cPrep \/ Proposed) /\ ~cSrc /\ preExpired /\
                         cPh \in {"Requested", "Cancelling"} /\
                         fOOR \in {"none", "failedPre"}
                      /\ cPh' = "Failed"
                      /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXStep, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                   \/ /\ cUp /\ cPrep /\ ~cSrc /\ fOOR = "prepared" /\
                         cPh \in {"Requested", "Cancelling"}
                      /\ cSrc' = TRUE
                      /\ cPh' = (IF cPh = "Requested" THEN "Negotiating" ELSE cPh)
                      /\ UNCHANGED <<cPrep, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXStep, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                   \/ /\ cUp /\ cSrc /\ cPh = "Negotiating" /\ ~hSrc /\ hUp /\
                         hPh \in {"Requested", "Negotiating"}
                      /\ hSrc' = TRUE
                      /\ hPh' = (IF hPh = "Requested" THEN "Negotiating" ELSE hPh)
                      /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXStep, cXFin, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                   \/ /\ cUp /\ cSrc /\ preExpired /\
                         (Proposed \/ (hUp /\ hSrc)) /\
                         cPh \in {"Requested", "Negotiating"}
                      /\ cPh' = "Cancelling"
                      /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXStep, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                   \/ /\ cUp /\ cXStep = "idle" /\ cSrc /\ cPh = "Cancelling" /\
                         fOOR \in {"prepared", "failedPre"}
                      /\ fOOR' = "failedPre"
                      /\ cOA' = TRUE
                      /\ cXStep' = "cancel1"
                      /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                   \/ /\ cUp /\ Proposed /\ cPh = "Failed" /\ fOOR = "prepared"
                      /\ fOOR' = "failedPre"
                      /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXStep, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                   \/ /\ \/ /\ cUp /\ cXStep = "reg" /\ hUp
                            /\ hPh' = (IF hPh = "None" THEN "Requested" ELSE hPh)
                            /\ cXStep' = "local"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "local"
                            /\ cPh' = (IF cPh = "None" THEN "Requested" ELSE cPh)
                            /\ cXStep' = "prep"
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "prep"
                            /\ IF cPh = "Requested"
                                  THEN /\ cPrep' = TRUE
                                       /\ cXStep' = "oorprep"
                                  ELSE /\ cXStep' = "idle"
                                       /\ cPrep' = cPrep
                            /\ UNCHANGED <<cPh, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "oorprep"
                            /\ fOOR' = (IF fOOR = "none" THEN "prepared" ELSE fOOR)
                            /\ cXStep' = "bindHub"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "bindHub" /\ hUp
                            /\ hSrc' = TRUE
                            /\ hPh' = (IF hPh = "Requested" THEN "Negotiating" ELSE hPh)
                            /\ cXStep' = "bindLocal"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "bindLocal"
                            /\ IF cPh \in {"Requested", "Negotiating", "Cancelling"}
                                  THEN /\ cSrc' = TRUE
                                       /\ cPh' = (IF cPh = "Requested" THEN "Negotiating" ELSE cPh)
                                       /\ cXStep' = "neg"
                                       /\ cXFin' = TRUE
                                  ELSE /\ cXStep' = "idle"
                                       /\ UNCHANGED << cPh, cSrc, cXFin >>
                            /\ UNCHANGED <<cPrep, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "neg"
                            /\ IF cPh # "Negotiating"
                                  THEN /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ UNCHANGED << cPh, cLnd, hLnd >>
                                  ELSE /\ IF cBk /\ cLnd = "pending"
                                             THEN /\ cXStep' = "fin1"
                                                  /\ UNCHANGED << cPh, cLnd, 
                                                                  cXFin, hLnd >>
                                             ELSE /\ IF cBk /\ cCF
                                                        THEN /\ /\ cXFin' = FALSE
                                                                /\ cXStep' = "idle"
                                                             /\ UNCHANGED << cPh, 
                                                                             cLnd, 
                                                                             hLnd >>
                                                        ELSE /\ IF cLnd \notin {"flow", "sent"} /\ cAuth
                                                                   THEN /\ /\ cPh' = "Cancelling"
                                                                           /\ cXFin' = FALSE
                                                                           /\ cXStep' = "abort"
                                                                        /\ UNCHANGED << cLnd, 
                                                                                        hLnd >>
                                                                   ELSE /\ IF cLnd = "sent"
                                                                              THEN /\ cXStep' = "waitFS"
                                                                                   /\ UNCHANGED << cLnd, 
                                                                                                   hLnd >>
                                                                              ELSE /\ IF cLnd = "flow"
                                                                                         THEN /\ cXStep' = "auth"
                                                                                              /\ UNCHANGED << cLnd, 
                                                                                                              hLnd >>
                                                                                         ELSE /\ hUp
                                                                                              /\ cLnd' = "flow"
                                                                                              /\ hLnd' = (IF hLnd = "none" THEN "rsv" ELSE hLnd)
                                                                                              /\ cXStep' = "auth"
                                                                        /\ UNCHANGED << cPh, 
                                                                                        cXFin >>
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "auth"
                            /\ IF cPh = "Negotiating"
                                  THEN /\ cAuth' = TRUE
                                       /\ cXStep' = "sign"
                                       /\ cXFin' = cXFin
                                  ELSE /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ cAuth' = cAuth
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "sign" /\ hUp
                            /\ IF hPh = "Negotiating" /\ hLnd = "rsv"
                                  THEN /\ hAuth' = TRUE
                                       /\ cXStep' = "instHub"
                                       /\ cXFin' = cXFin
                                  ELSE /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ hAuth' = hAuth
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "instHub" /\ hUp
                            /\ IF hPh = "Negotiating" /\ hAuth
                                  THEN /\ hBk' = TRUE
                                       /\ cXStep' = "instLocal"
                                       /\ cXFin' = cXFin
                                  ELSE /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ hBk' = hBk
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "instLocal"
                            /\ IF cPh = "Negotiating"
                                  THEN /\ cBk' = TRUE
                                       /\ cXStep' = "fcSend"
                                       /\ cXFin' = cXFin
                                  ELSE /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ cBk' = cBk
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "fcSend" /\ cLnd = "flow"
                            /\ cLnd' = "sent"
                            /\ fcSt' = (IF fcSt = "none" THEN "queued" ELSE fcSt)
                            /\ cXStep' = "waitFS"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "waitFS" /\ (fsRecv \/ cLnd # "sent")
                            /\ IF cLnd = "sent"
                                  THEN /\ /\ cLnd' = "pending"
                                          /\ cXStep' = "fin1"
                                       /\ cXFin' = cXFin
                                  ELSE /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ cLnd' = cLnd
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "fin1" /\ cLnd = "pending"
                            /\ IF cPh \in {"Cancelling", "Failed"}
                                  THEN /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ cCF' = cCF
                                  ELSE /\ cCF' = TRUE
                                       /\ cXStep' = "fin2"
                                       /\ cXFin' = cXFin
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "fin2" /\ hUp /\ hLnd = "pending"
                            /\ IF hPh \in {"Cancelling", "Failed"}
                                  THEN /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ hHF' = hHF
                                  ELSE /\ hHF' = TRUE
                                       /\ cXStep' = "fin3"
                                       /\ cXFin' = cXFin
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "fin3" /\ hUp
                            /\ IF hPh \in {"Cancelling", "Failed"}
                                  THEN /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ UNCHANGED << hPh, hCF >>
                                  ELSE /\ hCF' = TRUE
                                       /\ hPh' = (IF hPh = "Negotiating" /\ hBk /\ hHF
                                                  THEN "BackingReady" ELSE hPh)
                                       /\ cXStep' = "fin4"
                                       /\ cXFin' = cXFin
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hSrc, hAuth, hBk, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "fin4"
                            /\ IF cPh \in {"Cancelling", "Failed"}
                                  THEN /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ UNCHANGED << cPh, cHF >>
                                  ELSE /\ IF cPh = "Negotiating" /\ cBk /\ cCF
                                             THEN /\ /\ cHF' = TRUE
                                                     /\ cPh' = "BackingReady"
                                                     /\ cXStep' = "commit"
                                                  /\ cXFin' = cXFin
                                             ELSE /\ /\ cHF' = TRUE
                                                     /\ cXFin' = FALSE
                                                     /\ cXStep' = "idle"
                                                  /\ cPh' = cPh
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "commit"
                            /\ IF cPh # "BackingReady" \/ cOF
                                  THEN /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ fOOR' = fOOR
                                  ELSE /\ IF fOOR = "prepared"
                                             THEN /\ fOOR' = IF expiring THEN "failedPre" ELSE "submitted"
                                                  /\ cXStep' = "commitWait"
                                             ELSE /\ cXStep' = "commitWait"
                                                  /\ fOOR' = fOOR
                                       /\ cXFin' = cXFin
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "commitWait" /\
                               fOOR \in {"completed", "failedPre", "failedPost"}
                            /\ IF cPh # "BackingReady"
                                  THEN /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ UNCHANGED << cPh, cOF, cOA, cUnk >>
                                  ELSE /\ IF fOOR = "completed"
                                             THEN /\ /\ cOF' = TRUE
                                                     /\ cXStep' = "rec1"
                                                  /\ UNCHANGED << cPh, cOA, 
                                                                  cUnk, cXFin >>
                                             ELSE /\ IF fOOR = "failedPre"
                                                        THEN /\ /\ cOA' = TRUE
                                                                /\ cPh' = "Cancelling"
                                                                /\ cXStep' = "cancel1"
                                                             /\ UNCHANGED << cUnk, 
                                                                             cXFin >>
                                                        ELSE /\ IF Proposed
                                                                   THEN /\ /\ cUnk' = TRUE
                                                                           /\ cXStep' = "resolve"
                                                                        /\ cXFin' = cXFin
                                                                   ELSE /\ /\ cXFin' = FALSE
                                                                           /\ cXStep' = "idle"
                                                                        /\ cUnk' = cUnk
                                                             /\ UNCHANGED << cPh, 
                                                                             cOA >>
                                                  /\ cOF' = cOF
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cCR, cHR, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "resolve" /\ Proposed
                            /\ IF cPh # "BackingReady" \/ ~cUnk
                                  THEN /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ UNCHANGED << cPh, cOF, cOA, cUnk >>
                                  ELSE /\ IF vtxo
                                             THEN /\ /\ cOF' = TRUE
                                                     /\ cUnk' = FALSE
                                                     /\ cXStep' = "rec1"
                                                  /\ UNCHANGED << cPh, cOA >>
                                             ELSE /\ /\ cOA' = TRUE
                                                     /\ cPh' = "Cancelling"
                                                     /\ cUnk' = FALSE
                                                     /\ cXStep' = "cancel1"
                                                  /\ cOF' = cOF
                                       /\ cXFin' = cXFin
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cCR, cHR, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "rec1"
                            /\ IF cPh = "BackingReady" /\ cOF
                                  THEN /\ cCR' = TRUE
                                       /\ cXStep' = "rec2"
                                       /\ cXFin' = cXFin
                                  ELSE /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ cCR' = cCR
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "rec2" /\ hUp
                            /\ IF HReady /\ ~hOA /\ hPh \notin {"Cancelling", "Failed"}
                                  THEN /\ hCR' = TRUE
                                       /\ hHR' = TRUE
                                       /\ IF hPh = "BackingReady" /\ hOF
                                             THEN /\ hPh' = "Activating"
                                                  /\ IF hRStep = "idle"
                                                        THEN /\ hDrive' = TRUE
                                                             /\ UNCHANGED hAgain
                                                        ELSE /\ hAgain' = TRUE
                                                             /\ UNCHANGED hDrive
                                             ELSE /\ TRUE
                                                  /\ UNCHANGED << hPh, hDrive, 
                                                                  hAgain >>
                                       /\ cXStep' = "rec3"
                                       /\ cXFin' = cXFin
                                  ELSE /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ UNCHANGED << hPh, hCR, hHR, hDrive, 
                                                       hAgain >>
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hReq, hSig, hLnd, hKind, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "rec3"
                            /\ cHR' = TRUE
                            /\ IF cPh = "BackingReady" /\ cOF /\ cCR
                                  THEN /\ /\ cPh' = "Activating"
                                          /\ cXStep' = "act"
                                       /\ cXFin' = cXFin
                                  ELSE /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ cPh' = cPh
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "act"
                            /\ IF cPh # "Activating"
                                  THEN /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ UNCHANGED << cLnd, crSt >>
                                  ELSE /\ cLnd' = (IF cLnd = "pending" THEN "open" ELSE cLnd)
                                       /\ crSt' = (IF crSt = "none" THEN "queued" ELSE crSt)
                                       /\ cXStep' = (IF cXFin \/ Proposed THEN "fin5" ELSE "ok")
                                       /\ cXFin' = cXFin
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "fin5" /\ hUp
                            /\ IF hOF
                                  THEN /\ cXStep' = "fin6"
                                       /\ UNCHANGED << cXFin, hPh, hOF, hDrive, 
                                                       hAgain >>
                                  ELSE /\ IF hPh = "BackingReady" /\ HReady
                                             THEN /\ hOF' = TRUE
                                                  /\ IF hCR /\ hHR
                                                        THEN /\ hPh' = "Activating"
                                                             /\ IF hRStep = "idle"
                                                                   THEN /\ hDrive' = TRUE
                                                                        /\ UNCHANGED hAgain
                                                                   ELSE /\ hAgain' = TRUE
                                                                        /\ UNCHANGED hDrive
                                                        ELSE /\ TRUE
                                                             /\ UNCHANGED << hPh, 
                                                                             hDrive, 
                                                                             hAgain >>
                                                  /\ IF "LostReply" \in Faults
                                                        THEN /\ \/ /\ cXStep' = "fin6"
                                                                   /\ cXFin' = cXFin
                                                                \/ /\ /\ cXFin' = FALSE
                                                                      /\ cXStep' = "idle"
                                                        ELSE /\ cXStep' = "fin6"
                                                             /\ cXFin' = cXFin
                                             ELSE /\ /\ cXFin' = FALSE
                                                     /\ cXStep' = "idle"
                                                  /\ UNCHANGED << hPh, hOF, 
                                                                  hDrive, 
                                                                  hAgain >>
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hSrc, hAuth, hBk, hCF, hHF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "fin6" /\ hUp /\ hLnd = "open" /\ crSt = "done"
                            /\ hPh' = (IF hPh = "Activating" THEN "Active" ELSE hPh)
                            /\ cXStep' = "fin7"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "fin7" /\ cLnd = "open" /\ hrRecv
                            /\ cPh' = (IF cPh = "Activating" THEN "Active" ELSE cPh)
                            /\ /\ cXFin' = FALSE
                               /\ cXStep' = "ok"
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "abort" /\ fOOR \notin {"submitted", "cosigned"}
                            /\ IF cPh # "Cancelling" \/ cOA
                                  THEN /\ /\ cXFin' = FALSE
                                          /\ cXStep' = "idle"
                                       /\ UNCHANGED << cOA, fOOR >>
                                  ELSE /\ IF fOOR \in {"prepared", "failedPre"}
                                             THEN /\ /\ cOA' = TRUE
                                                     /\ cXStep' = "cancel1"
                                                     /\ fOOR' = "failedPre"
                                                  /\ cXFin' = cXFin
                                             ELSE /\ /\ cXFin' = FALSE
                                                     /\ cXStep' = "idle"
                                                  /\ UNCHANGED << cOA, fOOR >>
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "cancel1"
                            /\ cLnd' = (IF cLnd \in {"flow", "sent"} THEN "none"
                                        ELSE IF cLnd = "pending" THEN "closed" ELSE cLnd)
                            /\ cXStep' = "cancel2"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "cancel2" /\ hUp
                            /\ IF Proposed /\ hPh = "Failed"
                                  THEN /\ cXStep' = "cancel3"
                                       /\ UNCHANGED << cXFin, hPh, hOA, hDrive, 
                                                       hAgain >>
                                  ELSE /\ IF hOA \/ (hSrc /\ ~hOF /\
                                              hPh \in {"Negotiating", "Cancelling", "BackingReady"})
                                             THEN /\ hOA' = TRUE
                                                  /\ hPh' = (IF hPh = "Failed" THEN hPh ELSE "Cancelling")
                                                  /\ IF hRStep = "idle"
                                                        THEN /\ hDrive' = TRUE
                                                             /\ UNCHANGED hAgain
                                                        ELSE /\ hAgain' = TRUE
                                                             /\ UNCHANGED hDrive
                                                  /\ cXStep' = "cancel3"
                                                  /\ cXFin' = cXFin
                                             ELSE /\ /\ cXFin' = FALSE
                                                     /\ cXStep' = "idle"
                                                  /\ UNCHANGED << hPh, hOA, 
                                                                  hDrive, 
                                                                  hAgain >>
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hSrc, hAuth, hBk, hCF, hHF, hOF, hCR, hHR, hReq, hSig, hLnd, hKind, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "cancel3"
                            /\ cPh' = (IF cPh = "Cancelling" THEN "Failed" ELSE cPh)
                            /\ cXStep' = "ok"
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "mat1"
                            /\ IF cPh # "Materializing"
                                  THEN /\ cXStep' = "idle"
                                       /\ UNCHANGED << cLnd, unrolled, 
                                                       srcSpent >>
                                  ELSE /\ cLnd' = (IF cLnd = "pending" THEN "open" ELSE cLnd)
                                       /\ unrolled' = TRUE
                                       /\ srcSpent' = TRUE
                                       /\ cXStep' = "mat2"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "mat2" /\ (chanSpend # "none" \/ ~kFinal)
                            /\ IF cPh # "Materializing"
                                  THEN /\ cXStep' = "idle"
                                       /\ UNCHANGED << cPh, chanSpend >>
                                  ELSE /\ IF chanSpend = "checkpoint"
                                             THEN /\ cXStep' = "idle"
                                                  /\ UNCHANGED << cPh, 
                                                                  chanSpend >>
                                             ELSE /\ chanSpend' = "backing"
                                                  /\ cPh' = "OnChain"
                                                  /\ cXStep' = IF cConf THEN "fc" ELSE "ok"
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "fc"
                            /\ IF cPh = "OnChain"
                                  THEN /\ commitPub' = TRUE
                                  ELSE /\ TRUE
                                       /\ UNCHANGED commitPub
                            /\ cXStep' = "ok"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "coopReq" /\ hUp
                            /\ IF cPh = "Active"
                                  THEN /\ /\ cPh' = "CoopClosing"
                                          /\ cReq' = coops
                                          /\ cXStep' = "coopQ"
                                  ELSE /\ cXStep' = "idle"
                                       /\ UNCHANGED << cPh, cReq >>
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "coopQ"
                            /\ IF cPh # "CoopClosing"
                                  THEN /\ cXStep' = "idle"
                                       /\ UNCHANGED localFailed
                                  ELSE /\ IF cSig # 0
                                             THEN /\ cXStep' = "coopConfirm"
                                                  /\ UNCHANGED localFailed
                                             ELSE /\ \/ /\ cXStep' = "coopComplete"
                                                        /\ UNCHANGED localFailed
                                                     \/ /\ "LocalCloseFail" \in Faults /\ ~localFailed
                                                        /\ /\ cXStep' = "coopAbort"
                                                           /\ localFailed' = TRUE
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, hubSigned>>
                         \/ /\ cUp /\ cXStep = "coopComplete" /\ hUp
                            /\ IF hSig # 0
                                  THEN /\ IF hSig = cReq
                                             THEN /\ /\ cSig' = hSig
                                                     /\ cXStep' = "coopConfirm"
                                             ELSE /\ cXStep' = "idle"
                                                  /\ cSig' = cSig
                                       /\ UNCHANGED << hPh, hReq, hSig, 
                                                       hubSigned >>
                                  ELSE /\ IF hPh = "Active" \/
                                             (hPh = "CoopClosing" /\ hReq = cReq)
                                             THEN /\ \/ /\ /\ hPh' = "CoopClosing"
                                                           /\ hReq' = cReq
                                                           /\ hSig' = cReq
                                                           /\ hubSigned' = (hubSigned \union {cReq})
                                                        /\ IF "LostReply" \in Faults
                                                              THEN /\ \/ /\ cXStep' = "coopSigned"
                                                                      \/ /\ cXStep' = "idle"
                                                              ELSE /\ cXStep' = "coopSigned"
                                                     \/ /\ "HubRejectsClose" \in Faults
                                                        /\ /\ hPh' = "CoopClosing"
                                                           /\ hReq' = cReq
                                                        /\ cXStep' = IF Proposed THEN "coopAbort" ELSE "idle"
                                                        /\ UNCHANGED <<hSig, hubSigned>>
                                             ELSE /\ cXStep' = "idle"
                                                  /\ UNCHANGED << hPh, hReq, 
                                                                  hSig, 
                                                                  hubSigned >>
                                       /\ cSig' = cSig
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cLnd, cKind, cXFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed>>
                         \/ /\ cUp /\ cXStep = "coopSigned"
                            /\ IF cPh = "CoopClosing"
                                  THEN /\ cSig' = cReq
                                       /\ cXStep' = "coopConfirm"
                                  ELSE /\ cXStep' = "idle"
                                       /\ cSig' = cSig
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "coopConfirm" /\ hUp
                            /\ IF hSig = cSig /\ hPh = "CoopClosing"
                                  THEN /\ hPh' = "CoopCloseSigned"
                                       /\ cXStep' = "coopReady"
                                  ELSE /\ IF hSig = cSig /\
                                             hPh \in {"CoopCloseSigned", "CoopClosePublished",
                                                      "Closed"}
                                             THEN /\ cXStep' = "coopReady"
                                             ELSE /\ cXStep' = "idle"
                                       /\ hPh' = hPh
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "coopReady"
                            /\ IF cPh = "CoopClosing" /\ cSig # 0
                                  THEN /\ cPh' = "CoopCloseSigned"
                                       /\ cXStep' = "coopSettle"
                                  ELSE /\ cXStep' = "idle"
                                       /\ cPh' = cPh
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "coopSettle"
                            /\ IF cPh # "CoopCloseSigned"
                                  THEN /\ cXStep' = "idle"
                                       /\ kOOR' = kOOR
                                  ELSE /\ kOOR' = (IF kOOR = "none" THEN "submitted" ELSE kOOR)
                                       /\ cXStep' = "coopWait"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "coopWait" /\
                               kOOR \in {"completed", "failedPre", "failedPost"}
                            /\ IF cPh # "CoopCloseSigned"
                                  THEN /\ cXStep' = "idle"
                                       /\ cPh' = cPh
                                  ELSE /\ IF kOOR = "completed"
                                             THEN /\ cXStep' = "coopPub"
                                                  /\ cPh' = cPh
                                             ELSE /\ IF ~Proposed
                                                        THEN /\ cXStep' = "idle"
                                                             /\ cPh' = cPh
                                                        ELSE /\ IF kOOR = "failedPost" /\ kFinal
                                                                   THEN /\ cXStep' = "coopPub"
                                                                        /\ cPh' = cPh
                                                                   ELSE /\ /\ cPh' = "Materializing"
                                                                           /\ cXStep' = "mat1"
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "coopPub"
                            /\ IF cPh \in {"CoopCloseSigned", "CoopClosePublished"}
                                  THEN /\ cPh' = "CoopClosePublished"
                                       /\ cXStep' = "coopNotify"
                                  ELSE /\ cXStep' = "idle"
                                       /\ cPh' = cPh
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "coopNotify" /\ hUp /\
                               (hPh # "CoopCloseSigned" \/ ~HubPayout \/ kFinal)
                            /\ IF cPh # "CoopClosePublished"
                                  THEN /\ cXStep' = "idle"
                                       /\ UNCHANGED << hPh, hLnd, hKind >>
                                  ELSE /\ IF hSig # cSig
                                             THEN /\ cXStep' = "idle"
                                                  /\ UNCHANGED << hPh, hLnd, 
                                                                  hKind >>
                                             ELSE /\ IF hPh \in {"CoopCloseSigned", "CoopClosePublished"}
                                                        THEN /\ /\ cXStep' = "coopFin"
                                                                /\ hKind' = "coop"
                                                                /\ hLnd' = "closed"
                                                                /\ hPh' = "Closed"
                                                        ELSE /\ IF hPh = "Closed"
                                                                   THEN /\ cXStep' = "coopFin"
                                                                   ELSE /\ cXStep' = "idle"
                                                             /\ UNCHANGED << hPh, 
                                                                             hLnd, 
                                                                             hKind >>
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "coopFin"
                            /\ IF cPh = "CoopClosePublished"
                                  THEN /\ /\ cKind' = "coop"
                                          /\ cLnd' = "closed"
                                          /\ cPh' = "Closed"
                                          /\ cXStep' = "ok"
                                  ELSE /\ cXStep' = "idle"
                                       /\ UNCHANGED << cPh, cLnd, cKind >>
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "coopAbort" /\ hUp
                            /\ IF hSig # 0
                                  THEN /\ cXStep' = "idle"
                                       /\ UNCHANGED << hPh, hReq >>
                                  ELSE /\ IF hPh = "CoopClosing"
                                             THEN /\ /\ cXStep' = "coopAbort2"
                                                     /\ hPh' = "Active"
                                                     /\ hReq' = 0
                                             ELSE /\ IF hPh = "Active"
                                                        THEN /\ cXStep' = "coopAbort2"
                                                        ELSE /\ cXStep' = "idle"
                                                  /\ UNCHANGED << hPh, hReq >>
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep = "coopAbort2"
                            /\ IF cPh = "CoopClosing" /\ cSig = 0
                                  THEN /\ /\ cPh' = "Active"
                                          /\ cReq' = 0
                                          /\ cXStep' = "ok"
                                  ELSE /\ cXStep' = "idle"
                                       /\ UNCHANGED << cPh, cReq >>
                            /\ UNCHANGED <<cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                         \/ /\ cUp /\ cXStep \in RemoteSteps /\ ~hUp
                            /\ /\ cXFin' = FALSE
                               /\ cXStep' = "idle"
                            /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                   \/ /\ cXStep = "ok"
                      /\ cXStep' = "idle"
                      /\ UNCHANGED <<cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, cHR, cUnk, cReq, cSig, cLnd, cKind, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hReq, hSig, hLnd, hKind, hDrive, hAgain, fcSt, crSt, fOOR, kOOR, unrolled, srcSpent, chanSpend, commitPub, localFailed, hubSigned>>
                /\ UNCHANGED << cConf, cUp, cStep, cFin, cRStep, cRFin, cDrive, 
                                cAgain, hConf, hUp, hRStep, fsRecv, hrRecv, 
                                vtxo, kFinal, expiring, preExpired, crashes, 
                                coops >>

ClientWatch == /\ \/ /\ cUp /\ srcSpent /\ CRecAvail /\ cSrc /\ ~cConf /\ cOF /\
                        (cPh \in ProtectPhases \/ cPh \in SpentKeepPhases) /\
                        (cPh # "Closed" \/ cSig # 0)
                     /\ cConf' = TRUE
                     /\ IF cPh \in ProtectPhases
                           THEN /\ cPh' = "Materializing"
                                /\ cReq' = (IF cSig = 0 THEN 0 ELSE cReq)
                           ELSE /\ TRUE
                                /\ UNCHANGED << cPh, cReq >>
                     /\ IF cRStep = "idle"
                           THEN /\ cDrive' = TRUE
                                /\ UNCHANGED cAgain
                           ELSE /\ cAgain' = TRUE
                                /\ UNCHANGED cDrive
                     /\ UNCHANGED <<cSig, cLnd, cKind>>
                  \/ /\ cUp /\ expiring /\ cSrc /\ cOF /\ CRecAvail /\
                        cPh \in ProtectPhases
                     /\ cPh' = "Materializing"
                     /\ cReq' = (IF cSig = 0 THEN 0 ELSE cReq)
                     /\ IF cRStep = "idle"
                           THEN /\ cDrive' = TRUE
                                /\ UNCHANGED cAgain
                           ELSE /\ cAgain' = TRUE
                                /\ UNCHANGED cDrive
                     /\ UNCHANGED <<cConf, cSig, cLnd, cKind>>
                  \/ /\ cUp /\ cSig # 0 /\ chanSpend = "checkpoint" /\
                        cPh \in {"Materializing", "OnChain"}
                     /\ cPh' = "CoopClosePublished"
                     /\ IF cRStep = "idle"
                           THEN /\ cDrive' = TRUE
                                /\ UNCHANGED cAgain
                           ELSE /\ cAgain' = TRUE
                                /\ UNCHANGED cDrive
                     /\ UNCHANGED <<cConf, cReq, cSig, cLnd, cKind>>
                  \/ /\ cUp /\ chanSpend = "backing" /\
                        cLnd \in {"pending", "open"} /\
                        cPh \in ObservePhases \ {"OnChain"}
                     /\ cPh' = "OnChain"
                     /\ cReq' = 0
                     /\ cSig' = 0
                     /\ UNCHANGED <<cConf, cLnd, cKind, cDrive, cAgain>>
                  \/ /\ cUp /\ commitPub /\ cLnd \in {"pending", "open"} /\
                        cPh \in ObservePhases
                     /\ cLnd' = "closed"
                     /\ cPh' = "Closed"
                     /\ cKind' = "force"
                     /\ UNCHANGED <<cConf, cReq, cSig, cDrive, cAgain>>
               /\ UNCHANGED << cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, 
                               cCR, cHR, cUnk, cUp, cStep, cFin, cRStep, cRFin, 
                               cXStep, cXFin, hPh, hSrc, hAuth, hBk, hCF, hHF, 
                               hOF, hOA, hCR, hHR, hConf, hReq, hSig, hLnd, 
                               hKind, hUp, hRStep, hDrive, hAgain, fcSt, crSt, 
                               fsRecv, hrRecv, fOOR, vtxo, kOOR, kFinal, 
                               unrolled, srcSpent, chanSpend, commitPub, 
                               expiring, preExpired, crashes, coops, 
                               localFailed, hubSigned >>

ClientRetry == /\ cUp /\ Proposed /\ cStep = "idle" /\ cRStep = "idle" /\
                  ~cDrive /\ CEntry # "ok"
               /\ cDrive' = TRUE
               /\ UNCHANGED << cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, 
                               cOA, cCR, cHR, cConf, cUnk, cReq, cSig, cLnd, 
                               cKind, cUp, cStep, cFin, cRStep, cRFin, cXStep, 
                               cXFin, cAgain, hPh, hSrc, hAuth, hBk, hCF, hHF, 
                               hOF, hOA, hCR, hHR, hConf, hReq, hSig, hLnd, 
                               hKind, hUp, hRStep, hDrive, hAgain, fcSt, crSt, 
                               fsRecv, hrRecv, fOOR, vtxo, kOOR, kFinal, 
                               unrolled, srcSpent, chanSpend, commitPub, 
                               expiring, preExpired, crashes, coops, 
                               localFailed, hubSigned >>

HubResume == /\ \/ /\ hUp /\ hRStep = "idle" /\ hDrive
                   /\ IF HEntry = "ok"
                         THEN /\ /\ hAgain' = FALSE
                                 /\ hDrive' = hAgain
                              /\ UNCHANGED hRStep
                         ELSE /\ hRStep' = HEntry
                              /\ UNCHANGED << hDrive, hAgain >>
                   /\ UNCHANGED <<hPh, hLnd, hKind, hrRecv, unrolled, srcSpent, chanSpend, commitPub>>
                \/ /\ hUp /\ hRStep = "hact"
                   /\ IF hPh = "Activating"
                         THEN /\ hLnd' = (IF hLnd = "pending" THEN "open" ELSE hLnd)
                              /\ hrRecv' = TRUE
                         ELSE /\ TRUE
                              /\ UNCHANGED << hLnd, hrRecv >>
                   /\ hRStep' = "ok"
                   /\ UNCHANGED <<hPh, hKind, hDrive, hAgain, unrolled, srcSpent, chanSpend, commitPub>>
                \/ /\ hUp /\ hRStep = "hcancel"
                   /\ IF hPh = "Cancelling"
                         THEN /\ hLnd' = (IF hLnd = "rsv" THEN "none"
                                          ELSE IF hLnd = "pending" THEN "closed" ELSE hLnd)
                              /\ hPh' = "Failed"
                         ELSE /\ TRUE
                              /\ UNCHANGED << hPh, hLnd >>
                   /\ hRStep' = "ok"
                   /\ UNCHANGED <<hKind, hDrive, hAgain, hrRecv, unrolled, srcSpent, chanSpend, commitPub>>
                \/ /\ hUp /\ hRStep = "hmat1"
                   /\ IF hPh = "Materializing"
                         THEN /\ hLnd' = (IF hLnd = "pending" THEN "open" ELSE hLnd)
                              /\ unrolled' = TRUE
                              /\ srcSpent' = TRUE
                              /\ hRStep' = "hmat2"
                         ELSE /\ hRStep' = "idle"
                              /\ UNCHANGED << hLnd, unrolled, srcSpent >>
                   /\ UNCHANGED <<hPh, hKind, hDrive, hAgain, hrRecv, chanSpend, commitPub>>
                \/ /\ hUp /\ hRStep = "hmat2" /\ (chanSpend # "none" \/ ~kFinal)
                   /\ IF hPh # "Materializing" \/ chanSpend = "checkpoint"
                         THEN /\ hRStep' = "idle"
                              /\ UNCHANGED << hPh, chanSpend >>
                         ELSE /\ chanSpend' = "backing"
                              /\ hPh' = "OnChain"
                              /\ hRStep' = IF hConf THEN "hfc" ELSE "ok"
                   /\ UNCHANGED <<hLnd, hKind, hDrive, hAgain, hrRecv, unrolled, srcSpent, commitPub>>
                \/ /\ hUp /\ hRStep = "hfc"
                   /\ IF hPh = "OnChain"
                         THEN /\ commitPub' = TRUE
                         ELSE /\ TRUE
                              /\ UNCHANGED commitPub
                   /\ hRStep' = "ok"
                   /\ UNCHANGED <<hPh, hLnd, hKind, hDrive, hAgain, hrRecv, unrolled, srcSpent, chanSpend>>
                \/ /\ hUp /\ hRStep = "hsettle"
                   /\ IF hPh = "CoopCloseSigned" /\ HubPayout /\ kFinal
                         THEN /\ /\ hKind' = "coop"
                                 /\ hLnd' = "closed"
                                 /\ hPh' = "Closed"
                         ELSE /\ TRUE
                              /\ UNCHANGED << hPh, hLnd, hKind >>
                   /\ hRStep' = "ok"
                   /\ UNCHANGED <<hDrive, hAgain, hrRecv, unrolled, srcSpent, chanSpend, commitPub>>
                \/ /\ hUp /\ hRStep = "hfinal"
                   /\ IF hPh = "CoopClosePublished"
                         THEN /\ /\ hKind' = "coop"
                                 /\ hLnd' = "closed"
                                 /\ hPh' = "Closed"
                         ELSE /\ TRUE
                              /\ UNCHANGED << hPh, hLnd, hKind >>
                   /\ hRStep' = "ok"
                   /\ UNCHANGED <<hDrive, hAgain, hrRecv, unrolled, srcSpent, chanSpend, commitPub>>
                \/ /\ hRStep = "ok"
                   /\ /\ hAgain' = FALSE
                      /\ hDrive' = hAgain
                      /\ hRStep' = "idle"
                   /\ UNCHANGED <<hPh, hLnd, hKind, hrRecv, unrolled, srcSpent, chanSpend, commitPub>>
             /\ UNCHANGED << cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, 
                             cCR, cHR, cConf, cUnk, cReq, cSig, cLnd, cKind, 
                             cUp, cStep, cFin, cRStep, cRFin, cXStep, cXFin, 
                             cDrive, cAgain, hSrc, hAuth, hBk, hCF, hHF, hOF, 
                             hOA, hCR, hHR, hConf, hReq, hSig, hUp, fcSt, crSt, 
                             fsRecv, fOOR, vtxo, kOOR, kFinal, expiring, 
                             preExpired, crashes, coops, localFailed, 
                             hubSigned >>

HubLane == /\ \/ /\ hUp /\ fcSt = "queued" /\
                    (hLnd = "rsv" \/ hPh \in {"Closed", "Failed"} \/ hHF)
                 /\ IF hLnd = "rsv"
                       THEN /\ /\ fcSt' = "dispatching"
                               /\ hLnd' = "pending"
                       ELSE /\ fcSt' = "done"
                            /\ hLnd' = hLnd
                 /\ UNCHANGED <<crSt, fsRecv>>
              \/ /\ hUp /\ fcSt = "dispatching"
                 /\ /\ fcSt' = "done"
                    /\ fsRecv' = TRUE
                 /\ UNCHANGED <<hLnd, crSt>>
              \/ /\ hUp /\ fcSt = "done" /\ crSt = "queued"
                 /\ crSt' = "done"
                 /\ UNCHANGED <<hLnd, fcSt, fsRecv>>
           /\ UNCHANGED << cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, 
                           cCR, cHR, cConf, cUnk, cReq, cSig, cLnd, cKind, cUp, 
                           cStep, cFin, cRStep, cRFin, cXStep, cXFin, cDrive, 
                           cAgain, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, 
                           hCR, hHR, hConf, hReq, hSig, hKind, hUp, hRStep, 
                           hDrive, hAgain, hrRecv, fOOR, vtxo, kOOR, kFinal, 
                           unrolled, srcSpent, chanSpend, commitPub, expiring, 
                           preExpired, crashes, coops, localFailed, hubSigned >>

HubWatch == /\ \/ /\ hUp /\ srcSpent /\ HRecAvail /\ hSrc /\ ~hConf /\ hOF /\
                     (hPh \in ProtectPhases \/ hPh \in SpentKeepPhases) /\
                     (hPh # "Closed" \/ hSig # 0)
                  /\ hConf' = TRUE
                  /\ IF hPh \in ProtectPhases
                        THEN /\ hPh' = "Materializing"
                             /\ hReq' = (IF hSig = 0 THEN 0 ELSE hReq)
                        ELSE /\ TRUE
                             /\ UNCHANGED << hPh, hReq >>
                  /\ IF hRStep = "idle"
                        THEN /\ hDrive' = TRUE
                             /\ UNCHANGED hAgain
                        ELSE /\ hAgain' = TRUE
                             /\ UNCHANGED hDrive
                  /\ UNCHANGED <<hOF, hSig, hLnd, hKind>>
               \/ /\ hUp /\ expiring /\ hSrc /\ hOF /\ HRecAvail /\
                     hPh \in ProtectPhases
                  /\ hPh' = "Materializing"
                  /\ hReq' = (IF hSig = 0 THEN 0 ELSE hReq)
                  /\ IF hRStep = "idle"
                        THEN /\ hDrive' = TRUE
                             /\ UNCHANGED hAgain
                        ELSE /\ hAgain' = TRUE
                             /\ UNCHANGED hDrive
                  /\ UNCHANGED <<hOF, hConf, hSig, hLnd, hKind>>
               \/ /\ hUp /\ hSig # 0 /\ chanSpend = "checkpoint" /\
                     hPh \in {"Materializing", "OnChain"}
                  /\ hPh' = "CoopClosePublished"
                  /\ IF hRStep = "idle"
                        THEN /\ hDrive' = TRUE
                             /\ UNCHANGED hAgain
                        ELSE /\ hAgain' = TRUE
                             /\ UNCHANGED hDrive
                  /\ UNCHANGED <<hOF, hConf, hReq, hSig, hLnd, hKind>>
               \/ /\ hUp /\ chanSpend = "backing" /\
                     hLnd \in {"pending", "open"} /\
                     (hPh \in ObservePhases \ {"OnChain"} \/
                      (Proposed /\ hPh = "BackingReady" /\ HReady))
                  /\ hOF' = TRUE
                  /\ hPh' = "OnChain"
                  /\ hReq' = 0
                  /\ hSig' = 0
                  /\ UNCHANGED <<hConf, hLnd, hKind, hDrive, hAgain>>
               \/ /\ hUp /\ commitPub /\ hLnd \in {"pending", "open"} /\
                     (hPh \in ObservePhases \/
                      (Proposed /\ hPh = "BackingReady" /\ HReady))
                  /\ hLnd' = "closed"
                  /\ hPh' = "Closed"
                  /\ hKind' = "force"
                  /\ UNCHANGED <<hOF, hConf, hReq, hSig, hDrive, hAgain>>
            /\ UNCHANGED << cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, 
                            cCR, cHR, cConf, cUnk, cReq, cSig, cLnd, cKind, 
                            cUp, cStep, cFin, cRStep, cRFin, cXStep, cXFin, 
                            cDrive, cAgain, hSrc, hAuth, hBk, hCF, hHF, hOA, 
                            hCR, hHR, hUp, hRStep, fcSt, crSt, fsRecv, hrRecv, 
                            fOOR, vtxo, kOOR, kFinal, unrolled, srcSpent, 
                            chanSpend, commitPub, expiring, preExpired, 
                            crashes, coops, localFailed, hubSigned >>

HubRetry == /\ \/ /\ hUp /\ Proposed /\ preExpired /\
                     hPh \in {"Requested", "Negotiating"}
                  /\ hPh' = "Failed"
                  /\ hLnd' = (IF hLnd = "rsv" THEN "none"
                              ELSE IF hLnd = "pending" THEN "closed" ELSE hLnd)
                  /\ UNCHANGED hDrive
               \/ /\ hUp /\ Proposed /\ hRStep = "idle" /\ ~hDrive /\
                     HEntry # "ok"
                  /\ hDrive' = TRUE
                  /\ UNCHANGED <<hPh, hLnd>>
            /\ UNCHANGED << cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, 
                            cCR, cHR, cConf, cUnk, cReq, cSig, cLnd, cKind, 
                            cUp, cStep, cFin, cRStep, cRFin, cXStep, cXFin, 
                            cDrive, cAgain, hSrc, hAuth, hBk, hCF, hHF, hOF, 
                            hOA, hCR, hHR, hConf, hReq, hSig, hKind, hUp, 
                            hRStep, hAgain, fcSt, crSt, fsRecv, hrRecv, fOOR, 
                            vtxo, kOOR, kFinal, unrolled, srcSpent, chanSpend, 
                            commitPub, expiring, preExpired, crashes, coops, 
                            localFailed, hubSigned >>

Operator == /\ \/ /\ fOOR = "submitted"
                  /\ \/ /\ fOOR' = "cosigned"
                     \/ /\ "PrePONRFail" \in Faults
                        /\ fOOR' = "failedPre"
                  /\ UNCHANGED <<vtxo, kOOR, kFinal, chanSpend>>
               \/ /\ fOOR = "cosigned"
                  /\ \/ /\ /\ fOOR' = "completed"
                           /\ vtxo' = TRUE
                     \/ /\ "PostPONRFail" \in Faults
                        /\ \E v \in BOOLEAN:
                             /\ fOOR' = "failedPost"
                             /\ vtxo' = v
                  /\ UNCHANGED <<kOOR, kFinal, chanSpend>>
               \/ /\ kOOR = "submitted"
                  /\ \/ /\ kOOR' = "cosigned"
                     \/ /\ "CoopOORFail" \in Faults
                        /\ kOOR' = "failedPre"
                  /\ UNCHANGED <<fOOR, vtxo, kFinal, chanSpend>>
               \/ /\ kOOR = "cosigned" /\ chanSpend = "none"
                  /\ \/ /\ /\ kFinal' = TRUE
                           /\ kOOR' = "completed"
                     \/ /\ "CoopOORFail" \in Faults
                        /\ \E v \in BOOLEAN:
                             /\ kFinal' = v
                             /\ kOOR' = "failedPost"
                  /\ UNCHANGED <<fOOR, vtxo, chanSpend>>
               \/ /\ kOOR = "cosigned" /\ chanSpend # "none"
                  /\ kOOR' = "failedPost"
                  /\ UNCHANGED <<fOOR, vtxo, kFinal, chanSpend>>
               \/ /\ unrolled /\ kFinal /\ chanSpend = "none"
                  /\ chanSpend' = "checkpoint"
                  /\ UNCHANGED <<fOOR, vtxo, kOOR, kFinal>>
            /\ UNCHANGED << cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, 
                            cCR, cHR, cConf, cUnk, cReq, cSig, cLnd, cKind, 
                            cUp, cStep, cFin, cRStep, cRFin, cXStep, cXFin, 
                            cDrive, cAgain, hPh, hSrc, hAuth, hBk, hCF, hHF, 
                            hOF, hOA, hCR, hHR, hConf, hReq, hSig, hLnd, hKind, 
                            hUp, hRStep, hDrive, hAgain, fcSt, crSt, fsRecv, 
                            hrRecv, unrolled, srcSpent, commitPub, expiring, 
                            preExpired, crashes, coops, localFailed, hubSigned >>

Clock == /\ (cPrep \/ hPh # "None") /\ ~preExpired
         /\ preExpired' = TRUE
         /\ UNCHANGED << cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, 
                         cHR, cConf, cUnk, cReq, cSig, cLnd, cKind, cUp, cStep, 
                         cFin, cRStep, cRFin, cXStep, cXFin, cDrive, cAgain, 
                         hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, 
                         hConf, hReq, hSig, hLnd, hKind, hUp, hRStep, hDrive, 
                         hAgain, fcSt, crSt, fsRecv, hrRecv, fOOR, vtxo, kOOR, 
                         kFinal, unrolled, srcSpent, chanSpend, commitPub, 
                         expiring, crashes, coops, localFailed, hubSigned >>

Deadline == /\ "CallTimeout" \in Faults /\ cUp /\ cStep \in WaitSteps
            /\ /\ cFin' = FALSE
               /\ cStep' = "idle"
            /\ UNCHANGED << cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, 
                            cCR, cHR, cConf, cUnk, cReq, cSig, cLnd, cKind, 
                            cUp, cRStep, cRFin, cXStep, cXFin, cDrive, cAgain, 
                            hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, 
                            hHR, hConf, hReq, hSig, hLnd, hKind, hUp, hRStep, 
                            hDrive, hAgain, fcSt, crSt, fsRecv, hrRecv, fOOR, 
                            vtxo, kOOR, kFinal, unrolled, srcSpent, chanSpend, 
                            commitPub, expiring, preExpired, crashes, coops, 
                            localFailed, hubSigned >>

Expiry == /\ "Expiry" \in Faults /\ ~expiring
          /\ expiring' = TRUE
          /\ UNCHANGED << cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, 
                          cCR, cHR, cConf, cUnk, cReq, cSig, cLnd, cKind, cUp, 
                          cStep, cFin, cRStep, cRFin, cXStep, cXFin, cDrive, 
                          cAgain, hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, 
                          hCR, hHR, hConf, hReq, hSig, hLnd, hKind, hUp, 
                          hRStep, hDrive, hAgain, fcSt, crSt, fsRecv, hrRecv, 
                          fOOR, vtxo, kOOR, kFinal, unrolled, srcSpent, 
                          chanSpend, commitPub, preExpired, crashes, coops, 
                          localFailed, hubSigned >>

Env == /\ \/ /\ cUp /\ cStep = "idle" /\ cPh = "Active" /\ coops < MaxCoop /\
                CoopLockFree(cRStep)
             /\ /\ cStep' = "coopReq"
                /\ coops' = coops + 1
             /\ UNCHANGED srcSpent
          \/ /\ "ThirdPartySpend" \in Faults /\ ~srcSpent
             /\ srcSpent' = TRUE
             /\ UNCHANGED <<cStep, coops>>
       /\ UNCHANGED << cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, 
                       cHR, cConf, cUnk, cReq, cSig, cLnd, cKind, cUp, cFin, 
                       cRStep, cRFin, cXStep, cXFin, cDrive, cAgain, hPh, hSrc, 
                       hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, hConf, hReq, 
                       hSig, hLnd, hKind, hUp, hRStep, hDrive, hAgain, fcSt, 
                       crSt, fsRecv, hrRecv, fOOR, vtxo, kOOR, kFinal, 
                       unrolled, chanSpend, commitPub, expiring, preExpired, 
                       crashes, localFailed, hubSigned >>

Crash == /\ \/ /\ "client" \in Crashable /\ cUp /\ crashes < MaxCrashes
               /\ crashes' = crashes + 1
               /\ cUp' = FALSE
               /\ cStep' = "idle"
               /\ cFin' = FALSE
               /\ cRStep' = "idle"
               /\ cRFin' = FALSE
               /\ cXStep' = "idle"
               /\ cXFin' = FALSE
               /\ cDrive' = FALSE
               /\ cAgain' = FALSE
               /\ cLnd' = (IF cLnd \in {"flow", "sent"} THEN "none" ELSE cLnd)
               /\ UNCHANGED <<hLnd, hUp, hRStep, hDrive, hAgain, fcSt>>
            \/ /\ "hub" \in Crashable /\ hUp /\ crashes < MaxCrashes
               /\ crashes' = crashes + 1
               /\ hUp' = FALSE
               /\ hRStep' = "idle"
               /\ hDrive' = FALSE
               /\ hAgain' = FALSE
               /\ hLnd' = (IF hLnd = "rsv" THEN "none" ELSE hLnd)
               /\ IF fcSt = "dispatching"
                     THEN /\ fcSt' = "queued"
                     ELSE /\ TRUE
                          /\ fcSt' = fcSt
               /\ UNCHANGED <<cLnd, cUp, cStep, cFin, cRStep, cRFin, cXStep, cXFin, cDrive, cAgain>>
         /\ UNCHANGED << cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, cCR, 
                         cHR, cConf, cUnk, cReq, cSig, cKind, hPh, hSrc, hAuth, 
                         hBk, hCF, hHF, hOF, hOA, hCR, hHR, hConf, hReq, hSig, 
                         hKind, crSt, fsRecv, hrRecv, fOOR, vtxo, kOOR, kFinal, 
                         unrolled, srcSpent, chanSpend, commitPub, expiring, 
                         preExpired, coops, localFailed, hubSigned >>

Restart == /\ \/ /\ ~cUp
                 /\ cUp' = TRUE
                 /\ cDrive' = NonTerminal(cPh)
                 /\ UNCHANGED <<hUp, hDrive>>
              \/ /\ ~hUp
                 /\ hUp' = TRUE
                 /\ hDrive' = NonTerminal(hPh)
                 /\ UNCHANGED <<cUp, cDrive>>
           /\ UNCHANGED << cPh, cPrep, cSrc, cAuth, cBk, cCF, cHF, cOF, cOA, 
                           cCR, cHR, cConf, cUnk, cReq, cSig, cLnd, cKind, 
                           cStep, cFin, cRStep, cRFin, cXStep, cXFin, cAgain, 
                           hPh, hSrc, hAuth, hBk, hCF, hHF, hOF, hOA, hCR, hHR, 
                           hConf, hReq, hSig, hLnd, hKind, hRStep, hAgain, 
                           fcSt, crSt, fsRecv, hrRecv, fOOR, vtxo, kOOR, 
                           kFinal, unrolled, srcSpent, chanSpend, commitPub, 
                           expiring, preExpired, crashes, coops, localFailed, 
                           hubSigned >>

Next == ClientCall \/ ClientResume \/ ClientReaper \/ ClientWatch
           \/ ClientRetry \/ HubResume \/ HubLane \/ HubWatch \/ HubRetry
           \/ Operator \/ Clock \/ Deadline \/ Expiry \/ Env \/ Crash \/ Restart

Spec == /\ Init /\ [][Next]_vars
        /\ WF_vars(ClientCall)
        /\ WF_vars(ClientResume)
        /\ WF_vars(ClientReaper)
        /\ WF_vars(ClientWatch)
        /\ WF_vars(ClientRetry)
        /\ WF_vars(HubResume)
        /\ WF_vars(HubLane)
        /\ WF_vars(HubWatch)
        /\ WF_vars(HubRetry)
        /\ WF_vars(Operator)
        /\ WF_vars(Clock)
        /\ WF_vars(Deadline)
        /\ WF_vars(Restart)

\* END TRANSLATION

-----------------------------------------------------------------------------
(***************************************************************************)
(* Specifications.                                                         *)
(*                                                                         *)
(* Spec (from the translation) gives weak fairness to every process       *)
(* except Expiry, Env and Crash. Its liveness properties ask whether the  *)
(* protocol resolves without waiting for the batch to expire. ExpirySpec   *)
(* also makes expiry fair.                                                 *)
(***************************************************************************)
ExpirySpec == Spec /\ WF_vars(Expiry)

-----------------------------------------------------------------------------
(* Safety. *)

TypeOK ==
    /\ cPh \in {"None", "Requested", "Negotiating", "BackingReady",
                "Activating", "Active", "Materializing", "OnChain", "Closed",
                "Cancelling", "Failed", "CoopClosing", "CoopCloseSigned",
                "CoopClosePublished"}
    /\ hPh \in {"None", "Requested", "Negotiating", "BackingReady",
                "Activating", "Active", "Materializing", "OnChain", "Closed",
                "Cancelling", "Failed", "CoopClosing", "CoopCloseSigned",
                "CoopClosePublished"}
    /\ cLnd \in {"none", "flow", "sent", "pending", "open", "closed"}
    /\ hLnd \in {"none", "rsv", "pending", "open", "closed"}
    /\ fOOR \in {"none", "prepared", "submitted", "cosigned", "completed",
                 "failedPre", "failedPost"}
    /\ kOOR \in {"none", "submitted", "cosigned", "completed", "failedPre",
                 "failedPost"}
    /\ chanSpend \in {"none", "backing", "checkpoint"}

ActivePhases == {"Activating", "Active", "CoopClosing", "CoopCloseSigned",
                 "CoopClosePublished"}

\* No endpoint activates before both recovery packages are installed.
ActivationNeedsRecovery ==
    (cPh \in ActivePhases \/ hPh \in ActivePhases) => (cCR /\ hHR)

\* Once the operator co-signed and the channel output exists, each endpoint
\* holds a durable path to an exit.
ExitPathAfterPONR ==
    (PONRCrossed /\ vtxo) => (ClientExitPath /\ HubExitPath)

\* A cooperative close and a force close never both spend the channel
\* VTXO, and the two endpoints never archive the channel differently.
CoopForceExclusive ==
    /\ ~(kFinal /\ chanSpend = "backing")
    /\ (cKind # "none" /\ hKind # "none") => cKind = hKind
    /\ cKind = "coop" => ~commitPub
    /\ hKind = "coop" => ~commitPub

\* The hub never authorizes two different cooperative closes.
SingleHubAuthorization == Cardinality(hubSigned) <= 1

\* The OOR outcome and the channel facts agree.
OORFactsConsistent ==
    /\ (cOF \/ hOF) => fOOR \in {"completed", "failedPost"}
    /\ (cOF \/ hOF) => vtxo
    /\ cOA => fOOR = "failedPre" \/ (fOOR = "failedPost" /\ ~vtxo)
    /\ ~(cOF /\ cOA)

(* Reachability canaries. Each must be violated, which shows that the
   model reaches every intended outcome. *)

NeverBothActive == ~(cPh = "Active" /\ hPh = "Active")
NeverCoopClosed == ~(cKind = "coop" /\ hKind = "coop")
NeverForceClosed == ~(cKind = "force" /\ hKind = "force")
NeverCancelled == ~(cPh = "Failed" /\ hPh = "Failed" /\ cOA)
NeverFallback == ~(cSig # 0 /\ cPh = "OnChain")

-----------------------------------------------------------------------------
(* Liveness. *)

Settled(ph) == ph \in {"None", "Active", "OnChain", "Closed", "Failed"}

\* Every channel eventually reaches Active, Closed, Failed (after
\* cancellation), or a live on-chain channel, at both endpoints.
ChannelSettles == <>[](Settled(cPh) /\ Settled(hPh))

\* Once the funding OOR finalized, both endpoints leave the activation
\* barrier.
FinalizedActivates ==
    (fOOR = "completed") ~>
        (cPh \notin {"BackingReady", "Activating"} /\
         hPh \notin {"BackingReady", "Activating"})

\* The commit gate resolves: the client never stays in BackingReady.
CommitGateResolves ==
    (cPh = "BackingReady") ~> (cPh # "BackingReady")

\* A prepared OOR reservation is eventually committed or released.
PreparedResolves ==
    (fOOR = "prepared") ~> (fOOR # "prepared")

\* Every initiated cooperative close finishes, aborts before signing, or
\* falls back to force close.
CoopResolves ==
    (cPh \in {"CoopClosing", "CoopCloseSigned"} \/
     hPh \in {"CoopClosing", "CoopCloseSigned"}) ~>
        (cPh \notin {"CoopClosing", "CoopCloseSigned"} /\
         hPh \notin {"CoopClosing", "CoopCloseSigned"})

\* A Closed endpoint's peer eventually holds no open lnd channel.
ClosePropagates ==
    /\ (cPh = "Closed") ~> (hLnd \notin {"pending", "open"})
    /\ (hPh = "Closed") ~> (cLnd \notin {"pending", "open"})

\* Once the channel output exists, the client eventually holds its
\* recovery package or has closed the channel.
ExitInstalled ==
    vtxo ~> (cCR \/ cKind # "none")

=============================================================================
