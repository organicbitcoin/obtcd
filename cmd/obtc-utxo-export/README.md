# obtc-utxo-export

Private rehearsal tool for exporting the full OBTC expiry-indexed live UTXO set
and generating an offline REAP tax preview.

This command is intended for private mainnet-data rehearsal only. Do not publish
raw `utxo-expiry-snapshot-*.jsonl.gz` files because they contain txid/vout-level
UTXO detail. Public preview material should use the aggregate
`reap-preview-summary-*.json` output.

## RPC Expiry-Index Export

```bash
go build -o ./obtc-utxo-export ./cmd/obtc-utxo-export

./obtc-utxo-export \
  --network=obtcmainnet \
  --source=rpc \
  --rpcserver=127.0.0.1:9528 \
  --rpcuser="$RPC_USER" \
  --rpcpass="$RPC_PASS" \
  --notls \
  --outdir=/mnt/obtc-rehearsal/utxo-export
```

The command scans `listexpiring` from `0` to `snapshot_height + expiry_window`,
using the node's configured batch limit unless `--page-size` is set.
The node must report the requested OBTC network. The exporter checks
the reported expiry window, when available, and verifies that every
output expires exactly one network window after its creation height.
This also applies with `--allow-moving-tip`. Each unfiltered page must
be ordered by expiry height, transaction ID and numeric output index. A
continuation must identify the last returned row.

Use `--start-height` and `--end-height` to limit the inclusive expiry range.
The manifest marks a restricted or unverified range with `partial_range`.
`stats_total_utxos` still records the entire index. The exporter checks the
row count against that value only for a stable, complete scan. Use a
separate output directory for each range at a given snapshot, since the
filenames use the snapshot height and hash.

Before opening an output file, the exporter compares the height and
optional `tip_hash` in `getexpiryindexstats` with the starting chain tip.
A mismatch stops the export even with `--allow-moving-tip`. The exporter
checks the chain tip again after scanning and compares each nonempty
page's height with the starting tip. It also checks the
index tip hash on every page, including empty pages, when the node reports
it. In that case the manifest records `page_tip_hashes: true`. Older nodes
omit this hash, so a temporary change at the same height may go undetected.
The exporter rejects a mix of pages with and without tip hashes.

The manifest records the first differing page as `first_changed_page`,
starting at 1. If the tip changes,
the command fails by default and preserves any existing snapshot or manifest
for the starting tip. In a fresh directory it writes a diagnostic sample with
`snapshot_stable` set to `false`. Use `--allow-moving-tip` only when deliberately
collecting a moving-tip sample, including when replacing a previous export.

The command prints the paths of completed files to standard output. If
writing those paths fails, it exits with an error and leaves the files in
place. Check the manifest or preview summary before reusing them.

## BTC ffldb Direct Export

Use this mode for the private historical fork rehearsal when the data source is
a synced BTC mainnet node and OBTC `expiryindex` is not enabled.

```bash
./obtc-utxo-export \
  --network=obtcmainnet \
  --source=btcd-db \
  --dbpath=/var/lib/obtcd/mainnet/blocks_ffldb \
  --dbnet=mainnet \
  --fork-height=<btc_snapshot_height> \
  --fork-hash=<btc_snapshot_hash> \
  --outdir=/mnt/obtc-rehearsal/utxo-export
```

Direct export reads the on-disk live UTXO set, skips immature coinbase outputs,
derives OBTC `create_height`, `expiry_height`, and `blocks_to_expiry`, and
writes the same snapshot/manifest format as RPC export. Direct export also
includes input-level script metadata needed for research reproduction:
`outpoint`, `is_coinbase`, `script_type`, `script_pubkey_length`, and
`script_pubkey_sha256`. It does not write the full raw `scriptPubKey`.

Safety checks:

- The local DB hash at `--fork-height` must exactly match `--fork-hash`.
- The DB best height/hash must equal the fork anchor.
- The flushed UTXO state hash must match the best hash unless
  `--allow-stale-utxo` is explicitly set.
- When these hashes match, the exporter checks the outpoints touched by
  the best block before opening any output file. This includes immature
  coinbase outputs that the export itself skips. A mismatch stops the
  export even with `--allow-stale-utxo`.

For a deterministic full snapshot, stop the node cleanly at the rehearsal
anchor height before running direct export.

