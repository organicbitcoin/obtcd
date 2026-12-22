#!/usr/bin/env bash
# Build the selected command in the validation module. Run it in the
# caller's directory so relative certificates, reports and caches agree
# with the directly invoked binary.
set -euo pipefail

case "${1-}" in
    utxo_expiry_validator.go|./replay_block_audit) source_path=$1 ;;
    *) echo "Unknown validation command" >&2; exit 2 ;;
esac
shift

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
temp_root=${TMPDIR:-/tmp}
if [[ "$temp_root" != /* ]]; then
    temp_root=$PWD/$temp_root
fi
umask 077
build_dir=$(mktemp -d "$temp_root/obtc-validation.XXXXXXXX")
tool=$build_dir/validator
cleanup() {
    rm -f -- "$tool"
    rmdir -- "$build_dir"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

(
    cd -- "$script_dir"
    TMPDIR="$temp_root" go build -mod=readonly -o "$tool" "$source_path"
)
"$tool" "$@"
