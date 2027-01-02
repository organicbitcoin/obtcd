PKG := github.com/btcsuite/btcd

LINT_PKG := github.com/golangci/golangci-lint/v2/cmd/golangci-lint
GOIMPORTS_PKG := golang.org/x/tools/cmd/goimports

GO_BIN := ${shell go env GOBIN}

# If GOBIN is not set, default to GOPATH/bin.
ifeq ($(GO_BIN),)
GO_BIN := $(shell go env GOPATH)/bin
endif

LINT_BIN := $(GO_BIN)/golangci-lint
GOIMPORTS_BIN := $(GO_BIN)/goimports

LINT_COMMIT := v2.1.6
GOIMPORTS_COMMIT := a24facf9e5586c95743d2f4ad15d148c7a8cf00b

GOBUILD := go build -v
GOINSTALL := go install -v 
GOTEST := go test -v
EACH_MODULE := bash scripts/for_each_go_module.sh

# Linting uses a lot of memory, so keep it under control by limiting the number
# of workers if requested.
ifneq ($(workers),)
LINT_WORKERS = --concurrency=$(workers)
endif
LINT_TIMEOUT := 5m

LINT = $(LINT_BIN) run -v $(LINT_WORKERS) --timeout=$(LINT_TIMEOUT)

GREEN := "\\033[0;32m"
NC := "\\033[0m"
define print
	echo $(GREEN)$1$(NC)
endef

#? default: Run `make build`
default: build

#? all: Run `make build` and `make check`
all: build check

# ============
# DEPENDENCIES
# ============

$(LINT_BIN):
	@$(call print, "Fetching linter")
	$(GOINSTALL) $(LINT_PKG)@$(LINT_COMMIT)

#? goimports: Install goimports
goimports:
	@$(call print, "Installing goimports.")
	$(GOINSTALL) $(GOIMPORTS_PKG)@$(GOIMPORTS_COMMIT)

# ============
# INSTALLATION
# ============

#? build: Build all binaries, place them in project directory
build:
	@$(call print, "Building all binaries")
	$(GOBUILD) $(PKG)
	$(GOBUILD) $(PKG)/cmd/btcctl
	$(GOBUILD) $(PKG)/cmd/gencerts
	$(GOBUILD) $(PKG)/cmd/findcheckpoint
	$(GOBUILD) $(PKG)/cmd/addblock

#? install: Install all binaries, place them in $GOPATH/bin
install:
	@$(call print, "Installing all binaries")
	$(GOINSTALL) $(PKG)
	$(GOINSTALL) $(PKG)/cmd/btcctl
	$(GOINSTALL) $(PKG)/cmd/gencerts
	$(GOINSTALL) $(PKG)/cmd/findcheckpoint
	$(GOINSTALL) $(PKG)/cmd/addblock

#? release-install: Install btcd and btcctl release binaries, place them in $GOBIN
release-install:
	@$(call print, "Installing btcd and btcctl release binaries")
	env CGO_ENABLED=0 $(GOINSTALL) -trimpath -ldflags="-s -w -buildid=" $(PKG)
	env CGO_ENABLED=0 $(GOINSTALL) -trimpath -ldflags="-s -w -buildid=" $(PKG)/cmd/btcctl

# =======
# TESTING
# =======

#? check: Run `make unit`
check: unit

#? check-python-tests: Discover script tests and require complete, skip-free results
check-python-tests:
	python3 scripts/run_python_tests.py

#? check-go-modules: Verify that all Go modules are tested and tidied
check-go-modules:
	python3 scripts/go_modules_test.py

#? check-btcutil: Exercise block caches through the node and replay module imports
check-btcutil:
	bash scripts/check_btcutil.sh

#? check-go-workspace: Test local modules together with shuffled test order
check-go-workspace:
	bash scripts/check_go_workspace.sh

#? check-local-rpctest: Build and run the RPC suites with sibling module sources
check-local-rpctest:
	bash scripts/check_go_workspace.sh --rpctest

#? check-ci-runner: Exercise failure reporting in the local CI runner
check-ci-runner:
	python3 scripts/ci_validate_test.py

#? check-release-upgrade: Exercise packaged MC1 and candidate binaries on loopback
check-release-upgrade:
	bash scripts/check_release_upgrade.sh

