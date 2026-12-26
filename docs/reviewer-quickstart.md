# OBTC Reviewer Quick Start

This guide is for protocol, wallet, mining, pool, and documentation reviewers
who want to understand OBTC before deciding whether to run anything.

OBTC is a separate Bitcoin-derived proof-of-work experiment around UTXO
lifecycle rules. It is not a Bitcoin consensus proposal, not an investment
project, not an endorsement request, and not a request that any pool, firmware
project, or protocol project adopt OBTC.

## 1. What OBTC is testing

OBTC makes long-dormant UTXOs explicit protocol state:

- **expiry:** outputs eventually enter an expired state after the configured
  lifecycle window;
- **renewal:** active holders can renew eligible outputs before they expire;
- **REAP:** expired candidates can enter a rule-bound reclaim path;
- **refund/security-budget accounting:** REAP keeps a refund share while
  directing the protocol-defined remainder to the security budget;
- **expiry commitments:** block templates commit to expiry-index state;
- **replay protection:** OBTC uses separate network parameters and activation
  boundaries from the inherited Bitcoin history.

The current public status is mainnet-candidate and public testnet review. Treat
the code and documentation as review material, not as final release guidance for
valuable funds.

## 2. What to read first

1. [Repository README](../README.md) for the project scope, status, and
   non-goals.
2. [OBTC Reviewer Primer](../OBTC_REVIEWER_PRIMER.md) if you are new to Bitcoin
   internals or want the compact glossary first.
3. [Review Fixture Vectors](../REVIEW_FIXTURE_VECTORS.md) for concrete replay,
   expiry, REAP, and coinbase examples.
4. [Testnet Join Guide](testnet-join.md) for the fastest external node path.
5. [Mining Review Checklist](mining-review-checklist.md) if your review touches
   `getblocktemplate`, coinbase construction, pools, or Stratum assumptions.
6. [Mainnet Join Runbook](mainnet-join.md) and
   [Mainnet Parameters](mainnet-params.md) if you are reviewing the
   mainnet-candidate boundary.
7. [Network Parameters](network-parameters.md) for ports, address namespaces,
   and activation heights.

## 3. What to review

Useful review is specific. The best reports include the commit, command,
output, expected behavior, host role, and whether the issue affects consensus,
sync, wallet behavior, mining, or documentation clarity.

Protocol reviewers:

- activation heights and network isolation;
- expiry-index state transitions;
- expiry commitment construction and validation;
- REAP candidate selection, ordering, weight limits, and refund accounting;
- replay-protection behavior at and after the fork boundary.

Wallet reviewers:

- expiry visibility through RPC and wallet flows;
- renewal eligibility and error handling;
- default-off automation boundaries;
- backup, restore, rescan, and near-expiry behavior.

Mining and pool reviewers:

- `getblocktemplate` behavior and returned capabilities;
- coinbase value/output handling;
- expiry commitment and REAP commitment preservation;
- template mutation boundaries;
- share difficulty versus block target handling;
- `submitblock` behavior and error reporting;
- Stratum v1 and Stratum v2 translator assumptions.

Documentation reviewers:

- whether the first page explains what OBTC is and why it exists;
- whether the current status is clear;
- whether any wording implies maturity, adoption, or revenue that the project
  does not claim;
- whether a clean external operator can follow the testnet guide.

## 4. What to run

For the smallest no-peer, no-wallet check, use the
[contributor quickstart](contributing/QUICKSTART.md). The testnet startup below
is optional and needs a verified peer; see the
[canonical self-test guide](limited-public-testnet-user-test.md) for that path.

Build from the repository root:

```bash
go build -o ./btcd .
go build -o ./btcctl ./cmd/btcctl
go build -o ./obtc-status ./cmd/obtc-status
```

Run focused checks that do not require a full external network:

```bash
go test ./chaincfg ./wire -count=1
go test ./blockchain/expiryindex -run 'ExpiryRebuild|IncrementalCatchUp|ExpiryIndexTipPair|ShadowRechecksDestination' -count=1
go test ./mempool -run 'REAP|RejectREAPSystemTxFromMempool' -count=1
go test ./mining -run 'REAP|Accounting|Witness' -count=1
```

