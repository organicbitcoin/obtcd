# Pinned OBTC test snapshots

Use this experiment to start a **new disposable test node** from a trusted
checkpoint. Linux and macOS builds with the `obtcsnapshot` tag support
`obtctestnet` and `obtcregtest` only. Keep the original databases and a
separate recovery copy. Keep wallets, keys and production data outside this
experiment.

Continuous CPU mining is disabled on imported databases. Startup rejects
`--generate` and the admin RPC rejects `setgenerate true` with an active
worker limit. A stop request or zero limit still works. Finite `generate`
calls remain available for controlled tests. External block schedulers
must be managed separately.

## What the verifier trusts

A miner needs a trusted pin and the archive. An operator with an independently
validated source can supply the pin. Obtain it over an authenticated channel
separate from the download. Never accept a pin from the file server alone.
A pin contains the decimal file length, lowercase SHA-256 of the compressed
bytes and the state SHA-256, separated by colons. It is an operator assertion.
There is no hardcoded checkpoint, signing service or background validation of
missing historical transactions.

For end height `H`, the trusted base is `B = H - 288`. The archive contains
headers after genesis, the first retained block and its logical undo records,
a [compact locator](../../blockchain/expiryindex/compact/README.md), the
matching coinbase flags and exact output scripts at `B`, and the 288 full
successors through `H`. Each outpoint, creation height and amount is stored
once in the paired base. The locator preserves full outpoint identity.
Genesis comes from the selected network parameters.

* Validate the compressed byte count and hash **before decoding**. Verify the
  network, state pin, header linkage, work, contextual header checks, locator,
  scripts and first retained block in a fresh private staging directory.
* Reconstruct the UTXO database and v6 expiry index at the base. Replay the
  successors with normal block processing, including proof of work, expiry
  commitments and REAP checks. Flush, close and reopen the database. Compare
  both endpoints and the complete logical rollback interval with the pin.
* Publish with an exclusive same-filesystem rename. P2P and RPC start after
  successful verification. Subsequent blocks and branch switches stage the
  two packed mappings, local full-output checksum and v6 updates in the same
  block transaction. The usual UTXO cache and crash recovery still apply.

The v6 index remains authoritative for consensus, templates and RPC. The
additional packed tables are checked against it. They increase live storage.
The archive size is **not** an estimate of working disk usage. Rechecking
both packed directories on each block is deliberate overhead in this test
build.

## Build and run the offline tests

Run from the repository root with the Go toolchain described in the
[build guide](../../docs/engineering.md). Use a new private working directory.

```sh
set -eu
umask 077
lab=$(mktemp -d)
go build -mod=readonly -tags obtcsnapshot -o "$lab/snapshot" ./cmd/obtc-snapshot
go build -mod=readonly -tags obtcsnapshot -o "$lab/btcd" .
make check-test-snapshot
```

The check uses local regtest nodes and loopback HTTP. It exercises download,
mining, replay, an interrupted checkpoint, detach and reconsider, damaged
archives, publication races and rollback after the last index write.
A fork test detaches all 288 successors, spends a retained output just
before expiry and checks REAP of the same output on another branch.
A capacity test fills the live script budget and checks that an ordinary
node accepts the same block that exceeds the experimental limit. Allow
at least 1 GiB of free temporary space for these tests. They require no
public miners or test coins.

## Produce and independently check an archive

Use two independently synced, cleanly stopped test nodes. Each `--db` points
to its network's `blocks_ffldb` directory. A pruned source works if it still
has every required body and journal. The tool takes the LevelDB lock and
opens only a private copy. Allow space for a full copy of the source,
scratch files, the compressed archive and a restored database. Use a
trusted local filesystem. The destination must be new and outside the
source.

```sh
: "${SOURCE_DB:?set the stopped source blocks_ffldb path}"
: "${REFERENCE_DB:?set the independent stopped verifier blocks_ffldb path}"
"$lab/snapshot" pack --network obtctestnet --db "$SOURCE_DB" \
  --out "$lab/test.obs" > "$lab/producer.json"
height=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["height"])' "$lab/producer.json")
"$lab/snapshot" state --network obtctestnet --db "$REFERENCE_DB" \
  --height "$height" > "$lab/reference.json"
python3 - "$lab/producer.json" "$lab/reference.json" > "$lab/trusted.pin" <<'PY'
import json
import sys
producer, reference = (json.load(open(name)) for name in sys.argv[1:])
for field in ("network", "height", "block_hash", "base_height", "base_hash",
              "rows", "expiry_root", "state_sha256"):
    if producer[field] != reference[field]:
        raise SystemExit("checkpoint disagreement in " + field)
print(producer["pin"])
PY
"$lab/snapshot" verify --network obtctestnet --source "$lab/test.obs" \
  --pin "$(cat "$lab/trusted.pin")"
```

