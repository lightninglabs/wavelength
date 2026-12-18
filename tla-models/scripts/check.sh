#!/usr/bin/env bash
# Run the TLA+ models and prove that weakened profiles still fail.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MODEL_ROOT="$(dirname "$SCRIPT_DIR")"
REPO_ROOT="$(dirname "$MODEL_ROOT")"
MODEL_DIR="${MODEL_ROOT}/durablehandoff"
MODULE="${MODEL_DIR}/DurableHandoff.tla"
ARK_DIR="${MODEL_ROOT}/arkchannel"
ARK_MODULE="${ARK_DIR}/ArkChannel.tla"
TLC_WORKERS="${TLC_WORKERS:-1}"

TLA_VERSION="1.7.4"
TLA_SHA256="936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88"
TLA_URL="https://github.com/tlaplus/tlaplus/releases/download/v${TLA_VERSION}/tla2tools.jar"
CACHE_ROOT="${XDG_CACHE_HOME:-${HOME}/.cache}/wavelength-tla"
JAR="${TLA2TOOLS_JAR:-${CACHE_ROOT}/tla2tools-${TLA_VERSION}.jar}"
TLC_STATE_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/wavelength-tla.XXXXXX")"

trap 'rm -rf "$TLC_STATE_ROOT"' EXIT

cd "$REPO_ROOT"

if ! command -v java >/dev/null 2>&1; then
    echo "Error: Java 17 or newer is required."
    exit 1
fi

java_major="$(java -version 2>&1 | awk -F '[\".]' 'NR == 1 {print $2}')"
if [ "${java_major:-0}" -lt 17 ]; then
    echo "Error: Java 17 or newer is required; found Java ${java_major:-unknown}."
    exit 1
fi

sha256() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
        return
    fi

    shasum -a 256 "$1" | awk '{print $1}'
}

if [ -z "${TLA2TOOLS_JAR:-}" ]; then
    mkdir -p "$CACHE_ROOT"
    if [ ! -f "$JAR" ]; then
        curl --fail --location --retry 3 \
            --connect-timeout 15 --max-time 120 \
            --max-filesize 67108864 \
            --output "${JAR}.tmp" "$TLA_URL"
        mv "${JAR}.tmp" "$JAR"
    fi

    actual_sha="$(sha256 "$JAR")"
    if [ "$actual_sha" != "$TLA_SHA256" ]; then
        echo "Error: unexpected SHA-256 for $JAR"
        echo "Expected: $TLA_SHA256"
        echo "Actual:   $actual_sha"
        exit 1
    fi
fi

# The model checker reads the TLA+ translation, not the PlusCal algorithm, so
# an algorithm edited without retranslating would check a stale spec.
# Retranslate a copy and require it to match the checked-in module.
translation_dir="${TLC_STATE_ROOT}/translation"
mkdir -p "$translation_dir"
cp "$ARK_MODULE" "$translation_dir/"
java -cp "$JAR" pcal.trans -nocfg \
    "${translation_dir}/$(basename "$ARK_MODULE")" >/dev/null
if ! cmp -s "$ARK_MODULE" "${translation_dir}/$(basename "$ARK_MODULE")"; then
    echo "Error: ${ARK_MODULE} has a stale PlusCal translation."
    echo "Run: java -cp tla2tools.jar pcal.trans -nocfg ArkChannel.tla"
    exit 1
fi

run_tlc() {
    local config="$1"

    run_tlc_file "$config" "${MODEL_DIR}/${config}.cfg" "$MODULE"
}

run_tlc_file() {
    local name="$1"
    local config_file="$2"
    local module="$3"
    local state_dir="${TLC_STATE_ROOT}/${name}"

    mkdir -p "$state_dir"

    # TLC resolves a configuration outside the module's directory only when
    # it runs from that directory with a relative module name.
    (
        cd "$(dirname "$module")"
        java -XX:+UseParallelGC -cp "$JAR" tlc2.TLC \
            -cleanup \
            -deadlock \
            -metadir "$state_dir" \
            -workers "$TLC_WORKERS" \
            -config "$config_file" \
            "$(basename "$module")"
    )
}

check_negative() {
    local config="$1"
    local invariant="$2"
    local output

    output="$(mktemp "${TMPDIR:-/tmp}/tla-${config}.XXXXXX")"
    if run_tlc "$config" >"$output" 2>&1; then
        cat "$output"
        rm -f "$output"
        echo "Error: ${config} found no counterexample."
        return 1
    fi

    if ! grep -Fq "Invariant ${invariant} is violated" "$output"; then
        cat "$output"
        rm -f "$output"
        echo "Error: ${config} failed without the expected ${invariant} counterexample."
        return 1
    fi

    echo "OK: ${config} violates ${invariant} as expected."
    rm -f "$output"
}

echo "=== production durable handoff model ==="
run_tlc Production

echo "=== expected counterexamples ==="
check_negative SplitHandoff AckHasDurableSuccessor
check_negative OmitDelayedRecovery PendingTargetHasConsumer
check_negative OmitLeasedRecovery PendingTargetHasConsumer
check_negative ReapTerminalConsumer PendingTargetHasConsumer

# check_ark runs one Ark channel property against one configuration. Each
# run checks exactly one invariant or temporal property, so a violation of
# one property never hides a violation of another. The expected outcome is
# "holds" or "violated".
check_ark() {
    local config="$1"
    local spec="$2"
    local kind="$3"
    local property="$4"
    local expected="$5"
    local name="ark-${config}-${spec}-${property}"
    local config_file="${TLC_STATE_ROOT}/configs/${name}.cfg"
    local output="${TLC_STATE_ROOT}/configs/${name}.out"
    local status=0

    mkdir -p "${TLC_STATE_ROOT}/configs"

    {
        cat "${ARK_DIR}/${config}.cfg"
        echo "SPECIFICATION ${spec}"
        echo "${kind} ${property}"
    } >"$config_file"

    run_tlc_file "$name" "$config_file" "$ARK_MODULE" </dev/null >"$output" 2>&1 ||
        status=$?

    if [ "$expected" = "holds" ]; then
        if [ "$status" -ne 0 ]; then
            cat "$output"
            echo "Error: ${config} ${spec} violates ${property}."
            return 1
        fi
        echo "OK: ${config} ${spec} satisfies ${property}."
        return 0
    fi

    local pattern="Temporal properties were violated"
    if [ "$kind" = "INVARIANT" ]; then
        pattern="Invariant ${property} is violated"
    fi
    if [ "$status" -eq 0 ] || ! grep -Fq "$pattern" "$output"; then
        cat "$output"
        echo "Error: ${config} ${spec} has no expected ${property} counterexample."
        return 1
    fi
    echo "OK: ${config} ${spec} violates ${property} as expected."
}

echo "=== Ark channel protocol model ==="
while read -r config spec kind property expected; do
    case "$config" in
    "" | "#"*)
        continue
        ;;
    esac
    check_ark "$config" "$spec" "$kind" "$property" "$expected"
done <"${ARK_DIR}/expected.txt"
