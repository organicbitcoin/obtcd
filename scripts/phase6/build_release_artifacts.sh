#!/usr/bin/env bash

set -euo pipefail

# Release builds must not pick up a developer's surrounding Go workspace.
export GOWORK=off

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

VERSION="${VERSION:-mainnet-candidate}"
OUT_DIR="${OUT_DIR:-${REPO_ROOT}/dist}"
GOOS_VALUE="${GOOS_VALUE:-}"
GOARCH_VALUE="${GOARCH_VALUE:-}"
CGO_ENABLED_VALUE="${CGO_ENABLED_VALUE:-0}"
COMMIT="${COMMIT:-}"
DRY_RUN=0

usage() {
    cat <<EOF
Build OBTC mainnet-candidate release artifacts and checksums.

Usage:
  $0 [options]

Options:
  --version <name>       release name/tag used in output paths (default: mainnet-candidate)
  --version=<name>
  --out <dir>            artifact output directory (default: ./dist)
  --out=<dir>
  --goos <name>          target GOOS (default: current go env GOOS)
  --goos=<name>
  --goarch <name>        target GOARCH (default: current go env GOARCH)
  --goarch=<name>
  --commit <sha>         commit recorded in MANIFEST.md (default: git HEAD)
  --commit=<sha>
  --dry-run              print build plan without creating artifacts
  -h, --help             show this help

Examples:
  $0 --version mainnet-candidate-2026-07
  $0 --version mainnet-candidate-2026-07 --goos linux --goarch amd64
  $0 --dry-run
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --version)
            VERSION="$2"
            shift 2
            ;;
        --version=*)
            VERSION="${1#*=}"
            shift
            ;;
        --out)
            OUT_DIR="$2"
            shift 2
            ;;
        --out=*)
            OUT_DIR="${1#*=}"
            shift
            ;;
        --goos)
            GOOS_VALUE="$2"
            shift 2
            ;;
        --goos=*)
            GOOS_VALUE="${1#*=}"
            shift
            ;;
        --goarch)
            GOARCH_VALUE="$2"
            shift 2
            ;;
        --goarch=*)
            GOARCH_VALUE="${1#*=}"
            shift
            ;;
        --commit)
            COMMIT="$2"
            shift 2
            ;;
        --commit=*)
            COMMIT="${1#*=}"
            shift
            ;;
        --dry-run)
            DRY_RUN=1
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            echo "[ERROR] unknown option: $1" >&2
            usage
            exit 1
            ;;
    esac
done

if [[ -z "${GOOS_VALUE}" ]]; then
    GOOS_VALUE="$(go env GOOS)"
fi

if [[ -z "${GOARCH_VALUE}" ]]; then
    GOARCH_VALUE="$(go env GOARCH)"
fi

if [[ -z "${COMMIT}" ]]; then
    COMMIT="$(git -C "${REPO_ROOT}" rev-parse HEAD)"
fi

