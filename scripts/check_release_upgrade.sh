#!/usr/bin/env bash
# Build the public MC1 sources and this checkout using their own packagers.
# Keep the fixture version fixed even when testing a subsequent release.
set -euo pipefail

cd -- "$(dirname -- "$0")/.."
readonly mc1=a69906c5e350a931d34e3894eb612ec9076baa5c
if ! git cat-file -e "$mc1^{commit}" 2>/dev/null; then
    echo "Missing MC1 history. Fetch v0.1.0-mainnet-candidate.1 before running this check." >&2
    exit 1
fi

export GOWORK=off
# This check must execute both sets of binaries on the current host even
# when the caller normally stages cross-compiled releases.
export CGO_ENABLED_VALUE=0
GOOS=$(go env GOHOSTOS)
GOARCH=$(go env GOHOSTARCH)
export GOOS GOARCH
scratch=$(mktemp -d "${TMPDIR:-/tmp}/obtc-upgrade.XXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
scratch=$(cd "$scratch" && pwd -P)
mkdir "$scratch/baseline"
git archive "$mc1" | tar -xf - -C "$scratch/baseline"

head=$(git rev-parse HEAD)
build() {
    local source=$1 version=$2 commit=$3
    bash "$source/scripts/phase6/build_release_artifacts.sh" \
        --goos "$GOOS" --goarch "$GOARCH" \
        --version "$version" --commit "$commit" --out "$scratch/build"
    (cd "$scratch/build/$version-${commit:0:12}-$GOOS-$GOARCH" && shasum -a 256 -c SHA256SUMS)
}
build "$scratch/baseline" mc1 "$mc1"
build . candidate "$head"

old="$scratch/build/mc1-${mc1:0:12}-$GOOS-$GOARCH"
new="$scratch/build/candidate-${head:0:12}-$GOOS-$GOARCH"
python3 scripts/check_node_upgrade.py \
    --old-node "$old/btcd-$GOOS-$GOARCH" --old-ctl "$old/btcctl-$GOOS-$GOARCH" \
    --new-node "$new/btcd-$GOOS-$GOARCH" --new-ctl "$new/btcctl-$GOOS-$GOARCH" \
    --monitor-commit "$head" --height "${OBTC_UPGRADE_HEIGHT:-2016}"
