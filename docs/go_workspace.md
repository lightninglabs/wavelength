# Go Workspace Setup

This repository uses Go workspaces (`go.work`) to support multiple modules.

## Why

The `tools/` directory is a separate Go module with its own `go.mod`. The
workspace enables targeted package testing across modules.

The actor framework and protofsm engine used to live here as the `baselib/`
submodule. They are now the external module
[`github.com/lightninglabs/stateactor`](https://github.com/lightninglabs/stateactor).
To develop against a local stateactor checkout, add it to your workspace with
`go work use ../stateactor` and do not commit that change.

## Files

- `go.work` - Committed. Links modules for development convenience.
- `go.work.sum` - Gitignored. Regenerated locally as needed.

## CI Behavior

CI sets `GOWORK=off` for static checks to test modules as external consumers
would see them (per Go team guidance). The `make unit` target tests all
submodules by cd'ing into each directory, which doesn't require the workspace.

## Setup

If the `go.work` file is accidentally deleted, recreate it:

```bash
go work init . ./tools
```

## Usage

```bash
# Run all tests (root module + all submodules)
make unit

# Target a specific package
make unit pkg=round
make unit pkg=round case=TestTriggerBoardDoesNotParkOnStalledWallet

# Target root module package
make unit pkg=db
```

## Adding New Submodules

If you add a new directory with its own `go.mod`:

```bash
go work use ./new-submodule
```

The `make unit` target auto-discovers submodules, so no Makefile changes needed.