#? check-chain-recovery: Exercise deep reorganizations, refund replay and a large expiry bucket
check-chain-recovery:
	OBTC_TEST_LARGE_REORG=1 OBTC_EXPIRY_PRESSURE_OUTPUTS=100000 \
		$(GOTEST) -p 1 -count=1 -timeout=20m \
		-run '^(TestFullBlocks|TestSingleExpiryKeyTheoreticalMaxPressure|TestNodeRefundHistoryRestart)$$' \
		./blockchain ./blockchain/expiryindex .

#? check-expiry-benchmarks: Run each expiry benchmark twice to check its fixture and reuse
check-expiry-benchmarks:
	go test -mod=readonly -count=1 -run '^$$' -bench=. -benchtime=2x -timeout=10m ./blockchain/expiryindex

#? check-test-snapshot: Test operator-pinned bootstrap with isolated regtest nodes
check-test-snapshot:
	@case "$$(go env GOOS)" in \
		darwin|linux) go test -mod=readonly -tags obtcsnapshot -count=1 -run '^TestSnapshot' \
			. ./internal/testsnapshot ./blockchain/expiryindex/compact ./cmd/obtc-snapshot ;; \
		*) echo "Test snapshots require Linux or macOS" ;; \
	esac

#? check-shared-utxo: Compare shared test storage to the native chain and verify rollback
check-shared-utxo:
	@case "$$(go env GOOS)" in \
		darwin|linux) go test -mod=readonly -tags obtcshared -count=1 -timeout 10m \
			-run '^(TestShared|FuzzShared)' . ./internal/sharedutxo ./blockchain ./blockchain/expiryindex ./database/ffldb ;; \
		*) echo "Shared test storage requires Linux or macOS" ;; \
	esac

#? check-storage-shared: Run the shared build across every Go module
#? check-storage-snapshot: Test every module with the snapshot tag
#? check-storage-combined: Run the combined build with race detection
#? check-storage-prune: Exercise real pruning, fault recovery and coverage
#? check-storage-fuzz: Mutate shared row encodings
check-storage-shared check-storage-snapshot check-storage-combined check-storage-prune check-storage-fuzz:
	bash scripts/check_storage.sh $(patsubst check-storage-%,%,$@)

#? check-storage-nodes: Check mixed-version nodes on disposable loopback chains
check-storage-nodes:
	bash scripts/check_shared_nodes.sh

#? check-operator-tests: Run offline operator fixtures with mock node commands
check-operator-tests:
	@status=0; \
	for suite in scripts/phase6/test_*.sh; do \
		echo "Running $$suite"; \
		bash "$$suite" || { \
			code=$$?; \
			if [ "$$code" -ge 128 ]; then exit "$$code"; fi; \
			if [ "$$status" -eq 0 ]; then status=$$code; fi; \
		}; \
	done; \
	exit "$$status"

#? check-doc-links: Check handbook links and section anchors without network access
check-doc-links:
	python3 scripts/check_doc_links.py

#? check-obtc-parameters: Check OBTC parameter consistency against code and docs
check-obtc-parameters:
	@$(call print, "Checking OBTC parameter consistency.")
	python3 scripts/check_obtc_parameters.py

#? check-obtc-parameters-tests: Run the parameter and public-doc drift checker tests
check-obtc-parameters-tests:
	@$(call print, "Running OBTC parameter checker tests.")
	python3 -m unittest discover -s scripts -p '*parameter*test*.py'

#? unit: Run default tests in every module followed by the tagged integration tests
unit:
	@$(call print, "Running unit tests.")
	@result=0; \
	$(EACH_MODULE) --keep-going $(GOTEST) -count=1 -timeout=20m ./... || result=$$?; \
	if [ "$$result" -ge 128 ]; then exit "$$result"; fi; \
	$(RUN_RPCTEST) || exit $$?; \
	exit "$$result"

