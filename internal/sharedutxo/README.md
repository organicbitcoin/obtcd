# Shared UTXO and expiry storage on OBTC test networks

This is an experimental **live database** for a fresh, disposable node.
Linux and macOS builds with the `obtcshared` tag can use the stock
`obtctestnet` or `obtcregtest` network. Mainnet activation, conversion of
existing stores, snapshot import, automatic generation, historical indexes
and index maintenance are disabled for this mode. Keep the original node,
wallets, keys and backups separate.

On first start the node prepares genesis and the expiry index in a private
sibling directory, closes the database and verifies it on a second open.
An exclusive rename publishes it before any listener starts. After a port
conflict, free the port and retry with the same options. An abrupt exit
can leave a `.obtc-new-shared-*` directory. The node ignores it on retry.
Preserve incomplete or damaged stores for diagnosis. If an earlier build
left a partial database at the final path, use a fresh directory or a
verified backup. Startup never resets an existing database.

In shared mode both `--generate` and RPC requests to start continuous CPU
mining are disabled. `setgenerate false` and a zero worker limit still stop
the miner. A finite `generate` request remains available for controlled
tests. Pause any external scheduler separately when coordinating a trial.

## Run isolated checks

From the repository root, use the toolchain in the
[build guide](../../docs/engineering.md).

```sh
set -eu
umask 077
lab=$(mktemp -d)
go build -mod=readonly -tags obtcshared -o "$lab/btcd" .
make check-shared-utxo
```

The check mines on private regtest and compares complete output records,
expiry roots, statistics, amount pagination and REAP ordering with the
native store. It sends ordinary payments through the local mempool, spends
a same-block output, splits and merges a height, and tests both branches of
a reorganization with independently mined blocks. Other tests cover
shard splits and merges, routing collisions, same-block spends, failed
writes, abrupt exit, journal faults, interrupted scans, rollback and
restart. The default build omits the flag and refuses this database.

The Linux CI matrix also runs the following targets from the repository
root. Linux and macOS contributors can run them separately. Use Go 1.24.0,
Python 3 and a C compiler for the race detector. The node check builds
the pinned pre-experiment commit from Git history and runs disposable
loopback peers. The prune check writes real block files at a 1,536 MiB
target and requires 8 GiB of free temporary space for stopped copies and
recovery. Allow additional space for the Go cache.

```sh
make check-storage-shared
make check-storage-snapshot
make check-storage-combined
make check-storage-prune
make check-storage-fuzz
make check-storage-nodes
```

The first three targets run all Go modules with the corresponding tags.
The combined build includes the race detector. The pruning job verifies
every coverage range against a separate build, then reports statement
coverage for shared sources and the format marker. These checks use
private fixtures and do not require a public node or external miner.

For a new public testnet observer, use the [documented testnet
peers](../../docs/testnet-join.md) and a separate data directory. Outbound
connections require the peer to offer full block service. A pruned peer
does not advertise it. In a private pair, let the pruned observer dial an
ordinary full node that still has the complete history. This example starts
from genesis, disables inbound connections and RPC, and has no mining
address.

```sh
touch "$lab/observer.conf"
"$lab/btcd" --configfile="$lab/observer.conf" --obtctestnet \
  --datadir="$lab/data" --logdir="$lab/logs" --sharedutxo \
  --prune=1536 --nocfilters --expiryindex --nolisten --norpc \
  --connect=seed1.testnet.organicbitcoin.org:19527 \
  --connect=seed2.testnet.organicbitcoin.org:19527 \
  --connect=seed3.testnet.organicbitcoin.org:19527
```

Stop with Ctrl-C before copying the directory. Reopen with the same
network, build and options. To return to the ordinary format use the
untouched ordinary node or sync a fresh one separately. On any failure
preserve the failed store for diagnosis. Never remove the format marker,
copy one bucket into a live database or try to rebuild from pruned bodies.
The [pinned snapshot experiment](../../cmd/obtc-snapshot/README.md)
uses a different format and must have its own directory.