On Linux or macOS, run `bash scripts/ci-validate.sh --full` in a clean
checkout to repeat the main workflow locally. The script writes binaries
and module coverage profiles. Allow several GiB for temporary chain
databases. The script runs tests on the current host and cross-compiles
for the other platforms. Check the native GitHub jobs for test results
on those systems.

To run the inventory checks individually, use Bash, Python 3 and a Go
toolchain that supports the race detector. The RPC tests start temporary
nodes on loopback. CI discovers both `*_test.py` and `test_*.py` under
`scripts/`, including nested directories without an `__init__.py`. It
checks for the existing suites and fails if any test is skipped.

```bash
set -eo pipefail
make check-python-tests check-operator-tests
make check-btcutil
make check-release-upgrade
make check-go-workspace
make check-local-rpctest
make unit-cover GOTEST='go test -json' | python3 -u scripts/ci_go_test.py --check-modules cover
python3 scripts/ci_coverage.py
make unit-race GOTEST='go test -json' | python3 -u scripts/ci_go_test.py --check-modules race
go build -o ./btcd .
make unit-rpctest
make unit-rpctest-race
```

The standalone jobs use each module's declared dependencies. The node
and `scripts/validation` explicitly select the in-tree `btcutil`. The
`check-btcutil` target replays the same cache tests from both module
roots. This catches dependency drift even if the nested module passes
its own tests. The standalone PSBT module retains its own dependency
versions.

A separate Linux job runs all seven modules in a temporary Go workspace so that
the node also runs against the sibling modules in this checkout. It
builds with `-trimpath`, shuffles the test order and prints the seed for
each package. To repeat a failure, run
`OBTC_TEST_SHUFFLE=<seed> make check-go-workspace` using the seed from
the failing package. The independent `make check-local-rpctest` step
uses the same workspace setup for the tagged integration tests and their
node subprocesses. Both commands remove their temporary workspace on exit.

For native, coverage, race, recovery and default workspace runs, `--compact`
keeps package progress and shuffle seeds visible while buffering the full
Go output. A failure, skip or incomplete report replays the output for
diagnosis. This keeps slow console writes out of timed shutdown tests.

The reporter matches top-level tests and their counts to `go test -list`
for each module or tagged package. It also checks for one result per
selected package, including packages that build without any test files.
Missing results, unexpected repetitions, skipped tests or subtests and
unfinished runs fail the job. Every start
must have one matching completion within the same package run. Each
subtest must start and finish while its top-level test is running in
the same package and module.
The coverage, race and native jobs continue through the remaining
modules after a test failure and still report the failure. A failed
binary build does not suppress the platform's module tests. The tagged
runner also continues through modules with additional integration tests.
The offline operator job runs every `scripts/phase6/test_*.sh` fixture
and reports a failed run even when a later fixture passes.
Both the local CI runner and Actions run `go vet` in every module with
the default build and with `-tags=rpctest`. A failure in either build
still allows the remaining modules and formatting check to run.

The normal Go run includes fuzz seeds and examples with expected output.
Run performance measurements and sustained fuzzing separately.

For a plain run, `make unit` runs each module's default tests and then
the same tagged suite as `make unit-rpctest`. An ordinary test failure
still allows the remaining modules and tagged suite to run. The command
returns a failure if either stage fails and stops on interruption.
The tagged suite discovers packages with additional test files under
the `rpctest` tag and runs them serially. This also keeps
tests that require the default build, such as the harness startup checks,
in the plain run. The RPC job checks chain work and pruning over live
RPC, including the zero prune height on a new node. It follows an indexed
transaction from the mempool through confirmation, rollback and reactivation.
The simulator fixture extends its chain with a coinbase-only block and checks
that a missing transaction list leaves the previous snapshot unchanged. The
`TestOBTCExpiryBranchSync` test compares a newly synchronized
node with the two nodes that mined competing branches across the first
REAP transaction. At height 146 the separate nodes report equal counts
but different block hashes. After synchronization the test compares
the indexed hashes, every live output and the next REAP plan, then
repeats those checks after one more block.

This focused check uses a single isolated node for expiry pagination.

```bash
go test -tags=rpctest -count=1 -run '^TestOBTCListExpiringOrderingAndCursorContract$' ./integration
```

The test compares pages of one, two and three scanned outputs with an
unfiltered scan across four expiry heights. It checks every continuation,
including cursors on pages where the amount filter hides every row.