# Share the required integration scenarios between native and race builds.
RPCTEST_REQUIRED := TestOBTCChainSnapshotRPC TestOBTCExpiryActivationRecovery TestOBTCExpiryBranchSync \
	TestOBTCExpiryBranchSync/same_height TestExpiryValidatorCLI \
	TestOperatorRunbookRPCExamples/getexpiryindexstats TestOperatorRunbookRPCExamples/getreapplan \
	TestOBTCChainReadTransports TestPrune TestOBTCMempoolCounters \
	TestOBTCMempoolCounters/empty_address_page \
	TestHarness TestRpcServer TestRPCNodeStop TestWalletReorgNotifications TestWalletPaymentRecovery \
	TestRpcServer/network_default TestRpcServer/network_window TestRpcServer/network_height \
	TestRpcServer/best_block TestRpcServer/block_count TestRpcServer/block_hash \
	TestRpcServer/batch_blocks TestHarness/send_outputs TestHarness/connect_node \
	TestHarness/active_harnesses TestHarness/join_blocks TestHarness/join_mempools \
	TestHarness/submit_block TestHarness/custom_coinbase TestHarness/wallet_reorg \
	TestHarness/wallet_locks \
	TestWaitForWalletReplacement TestWalletSyncSnapshot/growth \
	TestWalletSyncSnapshot/empty_extension \
	TestOBTCListExpiringOrderingAndCursorContract \
	TestOBTCListExpiringOrderingAndCursorContract/multiple_heights

RUN_RPCTEST = bash -o pipefail -c 'python3 -u scripts/ci_go_test.py --run-tag rpctest | python3 -u scripts/ci_go_test.py --check-tag rpctest $(addprefix --require ,$(RPCTEST_REQUIRED))'

#? unit-rpctest: Run and verify all packages with additional rpctest files
unit-rpctest:
	$(RUN_RPCTEST)

#? unit-rpctest-race: Instrument the tagged tests and their node subprocesses
unit-rpctest-race:
	CGO_ENABLED=1 GOFLAGS="$(GOFLAGS) -race" OBTC_RPCTEST_RACE=1 \
		GORACE="halt_on_error=1 atexit_sleep_ms=0" $(MAKE) unit-rpctest

#? unit-cover: Run unit coverage tests
unit-cover:
	@$(call print, "Running unit coverage tests.")
	$(EACH_MODULE) --keep-going bash "$(CURDIR)/scripts/cover_go_module.sh" $(GOTEST)

	# Only the Coveralls upload needs a repository-relative v2 path.
	sed 's|^$(PKG)/btcec/v2/|$(PKG)/btcec/|' btcec/coverage.txt > btcec/coveralls.txt

#? unit-race: Run unit race tests
unit-race:
	@$(call print, "Running unit race tests.")
	$(EACH_MODULE) --keep-going env CGO_ENABLED=1 GORACE="history_size=7 halt_on_error=1" $(GOTEST) -race -count=1 -test.timeout=20m ./...

# =========
# UTILITIES
# =========

#? fmt: Fix imports and formatting source
fmt: goimports
	@$(call print, "Fixing imports.")
	$(GOIMPORTS_BIN) -w .
	@$(call print, "Formatting source.")
	gofmt -l -w -s .

#? lint: Lint source
lint: $(LINT_BIN)
	@$(call print, "Linting source.")
	$(LINT)

#? clean: Clean source
clean:
	@$(call print, "Cleaning source.$(NC)")
	$(EACH_MODULE) rm -f coverage.txt
	rm -f btcec/coveralls.txt

#? tidy-module: Run 'go mod tidy' for all modules
tidy-module:
	echo "Running 'go mod tidy' for all modules"
	scripts/tidy_modules.sh

.PHONY: all \
	default \
	build \
	check \
	check-python-tests \
	check-go-modules \
	check-btcutil \
	check-go-workspace \
	check-local-rpctest \
	check-ci-runner \
	check-release-upgrade \
	check-chain-recovery \
	check-expiry-benchmarks \
	check-test-snapshot \
	check-shared-utxo \
	check-storage-shared \
	check-storage-snapshot \
	check-storage-combined \
	check-storage-prune \
	check-storage-fuzz \
	check-storage-nodes \
	check-operator-tests \
	check-doc-links \
	check-obtc-parameters \
	check-obtc-parameters-tests \
	unit \
	unit-rpctest \
	unit-rpctest-race \
	unit-cover \
	unit-race \
	fmt \
	lint \
	clean \
	tidy-module

#? help: Get more info on make commands
help: Makefile
	@echo " Choose a command run in btcd:"
	@sed -n 's/^#?//p' $< | column -t -s ':' |  sort | sed -e 's/^/ /'

.PHONY: help
