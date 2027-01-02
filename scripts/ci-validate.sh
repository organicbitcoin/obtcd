#!/usr/bin/env bash

set -euo pipefail

readonly MAIN_WORKFLOW_FILE=".github/workflows/main.yml"
readonly RELEASE_WORKFLOW_FILE=".github/workflows/dimagespub.yml"
readonly RELEASE_DOCKERFILE=".github/workflows/Dockerfile"

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[0;33m'
BLUE='\033[0;34m'
NC='\033[0m'

print_status() {
    echo -e "${BLUE}[CI]${NC} $1"
}

print_success() {
    echo -e "${GREEN}[OK]${NC} $1"
}

print_warn() {
    echo -e "${YELLOW}[WARN]${NC} $1"
}

print_error() {
    echo -e "${RED}[FAIL]${NC} $1"
}

print_section() {
    echo ""
    echo -e "${YELLOW}========================================${NC}"
    echo -e "${YELLOW} $1${NC}"
    echo -e "${YELLOW}========================================${NC}"
}

usage() {
    cat <<'EOF'
OBTC local GitHub Actions runner

Usage:
  scripts/ci-validate.sh [--quick|--full] [--release] [--docker-only] [--help]

Options:
  --quick        Run the default profile (build, coverage, race, workspace, upgrade, recovery, storage, OBTC smoke, rpctest, quality and build matrix).
  --full         Run the full main workflow simulation (default).
  --release      Include the release/tag workflow local simulation.
  --docker-only  Run only the release/tag workflow local simulation.
  --help         Show this help text.

Behavior:
  - Default run mirrors jobs in .github/workflows/main.yml.
  - --quick currently matches the full main workflow simulation.
  - --release additionally simulates .github/workflows/dimagespub.yml.
  - Coveralls upload and Docker push are replaced with local-only validation.
EOF
}

require_command() {
    local command_name="$1"

    if ! command -v "$command_name" >/dev/null 2>&1; then
        print_error "Missing required command: ${command_name}"
        return 1
    fi
}

run_cmd() {
    local description="$1"
    shift

    print_status "${description}"
    "$@" || return 1
}

workflow_go_version() {
    awk -F': ' '/GO_VERSION:/ {print $2; exit}' "${MAIN_WORKFLOW_FILE}"
}

release_platforms() {
    awk -F': ' '/TPLATFORMS:/ {print $2; exit}' "${RELEASE_WORKFLOW_FILE}"
}

repo_root="$(git rev-parse --show-toplevel)"
cd "${repo_root}"

run_main_workflow=1
run_release_workflow=0
validation_profile="full"

while [[ $# -gt 0 ]]; do
    case "$1" in
        --quick)
            validation_profile="quick"
            ;;
        --full)
            validation_profile="full"
            ;;
        --release)
            run_release_workflow=1
            ;;
        --docker-only)
            run_main_workflow=0
            run_release_workflow=1
            ;;
        --help|-h)
            usage
            exit 0
            ;;
        *)
            print_error "Unknown option: $1"
            echo "Run 'scripts/ci-validate.sh --help' for usage."
            exit 1
            ;;
    esac
    shift
done

if [[ "${run_main_workflow}" -eq 0 && "${run_release_workflow}" -eq 0 ]]; then
    print_error "Nothing to run."
    exit 1
fi

require_command go
require_command make
require_command bash
if [[ "${run_main_workflow}" -eq 1 ]]; then
    require_command python3
fi

tmp_root="$(mktemp -d "${TMPDIR:-/tmp}/obtc-ci.XXXXXX")"
go_cache_root="${OBTC_GO_CACHE_ROOT:-${TMPDIR:-/tmp}/obtc-go-cache}"

# Match the independent module builds even inside a contributor's workspace.
# The workspace job creates and selects its own go.work.
export GOWORK=off
export GOCACHE="${GOCACHE:-${go_cache_root}/build}"
export GOTMPDIR="${GOTMPDIR:-${go_cache_root}/tmp}"

cleanup() {
    rm -rf "${tmp_root}"
}
trap cleanup EXIT
mkdir -p "${GOCACHE}" "${GOTMPDIR}"