## Storage and lookup

* A creation height owns all its live outputs. The active network window
  determines the expiry height. Reaching expiry alone never deletes a row.
* One remaining output of a transaction goes in a group with the same
  vout, script length and coinbase flag. Each row has its complete 32-byte
  transaction hash, 8-byte amount and the exact script. Transactions with
  several remaining outputs store a single full hash and coinbase flag,
  followed by their complete output records. Counts and output numbers
  are uint32, script lengths are uint16 and flags are one byte.
* A creation height with fewer than 64 live outputs fits in one page.
  At 64 outputs it splits into two hash ranges. The number of ranges
  doubles as the live count doubles, up to 256 ranges. All outputs of a
  transaction stay in one range. The directory authenticates each shard.
  Spending an output rewrites the directory and only changed shards.
  Crossing a partition boundary can rewrite the whole height.
* The first 20 hash bits select a routing page. Its ordered pairs of a
  16-bit tag and a 32-bit height locate candidate shards. Every hit
  requires the full txid and numeric vout. Multiple outputs can share a
  route. It survives until the last corresponding row has gone.
* The REAP reader uses expiry height, amount, raw txid and numeric vout.
  RPC pagination uses expiry height, display-order txid and numeric vout.
  They read the same records as input validation and mining. The native
  UTXO bucket is empty and the four native expiry mappings are absent.

This layout uses fixed-width fields and raw scripts. It adds no archive,
script template, prefix compression or variable-size integer codec.
Existing wire, journal and database engine encodings remain in use.

Only the shared test store sets LevelDB's targets for levels 2 and 3
to 640 MiB and 16 GiB. Each block creates a small table. A 4 MiB first
level reduces rewrites on small stores. A large store with scattered
spends can pay for many overlapping compactions with such a small first
level. At open, existing stores with at least 640 MiB of table files
use the previous 64 MiB first level. An unavailable estimate also uses
64 MiB. The estimate uses logical file lengths and may include obsolete
tables. It is only a tuning hint, checked again on the next open. Growth
does not require a restart. No setting reserves space or caps usage.
LevelDB block compression stays off.

## Read paths

* Each committed state has a process-local identity. A reader can reuse
  results only if it acquired its snapshot under one stable identity.
  Publication invalidates the identity even if the commit fails. No
  writer or speculative reorganization receives a read identity.
* Point reads keep a 16 MiB budget for decoded parts and their exact
  source bytes. Across versions or in a writer, reuse requires rereading
  and matching both the directory and the selected shard byte for byte.
  A single-entry route cache uses up to 65,536 slots (1.5 MiB on 64-bit
  hosts) and only serves the same read version. Full outpoints are still
  checked and the caller receives its own script. Audits and full-height
  rewrites always decode the records they inspect.
* The mining query keeps at most one ordered prefix of up to 2,048
  candidates, keyed by version and requested height. Block validation
  independently checks the parent and reads its own prefix. For a small
  prefix of a large height, a bounded heap selects the needed positions
  before sorting. Position breaks amount ties because decoded rows are
  already ordered by raw txid and numeric output number.
* RPC pagination can retain one sorted height of up to 32,768 outpoint
  and amount pairs (1.5 MiB on 64-bit hosts). It checks the read version,
  request bounds and returned routes. At a height boundary the database
  cursor determines whether another page exists.

These are memory caches. They add no persistent mappings or changes to
the on-disk format. The existing UTXO cache keeps its configured budget
and starts with a smaller map in shared mode. Total process memory also
includes database buffers, audits and temporary work during requests.

A long audit can pin obsolete table files during a rewrite. A shared
scan releases its physical iterator every 256 records, seeks the exact
continuation key and checks that it is still present in the same logical
transaction snapshot. A mismatch fails the transaction. Reads do not
trigger extra compactions in this mode. Size-driven compaction continues.
A long-lived reader can still delay pruning and cleanup.

## Safety and limits

