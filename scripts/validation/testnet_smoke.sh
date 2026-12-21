#!/usr/bin/env bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
DEFAULT_BTCCTL="${REPO_ROOT}/cmd/btcctl/btcctl"

BTCCTL_BIN="${BTCCTL_BIN:-${DEFAULT_BTCCTL}}"
RPC_USER="${RPC_USER:-}"
RPC_PASS="${RPC_PASS:-}"
RPC_SERVER="${RPC_SERVER:-127.0.0.1:19528}"
RPC_CERT="${RPC_CERT:-}"
STRICT_EXPIRYINDEX=0

usage() {
    cat <<EOF
OBTC Testnet Smoke Check

Usage:
  $0 --rpcuser <user> --rpcpass <pass> [--rpcserver host:port] [--rpccert path] [--btcctl path] [--strict-expiryindex]

Options:
  --rpcuser <user>          RPC username (required)
  --rpcpass <pass>          RPC password (required)
  --rpcserver <host:port>   RPC endpoint (default: 127.0.0.1:19528)
  --rpccert <path>          RPC TLS certificate path
  --btcctl <path>           btcctl binary path (default: ./cmd/btcctl/btcctl)
  --strict-expiryindex      fail when getexpiryindexstats is unavailable
  -h, --help                show this help
EOF
}

while (( $# )); do
    arg=$1
    shift
    case "$arg" in
        --strict-expiryindex) STRICT_EXPIRYINDEX=1 ;;
        -h|--help) usage; exit 0 ;;
        *)
            key=${arg%%=*}
            case "$key" in
                --rpcuser|--rpcpass|--rpcserver|--rpccert|--btcctl) ;;
                *) echo "Unknown option. See --help" >&2; exit 2 ;;
            esac
            if [[ "$arg" == *=* ]]; then
                value=${arg#*=}
            else
                if (( $# == 0 )) || [[ "$1" == --* || "$1" == -h ]]; then
                    echo "$key requires a value" >&2
                    exit 2
                fi
                value=$1
                shift
            fi
            if [[ -z "$value" ]]; then
                echo "$key requires a nonempty value" >&2
                exit 2
            fi
            case "$key" in
                --rpcuser) RPC_USER=$value ;;
                --rpcpass) RPC_PASS=$value ;;
                --rpcserver) RPC_SERVER=$value ;;
                --rpccert) RPC_CERT=$value ;;
                --btcctl) BTCCTL_BIN=$value ;;
            esac
            ;;
    esac
done

if [[ -z "${RPC_USER}" || -z "${RPC_PASS}" ]]; then
    echo "[ERROR] --rpcuser and --rpcpass are required" >&2
    usage
    exit 1
fi

if [[ ! -x "${BTCCTL_BIN}" ]]; then
    echo "[ERROR] btcctl not found or not executable: ${BTCCTL_BIN}" >&2
    exit 1
fi

run_rpc() {
    local -a options=(--obtctestnet "--rpcuser=$RPC_USER" "--rpcpass=$RPC_PASS" "--rpcserver=$RPC_SERVER")
    if [[ -n "$RPC_CERT" ]]; then
        options+=("--rpccert=$RPC_CERT")
    fi
    "$BTCCTL_BIN" "${options[@]}" "$@"
}

check_required() {
    local method="$1"
    echo "[CHECK] ${method}"
    if run_rpc "${method}" >/dev/null; then
        echo "[ OK ] ${method}"
    else
        echo "[FAIL] ${method}" >&2
        return 1
    fi
}

check_optional_expiryindex() {
    echo "[CHECK] getexpiryindexstats (optional unless --strict-expiryindex)"

    local output
    if output="$(run_rpc getexpiryindexstats 2>&1)"; then
        echo "[ OK ] getexpiryindexstats"
        return 0
    fi

    echo "[WARN] getexpiryindexstats unavailable"
    echo "       details: ${output}" >&2

    if [[ ${STRICT_EXPIRYINDEX} -eq 1 ]]; then
        echo "[FAIL] strict mode enabled; treating expiryindex RPC as required" >&2
        return 1
    fi

    echo "[INFO] continuing (node may be running without --expiryindex)"
    return 0
}

main() {
    local failed=0

    check_required getblockchaininfo || failed=1
    check_required getpeerinfo || failed=1
    check_required getchaintips || failed=1
    check_required getmempoolinfo || failed=1
    check_optional_expiryindex || failed=1

    if [[ ${failed} -ne 0 ]]; then
        echo "[RESULT] SMOKE CHECK FAILED" >&2
        exit 1
    fi

    echo "[RESULT] SMOKE CHECK PASSED"
}

main
