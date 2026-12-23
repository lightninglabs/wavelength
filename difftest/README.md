# difftest

`difftest` compares the on-chain wallet of two waved builds. It was written
for the move from btcwallet v0.18 to the managed wallet in btcwallet v0.19.
Before that move, waved served btcwallet's native `WalletService` through
btcwallet's own RPC server on a legacy wallet. After it, waved implements
every method itself on the managed wallet. The proto is the same in both
builds, so one client can drive either.

The tests start bitcoind and electrs from the `harness` package and run two
waved processes, old and new, side by side. Both create a wallet from the
same seed, so they hold the same keys and see the same coins. Each step
calls the same RPC on both and compares the answers:

- successful answers are compared as canonical JSON;
- errors are compared by gRPC status code, not by message text;
- state checks (accounts, every account's balance at zero and one
  confirmation, the full transaction history, and what the three
  notification streams reported) wait until both wallets reach bitcoind's
  tip, then retry for up to 45 seconds until they agree;
- a difference passes only through a normalizer or a waiver that states why,
  and it is still written to `divergences.json` in the run's directory.

No Ark operator runs. waved's `InitWallet` and `UnlockWallet` start the
wallet and then wait for the operator services, so the harness bounds that
wait and polls the wallet RPC instead. Nothing compared here needs the
operator.

## Running

```sh
OUT=/tmp/walletdiff ./difftest/run.sh -run 'TestWalletDiff(Basic|Upgrade)'
```

`run.sh` builds waved at `OLD_REF` (default `2b8fa80a`, the last main before
the managed wallet) and `NEW_REF` (default `HEAD`) in temporary worktrees,
then runs the tests with the `walletdiff` tag. The tag keeps the package out
of a plain `go test ./...`, since it needs Docker and two binaries. To use
binaries you built yourself, set `WAVED_OLD` and `WAVED_NEW` and run
`go test -tags walletdiff ./difftest/` directly.

Every scenario runs once per backend: lwwallet on bolt, lwwallet on sqlite,
and btcwallet (neutrino) on bolt. `WALLETDIFF_CONFIG=lwwallet-sqlite` runs
one. `WALLETDIFF_CONTINUE=1` keeps going past an unexplained divergence.
`WALLETDIFF_DEBUGLEVEL` passes a `debuglevel` to both daemons, and a stall
saves two goroutine dumps and a CPU profile next to the daemon's logs.

## Scenarios

| Test | What it drives |
|---|---|
| `TestWalletDiffBasic` | addresses, accounts and renames, deposits, coin selection, signing, publishing, key import, passphrase changes, restart |
| `TestWalletDiffUpgrade` | a wallet old created and used, opened by new from a copy of its directory; both continue and restart; then old opens the directory new used |
| `TestWalletDiffImportRescan` | keys imported with a rescan after their coins are buried under later blocks |
| `TestWalletDiffReorg` | a reorg that mines a spend again at a new height, one that returns a deposit to the mempool, one where a confirmed spend loses to a competing spend of the same coins, and one that removes the block a subscription saw as its tip |
| `TestWalletDiffSeedRestore` | a wallet with history and an address gap, restored from its seed into a fresh directory by each build |
| `TestWalletDiffFuzz` | a seeded random sequence of addresses, deposits, mining, spends, accounts, renames, imports, restarts, reorgs and unconfirmations |

Reorgs are not compared on lwwallet-sqlite: the reorg scenario skips it and
the fuzzer's reorg and unconfirm steps do nothing there. Up to #1731, the
SQLite cursor lost its position on a seek past the last key, so wtxmgr's
rollback removed nothing. The old build keeps reorged-out transactions mined
in orphaned blocks and can stop following the chain, and a new build without
the fix never syncs past the fork. Set `WALLETDIFF_SQLITE_REORG=1` when both
builds carry the fix.

## Notification streams

Every daemon subscribes to `TransactionNotifications`,
`SpentnessNotifications` (account 0) and `AccountNotifications` once its
wallet is ready, and the state checks compare what they reported. Message
boundaries are not compared, nor are the unmined snapshots and receive
times, which depend on when each daemon saw a transaction. Each state check
compares what arrived since the previous one, so a missing or extra event
shows up in the step that caused it. A restart reopens both sides' streams.

## Fuzzing

```sh
WALLETDIFF_SEED=42 WALLETDIFF_STEPS=60 OUT=/tmp/walletdiff \
./difftest/run.sh -run TestWalletDiffFuzz
```

The seed is logged when it is not set. Each step draws from its own
generator seeded by the seed and the step number, so `WALLETDIFF_ONLY=3,7`
replays only those steps with the same choices, as far as the wallet state
allows. Each divergence names its step in `divergences.json`.

## Normalizers and waivers

`waivers_test.go` holds them, each with its reason:

- `receive-time` (normalizer): an unmined transaction's timestamp and a
  selected output's `receive_time` are the wall-clock time the daemon first
  saw it, and the harness publishes to the two daemons seconds apart.
- `duplicate-import-code`: importing a key the wallet already has returns
  `AlreadyExists` instead of `Unknown`.
- `fixed-public-passphrase`: new refuses to change the public passphrase.
  Old accepted the change and left a wallet waved could no longer open.
- `coin-order`: `FundTransaction` selects greedily in the order the wallet
  lists unspent outputs, and the managed wallet lists them in a different
  order. The selections then differ. Each side's selection must still be
  valid, and both must pay change to the same script.
- `stream-blocks` (normalizer): old announces each block once with all its
  wallet transactions. New announces a block once with no transactions from
  its tip subscription, then again for each wallet transaction. Attaches are
  merged per block, and empty ones are dropped.
- `account-counts` (normalizer): old's account notifications carry the key
  counts from before each derivation and none for change addresses. New's
  match `Accounts`. Only account numbers and names are compared.
- `stream-gaps`: the remaining stream differences, most of them old's. Old's
  spentness stream ignored the account filter, never announced a spend, and
  announced an output only once. Old also left out transactions a reorg
  returned to the mempool. Two differences are new's. It cannot detach a
  block mined before the subscription, so a reorg of that block reaches the
  client only as the replacement attach. An import rescan also announces
  the wallet's earlier transactions again in the blocks it revisits. The
  waiver checks that new attached every block and transaction old did, that
  new's detaches are a subsequence of old's, and that every extra output new
  calls unspent belongs to a transaction it announced in the same window.

The upgrade scenario records the downgrade as a waived divergence, not a
failure. Old waved refuses to start on a directory new waved has used,
because new waved's daemon database carries a schema migration old does not
know.

## Not covered

- `wallet.type=lnd`, which does not serve `WalletService`.
- Chain backend faults: Esplora or the neutrino peer going away mid-sync.

electrs can panic when a reorg lands while it is indexing
(`schema.rs:330`, an assertion that the fork point equals its old tip).
Both lwwallet daemons then lose Esplora, and the step fails as a stall.
When a reorg step stalls on an lwwallet configuration, check `electrs.log`
in the run's harness directory before suspecting either wallet.