## Offline Preview

```bash
./obtc-utxo-export \
  --network=obtcmainnet \
  --input=/mnt/obtc-rehearsal/utxo-export/utxo-expiry-snapshot-<height>-<hash>.jsonl.gz \
  --outdir=/mnt/obtc-rehearsal/utxo-export
```

Offline mode does not require RPC credentials. It validates that all input rows
belong to one snapshot before generating preview files. Each row needs a
nonnegative `snapshot_height`, nonempty `snapshot_hash`, `expiry_height` and
nonnegative `amount_sat`. Record zero values explicitly. Detailed previews
also need a transaction ID. An empty offline stream uses `0/empty` as its
identity. A preview run as part of an export takes the empty snapshot's
identity from the export manifest.

`--reap-start-height` sets the earliest projected REAP block in both modes.
Earlier expiries enter the initial backlog. If only `--fork-height` is
provided, the tool uses the network's activation delay from that anchor.

| Network | Delay in blocks |
| --- | ---: |
| `obtcmainnet` | 2016 |
| `obtcmainnet72h` | 24 |
| `obtctestnet` | 120 |
| `obtcregtest` | 12 |

With neither flag, the first available expiry starts the projection. An
explicit `--reap-start-height=0` also selects this behavior.

For full BTC mainnet snapshots, use aggregate preview so the command does not
load every UTXO into memory and does not emit txid/vout detail:

```bash
./obtc-utxo-export \
  --network=obtcmainnet \
  --input=/mnt/obtc-rehearsal/utxo-export/utxo-expiry-snapshot-<height>-<hash>.jsonl.gz \
  --aggregate-preview \
  --outdir=/mnt/obtc-rehearsal/utxo-export
```

Direct DB export uses aggregate preview by default unless `--no-preview` is
set.

## Comparing input limits

The offline parameter scanner accepts the same snapshot. Set a positive
start height and a comma-separated list of scenarios. The four fields are
name, maximum normal inputs, maximum dust inputs and weight budget.

```bash
go build -o ./obtc-reap-param-scan ./cmd/obtc-reap-param-scan

./obtc-reap-param-scan \
  --input="$SNAPSHOT" \
  --out=./comparison.json \
  --reap-start-height="$START_HEIGHT" \
  --scenarios=two_tiers:256:1024:200000,single_cap:256:0:200000
```

The default `current` scenario reads the OBTC mainnet candidate's input
caps and weight budget from the node parameters. Use
`--scenarios=previous:256:1024:200000` to reproduce the earlier baseline.
A zero dust limit uses a single input cap and the node's single-tier weight
estimate. A zero weight budget disables that limit. The scanner reuses its
temporary shards across scenarios. Use `--workdir` for a different scratch
directory. The report records the local input path.

## Outputs

- `utxo-expiry-snapshot-<height>-<hash>.jsonl.gz`: private raw UTXO rows.
- `utxo-expiry-snapshot-<height>-<hash>.manifest.json`: export counts,
  integrity metrics, duration, page size, and hashes.
- `reap-preview-detail-<height>-<hash>.jsonl.gz`: private per-REAP block input
  details.
- `reap-preview-summary-<height>-<hash>.json`: aggregate preview by height,
  day, and week.
- `reap-preview-blocks-<height>-<hash>.jsonl.gz`: public aggregate per future
  REAP block, including expired input count, selected input count, tax, refund,
  and backlog.
- `reap-preview-aggregate-summary-<height>-<hash>.json`: public aggregate
  totals and hashes for the block-level preview.

The manifest `sha256` is computed over the uncompressed JSONL content so the
same snapshot can be compared across repeated exports. `file_sha256` covers
the gzip bytes. Gzip output omits the local path and timestamp. Each file
is first written privately in its destination directory and renamed after
a successful close. Check both the exit status and the manifest before
using an export. Run only one writer at a time in each output directory.
The exporter stages the snapshot and manifest together and attempts to
restore the prior snapshot if publishing the manifest fails. Each preview
and its summary follow the same procedure independently. A preview failure
leaves the completed snapshot in place. If restoration also fails, the
error gives the location of the previous data. A crash can
still interrupt the two renames. Verify the hashes before using either
file after an interruption. Review local paths in reports before sharing
aggregate results.
