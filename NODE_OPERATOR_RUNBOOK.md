# Node deployment and maintenance

[OBTC handbook](docs/index.md) · [Testnet setup](docs/testnet-join.md) · [Wallet operations](WALLET_OPERATOR_RUNBOOK.md) · [Troubleshooting](TROUBLESHOOTING.md)

This is the day-to-day procedure for a testnet operator. Regtest uses its own
[disposable lab](RUN_LOCAL_DEMO.md). A future mainnet operator needs separate
[bootstrap approval and observation](docs/mainnet-ops-runbook.md). Do not
substitute a different network flag into a running instance.

## Prepare a host

1. Assign an operator, a backup contact and a maintenance window. Record the
   network, role, source commit, binary digest, toolchain, configuration
   revision, storage location, indexes, listeners and rollback owner.
2. Build the [node tools](docs/engineering.md) and check the matching release
   notes. Use versioned, read-only binary directories. Keep the prior set.
3. Give the service its own unprivileged user, writable home, data volume and
   log directory. Size storage from measured chain, index, temporary rebuild,
   log and backup growth. Reserve room for a second copy before a migration.
   Configure clock sync and alerts for disk, memory pressure and process restarts.
4. Choose the [testnet configuration](docs/testnet-join.md). Verify the file
   exists and is readable by the service user only. Keep the config and RPC
   credentials outside the checkout. The node appends the network name to
   `datadir` and `logdir`. Never point two processes at the same database.
5. For a public peer allow inbound P2P only. Keep node RPC, wallet RPC, agent
   gRPC, status and monitoring on loopback. Use a protected management tunnel
   for remote observation. Check actual bindings and upstream firewall policy.
   Use TLS when leaving the isolated loopback test environment.

### Example service on Linux

This example assumes the configuration in the testnet setup guide, an
`obtc` service account, a writable home under `/var/lib/obtc-test` and binaries
installed under `/opt/obtc-test/current`. Adapt and inspect the paths first.
Set the stop timeout from a measured graceful shutdown with margin.

```ini
[Unit]
Description=OBTC testnet observer
After=network-online.target
Wants=network-online.target

[Service]
User=obtc
Group=obtc
WorkingDirectory=/var/lib/obtc-test
Environment=HOME=/var/lib/obtc-test
UMask=0077
ExecStartPre=/usr/bin/test -r /etc/obtc-test/node.conf
ExecStart=/opt/obtc-test/current/btcd --obtctestnet --configfile=/etc/obtc-test/node.conf
Restart=on-failure
RestartSec=10
TimeoutStopSec=10min
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=full

[Install]
WantedBy=multi-user.target
```

Install the reviewed unit as `obtcd-testnet.service`. Choose **either** this
service **or** the foreground process. On the prepared test host, reload the
unit and test one start before enabling restart at boot.

```bash
sudo systemctl daemon-reload
sudo systemctl start obtcd-testnet
sudo systemctl status obtcd-testnet
sudo journalctl -u obtcd-testnet -n 50 --no-pager
```

Confirm the actual process, network and storage layout. Check persistent file
logs as well as the journal. Set retention and disk limits for both. The node
rotates its own files. Do not have a second rotator truncate a live log.

## Daily checks

