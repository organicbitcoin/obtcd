#!/usr/bin/env bash
# Test the local modules together in addition to the standalone builds,
# which can import released versions of other modules in the repository.
set -euo pipefail

cd -- "$(dirname -- "$0")/.."
temp=$(mktemp -d "${TMPDIR:-/tmp}/obtc-workspace.XXXXXX")
trap 'rm -rf -- "$temp"' EXIT
(
    cd -- "$temp"
    GOWORK=off go work init
)
export GOWORK="$(cd -- "$temp" && pwd -P)/go.work"
bash scripts/for_each_go_module.sh go work use .

bash scripts/for_each_go_module.sh --keep-going go test -mod=readonly \
    -json -shuffle=on -count=1 -timeout=20m ./... |
    python3 -u scripts/ci_go_test.py --check-modules default
