#!/usr/bin/env bash
# Test the local modules together in addition to the standalone builds,
# which can import released versions of other modules in the repository.
set -euo pipefail

if [[ $# -gt 1 || ( $# -eq 1 && $1 != --rpctest ) ]]; then
    echo "Usage: $0 [--rpctest]" >&2
    exit 2
fi
cd -- "$(dirname -- "$0")/.."
temp=$(mktemp -d "${TMPDIR:-/tmp}/obtc-workspace.XXXXXX")
trap 'rm -rf -- "$temp"' EXIT
(
    cd -- "$temp"
    GOWORK=off go work init
)
export GOWORK="$(cd -- "$temp" && pwd -P)/go.work"
bash scripts/for_each_go_module.sh go work use .

# Use the release path layout for both the binaries and the test inventory.
export GOFLAGS="${GOFLAGS:-} -trimpath"
if [[ ${1:-} == --rpctest ]]; then
    # The harness builds its node in a child process. Keep GOWORK and
    # GOFLAGS in its environment through the last integration test.
    make unit-rpctest
    exit 0
fi
bash scripts/for_each_go_module.sh --keep-going go test -mod=readonly \
    -json -shuffle="${OBTC_TEST_SHUFFLE:-on}" -count=1 -timeout=20m ./... |
    python3 -u scripts/ci_go_test.py --check-modules default --compact