After the harness builds, the RPC job runs both tagged suites even if
the ordinary run fails. The second run uses `make unit-rpctest-race`.
This enables Go's race detector in the tests and the node executables
they build. The harness verifies the node's build information. An
unexpected node exit or a forced stop after the shutdown timeout fails
the test. `TestRPCNodeStop` sends `stop` over HTTP and WebSocket to
separate regtest nodes. It checks each reply, exit status, UTXO
checkpoint and expiry index tip before any restart. All three RPC runs use
the same list of mandatory scenarios in the Makefile. They also check
that the test wallet follows the active block hash and balance when a
branch crosses the first REAP, disconnects, and becomes active again.

To isolate an individual RPC scenario, use the subtest name from the log.

```bash
go test -tags=rpctest -count=1 -run '^TestRpcServer$/^batch_blocks$' ./integration
go test -tags=rpctest -count=1 -run '^TestHarness$/^wallet_reorg$' ./integration/rpctest
```

### Packaged node upgrade and rollback

`make check-release-upgrade` requires Git history containing the
[MC1 source](https://github.com/organicbitcoin/obtcd/commit/a69906c5e350a931d34e3894eb612ec9076baa5c),
Go, Bash, Python 3, jq and the checksum utilities used by the release and
monitoring scripts. For a shallow clone, fetch the
`v0.1.0-mainnet-candidate.1` tag first. The job builds that revision and
the current checkout with their respective packagers. It runs the
resulting node and CLI binaries on loopback with temporary data.

Two current nodes first exercise the monitor at heights 108, 109 and
110 on an isolated chain. These samples cover the transitions when
the commitment is inactive, active for the next block and active for
the current block. The upgrade test starts with separate data.

The old node saves a database at height 144. The new node must recover
that height offline, process the first expiring coinbase at 145 and
stay in agreement with the old observer. At 2,016 a new node syncs from
scratch. Another rebuilds the expiry index. The test compares their
monitor samples, restores the old binary with its matching height-144
backup, lets it catch up and verifies one further block.

The second upgrade uses a copy of that old database at height 2,017,
after several expiry periods. The new node mines 144 blocks. The old
node reopens the untouched copy, catches up and mines another block.
The restarted candidate and three running nodes must agree at 2,162.
Use `OBTC_UPGRADE_HEIGHT=432 make check-release-upgrade` for a shorter
check. The height setting must exceed 288. These local samples do not
count towards a public observation window.

To exercise a branch switch across the earlier commitment activation,
run the following test. It checks which parent state each coinbase
commits to, then compares a new node with both existing nodes after the
winning branch is extended.

```bash
go test -tags=rpctest -count=1 -run '^TestOBTCExpiryActivationRecovery$' ./integration
```

### Native checks

The **Build Matrix** runs the default Go tests in all seven modules on
Linux, macOS and Windows without coverage or race instrumentation.
Each hosted job has 45 minutes for setup, builds, tests and inventory
checks. The 20-minute Go timeout applies separately to each test
binary. A timeout fails that job. The other platforms continue.
Each host checks its results against its own Go test list. Git Bash
runs the same module loop on Windows. The validation tools and replay
audit run on all three hosts. Linux and macOS also require the POSIX
wrapper, devnet manifest and smoke tests, which use Unix file modes
and shell paths.

These focused checks cover restarts, expiry rebuilds and RPC exports.

```bash
go test -count=1 -run '^TestNode(CheckpointRestart|DetachRecoveryRestart|MainPeerProfileRetry)$' .
go test -count=1 -run '^TestExpiry(BenchmarkBlocks|Clear|FastClear|FreshClear|Resume|Replacement)' ./blockchain/expiryindex
go test -count=1 -run '^TestRPCExportExpiryKeyCounts$' ./cmd/obtc-utxo-export
```

The expiry tests retry each metadata write in the reset and in the final
batch. A failed reset must preserve the published tip and both counters.
A failed final batch must leave its rows and the clear marker intact.
The tests also request shutdown during a reset and check that a changed
marker or a restored counter prevents further row deletion.

The native suites cover disk errors, prune recovery,
index rebuilds, RPC retries, shutdown and report publication. A regtest
subprocess also exits with an unflushed block at height 145. Its parent
reopens the database, replays that block and verifies the recovered state
after a clean restart. The checkpoint tests start with a committed tip
two blocks ahead of the UTXO set and repeat recovery with a 146-block
gap and an explicit expiry index rebuild. Removing a spend journal or
substituting a checkpoint from a later height must stop recovery before
the node advances the affected checkpoint or resets a working index.
The tests restore the missing data and repeat normal startup.
The startup tests also interrupt a replay flush while waiting for the
writer, while staging UTXO rows and while writing the checkpoint. Each
retry starts at the last committed checkpoint. Normal shutdown still
requires the final flush. The sync tests cover fatal storage errors
while processing is paused or a block is already waiting in the queue.

The storage tests run LevelDB transactions with table creation returning
a disk-full error. They check rollback during initialization, retry cached
and direct writes across a block file rollover, and reopen after a failed
shutdown flush. The UTXO tests also check that a retry cannot overwrite a
newer checkpoint. To repeat these cases locally, run

```bash
go test -count=3 -race ./database/ffldb -run '^TestCache(Metadata|BlockWriteRetry|CloseAtCapacity)'
go test -count=3 -race ./blockchain -run '^Test(UtxoCache(StaleFlush|FlushBase)|UtxoRecoveryTarget)$'
```

To check file recovery and the data returned by a restarted node, run
these tests on an isolated checkout. They use temporary databases and
local regtest nodes.

```bash
go test -count=3 -race ./database/ffldb -run '^Test(FlatFileReader(Reopen|Handoff|Capacity)|BlockRegion(BatchSnapshot|IncompleteHeader))$'
go test -count=3 -race ./blockchain/expiryindex -run '^Test(ExpiringAmountTipRestore|ExpiringScanCompletion)$'
go test -count=3 -race ./blockchain -run '^Test(RecoveryCheckpointAppears|InitialCheckpointWriteInterrupt|UtxoReplay(ReadRetry|InputInterrupt))$'
go test -count=3 -race ./blockchain/indexers -run '^TestManager(ColdRetry|OfflineStorageRetry|CreationWriteRetry|InitialTipInterrupt)$'
go test -count=3 -race . -run '^TestNode(PaidFeeRestart|LogBlockRestart|ConfigFromPath|PeerConfigRetry|RegressionConfigRetry)$'
```

The file tests restore a complete block file after a short read or a
record mismatch and retry on the same open database. A separate case
keeps an old read transaction open across a prune and forces the file
cache to evict a block that the reader still needs. The batch test
checks that all requested regions of one block come from the file
used to verify its header.

The expiry tests remove one half of the stored height and hash pair,
then request both a continuation and an empty page. Once the pair is
restored, pagination resumes from the previous expiry key and outpoint.
The index manager tests interrupt creation and repeat an offline rewind
after read and write failures.

`TestNodePaidFeeRestart` mines a payment, restarts the node, detaches
the block and confirms the payment returns to the mempool. It restarts
again with an empty mempool, reconsiders the block and rebuilds the
expiry index. At each step it compares the fee estimate and the expected
chain state. The startup path tests cover launching through `PATH` and
retrying after correcting a path conflict.

The native jobs require a scheduled stop that fails to flush UTXOs
and another that fails to save the fee estimator. Both cases restart
the node, compare the selected branch and expiry counts, and mine the
next block. The branch tests also restore older side-chain flags and
interrupt a combined repair after each record. To run these cases with
the race detector, use

```bash
go test -count=3 -race . -run '^TestScheduledShutdownWriteRecovery$'
go test -count=3 -race ./blockchain -run '^Test(RestoredBranchSelection|StartupAtomicRecordRepair|BranchStatusWriteFailure)$'
```

Branch tests interrupt a two-block detach or reattach, restart the node
and repeat the original operation. They check retained block data, UTXOs,
the expiry index and the optional transaction, address and compact filter
indexes. They also
switch branches with just the transaction index enabled, then bring the
address and filter indexes back online. Resume checks cover the position
of each indexed transaction, the newest address rows and the reconstructed
compact filter at the respective resume points. A pruned
fixture removes old block files before rebuilding the expiry index.
The tests cover interrupted compact filter removal with and without
the history needed for a rebuild. They also verify that a missing fork
point leaves the tip unchanged. The RPC tests check both operator and
storage-triggered shutdown during a branch change. The final UTXO
checkpoint must match the last committed block. An expiry index upgrade
test reopens a database missing an older layout's reverse mapping and
verifies that two restarts preserve the rebuilt index. It also checks
that a node encountering a newer layout leaves it intact even with
`--reindex-expiry`. The migration tests stop after one of five UTXOs
has moved. Offline export and shadow builds must preserve their previous
results until migration finishes, even if the UTXO checkpoint still
matches the tip. Startup tests also interrupt genesis creation, legacy
record repair and index resets while waiting for a database writer.

The import tests reuse a single buffer across a batch and verify the
stored records after reopening. The snapshot tests check both directions
of the block index before export and again when a rebuild commits.
Restart tests also distinguish fee samples from different branches at
the same height. Transaction queries cover branch changes and the short
interval when a committed transaction is still present in the mempool.
The Unix socket client test runs on Linux and macOS. Run
`bash scripts/check_native_storage.sh` to repeat the checks on your
host. The local workflow also cross-compiles the node and CLI for all
target platforms.

The **Unit coverage** job reports per-module and total statement coverage
in the Actions summary. It counts each source range once across test
binaries in a module. Each run supplies the exact package names from
`go list ./...` so that a nested replacement is only counted in its own
module. The separate race, recovery and tagged runs do not
contribute to this total. An independent Go instrumentation pass checks
every source range and its statement count for the selected build. It
runs without test binaries so the same check works on downloaded profiles.
Files with only declarations or documentation can have no coverage rows.

Download the `go-coverage-<commit>` artifact within 14 days and extract
it at the matching checkout's root. The commit for a pull request run
can be GitHub's temporary merge commit. For a single module, run
`go tool cover -func=coverage.txt` in its directory. To reproduce the
Actions summary on another platform, select the Linux runner's build
when checking the downloaded profiles from the repository root.

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=1 python3 scripts/ci_coverage.py
```

Run `make check-chain-recovery` separately to exercise the 1,088-block
competing branch and an expiry bucket with 100,000 outputs. The bucket
check compares every paginated amount and ordered REAP candidate to the
original transaction, including output indexes above 65,535. It also
extends the node restart test from three to 70 refund rounds. The node
mines to height 10,081 on OBTC regtest, detaches 9,937 blocks and restores
them after a restart. This crosses the point where the regtest subsidy
reaches zero. The test compares every stored UTXO and expiry entry at both
tips and checks the total value against cumulative block subsidies.
The recovery job requires the corresponding named subtests in the Go
results. The large fork case counts the actual disconnect and connect
notifications in both directions. A run with the normal short fixtures
fails the recovery job even if all three parent tests pass.
Allow several GiB of temporary disk space.

The recovery job also runs `make check-expiry-benchmarks`. It exercises
each expiry benchmark for two iterations to catch setup and reuse errors.
The block fixtures use the parent index commitment at regtest heights
starting at 150. The connection benchmark restores the same parent
outside the timer between iterations. CI checks completion only. Use a
longer run on an idle host for performance comparisons.

The build matrix also checks the node and
command-line client for Linux, Windows and both macOS architectures.

For a public test node, follow the [testnet setup](testnet-join.md)
and [daily checks](../NODE_OPERATOR_RUNBOOK.md#daily-checks).
Keep credentials in private files. For an isolated example, reproduce the
[expiry statistics and REAP plan](../NODE_OPERATOR_RUNBOOK.md#reproduce-an-expiry-and-reap-sample)
on OBTC regtest.

For mining review, continue with
[Mining Review Checklist](mining-review-checklist.md).

## 5. Evidence to capture

Include only redacted output. Do not share RPC passwords, private keys, seed
phrases, wallet passphrases, private local paths, or screenshots containing
sensitive data.

Capture:

- operating system and architecture;
- `git rev-parse --short HEAD`;
- exact command and flags;
- network flag used (`--obtctestnet`, `--obtcmainnet`, or regtest);
- node height, best hash, peer count, and chain info;
- relevant RPC output;
- logs around the first error;
- expected behavior and actual behavior.

## 6. Where to file feedback

Use the public issue tracker for node bugs, release evidence,
mainnet-candidate blockers, mining-template review, and operator feedback:

<https://github.com/organicbitcoin/obtcd/issues>

Use a focused title, for example:

- `docs: unclear testnet peer setup in testnet-join.md`
- `mining: getblocktemplate coinbasevalue question at testnet height N`
- `review: expiry commitment boundary unclear in mining checklist`

If a finding includes private logs or sensitive host details, redact first and
include only the minimum reproduction data needed for review.