# go build runs from REPO_ROOT, while the manifest is written from the
# caller's directory. Resolve --out before those directories diverge.
if [[ ${OUT_DIR} != /* ]]; then
    OUT_DIR="${PWD}/${OUT_DIR}"
fi

SHORT_COMMIT="${COMMIT:0:12}"
ARTIFACT_DIR="${OUT_DIR}/${VERSION}-${SHORT_COMMIT}-${GOOS_VALUE}-${GOARCH_VALUE}"
EXT=""
if [[ "${GOOS_VALUE}" == "windows" ]]; then
    EXT=".exe"
fi

TARGET_NAMES=("btcd" "btcctl" "obtc-status")
TARGET_PKGS=("." "./cmd/btcctl" "./cmd/obtc-status")

verify_btcutil() {
    # Check the built file (including cross-compiled binaries), not just go.mod.
    # An unmodified dependency has a version line but no following => line.
    if ! go version -m "$1" | awk '
        $1 == "dep" && $2 == "github.com/btcsuite/btcd/btcutil" {
            if (getline > 0 && $1 == "=>" && $2 == "./btcutil") found = 1
        }
        END { exit !found }
    '; then
        echo "[ERROR] $1 was not built with the checkout btcutil module" >&2
        return 1
    fi
}

print_plan() {
    cat <<EOF
[INFO] release artifact build plan
  version: ${VERSION}
  commit: ${COMMIT}
  target: ${GOOS_VALUE}/${GOARCH_VALUE}
  cgo: ${CGO_ENABLED_VALUE}
  output: ${ARTIFACT_DIR}
  binaries: ${TARGET_NAMES[*]}
EOF
}

write_manifest() {
    local generated_at="$1"
    local digest name

    {
        echo "# OBTC Mainnet-Candidate Artifact Manifest"
        echo
        echo "| Field | Value |"
        echo "|---|---|"
        echo "| Version | \`${VERSION}\` |"
        echo "| Commit | \`${COMMIT}\` |"
        echo "| Generated UTC | \`${generated_at}\` |"
        echo "| Target | \`${GOOS_VALUE}/${GOARCH_VALUE}\` |"
        echo "| Go version | \`$(go version)\` |"
        echo '| btcutil | `./btcutil` from the same checkout |'
        echo "| CGO_ENABLED | \`${CGO_ENABLED_VALUE}\` |"
        echo
        echo "## Artifacts"
        echo
        echo "| File | SHA256 |"
        echo "|---|---|"
        while read -r digest name; do
            printf '| `%s` | `%s` |\n' "$name" "$digest"
        done <SHA256SUMS
        echo
        echo "## Verification"
        echo
        echo '```bash'
        echo "# Run from this artifact directory."
        echo "shasum -a 256 -c SHA256SUMS"
        echo '```'
        echo
        echo "Sign this manifest or attach the signature artifact before public release."
    } >MANIFEST.md
}

main() {
    print_plan

    if [[ ${DRY_RUN} -eq 1 ]]; then
        echo "[OK] dry run complete"
        return 0
    fi

    # Do not disturb a previous build if compilation or verification fails.
    mkdir -p "${OUT_DIR}"
    stage=$(mktemp -d "${OUT_DIR}/.obtc-build.XXXXXX")
    trap 'rm -rf -- "$stage"' EXIT

    local i name pkg output
    local programs=()
    for i in "${!TARGET_NAMES[@]}"; do
        name="${TARGET_NAMES[$i]}"
        pkg="${TARGET_PKGS[$i]}"
        programs+=("${name}-${GOOS_VALUE}-${GOARCH_VALUE}${EXT}")
        output="${stage}/${programs[$i]}"
        echo "[INFO] building ${name} from ${pkg}"
        (
            cd "${REPO_ROOT}"
            env GOOS="${GOOS_VALUE}" GOARCH="${GOARCH_VALUE}" CGO_ENABLED="${CGO_ENABLED_VALUE}" \
                go build -mod=readonly -trimpath -ldflags="-buildid=" -o "${output}" "${pkg}"
        )
        verify_btcutil "${output}"
    done

    (
        cd "${stage}"
        shasum -a 256 "${programs[@]}" >SHA256SUMS
        write_manifest "$(date -u +"%Y-%m-%dT%H:%M:%SZ")"
        shasum -a 256 MANIFEST.md >>SHA256SUMS
        shasum -a 256 -c SHA256SUMS

        # A partial copy must never have a completion marker. Unrelated
        # files already in the output directory stay out of both manifests.
        mkdir -p "${ARTIFACT_DIR}"
        rm -f -- "${ARTIFACT_DIR}/SHA256SUMS"
        mv "${programs[@]}" MANIFEST.md "${ARTIFACT_DIR}/"
        mv SHA256SUMS "${ARTIFACT_DIR}/"
    )

    echo "[OK] artifacts written to ${ARTIFACT_DIR}"
    echo "[OK] verify with: (cd ${ARTIFACT_DIR} && shasum -a 256 -c SHA256SUMS)"
}

main