check_go_version() {
    local expected current

    expected="$(workflow_go_version)"
    current="$(go version | awk '{print $3}' | sed 's/^go//')"

    if [[ -z "${expected}" ]]; then
        print_warn "Unable to read Go version from ${MAIN_WORKFLOW_FILE}"
        return 0
    fi

    if [[ "${current}" != "${expected}" ]]; then
        print_warn "Workflow uses Go ${expected}, local environment is Go ${current}"
        return 0
    fi

    print_status "Go version matches workflow: ${current}"
}

job_build() {
    run_cmd "Running make build" make build || return 1
}

job_unit_cover() {
    print_status "Running make unit-cover"
    make unit-cover GOTEST='go test -json' |
        python3 -u scripts/ci_go_test.py --check-modules cover --compact || return 1
    python3 scripts/ci_coverage.py || return 1
    print_warn "Coveralls upload is a GitHub-hosted step; local runner only produces coverage artifacts."
}

job_unit_race() {
    print_status "Running make unit-race"
    make unit-race GOTEST='go test -json' |
        python3 -u scripts/ci_go_test.py --check-modules race --compact || return 1
}

job_workspace() {
    local result=0
    run_cmd "Checking standalone block cache dependencies" make check-btcutil || result=1
    run_cmd "Testing the local modules together" make check-go-workspace || result=1
    run_cmd "Testing RPC integration with local modules" make check-local-rpctest || result=1
    return "${result}"
}

job_release_upgrade() {
    run_cmd "Testing upgrade, cold sync and rollback" make check-release-upgrade
}

job_recovery() {
    local result=0
    print_status "Running full chain reorganization and expiry rollback"
    make check-chain-recovery GOTEST='go test -json' |
        python3 -u scripts/ci_go_test.py --require TestFullBlocks --require TestSingleExpiryKeyTheoreticalMaxPressure \
            --require TestNodeRefundHistoryRestart --require TestFullBlocks/reorg-1088 \
            --require TestSingleExpiryKeyTheoreticalMaxPressure/outputs-100000 \
            --require TestSingleExpiryKeyTheoreticalMaxPressure/outputs-100000/amount_pages \
            --require TestSingleExpiryKeyTheoreticalMaxPressure/outputs-100000/candidate_order \
            --require TestNodeRefundHistoryRestart/rounds-70 --compact || result=1
    run_cmd "Checking expiry benchmark fixtures" make check-expiry-benchmarks || result=1
    run_cmd "Checking test snapshot bootstrap and recovery" make check-test-snapshot || result=1
    run_cmd "Checking shared UTXO and expiry storage" make check-shared-utxo || result=1
    return "${result}"
}

job_storage() {
    local suite result=0
    case "$(uname -s)" in
        Linux|Darwin) ;;
        *) print_warn "Experimental storage requires Linux or macOS"; return 0 ;;
    esac
    for suite in shared snapshot combined prune fuzz nodes; do
        run_cmd "Checking experimental storage ($suite)" make "check-storage-$suite" || result=1
    done
    return "$result"
}

job_obtc_tests() {
    local result=0
    print_status "Checking network registration, fork heights and wire parameters"
    go test -mod=readonly -json -count=1 ./chaincfg ./wire |
        python3 -u scripts/ci_go_test.py --check-packages ./chaincfg ./wire \
            --require TestIsOBTC --require TestOBTCForkHeights --require TestOBTCForkHeightValues \
            --require TestOBTCNetworkMagic --require TestBitcoinNetStringer || result=1

    local target
    for target in check-doc-links check-obtc-parameters check-python-tests check-operator-tests; do
        run_cmd "Running make ${target}" make "${target}" || result=1
    done

    run_cmd "Checking script entrypoints" bash scripts/check_script_entrypoints.sh || result=1
    return "${result}"
}

job_rpctest() {
    run_cmd "Building btcd for rpctest harness" go build -o btcd . || return 1

    local result=0
    run_cmd "Running rpctest integration suite" make unit-rpctest || result=1
    run_cmd "Running rpctest with instrumented nodes" make unit-rpctest-race || result=1
    return "${result}"
}

