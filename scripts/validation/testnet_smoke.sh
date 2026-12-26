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
  --strict-expiryindex      require enabled expiry index and valid statistics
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

# A successful btcctl process can still report a different network, a
# disabled index or an empty result. Check the actual JSON on stdin.
validate_reply() {
    python3 -c '
import json
import sys


def count(value):
    return type(value) is int and value >= 0


def height(value):
    return count(value) and value <= 2147483647


def valid(method, value):
    if method in ("getpeerinfo", "getchaintips"):
        if not isinstance(value, list) or not all(isinstance(item, dict) for item in value):
            return False
        if method == "getpeerinfo":
            return True
        active = [tip for tip in value if tip.get("status") == "active"]
        return len(active) == 1 and height(active[0].get("height"))

    if not isinstance(value, dict):
        return False
    if method == "getblockchaininfo":
        return value.get("chain") == "obtctestnet" and height(value.get("blocks"))
    if method == "getmempoolinfo":
        return count(value.get("size")) and count(value.get("bytes"))
    if method == "getexpiryindexstats":
        outputs = value.get("total_utxos")
        keys = value.get("total_expiry_keys")
        return (value.get("disabled") is False and height(value.get("tip_height"))
                and count(outputs) and count(keys)
                and (outputs == keys == 0 or 0 < keys <= outputs))
    return False


try:
    result = json.load(sys.stdin)
except (ValueError, RecursionError):
    sys.exit(1)
sys.exit(0 if valid(sys.argv[1], result) else 1)
' "$1"
}

check_required() {
    local method="$1"
    echo "[CHECK] ${method}"
    if run_rpc "$method" | validate_reply "$method"; then
        echo "[ OK ] ${method}"
    else
        echo "[FAIL] ${method}" >&2
        return 1
    fi
}

check_optional_expiryindex() {
    echo "[CHECK] getexpiryindexstats (optional unless --strict-expiryindex)"

    if run_rpc getexpiryindexstats | validate_reply getexpiryindexstats; then
        echo "[ OK ] getexpiryindexstats"
        return 0
    fi

    echo "[WARN] getexpiryindexstats unavailable, disabled or incomplete" >&2

    if [[ ${STRICT_EXPIRYINDEX} -eq 1 ]]; then
        echo "[FAIL] strict mode enabled; treating expiryindex RPC as required" >&2
        return 1
    fi

    echo "[INFO] continuing (node may be running without --expiryindex)"
    return 0
}

main() {
    command -v python3 >/dev/null || { echo "[ERROR] python3 is required for JSON checks" >&2; exit 1; }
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
