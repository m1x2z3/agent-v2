#!/bin/sh
set -eu

ROOT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
GO_BIN=${GO_BIN:-/Users/mengxiangzhi/sdk/go1.25.1/bin/go}
ARTIFACT_DIR=${ARTIFACT_DIR:-"$ROOT_DIR/.artifacts/week7-acceptance"}
BIN_DIR="$ARTIFACT_DIR/bin"

if [ "$#" -ne 1 ] || [ ! -f "$1" ]; then
    printf '%s\n' "usage: week7-recovery.sh <prepared-env-file>" >&2
    exit 2
fi

mkdir -p "$BIN_DIR"
set -a
. "$1"
set +a
(
    cd "$ROOT_DIR"
    "$GO_BIN" build -o "$BIN_DIR/async-recovery" ./cmd/async-recovery
    ACCEPTANCE_ROOT="$ROOT_DIR" GO_BIN="$GO_BIN" RECOVERY_BIN="$BIN_DIR/async-recovery" \
        "$GO_BIN" run ./z_docs/acceptance/recovery
)
