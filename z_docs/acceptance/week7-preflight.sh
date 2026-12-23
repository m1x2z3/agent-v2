#!/bin/sh
set -eu

ROOT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
GO_BIN=${GO_BIN:-/Users/mengxiangzhi/sdk/go1.25.1/bin/go}

usage() {
    cat >&2 <<'EOF'
usage:
  week7-preflight.sh prepare [env-file]
  week7-preflight.sh cleanup <env-file>

prepare requires DATABASE_TEST_URL, REDIS_TEST_ADDR and REDIS_TEST_DB.
REDIS_TEST_PASSWORD is optional.
EOF
}

command=${1:-}
case "$command" in
prepare)
    env_file=${2:-"$ROOT_DIR/.artifacts/week7-acceptance.env"}
    mkdir -p "$(dirname -- "$env_file")"
    (
        cd "$ROOT_DIR"
        "$GO_BIN" run ./z_docs/acceptance/preflight -env-file "$env_file"
    )
    printf '%s\n' "source $(printf '%s' "$env_file" | sed "s/'/'\\\\''/g" | sed "s/^/'/;s/$/'/") before starting acceptance processes"
    ;;
cleanup)
    if [ "$#" -ne 2 ]; then
        usage
        exit 2
    fi
    env_file=$2
    if [ ! -f "$env_file" ]; then
        printf '%s\n' "acceptance environment file not found" >&2
        exit 2
    fi
    # 资源值由探针写入临时文件；清理前加载它，但仍要求调用环境保留 DATABASE_TEST_URL。
    set -a
    . "$env_file"
    set +a
    (
        cd "$ROOT_DIR"
        "$GO_BIN" run ./z_docs/acceptance/preflight -env-file "$env_file" -cleanup
    )
    rm -f "$env_file"
    ;;
*)
    usage
    exit 2
    ;;
esac
