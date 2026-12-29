# Compact expiry index experiments

Ordinary builds keep the compact formats out of validation and mining.
The [offline command](../../../cmd/obtc-expiryindex-compact/README.md)
includes a reproducible fixture. A separate
[tagged test snapshot](../../../cmd/obtc-snapshot/README.md) can bootstrap
disposable OBTC testnet or regtest nodes and maintain packed mirror pages
in the chain transaction. That path keeps v6 authoritative and uses a
dedicated namespace. The independent shadow and overlay APIs below still
reject node databases. All formats, APIs and limits are experimental.

## What must survive

Each live record contains the complete 32-byte txid, numeric output index,
expiry key and amount in satoshis. The expiry rules come from the selected
network. Index all eligible unspent outputs, including immature coinbase
outputs. Skip genesis and outputs before the configured scan start.

The v6 accumulator consumes the raw txid, LE32 output index and BE64 expiry
key. Changing an amount leaves that root unchanged. Two additional SHA-256
digests cover the same bytes followed by a BE64 amount, once in raw
outpoint order and once in expiry then raw outpoint order. A locator inherits
the first digest from its verified input or recomputes it during a build or
checkpoint. Its verifier regenerates the routing table and checks the full
expiry-order transcript.

| Query | Ordering or identity check |
| --- | --- |
| Lookup | Exact txid and numeric output index, with agreement on amount and expiry |
| Scan | Expiry key, display-order txid, numeric output index |
| REAP prefix | Expiry key and the existing consensus candidate comparator, including amount |

A scan pins the height and block hash. Its exclusive cursor applies only to
the lower height bound. Discard partial walks after any visitor or read
error. A failed page read must never become a valid negative result.

## Immutable formats

Both files store point pages, then expiry pages, then the two ordered page
directories and a fixed footer. A directory entry holds a BE64 key, BE32 byte
length, BE32 output count and SHA-256 of the payload. Offsets follow from
these lengths. The independently pinned seal covers the directories and
footer, including network, tip, window, counts, both digests and serialized
accumulator. It differs from the SHA-256 of the entire file.

* `OBTCEXP1` stores both complete mappings. An outpoint page uses the first
  20 raw txid bits as its key. Each expiry page has a single expiry key.
  Within either page, rows are in raw txid then numeric output order. Each
  unsigned varint tag encodes the output index shifted left by six and the
  exact number of shared bytes with the preceding txid. The remaining txid
  bytes and unsigned varint amount follow. Point pages also encode the
  unsigned varint expiry key. Decoding rejects noncanonical representations,
  duplicates, misplaced records and trailing bytes.
* `OBTCLOC1` stores the same expiry pages and replaces the other copy with
  routes. For each 20-bit page prefix, retain every distinct pair of
  24-bit expiry page number and the next 16 raw txid bits, in that order.
  Multiple candidates can share a route or point to distinct expiry pages.
  Lookup checks every matching route and compares the complete outpoint.
  Verification independently derives the route bytes and counts from all
  expiry records. This format cannot stream records in outpoint order.

`Build` takes one synchronous pass over the source. `BuildLocatorFromUTXO`
requires two identical passes to number all occupied heights before writing
routes. `BuildLocator` converts a verified dual snapshot. Raw txid prefixes
must be nondecreasing. Output order within each prefix is normalized. Sorted
runs share one scratch file. Each group of at most 1,024 rows uses the
packed encoding with explicit expiry keys. The merge verifies the original
full-width row checksum of a group before exposing any of its rows. No build
replaces an existing path. Completed output is synced, closed, reopened and
verified before publication by hard link.

`Open` and `OpenLocator` check a retained seal and authenticate pages on
read. Run `Verify` to check every page, including untouched data. These
checks bind bytes to a trusted build. They cannot establish trust in a
third-party checkpoint by themselves. Check the original UTXO source, chain
tip, v6 root and a separately computed amount-inclusive digest.

### Reading a pruned node copy

`BuildLocatorFromUTXODB` accepts a caller-owned database handle for an
offline copy of a cleanly stopped node. Pass the raw input count, network,
tip, expected v6 root and a separately verified amount-inclusive point
digest in `Config`. The point digest is SHA-256 over concatenated indexed
rows ordered by raw txid then numeric output number. Each row is raw txid,
LE32 output number, BE64 expiry key and BE64 amount. All eligible coinbase
outputs count, even before maturity.

This path checks the genesis mapping and verifies the durable checkpoint
in the same read transaction as each of two UTXO scans. It avoids a separate
export file. It still needs the tip block and a complete primary UTXO view.
The checkpoint checks do not prove the validity of all history. Supply
independent pins and verify the source first. A genesis check alone cannot
distinguish networks sharing a genesis block. Use a separate output directory
and keep the source unchanged until verification is complete.

