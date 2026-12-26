# Reading OBTC node status

From the repository root, build the binary and select the same network as
the node. This example uses a local TLS endpoint and a PEM certificate.

```bash
go build -o ./obtc-status ./cmd/obtc-status
./obtc-status --obtcregtest --rpcserver=127.0.0.1:29528 \
  --rpcuser="$RPC_USER" --rpcpass="$RPC_PASS" --rpccert="$RPC_CERT" \
  --listen=127.0.0.1:9680
```

Open `http://127.0.0.1:9680/` for HTML or use `curl -fsS
http://127.0.0.1:9680/status` for JSON. Single-node mode reads node RPCs.
DevNet and Lab modes also expose local script actions. Keep the listener
on loopback and use the read endpoints for monitoring.

## What a successful health check means

| Mode | A 200 response from `/healthz` means |
| --- | --- |
| Single node | The required RPCs returned a consistent snapshot of the requested network. Inspect `warnings` for optional sections. |
| `--devnet` | At least one configured node returned a snapshot. Check `summary.synced` for agreement across the full set. |
| `--testnet-lab` | The current manifest can be read and passes the dashboard's manifest checks. Check `/status` and `/alerts` for node and wallet health. |

A node snapshot samples the chain on both sides of the RPC calls and retries
once if the tip moves. A network mismatch, a missing active tip or an
inconsistent retry fails the snapshot. An unavailable index, commitment or
REAP plan is reported separately. Use the section's `available` flag before
interpreting its values. A lagging index can return statistics even when
its tip differs from the node's. When the index supplies a block hash
at the same height, it must match the node's tip. A different hash marks
the counters unavailable and stops the Lab expiry preview. Older nodes
can omit this field. If the node omits the header height or
reports it as unknown, `chain.headers` is `-1`. Interpret `header_lag`
only when the header height is nonnegative.

## DevNet and Lab

Use `--devnet --devnet-manifest=./devnet-data/manifest.json` for a local
DevNet. Missing manifests show planned nodes. Invalid manifests produce
warnings. A synchronized set requires all nodes to respond on the configured
network and agree on both height and block hash.

The DevNet block view checks height and latest-block queries against the
active chain. A query by block hash can also return a detached block.
When a returned block matches the tip, its reported height must match
the tip height. The first block after genesis must name the selected
network's genesis block as its parent.

Use `--testnet-lab --lab-manifest=./testnet-lab.json` for an existing Lab
manifest. The server reads it again on each request. The declared network
must match the selected network. Node names must be unique. For a selected
node, use `/expiryindex.json?node=node1&limit=200`,
`/reap.json?node=node1&count=20` or `/commitment.json?node=node1`.
Substitute an actual manifest name. Omit `node` to use the first entry.

- Expiry rows are in index scan order. The strict view ranks the visible
  page using the node's selector. A preview is limited to this page and
  its estimated weight budget. Earlier pages, the final transaction weight
  and a miner's own budget can change the result. The accepted page limit
  is 1 through 5,000.
- REAP history accepts 1 through 200 recent blocks. The Lab follows parent
  hashes from a sampled tip and checks it again at the end. A changed tip
  can require a refresh. The transaction version and final marker output
  identify candidates. Use [block replay](../../scripts/validation/README.md)
  to check the spending and refund rules.
- Check `expiry_index_lag_available` and `commitment_lag_available` in
  `/commitment.json` before reading the lag counters. A disabled feature
  or failed call has no measured lag. The numerical fields stay zero for
  compatibility when the measurement is unavailable.
- Lab alerts use the selected network's activation heights. The code
  `node_tip_disagreement` identifies nodes that reported distinct tips at
  the same height during collection. Recheck the tips after propagation.
- A Lab wallet can answer `getinfo` while other calls fail. Check
  `blocks_available`, `balance_available` and `expiry_available`. A missing
  height suppresses the sync-lag calculation. Where zero values are omitted
  from JSON, the availability flag distinguishes zero from unavailable.
- Wallet expiry counts cover up to 100 outputs. If the wallet returns
  more, the dashboard shows a warning and sets `expiry_truncated` to
  `true`. An empty `items` array is a valid zero count. Missing items,
  incomplete warnings or unrecognized expiry categories make the expiry
  counts unavailable. The wallet height and balance are checked separately.
- The Lab reads the last `--lab-log-tail-lines` records per source (400 by
  default), including rotated files in modification time order. It reports
  unreadable sources and selected records larger than 1 MiB. An on-demand
  source that has yet to be fetched can be marked `deferred`.

For an isolated test using a temporary node and TLS, run the following
from the repository root.

```bash
go test -mod=readonly -tags=rpctest -count=1 -race \
  -run '^TestStatusWithOBTCNode$' ./cmd/obtc-status
```
