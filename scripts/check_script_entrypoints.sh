#!/usr/bin/env bash
# Keep the script checks identical in the local runner and GitHub Actions.
set -euo pipefail

cd -- "$(dirname -- "$0")/.."
help_scripts=(
    scripts/phase6/run_testnet_node.sh
    scripts/phase6/collect_validation_snapshot.sh
    scripts/phase6/seed_preflight.sh
    scripts/phase6/gen_testnet_conf.sh
    scripts/validation/testnet_smoke.sh
    scripts/validation/quick_validate.sh
    scripts/validation/demo.sh
)

# Require the noninteractive entrypoints used by the local tooling.
for script in scripts/ci-validate.sh scripts/check_native_storage.sh \
    scripts/validation/run_tool.sh scripts/validation/devnet_replay_audit.sh \
    scripts/validation/devnet_sim_smoke.sh; do
    if [[ ! -f "$script" ]]; then
        echo "Missing $script" >&2
        exit 1
    fi
done

# Parse each script independently. Newly added scripts need no permission
# to execute and are never run as part of the syntax check.
find scripts -type f -name '*.sh' -print0 | (
    result=0
    while IFS= read -r -d '' script; do
        echo "Checking $script"
        bash -n "$script" || result=1
    done
    exit "$result"
)

./scripts/devnet-up.sh help >/dev/null
for script in "${help_scripts[@]}"; do
    echo "Checking $script --help"
    "$script" --help >/dev/null
done