job_quality() {
    local unformatted result=0

    run_cmd "Vetting all Go modules" bash scripts/for_each_go_module.sh \
        --keep-going go vet -mod=readonly ./... || result=1
    run_cmd "Vetting the rpctest build" bash scripts/for_each_go_module.sh \
        --keep-going go vet -mod=readonly -tags=rpctest ./... || result=1

    print_status "Checking gofmt -s -l ."
    unformatted="$(gofmt -s -l .)" || return 1
    if [[ -n "${unformatted}" ]]; then
        print_error "Code is not properly formatted. Run 'gofmt -s -w .'"
        echo "${unformatted}"
        return 1
    fi
    return "${result}"
}

job_build_matrix() {
    local build_dir target os arch suffix result=0
    build_dir="${tmp_root}/build-matrix"
    mkdir -p "${build_dir}" || return 1

    print_status "Checking the default Go build and native node recovery on this host"
    bash scripts/check_native_storage.sh || result=1

    for target in linux/amd64 windows/amd64 darwin/amd64 darwin/arm64; do
        os="${target%/*}"
        arch="${target#*/}"
        suffix=""
        if [[ "${os}" == "windows" ]]; then
            suffix=".exe"
        fi

        print_status "Cross-building btcd for ${target}"
        GOOS="${os}" GOARCH="${arch}" go build -o "${build_dir}/btcd-${os}-${arch}${suffix}" . || result=1

        print_status "Cross-building btcctl for ${target}"
        GOOS="${os}" GOARCH="${arch}" go build -o "${build_dir}/btcctl-${os}-${arch}${suffix}" ./cmd/btcctl || result=1
    done
    return "${result}"
}

job_release_docker() {
    local platforms image_tag

    require_command docker || return 1

    if ! docker buildx version >/dev/null 2>&1; then
        print_error "docker buildx is required for release workflow simulation"
        return 1
    fi

    platforms="$(release_platforms)"
    if [[ -z "${platforms}" ]]; then
        print_error "Unable to read TPLATFORMS from ${RELEASE_WORKFLOW_FILE}"
        return 1
    fi

    image_tag="obtcd-local:$(git describe --tags --always --dirty 2>/dev/null || git rev-parse --short HEAD)"

    print_warn "Docker registry login, metadata extraction, and push are replaced by a local build-only check."
    print_status "Running docker buildx build for platforms: ${platforms}"
    docker buildx build \
        --platform "${platforms}" \
        --file "${RELEASE_DOCKERFILE}" \
        --tag "${image_tag}" \
        . || return 1
}

# A function called in an if condition does not inherit errexit.
# Check each required step explicitly, then continue with other groups.
run_job() {
    local job_name="$1"
    local job_func="$2"

    print_section "${job_name}"
    if "${job_func}"; then
        print_success "${job_name} passed"
    else
        failed_jobs+=("${job_name}")
        print_error "${job_name} failed"
    fi
}

failed_jobs=()

main() {
    print_section "OBTC local Actions runner"
    check_go_version

    if [[ "${run_main_workflow}" -eq 1 ]]; then
        if [[ "${validation_profile}" == "quick" ]]; then
            print_warn "Quick profile currently matches the full main-workflow validation."
        fi
        run_job "Build" job_build
        run_job "Unit coverage" job_unit_cover
        run_job "Unit race" job_unit_race
        run_job "Local Go modules" job_workspace
        run_job "Packaged node upgrade and rollback" job_release_upgrade
        run_job "Chain recovery" job_recovery
        run_job "Experimental storage" job_storage
        run_job "OBTC smoke" job_obtc_tests
        run_job "RPC integration (rpctest)" job_rpctest
        run_job "Code quality" job_quality
        run_job "Build matrix" job_build_matrix
    fi

    if [[ "${run_release_workflow}" -eq 1 ]]; then
        run_job "Docker release build" job_release_docker
    fi

    print_section "Summary"
    if [[ "${#failed_jobs[@]}" -eq 0 ]]; then
        print_success "All selected local workflow simulations passed"
        return 0
    fi

    print_error "The following workflow groups failed:"
    for job_name in "${failed_jobs[@]}"; do
        echo "  - ${job_name}"
    done
    return 1
}

main