## Writable experiments

Use a fresh, independent ffldb. The caller owns its lifecycle. The command
refuses any existing destination directory. The package also rejects
recognized node and v6 state. Never point a database driver at a live node
as opening a DB alone can affect its storage.

| Constructor | Required files | Update strategy |
| --- | --- | --- |
| `ImportShadow` | Standalone DB after verified import | Rewrite affected full pages |
| `CreateOverlay` | Exact dual base plus DB | Sparse changes to both page types |
| `CreateLocatorOverlay` | Exact locator base plus DB | Sparse changes to expiry pages |

Keep the base open for the entire overlay lifetime. A delta names deletions
by strictly increasing BE32 positions in the original sealed page and
stores full inserted rows. Restoring the original page removes the delta.
An empty live page can still require a record deleting every original row.

A locator overlay derives a separate in-memory map of all non-base live
insertions from the verified expiry deltas on every reopen. Original routes
remain immutable. Every candidate is checked against the live expiry page.
The map changes only after the DB transaction succeeds. The point page count
continues to describe the base routing table. During a single batch of edits,
each of the base and live lookup views may reuse its most recently verified
expiry page. These pages never cross transaction boundaries.

### Applying one transition

1. Obtain the previous revision, validated adjacent tip, ordered exact edits
   and independently expected target v6 root. The caller is responsible for
   block ancestry, activation rules, special historical overwrites, validity,
   maturity, script eligibility and spent-output information.
2. On attach, remove the exact spends and insert eligible outputs in
   transaction order. On detach, reverse the edit order and invert each
   operation. Supply the original amounts and creation heights. The v6 root
   alone cannot validate a newly supplied amount. A coinbase pre-state
   commitment and a post-update target root refer to different states.
3. Prefer `ApplyRecorded` with a new, independently protected path per step.
   It verifies a redo intent before allowing the DB transaction to commit.
   `Apply` requires the caller to retain its own replay history. Both update
   pages, tip, accumulator and publication marker in a single transaction.
4. Save the returned revision independently. The DB may cache a successful
   transaction until a later flush. Close cleanly, open with the matching
   constructor and pin, and compare the entire revision. File sync and
   close cannot establish hardware power-loss guarantees. Windows lacks a
   portable directory sync in this implementation.

### Recovery and compaction

An intent can exist even if the DB commit failed. Its existence cannot
decide which fork should be active. Independently validate the checkpoint,
branch and desired final state. Use `ReadIntent` with the exact preceding
revision for each step in order. A checksum detects accidental damage.
Keep this history authenticated separately from the DB.

`RecoverShadow`, `RecoverOverlay` and `RecoverLocatorOverlay` require the DB to
match a verified revision in that history. Each missing step must reproduce
its exact pinned result before commit. Recovery may stop after a verified
prefix and can be retried. If the checkpoint or history is unavailable,
stop and rebuild separately from an authoritative source.

`Checkpoint` materializes the pinned live view to a new file, preserving
the base format. Locator checkpoints sort complete rows by outpoint again
to audit uniqueness and regenerate the point digest. The scratch file is
released before writing expiry payloads. Validate the new file and a new
overlay, compare both digests, counts, tip and root, then rehearse rollback
before retiring anything. File and DB seals identify particular byte
representations. A logical round trip can preserve every row and the root
while changing the serialized accumulator state and seal.

Repacking needs the base and verified changes. It never fetches old blocks.
Undo still needs validated prior outputs. A pruned node that lacks required
history or a verified checkpoint may need to reacquire data.

## Limits to test before integration

* At most 131,072 rows per page, 1,048,576 point prefixes, 4,194,304 occupied
  heights and 512 sort runs of 1,048,576 records. Capacity errors abort.
* At most 1,048,576 edits per intent and 4,194,304 live insertions over a
  locator base. Checkpoint well before reaching these limits. There is no
  automatic eviction, pruning, compaction or storage budget enforcement.
* Opening a writable overlay verifies its whole base and the persisted
  deltas. Publication hashes the ordered directories on each transition.
  Measure startup, sustained update latency, peak RAM and scratch space on
  the target machine before considering any integration.
* No deployment, compatibility migration, cross-database atomic commit,
  block-download mechanism, trust distribution or consensus switch is
  implemented here.

Run package and command tests from the repository root.

```sh
go test -mod=readonly -race ./blockchain/expiryindex/compact ./cmd/obtc-expiryindex-compact
go test -mod=readonly -run '^$' -fuzz '^FuzzCompactPages$' -fuzztime=90s ./blockchain/expiryindex/compact
go test -mod=readonly -run '^$' -fuzz '^FuzzCompactDelta$' -fuzztime=90s ./blockchain/expiryindex/compact
```
