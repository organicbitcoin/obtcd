# OBTC expiry validation and block replay

Run the examples from the repository root with Go 1.24 or newer. The Go
commands read node data. They write reports, cached blocks and checkpoints
only when asked. Use a fresh directory for each independent run.

## Start with an isolated check

```bash
bash scripts/validation/demo.sh
```

The demo builds the tools and uses temporary OBTC regtest nodes. It checks
a real second page of expiry results, saves and reloads a checkpoint,
disconnects and reconsiders a block, then compares online, offline and
resumed reports. It also exercises the Bash wrappers from a directory with
spaces. No existing node, wallet, RPC settings or DevNet directory is needed.

## Check an existing node

For the index validator, enable `--expiryindex` on the node and wait for it
to catch up. Use the actual network name, RPC endpoint and certificate.
Set `RPC_USER`, `RPC_PASS` and `RPC_CERT` in your local shell. The commands
take the resulting values as arguments. Keep credentials and full command
lines out of shared logs.

```bash
work=$(mktemp -d)
bash scripts/validation/quick_validate.sh obtcregtest \
  --rpcuser="$RPC_USER" --rpcpass="$RPC_PASS" --rpccert="$RPC_CERT" \
  --max=100 --verbose --output="$work/index.json"
```

Both Go commands use HTTP POST. Passing `-rpccert` enables TLS with the
specified PEM file. Omitting it selects plaintext HTTP. Use that mode only
with an isolated local endpoint explicitly configured for `--notls`.
The wrappers preserve the caller's working directory for relative paths.
Use `--option=value` for values that start with a dash.

| Network | Default RPC port |
| --- | ---: |
| `obtcregtest` (default) | 29528 |
| `obtctestnet` | 19528 |
| `obtcmainnet` | 9528 |
| `obtcmainnet72h` | 39528 |

Set `--rpchost=host:port` for a custom endpoint. The standard Bitcoin names
`regtest`, `testnet` and `mainnet` select separate chains. The validator
requires the OBTC index RPCs to complete its checks. See
[the flag examples](config_examples.conf) for the corresponding Go flags.
Neither command loads that file.

### What the validator checks

1. Read the height and compare the reported chain with the requested network.
2. Check index availability and counters. When the index supplies
   `tip_hash`, compare both height and hash with `getbestblock` and record
   the verified block in the report. On older nodes, re-read the chain
   height once if it differs. A failure in either of the first two checks
   stops the suite.
3. Validate a `listexpiring` page, including its range, count, numeric
   fields, amounts, outpoints, scan order and consistent per-page height.
4. Require the invalid-parameter RPC error for a negative start, reversed
   range and zero limit. Transport errors fail these checks.
5. Request one row, then follow the returned `next_height` and
   `next_outpoint` together when present. A full page can be the last page.
   This probes continuation and does not enumerate every page.
6. Check the default horizon and a future query. The future probe is
   skipped with a reason when the requested height cannot fit in an int32.

Both ends of the interval are inclusive. With no flags, use the tip and
up to 1,000 preceding heights. With `--end` alone, count back from that
height. With `--start` alone, query through the earlier of the tip and
`start + 1000`. A start above the tip selects that single height. Zero
means height zero. Omission or `-1` selects an automatic bound.

The optional `--stress` check repeats sequential queries, ten by default.
Set `--stress-iterations` to change this. The optional `--bench` check
averages three reads each for spans of 10, 100 and 1,000 blocks, clipped
to the available range. Run extra queries on a dedicated local node.
Durations depend on the machine, index, range and node activity.

The JSON document contains `validation_summary`, `test_results` and
`configuration`. The totals cover checks actually run. A failed check
still produces a report when `--output` is writable. Configuration and
client setup errors can occur before a report exists.

## Replay a local chain

For the default local DevNet, the wrapper selects `obtcregtest`, node 1
at `127.0.0.1:18556` and the default miner selection comparison. Supply
overrides for a customized DevNet. The same wrapper is available through
`bash scripts/devnet-up.sh audit-replay`.

```bash
bash scripts/validation/devnet_replay_audit.sh \
  -json -output="$work/devnet.json"
```

For an existing TLS endpoint, build the binary once and retain the cache.
The first command below starts at genesis when the checkpoint is absent.
Repeat the online command to continue from a saved height.

```bash
go build -mod=readonly -o "$work/replay" ./scripts/validation/replay_block_audit/main.go
"$work/replay" -network=obtcregtest \
  -rpcuser="$RPC_USER" -rpcpass="$RPC_PASS" -rpccert="$RPC_CERT" \
  -check-reap-selection -block-cache-dir="$work/blocks" \
  -checkpoint="$work/state.json" -resume -checkpoint-every=100 \
  -output="$work/online.json" -verbose
```

Rebuild independently from the cached blocks by leaving out the checkpoint.
The offline command makes no RPC calls.

