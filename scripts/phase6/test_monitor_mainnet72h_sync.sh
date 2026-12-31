#!/usr/bin/env bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK_DIR="$(mktemp -d)"
trap 'rm -rf "${WORK_DIR}"' EXIT
FAKE_BTCCTL="${WORK_DIR}/btcctl"

cat >"${FAKE_BTCCTL}" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

for arg in "$@"; do
    case "$arg" in --rpcserver=*) server="${arg#*=}" ;; esac
done

# The first node can only finish its first call after the second node
# reaches its last call. This checks overlap without a speed threshold.
if [[ -n "${FAKE_PARALLEL_DIR:-}" ]]; then
    case "${server}:${!#}" in
        localhost:1:getblockchaininfo)
            for ((i=0; i<200; i++)); do
                [[ -e "${FAKE_PARALLEL_DIR}/second" ]] && break
                sleep 0.05
            done
            [[ -e "${FAKE_PARALLEL_DIR}/second" ]] || exit 1
            ;;
        localhost:2:getexpirycommitment)
            touch "${FAKE_PARALLEL_DIR}/second"
            ;;
    esac
fi

if [[ -n "${FAKE_INCOMPLETE:-}" && "${server}:${!#}" == localhost:1:getblockchaininfo ]]; then
    printf '{'
    exit 0
fi

# A new block reached the second node during this round.
if [[ -n "${FAKE_ADVANCE:-}" && "${server}:${!#}" == localhost:2:getblockchaininfo ]]; then
    printf '{"chain":"obtcmainnet72h","blocks":101,"headers":101,"bestblockhash":"%064d"}\n' 43
    exit 0
fi

case "${!#}" in
    getblockchaininfo)
        printf '{"chain":"obtcmainnet72h","blocks":100,"headers":100,"bestblockhash":"%064d"}\n' 42
        ;;
    getpeerinfo|getchaintips) echo '[]' ;;
    getmempoolinfo|getmininginfo) echo '{}' ;;
    getexpiryindexstats)
        if [[ "${FAKE_EXPIRY_DISABLED:-0}" == 1 ]]; then
            echo '{"disabled":true}'
        else
            printf '{"disabled":false,"tip_height":100,"tip_hash":"%064d","total_utxos":1,"total_expiry_keys":1}\n' 42
        fi
        ;;
    getreapplan)
        printf '{"enabled":true,"active":false,"height":101,"parent_hash":"%064d","picked":0,"tax_total":0,"refund_total":0,"est_weight":0}\n' 42
        ;;
    getexpirycommitment)
        printf '{"enabled":true,"tip_hash":"%064d","tip_height":100,"root":"%064d","enable_at_height":956566,"active":false,"active_at_next_height":false}\n' 42 17
        ;;
    *) echo "unexpected method: ${!#}" >&2; exit 1 ;;
esac
EOF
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

before_summary="$(run_monitor before-activation 102 0)"
jq -e '
  .no_go == false and
  .nodes[0].expiry_disabled == false and
  .nodes[0].reap_enabled == true and
  .nodes[0].reap_active == false and
  (.nodes[0] | has("commit") | not) and
  (.nodes[0].rpc_methods | length) == 7
' "${before_summary}" >/dev/null

# The plan at height 100 already describes block 101. An inactive plan
# at the exact boundary must not be reported as healthy.
next_summary="$(run_monitor next-activation 101 0)"
jq -e '.no_go == true and .inactive_after_activation_nodes == ["test-node"]' \
    "${next_summary}" >/dev/null

