# Offline compact expiry index experiment

This tool compares experimental expiry layouts in a private working
directory. It has no network connection, daemon switch or in-place upgrade
path. It only creates new artifacts. Keep the primary UTXO database, block
and undo data, v6 index and all independently verified checkpoints intact.

## Reproduce a small build

From the repository root, build the binary and change into a new directory.
The fixture is synthetic. Height zero is skipped. All three other outputs
are retained, including the immature coinbase outputs.

```sh
lab=$(mktemp -d)
go build -mod=readonly -o "$lab/compact" ./cmd/obtc-expiryindex-compact
cd "$lab"
python3 - <<'PY'
import struct
rows = b"".join(struct.pack("<32sIIQ", bytes([i])*32, i, (i << 1) | 1, 1000+i)
                for i in range(4))
with open("rows.bin", "xb") as f:
    f.write(rows)
PY
./compact --input rows.bin --rows 4 --height 3 --network obtctestnet \
  --tip-hash 1212121212121212121212121212121212121212121212121212121212121212 \
  --sha256 e487387d824ef7e0377b7097acf3f7b1d2014d28d078ded5326497120f65cfec \
  --index sample.cpt
```

The expected result has 3 indexed rows and 1,412 bytes. Keep the returned
seal separately. Verify against the expected value for this fixture before
creating any derivatives.

```sh
seal=5322103f6258598a23f7432a216a8313dd25804e1fe9398edf527277faaa9f8a
./compact --index sample.cpt --verify-seal "$seal"
./compact --index sample.cpt --verify-seal "$seal" --create-shadow shadow
./compact --index sample.cpt --verify-seal "$seal" --create-overlay overlay
./compact --index sample.cpt --verify-seal "$seal" --create-locator sample.loc
loc=c244f25507510b7b957aad905ed9cc1a5ecca1775ee6cda211eede54b789d916
./compact --index sample.loc --verify-locator-seal "$loc"
./compact --index sample.loc --verify-locator-seal "$loc" --create-overlay routed
```

To build the 1,314-byte locator without materializing the full dual
snapshot, read the same pinned source twice. Both passes must agree on every
input field, including records that will be skipped.

```sh
./compact --input rows.bin --rows 4 --height 3 --network obtctestnet \
  --tip-hash 1212121212121212121212121212121212121212121212121212121212121212 \
  --sha256 e487387d824ef7e0377b7097acf3f7b1d2014d28d078ded5326497120f65cfec \
  --build-locator --index direct.loc
cmp sample.loc direct.loc
```

## Input contract

Supply a complete, validated UTXO view of the stated block. This tool cannot
authenticate the chain, reconstruct scripts or determine whether the
snapshot is complete. Obtain the count, SHA-256, network, height and block
hash independently. Check the original primary checkpoint before export.
An export filtering out immature coinbase outputs changes the expiry index.

The input contains consecutive 48-byte records, ordered by raw txid. The
block hash flag uses display order. Supported selections are
`obtcmainnet`, `obtctestnet` and `obtcregtest`.

| Offset | Bytes | Field |
| --- | ---: | --- |
| 0 | 32 | Raw transaction hash in wire order |
| 32 | 4 | Little-endian unsigned output number |
| 36 | 4 | Little-endian unsigned creation height shifted left by one, with the low bit set for coinbase |
| 40 | 8 | Little-endian amount in satoshis |

For a known snapshot, also pass `--root` and `--point-digest`. Both are
64 hex digits in byte order. The v6 root omits amounts. The additional
digest covers each complete indexed row in raw txid and numeric output
order. A seal supplied alongside an untrusted file establishes no provenance.
A compact expiry file cannot stand in for the primary UTXO set.

The [Go API](../../blockchain/expiryindex/compact/README.md#reading-a-pruned-node-copy)
can scan an offline UTXO database copy directly with both verification pins.
The command itself only accepts a row file or an existing sealed index.

## Files and space

| Artifact | Retain | Measurement |
| --- | --- | --- |
| Dual snapshot | One immutable file | `bytes` |
| Locator | One immutable file | `bytes` |
| Standalone shadow | New independent ffldb directory | `shadow.bytes_after_close` |
| Either overlay | Exact base file and new ffldb directory | Sum of both byte counts |

Shadow creation closes the DB, measures regular file lengths and verifies a
reopen. The outer seal identifies the source file. The revision seal inside
`shadow` pins the DB state. Neither includes future growth, retained redo
files, filesystem allocation overhead or the rest of a node.

Budget up to 56 scratch bytes per indexed row for external sorting, in
addition to the source and output. Keep previous files until verification
and recovery have both succeeded. Work in a trusted directory on a filesystem
supporting hard links. Interrupted builds can leave hidden scratch files or
an incomplete DB. Use fresh destinations for retries. Never use a live data
directory. See the [format and recovery notes](../../blockchain/expiryindex/compact/README.md)
before using the Go API.
