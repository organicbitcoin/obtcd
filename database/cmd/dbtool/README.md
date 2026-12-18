# Inspecting a local ffldb database

Build the utility from the repository root with `go build ./database/cmd/dbtool`.
Use a disposable copy with the node stopped. The database driver takes an
exclusive lock and may perform normal storage recovery when opening a database.

`--datadir` names the parent of the network directory. The default is the
legacy btcd data directory. With no network flag the tool selects Bitcoin
mainnet. Choose at most one of `--regtest`, `--simnet`, `--testnet` (the
legacy `testnet` directory) and `--testnet4`. These are the legacy network
profiles. Keep them separate from OBTC node directories.

## Queries

The three query commands require an existing database. None creates a
database when the path is missing.

```sh
./dbtool --datadir="$DATA" --regtest loadheaders --bulk
./dbtool --datadir="$DATA" --regtest fetchblock "$HASH"
./dbtool --datadir="$DATA" --regtest fetchblockregion "$HASH" 0 80
```

- `loadheaders` reads each header and checks the hash against its ffldb
  index key. The time includes index traversal and hash verification.
  With `--bulk` each batch contains at most 4,096 headers.
- `fetchblock` prints the serialized block as hex.
- `fetchblockregion` takes a zero-based byte offset and a positive byte
  count. Only the serialized block counts toward the range. The network,
  length prefix and record checksum are outside it. The command prints
  the double SHA-256 hash and hex for the requested bytes.

## Raw storage fixtures

**Use `insecureimport` only for testing in a disposable database.** It
does not validate chain rules, update the active chain, build indexes
for node use or populate the UTXO set. Never run it against a node's
working database.

For a legacy regtest fixture in a new directory, run the following command.

```sh
./dbtool --datadir="$SCRATCH" --regtest insecureimport --infile="$ARCHIVE" --progress=0
```

Each record consists of a little-endian network identifier and byte count
(four bytes each) followed by exactly one serialized block. The importer
skips known blocks and checks that every nonzero parent is already stored.
It opens the database after decoding the first complete record. Empty
input imports zero blocks. The default progress interval is ten seconds.
Zero disables progress messages and keeps the final summary.

Records commit in file order. If a later record fails or the import is
interrupted, earlier commits remain available. After a clean close, a
corrected input can be replayed. Check any reported database close error
before retrying.

Help and successful runs exit with status 0. Operational errors and
interrupted imports return 1. Invalid arguments return 2.