for target in obtcmainnet:1002016 obtctestnet:100 obtcregtest:110; do
    network="${target%:*}"
    "${SCRIPT_DIR}/monitor_mainnet72h_sync.sh" \
        --network="${network}" --btcctl="${FAKE_BTCCTL}" --rpcuser=test --rpcpass=test \
        --outdir="${WORK_DIR}" --run-id="${network}" --node='node|localhost:1|miner' >/dev/null
    jq -e --argjson height "${target#*:}" '.activation_height == $height' \
        "${WORK_DIR}/${network}/automation"/*/summary.json >/dev/null
done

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

# Only the explicit commit form collects the additional RPC for window checks.
commit="$(printf '%040d' 123)"
"${SCRIPT_DIR}/monitor_mainnet72h_sync.sh" \
    --btcctl="${FAKE_BTCCTL}" --rpcuser=test --rpcpass=test \
    --outdir="${WORK_DIR}" --run-id=window --strict \
    --node="a|localhost:1|miner|${commit}" --node="b|localhost:2|validator|${commit}" >/dev/null
jq -e --arg commit "${commit}" --arg root "$(printf '%064d' 17)" '
  .no_go == false and .node_count == 2 and
  (.nodes | all(.commit == $commit and .chain == "obtcmainnet72h" and
      .best_hash == .expiry_tip_hash and .best_hash == .reap_parent_hash and
      .expiry_total_keys == 1 and .expiry_commitment.root == $root))
' "${WORK_DIR}/window/automation"/*/summary.json >/dev/null

# A successful snapshot has the checker's full input shape. One snapshot
# alone must still fall short of the elapsed-time requirement.
if python3 "${SCRIPT_DIR}/check_observation.py" "${WORK_DIR}/window" \
    --commit "${commit}" --network obtcmainnet72h 2>"${WORK_DIR}/errors"; then
    echo "expected short observation window to fail" >&2
    exit 1
fi
grep -q 'shorter than 72h' "${WORK_DIR}/errors"

# Collect in parallel, preserve the caller's node order and evidence layout,
# and keep the exact same inputs to the independent window checker.
run_parallel() {
    "${SCRIPT_DIR}/monitor_mainnet72h_sync.sh" \
        --parallel-nodes --strict --max-lag-blocks=0 \
        --btcctl="${FAKE_BTCCTL}" --rpcuser=test --rpcpass=test \
        --outdir="${WORK_DIR}" --run-id="$1" \
        --node="a|localhost:1|miner|${commit}" --node="b|localhost:2|validator|${commit}" >/dev/null
}
FAKE_PARALLEL_DIR="${WORK_DIR}" run_parallel overlap
parallel_dir=("${WORK_DIR}/overlap/automation"/*)
jq -e -s '
    def stable: .nodes | map(del(.captured_at, .rpc_methods[].latency_ms));
    (.[0] | stable) == (.[1] | stable) and
    (.[1].nodes | map(.name)) == ["a","b"] and
    (.[1].nodes | all(.ok and (.rpc_methods | length) == 8))
' "${WORK_DIR}/window/automation"/*/summary.json "${parallel_dir[0]}/summary.json" >/dev/null
(cd "${parallel_dir[0]}" && sha256sum -c SHA256SUMS >/dev/null)
if python3 "${SCRIPT_DIR}/check_observation.py" "${WORK_DIR}/overlap" \
    --commit "${commit}" --network obtcmainnet72h 2>"${WORK_DIR}/errors"; then
    echo "expected short parallel observation window to fail" >&2
    exit 1
fi
grep -q 'shorter than 72h' "${WORK_DIR}/errors"

# A failed first worker must not be hidden by a successful last worker.
if FAKE_INCOMPLETE=1 run_parallel incomplete 2>"${WORK_DIR}/errors"; then
    echo "expected incomplete node output to fail" >&2
    exit 1
fi
grep -q 'failed to collect all node reports' "${WORK_DIR}/errors"
test -s "${WORK_DIR}/incomplete/automation"/*/b.status.json
test -z "$(find "${WORK_DIR}/incomplete" \( -name summary.json -o -name SHA256SUMS \) -print)"

# A complete response with a no-go condition still produces a report.
if FAKE_EXPIRY_DISABLED=1 run_parallel disabled-parallel 2>"${WORK_DIR}/errors"; then
    echo "expected the parallel monitor to enforce strict mode" >&2
    exit 1
fi
jq -e '.no_go and .expiry_disabled_nodes == ["a","b"]' \
    "${WORK_DIR}/disabled-parallel/automation"/*/summary.json >/dev/null

# Parallel reads narrow the collection gap but cannot make it atomic.
if FAKE_ADVANCE=1 run_parallel advancing 2>"${WORK_DIR}/errors"; then
    echo "expected a one-block spread to fail with zero lag allowed" >&2
    exit 1
fi
jq -e '.no_go and .height_spread == 1 and .lagging_nodes == ["a"]' \
    "${WORK_DIR}/advancing/automation"/*/summary.json >/dev/null
