#!/usr/bin/env bash
# Run read-only checks against an already running node.
set -euo pipefail

usage_error() {
    printf '%s\n' "$1" >&2
    exit 2
}

show_help() {
    cat <<'EOF'
Usage
    quick_validate.sh [NETWORK] --rpcuser USER --rpcpass PASS [OPTIONS]

Networks
    obtcregtest (default), obtctestnet, obtcmainnet, obtcmainnet72h
    regtest, testnet and mainnet select the corresponding legacy network.

Options
    -h, --help              Show this help
    -v, --verbose           Print details
    -o, --output FILE       Write the JSON report even when a check fails
    -s, --stress            Repeat queries
    --stress-iterations N   Set the number of repetitions (default 10)
    -b, --bench             Run the benchmark queries
    --rpchost HOST:PORT     Override the network default
    --rpccert FILE          Use TLS and trust this certificate
    --start HEIGHT          First height to query
    --end HEIGHT            Last height to query
    --max N                 Maximum results per query (default 100)

Use --option=value for values starting with a flag. Relative file paths
are resolved from the directory in which you launch this script.

Example
    quick_validate.sh obtcregtest --rpcuser="$RPC_USER" --rpcpass="$RPC_PASS" \
        --rpccert ./rpc.cert -o validation.json
EOF
}

network=
have_user=false
have_pass=false
args=()
while (( $# )); do
    arg=$1
    shift
    case "$arg" in
        -h|--help) show_help; exit 0 ;;
        -v|--verbose) args+=(-verbose) ;;
        -s|--stress) args+=(-stress) ;;
        -b|--bench) args+=(-bench) ;;
        obtcregtest|obtctestnet|obtcmainnet|obtcmainnet72h|regtest|testnet|mainnet)
            [[ -z "$network" ]] || usage_error "Specify only one network"
            network=$arg
            ;;
        *)
            key=${arg%%=*}
            case "$key" in
                -o) key=--output ;;
                --rpcuser|--rpcpass|--rpchost|--rpccert|--start|--end|--max|--stress-iterations|--output) ;;
                *) usage_error "Unknown network or option. See --help" ;;
            esac
            if [[ "$arg" == *=* ]]; then
                value=${arg#*=}
            else
                if (( $# == 0 )) || [[ "$1" == --* || "$1" == -[hbvos] ]]; then
                    usage_error "$key requires a value"
                fi
                value=$1
                shift
            fi
            [[ -n "$value" ]] || usage_error "$key requires a nonempty value"
            case "$key" in
                --rpcuser) have_user=true ;;
                --rpcpass) have_pass=true ;;
            esac
            args+=("-${key#--}=$value")
            ;;
    esac
done
if [[ "$have_user" != true || "$have_pass" != true ]]; then
    usage_error "Specify both --rpcuser and --rpcpass"
fi

# Leave network-specific RPC ports and numeric defaults to the Go command.
script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
exec bash "$script_dir/run_tool.sh" utxo_expiry_validator.go "-network=${network:-obtcregtest}" "${args[@]}"
