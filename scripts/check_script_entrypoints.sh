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

# bash -n takes a single script. Further arguments become $1, $2, etc.
for script in scripts/devnet-up.sh scripts/ci-validate.sh scripts/check_native_storage.sh "${help_scripts[@]}" \
    scripts/validation/run_tool.sh scripts/validation/devnet_replay_audit.sh \
    scripts/validation/devnet_sim_smoke.sh; do
    echo "Checking $script"
    bash -n "$script"
done

./scripts/devnet-up.sh help >/dev/null
for script in "${help_scripts[@]}"; do
    echo "Checking $script --help"
    "$script" --help >/dev/null
done
