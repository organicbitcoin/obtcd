# obtc-expiryindex-shadow

This offline tool builds and benchmarks a private OBTC expiry index from a
stopped btcd-compatible database copy. Use the
[node backup procedure](../../NODE_OPERATOR_RUNBOOK.md#backup-and-recovery)
before running it. The database backend may perform recovery on open.
Keep the original data directory separate.

## Choose a source and destination

- The source must have a durable UTXO checkpoint at its best block. Verify
  the anchor height and hash separately. An earlier anchor checks ancestry.
  The scan always describes the **source tip** recorded in the report.
- Choose an empty or new shadow directory outside the source tree. Put the
  JSON report outside both database directories.
- For a subsequent build, `--reset-index` clears the expiry buckets of a
  recognized shadow database. Other files stay in place. Older shadow
  directories without the tool's marker are refused. Keep them intact and
  use a fresh destination. Never add a marker manually.
- The report includes a local path. Review it before sharing. Keep the
  database and raw output on private storage.

## Example with a stopped regression database

Set `SOURCE_COPY`, `SHADOW_DIR` and `REPORT` to separate paths. Set
`HEIGHT` and `HASH` to the verified snapshot anchor.

```sh
go build -o ./obtc-expiryindex-shadow ./cmd/obtc-expiryindex-shadow
./obtc-expiryindex-shadow \
  --source-dbpath="$SOURCE_COPY" \
  --index-dbpath="$SHADOW_DIR" \
  --dbnet=regtest \
  --fork-height="$HEIGHT" \
  --fork-hash="$HASH" \
  --batch-size=5000 \
  --out="$REPORT"
```

The `--dbnet` flag selects the source database network. The shadow builder
uses the OBTC mainnet candidate expiry parameters for its calculations. No
daemon is started. Compare the reported tip, indexed count, distinct expiry
keys, storage size and query latency against the expected snapshot.

The report is written in an existing directory outside both databases.
`index_db_bytes` measures the shadow directory after the final database
flush and close. Both query samples set `has_more` when the requested
limit omits at least one result. The timed REAP prefix lookup includes
one extra candidate when available. The reported count and rate use only
the requested prefix. Set `--progress-every=0` to silence progress lines.
