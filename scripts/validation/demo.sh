#!/usr/bin/env bash
# Use the integration harness to keep the demo independent of existing
# data directories, local RPC configurations and running nodes.
set -euo pipefail

if (( $# )); then
    if (( $# == 1 )) && [[ "$1" == -h || "$1" == --help ]]; then
        echo "Usage: demo.sh"
        echo "Run the expiry and replay checks on temporary OBTC regtest nodes."
        echo "Use quick_validate.sh to check an existing node."
        exit 0
    fi
    echo "Unexpected arguments. See demo.sh --help" >&2
    exit 2
fi

root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cd -- "$root"
echo "Building the node and validation commands for isolated OBTC regtest."
echo "Checking pagination, expiry, REAP, offline replay and checkpoint recovery."
exec go test -mod=readonly -count=1 -tags=rpctest -timeout=8m -v \
    -run '^Test(ExpiryValidatorCLI|ReplayAuditCLI|OperatorWrappers)$' ./integration
