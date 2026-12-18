# TLA+ Models

This directory contains exhaustive TLA+ models for small distributed-system
state spaces. The models complement the randomized P models under
[`p-models`](../p-models/): TLC explores every reachable state within the
declared finite bounds, while each negative configuration proves that the
corresponding invariant detects a concrete unsafe transition.

Models:

- [`durablehandoff`](durablehandoff/README.md) checks a transactional
  durable-message handoff and its restart recovery.
- [`arkchannel`](arkchannel/README.md) checks the Ark channel protocol
  between the client and the hub, in its current form and with a proposed
  set of liveness fixes.

Run every model and expected counterexample from the repository root:

```shell
./tla-models/scripts/check.sh
```

The script downloads the pinned TLA+ tools release into a user cache and
checks its SHA-256 digest. To use an existing copy instead:

```shell
TLA2TOOLS_JAR=/path/to/tla2tools.jar ./tla-models/scripts/check.sh
```

Java 17 or newer is required.

TLC uses one worker by default. Set `TLC_WORKERS` to use more, for example
`TLC_WORKERS=4 ./tla-models/scripts/check.sh`.
