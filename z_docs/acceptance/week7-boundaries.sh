#!/bin/sh
set -eu

ROOT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
GO_BIN=${GO_BIN:-/Users/mengxiangzhi/sdk/go1.25.1/bin/go}
ARTIFACT_DIR=${ARTIFACT_DIR:-"$ROOT_DIR/.artifacts/week7-acceptance"}
BIN_DIR="$ARTIFACT_DIR/bin"

if [ "$#" -ne 1 ] || [ ! -f "$1" ]; then
    printf '%s\n' "usage: week7-boundaries.sh <prepared-env-file>" >&2
    exit 2
fi

mkdir -p "$BIN_DIR"
set -a
. "$1"
set +a
(
    cd "$ROOT_DIR"
    "$GO_BIN" build -o "$BIN_DIR/server" ./cmd/server
    "$GO_BIN" build -o "$BIN_DIR/worker" ./cmd/worker
    "$GO_BIN" build -o "$BIN_DIR/auth-admin" ./cmd/auth-admin
    "$GO_BIN" run ./z_docs/acceptance/boundaries \
        -server "$BIN_DIR/server" -worker "$BIN_DIR/worker" -admin "$BIN_DIR/auth-admin"
)
