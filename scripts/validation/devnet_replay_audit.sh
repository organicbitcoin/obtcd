#!/bin/bash

set -euo pipefail

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
exec bash "$script_dir/run_tool.sh" ./replay_block_audit \
    -network=obtcregtest \
    -rpchost=127.0.0.1:18556 \
    -rpcuser=obtc \
    -rpcpass=obtcpass \
    -check-reap-selection \
    "$@"