The state pin binds the network, genesis, both tips, transaction counts,
UTXO counts, v6 roots, amount-inclusive mappings, complete outputs and
rollback records. The expiry root alone omits amounts, scripts and coinbase
flags. If a node was stopped uncleanly, resume that node normally and let
it recover before exporting. A verification failure requires investigation.
Do not reset indexes or replace a working database to force a match.

The default end height is the durable tip. `--height` can select an earlier
height up to 4,096 blocks behind it. The base must be at or above the
mandatory commitment height. Keep all blocks and undo data from the base
through the source tip. The prototype bounds each checkpoint to one
million rows, 128 MiB of scripts and height one million. The archive limit
is 2 GiB and the locator limit is 192 MiB. A packed page holds at most
131,072 rows. Budget memory for the entire test output set, the header
chain, packed page directories and database caches.

A managed node accounts for live rows and script bytes in the block
transaction. It refuses to advance beyond the height, row or script limits
of the next startup audit. This is a local storage limit. A different
block can still fit. If a valid chain outgrows the experiment, preserve
the directory and use a separate ordinary node for a full synchronization.
Keep a recent recovery copy even when the node is running normally.

## Start the receiving node

Build the same revision. Set `SNAPSHOT_SOURCE` to an HTTPS URL or an
absolute local path. Set `PIN_FILE` to the independently authenticated pin.
A literal loopback address also permits HTTP for local testing. Serve
the original bytes without HTTP content encoding or redirects. Do not put
credentials in URLs. A receiving node does not need the producing node's
files or RPC credentials.

```sh
: "${SNAPSHOT_SOURCE:?set an HTTPS URL or absolute file path}"
: "${PIN_FILE:?set the local path of the trusted pin}"
receiver=$(mktemp -d)
touch "$receiver/node.conf"
"$lab/btcd" --obtctestnet --configfile="$receiver/node.conf" \
  --datadir="$receiver/data" --logdir="$receiver/log" \
  --norpc --nolisten --nodnsseed --prune=1536 --nocfilters --expiryindex \
  --snapshotsource="$SNAPSHOT_SOURCE" --snapshotpin="$(cat "$PIN_FILE")" \
  --connect=seed1.testnet.organicbitcoin.org:19527 \
  --connect=seed2.testnet.organicbitcoin.org:19527 \
  --connect=seed3.testnet.organicbitcoin.org:19527
```

This example is an outbound-only observer. Save the private receiver
directory path. Use the same path and flags on restart. A matching
completion marker reuses the database without another download. The
standard build in this branch refuses a managed database. Keep older
binaries away from it. Automatic mining, maintenance options, transaction
and address indexes, and compact filters are incompatible with this
bootstrap. The 1,536 MiB prune value targets block storage only.

For a separate mining test, follow the [testnet guide](../../docs/testnet-join.md)
for authenticated loopback RPC, omit `--norpc` and configure only a disposable
test payout address. Keep the pruning and isolation flags above. Compare
the block height, best block hash, expiry tip, root and template parent
with an independent node before requesting work. The next template commits
to its parent. Coordinate any public test block with the testnet operator.
This command starts no Stratum service.

## Recovery limits

* Historical block bodies before the base are unavailable apart from
  locally initialized genesis. A retained UTXO has its amount, script,
  creation height and coinbase flag. The usual maturity and expiry rules
  apply. Once it expires, an ordinary spend is rejected and REAP can
  process it even when its creation block is absent.
* A branch switch needs every detached block, undo record and the fork
  point's body. A deeper reorganization needs another trusted checkpoint
  or a new full synchronization. Never overwrite the old directory.
* An interrupted download can be retried. A hard exit may leave an unused
  private `.obtc-restore-*` directory. No retry adopts it. Preserve it for
  investigation until the owning process is stopped and the active path
  has been independently identified.
* To roll back the experiment, stop the test process and use the preserved
  original database with its original binary and settings. There is no
  in-place conversion or fallback to an empty database.