See [testnet troubleshooting](docs/testnet-join.md#node-troubleshooting)
for peer, RPC and index problems, and the [regtest RPC sample](#reproduce-an-expiry-and-reap-sample)
for a local check without public peers.

Use a private `btcctl` config containing the matching `rpcuser` and `rpcpass`.
These commands assume the loopback testnet configuration and run from the
node build directory. Use the same binary revision as the service.

```bash
obtc_test_ctl() {
  ./btcctl --configfile="$HOME/.obtc-test-ctl.conf" --obtctestnet \
    --rpcserver=127.0.0.1:19528 --notls "$@"
}
obtc_test_ctl getblockchaininfo
obtc_test_ctl getconnectioncount
obtc_test_ctl getchaintips
obtc_test_ctl getmempoolinfo
obtc_test_ctl getexpiryindexstats
obtc_test_ctl getexpirycommitment
obtc_test_ctl getreapplan
obtc_test_ctl getblockchaininfo
```

Run after startup, on each shift, after changes and on alerts. Start with a
healthy sample and set alert thresholds from observed rates on this network.

| Signal | Expected observation | If it differs |
|---|---|---|
| Chain identity | `chain` is `obtctestnet`. The two samples agree on the best hash for a stable capture. | Stop dependent clients on a network mismatch. If a block arrived, repeat the sample. |
| Progress | Headers and blocks approach the independent observer. Outbound peers persist. | Check `getpeerinfo`, DNS, clock, peer availability and the agreed test mining schedule. A peer count alone does not establish sync. |
| Chain agreement | Compare `getblockhash HEIGHT` on two nodes at the same height. | For a persistent split, record both hashes, parents, versions and `getchaintips` before restarting. |
| Index | `disabled=false` and indexed tip catches up. The commitment tip hash matches the same chain tip. | Check startup scan or rebuild progress. Compare roots only for the same block hash. |
| REAP | Record plan height, `picked`, estimated weight, tax and refund totals. | Check activation and candidate age before treating an empty plan as a fault. Review [miner checks](MINER_OPERATOR_REAP_NOTES.md). |
| Capacity | Service uptime, disk growth, free inodes, memory and I/O follow baseline. | Reserve space, reduce nonessential probes or stop gracefully before exhaustion. Never discard block files by hand. |

For a status UI, see [local lab](RUN_LOCAL_DEMO.md). A status page can be
stale. Use direct RPC evidence for a handover. Record UTC time, role, commit,
height, hash, peer count, index tip, root and exceptions. Redact peer
addresses and credentials before sharing.

### Reproduce an expiry and REAP sample

This **isolated OBTC regtest** sample uses a synthetic payout script. The
node has zero peers. Its heights, counts and amounts describe only this run.
Neither an external miner nor a transaction index is needed. The monitoring
RPCs use `--expiryindex`. OBTC still maintains the commitment state when
those RPCs are disabled.

Build `./btcd` and `./btcctl` in the same checkout. In a private directory
create a mode-0600 `rpc.conf` containing only `rpcuser` and `rpcpass` with
fresh, local-only values. Set `lab` in both terminals to the absolute path
of that directory, using fresh data. Set `port` to the same unused loopback
port in both terminals. The capture used a free port selected at runtime.

```bash
./btcd --obtcregtest --configfile="$lab/rpc.conf" --notls \
  --datadir="$lab/data" --logdir="$lab/logs" --nolisten --nodnsseed \
  --rpclisten="127.0.0.1:$port" \
  --miningaddr=nu61BTGTraXLpWSMC84VFJWofCzLE8U1Y7 --expiryindex
```

From the second terminal confirm `chain=obtcregtest`, zero peers and height
zero before generating blocks. Use this address only for disposable tests.

```bash
obtc_reg_ctl() {
  ./btcctl --obtcregtest --configfile="$lab/rpc.conf" --notls \
    --rpcserver="127.0.0.1:$port" "$@"
}
obtc_reg_ctl getblockchaininfo
obtc_reg_ctl getconnectioncount
obtc_reg_ctl getblockcount
obtc_reg_ctl generate 144
obtc_reg_ctl getbestblockhash
obtc_reg_ctl getexpiryindexstats
obtc_reg_ctl getreapplan
obtc_reg_ctl getblocktemplate
obtc_reg_ctl stop
```

The following excerpts show the expiry statistics and REAP plan.
The generated block hashes vary between runs.

```json
{
  "disabled": false, "tip_height": 144,
  "total_expiry_keys": 144, "total_utxos": 144,
  "network_params": {
    "enable_at_height": 110, "list_batch_limit": 1000,
    "start_scan_height": 0, "window_blocks": 144
  }
}
```

```json
{
  "enabled": true, "active": true, "height": 145, "picked": 1,
  "tax_total": 1500000000, "refund_total": 3500000000,
  "est_weight": 496,
  "marker_hash": "addf596cd8ddf6bd00f32df6339c2f9eb80107b15fcce6113886c2eb95f6e40e"
}
```

Compare the live index's `tip_hash`, the plan's `parent_hash` and the
template's `previousblockhash` with `getbestblockhash`. All three should
match at height 144 in this isolated run. The two excerpts omit these
variable hashes. Older nodes may omit the index or plan hash. On a
moving chain, repeat the reads at a common tip before comparing totals.

The index counts live outputs and distinct expiry heights. The network
fields give the enable and scan start heights, maximum page size and
expiry window. The active plan and template both describe the **next**
height, 145. Here one input reaches expiry. The tax and
refund total 5,000,000,000 satoshis. Weight is in weight units.
`marker_hash` identifies the selected inputs and can differ on another run.
Zero picks can be normal when no output qualifies.

To check the examples against your checkout, run this test from the
repository root. It builds `btcctl` and uses an isolated regtest node with
TLS. It compares the documented fields with the replies and checks the
format and length of the variable marker.

```bash
go test -mod=readonly -tags=rpctest -count=1 \
  -run '^TestOperatorRunbookRPCExamples$' ./integration
```

In this lab the best hash, both responses and the peer count matched after
one restart with `--reindex-expiry` and a second without it. The next block
also connected. Without `--expiryindex`, the statistics reported
`disabled=true` and the plan returned `enabled=false` with a reason.
Share only the relevant fields. Remove credentials, filesystem paths, peer
addresses and personal identifiers from reports.

## Backup and recovery

1. Pause mining, wallet submissions and automation. Capture the last healthy
   sample. Stop through the service manager (`sudo systemctl stop obtcd-testnet`)
   or use `obtc_test_ctl stop` for a foreground node. Wait for process exit
   and database close. Disable any other restart mechanism during maintenance.
2. Snapshot the entire stopped network data directory as one unit. Retain
   matching binaries and a secured configuration copy. Store an encrypted,
   checksummed backup separately. A node backup does not restore a wallet.
3. Restore a verified copy to a **different** directory on an isolated test
   host. Check ownership and the namespace. Start with the original build,
   private listeners and the same index settings. Compare the recorded hash,
   then catch up and repeat the daily checks. Record recovery time.
4. For a [BIP30 audit failure](#bip30-upgrade-check), stop here and preserve
   the database. For other index-only faults, rule out a wrong network, a
   disabled scan RPC, an unfinished startup scan or an inconsistent chain
   database. Preserve the original. With sufficient space, test
   `--reindex-expiry` once on a stopped copy using the original network
   and `--expiryindex`. Startup checks the active chain, checkpoints and
   UTXO recovery before it **resets persisted index state** and rebuilds.
   If the expiry index format is newer than the running build supports,
   use a compatible build. The flag cannot downgrade the index. Remove
   the flag before the next start.
   Do not pair it with index-drop switches. Compare the restored root, tip
   hash and sampled pages against a healthy observer.
5. For unexplained storage corruption or a persistent root mismatch, keep
   the copy isolated. Recover from a verified backup or synchronize a fresh
   directory on the authorized test network. Retain the failing copy for review.

Choose separate output files for `--cpuprofile`, `--memprofile` and
`--traceprofile`. Keep them outside the active `blocks_ffldb` directory,
including the shared database selected for a 72h rehearsal. A conflict
with this directory, the node configuration, active log or `peers.json`
stops startup before the profile is written. Choose a different output
path and retry.

Older databases can require a one-time full counter scan. See [index
storage](blockchain/expiryindex/README.md) before classifying a slow first
start as a stalled process.

### Block index consistency after a restart

The node checks header keys, the stored best block and both directions of
the tip's height mapping on startup. It also reads the spend journal for
the current tip, even with optional indexes disabled. If the tip spent
outputs and its journal is missing or incomplete, preserve the database
and recover a consistent copy. Rebuilding an optional index cannot
recover spent outputs that are absent from the current UTXO set. During
recovery from an older UTXO checkpoint the node also compares each
replayed block's inputs with its journal before advancing the checkpoint.

Startup checks the inputs and outputs of the UTXO checkpoint block
against the stored UTXO set before replay. The same check runs at the tip
before creating a checkpoint for a legacy database without one. A mismatch can
mean that the marker and the table came from different backups. Keep them
together when restoring a database. This check covers only the block at
the checkpoint. Earlier history needs separate verification.

Older builds could store a detached child's cumulative work alongside
the parent's hash and height. When those
checks agree and a known direct child accounts for the stored work, the node
recomputes the parent's work from the header chain and logs
`Repaired legacy disconnect work`. The chosen tip stays the same.

If migration fails, an active block is marked invalid, or the work mismatch
is unexplained, preserve the original database and the first error. Follow
the [backup and recovery procedure](#backup-and-recovery). Do not use
`--reindex-expiry` to repair the block index. After an interrupted manual
invalidation, check the current best hash and `getchaintips` before retrying.
Earlier disconnects can already have committed.

Before detaching a branch, the node checks the fork block and the
intermediate restart points, including height mappings, spend journals
and the UTXOs that each parent would expose. A missing fork journal can
stop the operation even when the current tip loads successfully. After
restoring a consistent backup, confirm the best hash, index tips and a
sample of transaction lookups before resuming the operation.

### Interrupted index rebuild or delayed pruning

Startup checks the block ID mappings and every transaction location in
the last indexed block. It verifies the newest rows for addresses in
the last block processed by the address index, including addresses
from spent outputs. At the compact filter index tip it reconstructs the
filter, hash and header from the block, spent scripts and previous filter
header and compares them with the stored records.
These checks cover the resume point only. For missing records, preserve
the original database and check the restored copy's block history first.
If the problem is confined to an optional index and the full history is
available, test rebuilding that index on the copy. Remove the corresponding
enable flags during the drop, then restore them on the next start. Compare
the results of indexed queries at the same tip after another restart.

On a stopped database, review both the config file and the command line
before using index removal options. The node processes **all** selected
options and exits. Earlier versions could exit after the first drop.

- `--dropaddrindex` removes the address index.
- `--droptxindex` removes the address index first, then the transaction index.
- `--dropcfindex` removes the compact filter index independently.

The node checks the selected drop markers before starting removals.
An explicit drop can remove leftover index tables even when their tip
record is missing. Each index can commit changes separately.
After an interruption, repeat the same request to finish the remaining
work. Remove these options before restarting the node. Recreating
historical indexes requires the corresponding blocks, so check the
available history before dropping indexes on a pruned node.

Use `--reindex-expiry` in a separate startup. Missing tables in an enabled
transaction, address or compact filter index stop initialization before
the expiry reset. The node rechecks the recovered UTXO checkpoint in the
same transaction that marks the old expiry index for rebuilding.

If shutdown interrupts the initial reset before it commits, the old index
stays intact. After that commit a marker can remain between deletion
batches. The index withholds statistics while the marker is present.
A normal restart can resume the clear. If startup reports an inconsistent
marker or a missing mapping table, preserve the stopped copy and check
the storage and backup history before following the recovery procedure.
Keep the marker and all index tables together.

If startup reports `failed to clear expiry index for rebuild`, preserve
the error and the stopped database. The node refuses to replay blocks
over a partial index. Check free space, write access and storage health
before retrying on an isolated copy. Apply the BIP30 checks below first
if the logs also report an audit failure.

For a pruned node, old readers may briefly keep block files after their
locations have been removed from the current index. A
`Prune committed but could not remove block file` warning means the
logical prune succeeded and disk space is still in use. Check filesystem
errors and permissions. A subsequent prune covering the same files will
retry cleanup. Monitor free space and stop gracefully before it runs out.
Never remove individual files by hand.

### BIP30 upgrade check

For an existing OBTC mainnet index at height 91722 or later without a
matching BIP30 audit marker, back up the stopped node and allow downtime for one
sequential scan of all indexed outpoints. The scan uses constant extra
working memory. A graceful interruption leaves the audit unmarked, so the
next startup repeats the scan from the beginning. The marker records how
many of the two repeats the index has processed. Checking from the first
original reward also covers old databases rolled back across a repeat.

Before commitment activation, the audit can correct the accumulator only
when the entire difference matches one or both known stale contributions
from the [historical overwrites](docs/engineering.md#run-targeted-checks).
It leaves live outputs intact. If either the index or chain has reached
activation and roots differ, keep the node stopped. Do the same for an
incompatible schema after activation or an unexplained discrepancy. Preserve the database and logs for [incident handover](#incident-handover).
Do not force `--reindex-expiry` or retry automatically.

## Rolling upgrade and rollback

- Review [changes](CHANGELOG.md), protocol compatibility, schema migrations
  and available space. Verify the signed source or release material and the
  binary digests. A checksum by itself cannot authenticate the publisher.
- Rehearse restore and upgrade on a copy. Keep a second observer on the
  previous build while upgrading one non-mining node. Never upgrade all
  bootstrap peers together. Remove a peer from service before stopping it.
- Stop and back up as above. Switch the binary directory and reviewed config
  together. Start once, repeat the checks over several new blocks, test an
  RPC client and compare a common height with the observer. Restore traffic
  gradually. Record the last healthy sample and the next operator.
- On repeated crashes, lost peers, sustained lag, wrong-network state or
  divergent commitments, halt rollout. Stop the new process and preserve
  its logs. Restore the **matching** previous binary, config and pre-upgrade
  snapshot into a separate directory if the previous release can still follow
  the active rules. Never open migrated data with an older binary on guesswork.
  Otherwise keep services paused and obtain a compatible fix.

## Incident handover

For a persistent fork, commitment mismatch, unintended RPC exposure or
suspected credential disclosure, isolate the affected service. Stop signing,
template distribution and writes that depend on its state. Rotate affected
credentials through a trusted channel. Save a private timeline with versions,
first bad block, last good hash, actions, owner and next check. Use the
[security policy](SECURITY.md) for sensitive reports. Resume only after two
independent observations agree at a shared height, the failure is explained
and the owner has recorded recovery. Use the [symptom guide](TROUBLESHOOTING.md)
for routine faults.