Changes to the active chain, undo journal, shared pages, expiry accumulator,
statistics and UTXO checkpoint share one database transaction. Successful
block transitions request ffldb's block-file sync and direct metadata
commit before publishing the new tip. After syncing the block files,
ffldb writes the pending cache overlay and the current checkpoint, in
that order, in one LevelDB transaction. It retains the old overlay on
failure. Readers that arrive during the commit share a pinned pre-commit
snapshot with its matching overlay. They can finish after publication.
The last reader releases the pin, so a long scan can retain old tables.
These commits still add I/O during initial sync. A speculative
reorganization uses a separate, rolled-back writer.

If a manifest write, sync or CURRENT update fails, the new record may
already be present. The shared store stops accepting new transactions,
keeps the affected tables and block files, and reports a terminal storage
error. It never uses the failed handle to retry the block, flush the old
cache or start a new prune. Finish shutdown before reopening. A stalled
LevelDB worker can retain the lock until process exit. Preserve a stopped
copy first, correct the I/O problem and let startup reconcile and audit
the store. Check the actual tip before replay. A failed operation can
leave either the previous or the next complete checkpoint. In-memory
updates not covered by a durable checkpoint can require redelivery.
Do not reset or manually remove files if recovery fails.

The consensus expiry commitment is unchanged. An additional local
accumulator covers the complete pages and routes. Each retained block has
a 64-byte guard that binds the parent state to the full block and every
spend journal field. A rollback must reconstruct the same parent state,
including amounts, flags and scripts. Pruning removes the corresponding
guards and journals. A deeper reorg needs a trusted recovery copy or a
new sync.

On startup the node checks the selected network and checkpoint. It reads
the contiguous active blocks back to the pruning boundary, decodes each
spend journal and verifies its guard. It then scans all coins and
routes, resolves tag collisions and rebuilds both digests for comparison.
Before the first detach, the reorg simulation must restore the exact
parent digest for every requested block. These checks detect inconsistent
local records. They cannot authenticate an arbitrary replacement of the
entire database and all its checksums, guarantee hardware durability or
recover missing data.

This experiment limits an encoded height to 16 MiB and 131,072 outputs,
a routing page to 1,048,576 pairs and the live set to 200 million outputs.
A limit violation is a local error. The startup audit uses roughly eight
bytes per route plus the prefix map, page buffers and Go runtime. The
limits are independent of consensus. Expert review and full-history
testing are still required before considering other networks.

## Reproduce an offline sizing run

`TestSharedMeasure` defaults to a tiny fixture. A larger run requires an
absolute path to an uncompressed input, its separately verified SHA-256
and a fresh, nonexistent directory. The input must be sorted by raw txid
then numeric vout. Each record contains the full txid, little-endian uint32
vout and height, one coinbase byte, little-endian uint64 amount, little-endian
uint16 script length, then the script bytes. The external sort is bounded
to heights below 1,048,576 and partitions up to 512 MiB. Allow at least
40 GiB of extra working space for a 13 GB input and a sufficiently high
open file limit for the sort partitions. It is an offline measurement
tool and has no import path into the node.

```sh
OBTC_SHARED_INPUT="$input" OBTC_SHARED_SHA256="$verified_sha256" \
  OBTC_SHARED_FRESH="$lab/size-run" GOMEMLIMIT=2000MiB \
  go test -mod=readonly -tags obtcshared -run '^TestSharedMeasure$' \
  -count=1 -timeout 150m -v ./internal/sharedutxo
```

The test closes and reopens the table, reconstructs the original byte
stream, checks all routes and samples point lookups. Historical rows
excluded by local script policy remain in the measurement and are counted
separately. Live writes and audits enforce the node's script policy.

A 1,536 MiB prune target covers block files only. Add headers, chain
mappings, spend journals, metadata, logs, transient tables during updates
and any backup or rebuild space when sizing a machine. Compare peak
usage as well as closed stores. A small public testnet alone cannot
establish a mainnet disk budget.