```bash
"$work/replay" -network=obtcregtest -offline \
  -block-cache-dir="$work/blocks" -check-reap-selection \
  -output="$work/offline.json" -json
```

When comparing complete reports, keep the same end height, selected
network, start and selection setting. The reported tip may differ if the
online node or cache has advanced.

### Scope and interpretation

Replay checks block linkage, block body consistency, transaction sanity,
coinbase position and maturity, expiry commitments and spending of expired
outputs. It uses the selected network's heights for activation. The genesis
coinbase is excluded from the live output set. REAP checks include marker
contents, inputs, tier and weight limits, tax and refunds. The auditor
does not run full node validation, execute every input script or establish
that an offline chain is the canonical one.

Use `-check-reap-selection` to compare the observed inputs with the default
miner's ordered selection before the block is applied. A shorter valid
prefix may reflect a different miner weight budget. Inspect the `audit`
category separately from `consensus` findings. A skipped higher-priority
eligible input after prefix enforcement can produce a consensus finding.
The comparison applies to blocks containing REAP in the report interval.

| Flag | Behavior |
| --- | --- |
| `-start` | First height counted, default 0. Earlier blocks build the initial state. If that fails, use `-start=0` for details. |
| `-end` | Last height counted, default the sampled tip. An explicit 0 audits genesis. |
| `-max-issues` | Keep up to 20 issue examples by default. Zero hides samples and preserves counts and failure status. |
| `-rpc-retries` | Additional attempts per failed read, default 5. Zero makes one attempt. |
| `-verbose`, `-progress-every` | Progress goes to stderr every 100 heights by default. Zero leaves the initial and final progress events. |
| `-json`, `-output` | Print JSON to stdout or save JSON to a file. Without `-json` stdout is text. |

### Restart and cache behavior

- Cache files live under `<block-cache-dir>/<network>/`. Names use heights
  padded to at least nine digits, a hyphen, the lowercase block hash and
  `.block`. Keep a single branch per cache. Online reads can refetch damaged
  blocks. Offline replay indexes the directory once and rejects missing or
  ambiguous blocks when needed, malformed cache entries and wrong genesis.
- `-checkpoint` saves live outputs, accumulated state and report counters.
  `-checkpoint-every=0` disables intermediate saves and keeps the final
  save. Memory and checkpoint size grow with the live output set.
- `-resume` requires a checkpoint path. Match the saved network, start and
  selection setting. The requested end must include the last completed
  block. The saved anchor must be present in the selected source. After a
  reorg, preserve the old files for inspection and replay into a new
  directory if the anchor no longer matches.
- New version 1 checkpoints contain a CRC32C of the sorted live output rows.
  Older compatible files can lack this field. The checksum detects accidental
  damage and provides no authentication. Use trusted local files. A clean
  replay from genesis gives an independent check of a resumed result.
- Use distinct paths for the RPC certificate, reports, cache directory and
  checkpoint. Create report directories first. Avoid names that differ
  only in case. A parent traversal through a symlink is rejected if its
  physical and cleaned paths lead to different directories. Reports and
  checkpoints use
  a private temporary file in the destination directory, file sync and
  rename. Replaceable cache files skip per-block sync.

## Testnet smoke check

Build `btcctl` and use the explicit testnet endpoint. This script uses Bash
and Python 3 to check the returned JSON.

```bash
go build -o "$work/btcctl" ./cmd/btcctl
bash scripts/validation/testnet_smoke.sh --btcctl="$work/btcctl" \
  --rpcserver=127.0.0.1:19528 --rpcuser="$RPC_USER" --rpcpass="$RPC_PASS" \
  --rpccert="$RPC_CERT" --strict-expiryindex
```

The smoke check verifies the reported testnet name and height, the peer
list, one active chain tip and nonnegative mempool counts. Unavailable,
disabled or malformed index statistics produce a warning by default.
`--strict-expiryindex` makes these cases fail. Use the validator for
index alignment and pagination checks. If the tip changes between the two
pagination requests, repeat the check on a stable tip. Older nodes only
provide enough information to compare the heights of the two pages.

## Exit status and development checks

The validator and replay binaries return 0 for successful checks, 1 for
failed checks, replay findings or operational failures. Validator flag
parsing errors return 2. Wrapper usage errors can also return 2. Check
the process exit status and read the report from the same run. A fatal
replay error can leave a previous report at the destination.

The validation tools have their own Go module. Run the unit and integration checks below.

```bash
(cd scripts/validation && go test -mod=readonly -count=1 -race ./...)
go test -mod=readonly -count=1 -race ./scripts/validationfile ./scripts/validationrpc
go test -mod=readonly -count=1 -tags=rpctest -timeout=8m \
  -run '^Test(ExpiryValidatorCLI|ReplayAuditCLI|OperatorWrappers|OperatorRunbookRPCExamples|TestnetSmokeRejectsRegtestNode|StatusWithOBTCNode)$' \
  ./integration ./cmd/obtc-status
```
