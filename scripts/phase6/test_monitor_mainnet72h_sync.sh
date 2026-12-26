#!/usr/bin/env bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK_DIR="$(mktemp -d)"
trap 'rm -rf "${WORK_DIR}"' EXIT
FAKE_BTCCTL="${WORK_DIR}/btcctl"

printf '%s\n' \
    '#!/usr/bin/env bash' \
    'set -euo pipefail' \
    'method="${!#}"' \
    'case "${method}" in' \
    'getblockchaininfo) printf '\''{"blocks":100,"headers":100,"bestblockhash":"abc"}\n'\'' ;;' \
    'getpeerinfo|getchaintips) printf '\''[]\n'\'' ;;' \
    'getmempoolinfo|getmininginfo) printf '\''{}\n'\'' ;;' \
    'getexpiryindexstats)' \
    '  if [[ "${FAKE_EXPIRY_DISABLED:-0}" == 1 ]]; then' \
    '    printf '\''{"disabled":true}\n'\''' \
    '  else' \
    '    printf '\''{"disabled":false,"tip_height":100,"total_utxos":1}\n'\''' \
    '  fi' \
    '  ;;' \
    'getreapplan) printf '\''{"enabled":true,"active":false,"height":101,"picked":0,"tax_total":0,"est_weight":0}\n'\'' ;;' \
    '*) printf '\''unsupported method: %s\n'\'' "${method}" >&2; exit 1 ;;' \
    'esac' \
    >"${FAKE_BTCCTL}"
chmod 0755 "${FAKE_BTCCTL}"

run_monitor() {
    local run_id="$1"
    local activation_height="$2"
    local disabled="$3"
    local out_dir="${WORK_DIR}/${run_id}"

    FAKE_EXPIRY_DISABLED="${disabled}" \
        "${SCRIPT_DIR}/monitor_mainnet72h_sync.sh" \
        --network=obtcmainnet72h \
        --btcctl="${FAKE_BTCCTL}" \
        --rpcuser=test \
        --rpcpass=test \
        --notls \
        --outdir="${out_dir}" \
        --run-id="${run_id}" \
        --activation-height="${activation_height}" \
        --node='test-node|127.0.0.1:39528|validator' \
        >/dev/null || return 1

    find "${out_dir}/${run_id}/automation" -name summary.json -type f | head -1
}

before_summary="$(run_monitor before-activation 101 0)"
jq -e '
  .no_go == false and
  .nodes[0].expiry_disabled == false and
  .nodes[0].reap_enabled == true and
  .nodes[0].reap_active == false
' "${before_summary}" >/dev/null

disabled_summary="$(run_monitor disabled-at-activation 100 1)"
jq -e '
  .no_go == true and
  .expiry_disabled_nodes == ["test-node"] and
  .inactive_after_activation_nodes == ["test-node"]
' "${disabled_summary}" >/dev/null

# Filename normalization must not turn two nodes into two copies of one.
if "${SCRIPT_DIR}/monitor_mainnet72h_sync.sh" \
    --btcctl="${FAKE_BTCCTL}" --rpcuser=test --rpcpass=test \
    --outdir="${WORK_DIR}" --run-id=collision --strict \
    --node='node A|localhost:1|miner' --node='node_A|localhost:2|validator' \
    >"${WORK_DIR}/output" 2>"${WORK_DIR}/errors"; then
    echo "expected duplicate node directory to be rejected" >&2
    exit 1
fi
grep -q 'cannot create distinct node directory' "${WORK_DIR}/errors"
test -z "$(find "${WORK_DIR}/collision" -name summary.json -print)"

# Preserve an existing snapshot when the same run is sampled twice in a second.
mkdir "${WORK_DIR}/bin"
printf '%s\n' '#!/bin/sh' 'echo 20260101T000000Z' >"${WORK_DIR}/bin/date"
chmod +x "${WORK_DIR}/bin/date"
existing="${WORK_DIR}/repeat/repeat/automation/20260101T000000Z"
mkdir -p "${existing}"
echo previous >"${existing}/summary.json"
if PATH="${WORK_DIR}/bin:${PATH}" run_monitor repeat 101 0 >"${WORK_DIR}/output" 2>"${WORK_DIR}/errors"; then
    echo "expected existing snapshot to be preserved" >&2
    exit 1
fi
grep -qx previous "${existing}/summary.json"
