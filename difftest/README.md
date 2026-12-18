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
  confirmation, and the full transaction history) wait until both wallets
  reach bitcoind's tip, then retry for up to 45 seconds until they agree;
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

## Scenarios

| Test | What it drives |
|---|---|
| `TestWalletDiffBasic` | addresses, accounts and renames, deposits, coin selection, signing, publishing, key import, passphrase changes, restart |
| `TestWalletDiffUpgrade` | a wallet old created and used, opened by new from a copy of its directory; both continue and restart; then old opens the directory new used |
| `TestWalletDiffImportRescan` | keys imported with a rescan after their coins are buried under later blocks |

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
  valid.

The upgrade scenario records the downgrade as a waived divergence, not a
failure. Old waved refuses to start on a directory new waved has used,
because new waved's daemon database carries a schema migration old does not
know.

## Not covered

- The three notification streams (`TransactionNotifications`,
  `SpentnessNotifications`, `AccountNotifications`).
- Reorgs, seed restore and a seeded random sequence of operations.
- `wallet.type=lnd`, which does not serve `WalletService`.
