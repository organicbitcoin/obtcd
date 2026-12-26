expiryindex
===========

Package expiryindex maintains OBTC UTXO expiry state.

It is used by:

- RPC scans such as `getexpiryindexstats`
- REAP candidate selection for mining templates
- expiry commitment accumulator snapshots
- `--reindex-expiry` rebuilds from chain state

The package stores UTXOs in expiry-height buckets, supports deterministic
pagination, and maintains a MuHash accumulator so blocks can commit to the
expected expiry state once the network activation height requires it.

`getexpiryindexstats` reads transactionally maintained counters and is constant
time with respect to UTXO-set size. Databases created before the counters were
introduced receive a one-time full consistency scan during startup. The
expensive `AuditStats` path remains available to offline tooling and tests for
checking the counters against every index entry. Bulk rebuilds publish counters
with each completed batch. During a batched clear, stats are unavailable while
the mapping buckets are partially deleted. Startup resumes an interrupted clear
before publishing empty counters.

## Restart and recovery

A published index has a nonnegative height and a nonzero block hash.
`getexpiryindexstats` reads both in the same transaction as the counters.
Compare `tip_hash` as well as `tip_height` when checking which branch these
counts describe. Older nodes can omit the hash.

During a rebuild, height `-1` means that no tip is published. Counters can
describe a partial scan. The final clear transaction records a temporary
`rebuild-writer` value for the scan. Each new batch verifies that it still
owns the index. The transaction that publishes the accumulator, block hash
and height also removes this value. After interruption, startup clears the
unpublished rows before scanning again.

An index with missing version information or inconsistent publication
records needs investigation. Preserve the stopped database and check the
chain state before using `--reindex-expiry`. This option replaces the index
from the node's recovered UTXO snapshot. A newer index version requires a
compatible node, even when reindexing is requested.

## Operational Notes

`--expiryindex` enables scan and observability RPC features. Expiry commitment
consensus state is maintained independently by the node where required by the
active OBTC network parameters.

## License

Package expiryindex is licensed under the [copyfree](http://copyfree.org) ISC
License.
