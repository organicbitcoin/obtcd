#!/usr/bin/env bash
# Build the pre-experiment node and the candidate. Never use installed daemons.
set -euo pipefail
umask 077
cd -- "$(dirname -- "$0")/.."
readonly baseline=fd81e5fa4d8584f005f44083c5c3bae921e1e79a
git cat-file -e "$baseline^{commit}"
export GOWORK=off
export GOOS="$(go env GOHOSTOS)" GOARCH="$(go env GOHOSTARCH)"
case "$GOOS" in
    darwin|linux) ;;
    *) echo "Use a Linux or macOS build host" >&2; exit 1 ;;
esac
root=$(mktemp -d "${TMPDIR:-/tmp}/obtc-shared-nodes.XXXXXXXX")
trap 'rm -rf -- "$root"' EXIT
root=$(cd "$root" && pwd -P)
mkdir "$root/base" "$root/bin"
git archive "$baseline" | tar -xf - -C "$root/base"
build() {
    local src=$1 name=$2 tags=$3
    (cd "$src"; CGO_ENABLED=0 go build -mod=readonly -tags="$tags" -o "$root/bin/$name" .)
}
build "$root/base" base ""
build . current ""
build . shared obtcshared
build . snapshot obtcsnapshot
build . combined obtcshared,obtcsnapshot
for variant in base current shared; do
    src=.
    tags=""
    if [[ "$variant" = base ]]; then src="$root/base"; fi
    if [[ "$variant" = shared ]]; then tags=obtcshared; fi
    (cd "$src"; CGO_ENABLED=1 go build -race -mod=readonly -tags="$tags" -o "$root/bin/$variant-race" .)
done
export GORACE="halt_on_error=1 atexit_sleep_ms=0"
python3 -B scripts/check_shared_nodes.py "$root/bin"
