# Wallet operations and recovery

[OBTC handbook](docs/index.md) · [Node maintenance](NODE_OPERATOR_RUNBOOK.md) · [Wallet code and flags](https://github.com/organicbitcoin/obtcwallet/blob/master/WALLET_RENEWAL_RUNBOOK.md) · [Wallet risk review](https://github.com/organicbitcoin/obtcwallet/blob/master/WALLET_OPERATOR_RISK_REVIEW.md)

Use a new wallet and **test coins only**. Never provide an existing Bitcoin
seed, backup or key. Do not send secrets to a maintainer, issue tracker,
assistant or chat. This procedure assumes a single-user local test host,
a synced node and a matching wallet build. Record both commits with the run.
For an older release, check the fields and flags supported by that build.

## Create and connect

Build both [sibling repositories](docs/engineering.md). Run wallet commands
in the `obtcwallet` checkout. Choose one row and a fresh application directory.

| Lab | Flag | Node RPC | Wallet RPC | Explicit agent listener |
|---|---|---:|---:|---:|
| [Public testnet](docs/limited-public-testnet-user-test.md) | `--obtctestnet` | 19528 | 19554 | 19556 |
| [Local regtest](RUN_LOCAL_DEMO.md) | `--obtcregtest` | 29528 | 29554 | 29556 |

The following commands use testnet. For regtest, change **all** the ports,
the flag and the app directory. Verify the node's `getblockchaininfo.chain`
and compare its height and hash with the intended peer before using funds.

```bash
umask 077
app="$HOME/obtc-testnet/data/obtcwallet"
mkdir -p "$app"
./btcwallet --create --obtctestnet --appdata="$app"
```

Complete the prompts locally. Preserve the recovery material offline and
separate from the backup. Create `$app/btcwallet.conf` with mode `0600`.
Replace both password placeholders and match the node's RPC username.
Use distinct RPC credentials and a separate wallet passphrase. The test
configuration below requires a loopback node with TLS disabled. With TLS,
remove both TLS overrides and configure the trusted certificates.

```ini
rpcconnect=127.0.0.1:19528
btcdusername=obtc
btcdpassword=REPLACE_WITH_NODE_RPC_PASSWORD
username=wallet
password=REPLACE_WITH_DISTINCT_WALLET_RPC_PASSWORD
rpclisten=127.0.0.1:19554
experimentalrpclisten=127.0.0.1:19556
noservertls=1
noclienttls=1
autorenew=0
```

```bash
./btcwallet --obtctestnet --appdata="$app" --configfile="$app/btcwallet.conf"
```

Leave the wallet in the foreground. In a separate terminal, define this
loopback-only helper. `curl` prompts for the **wallet RPC password**.
Use only the literal method names and JSON argument arrays shown here.
Read the JSON `error` field even if the HTTP request succeeds.

```bash
obtc_test_wallet() {
  curl --noproxy '*' --silent --show-error --user wallet \
    -H 'Content-Type: application/json' \
    --data-binary "{\"jsonrpc\":\"1.0\",\"id\":\"lab\",\"method\":\"$1\",\"params\":$2}" \
    http://127.0.0.1:19554/
}
obtc_test_wallet getblockcount '[]'
obtc_test_wallet getbestblockhash '[]'
obtc_test_wallet walletislocked '[]'
obtc_test_wallet getnewaddress '[]'
```

Confirm the wallet has caught up to the **same block hash** as the node.
A successful RPC alone does not establish sync. Use the new address for the
[test coin request](docs/limited-public-testnet-user-test.md#request-testnet-coins)
or local regtest funding. Check again after confirmation.

## Inspect expiry before signing

```bash
obtc_test_wallet getbalance '[]'
obtc_test_wallet listunspent '[]'
obtc_test_wallet obtc.getexpiry '[20]'
```

Compare `tip_height` with the node. Review the exact `outpoint` (`txid:vout`),
`amount_sat`, `create_height`, `expiry_height` and `blocks_to_expiry`. Increase
the result limit for a larger test wallet. Check `status`, `dust_risk`,
`renewal_risk` and `near_expiry_warning`. Where present, `nominal_expiry_height`
is the creation height plus the window. `expiry_height` accounts for when
enforcement begins. `latest_renew_height` is the last possible confirmation
height. If `renewable_in_next_block` is false, stop. A transaction sent to
the mempool has **not** renewed anything until confirmed.

## Preview a batch

Run from the wallet checkout. The agent port is separate from the JSON-RPC
port. No signing passphrase is needed for selection.

```bash
./renewall --connect=127.0.0.1:19556 --notls --dry-run \
  --amount=0.0001 --minconf=1 --fetchlimit=1000 --limit=5 \
  --window-start=144 --window-end=13
```

- This test-only example selects within the short 144-block lifetime and
  leaves a warning margin. It can select healthy outputs. Without window
  flags the CLI normally selects expiring outputs. A zero count can also
  mean a stale view, insufficient confirmations or a filter mismatch.
- `--fetchlimit` bounds rows fetched. Treat a truncation warning as an
  incomplete scan. Review the limit or update the server before proceeding.
  `--limit` caps the selection shown or the number of successful renewals.
  Input failures can cause execution to consider later candidates.
- A dry run lists candidates. It cannot guarantee the final fee, signer
  availability or publication. For a first drill use the single-outpoint
  path below. The CLI's `--maxfeerate` is in coins per kB, while the
  scheduler's `autorenewmaxfeerate` uses sat per kB.
- Where supported, `--strict-exit` reports a nonzero exit after the run
  if any individual preview or submission failed. Default execution can
  continue past these failures. Inspect per-item results in either mode.
  Already submitted transactions are not reversed. Reconcile before retry.

## Renew one active test output

Choose a confirmed, spendable outpoint with enough value for the requested
amount and fee. Review ownership of the destination. This example uses a
fresh wallet destination (`null`), 0.0001 test OBTC, a maximum rate of
0.00003 test OBTC per kB and one minimum confirmation. Adjust only after
review. If the wallet is locked, unlock briefly at the local terminal.
The command below sends the private passphrase via the request body without
putting it on the process command line. It needs an interactive terminal.

```bash
python3 - <<'PY'
import getpass, json, subprocess
body = json.dumps({"jsonrpc": "1.0", "id": "test", "method": "walletpassphrase",
                   "params": [getpass.getpass("Wallet private passphrase: "), 60]})
reply = subprocess.run(
    ["curl", "--noproxy", "*", "--silent", "--show-error", "--user", "wallet",
     "-H", "Content-Type: application/json", "--data-binary", "@-",
     "http://127.0.0.1:19554/"],
    input=body, text=True, capture_output=True, check=True)
if json.loads(reply.stdout).get("error") is not None:
    raise SystemExit("Unlock failed. Stop and inspect the wallet locally.")
PY
```

Only after a successful unlock, replace `TXID:VOUT` below with the reviewed
test input. Lock again even if the request times out or returns an error.

```bash
obtc_test_wallet obtc.renew '[["TXID:VOUT"],0.0001,null,0.00003,1]'
obtc_test_wallet walletlock '[]'
obtc_test_wallet walletislocked '[]'
```

Record the transaction ID privately. After confirmation, verify the old
outpoint was spent and the replacement has the intended amount, new creation
height and later expiry. Check change and fees separately. If RPC fails,
inspect transaction history and the node's view before attempting another
submission. A timeout does not establish that publication failed.

## Daily operation and automation

Keep automatic renewal off for routine operation. Review tip agreement,
lock state, impending deadlines, unconfirmed submissions and available
storage every shift. On a stale tip, fork, rescan, inaccessible signer or
fee/budget rejection, pause submissions and investigate the cause.

For a separate funded test of the scheduler, isolate a disposable wallet.
Use a bounded window compatible with its network, a positive amount and
explicit confirmation, fee, count and total limits. The long default window
cannot select normal 144-block outputs. Run a corresponding batch selection
first. Do not run an independent scheduled CLI against the same wallet.
Check a locked run, no candidates, a temporary RPC loss, failure backoff,
restart and recovery. Confirm there are no duplicate submissions. Return to
`autorenew=0` and restart before using the wallet for manual tests again.
Record failures privately. A successful dry run is insufficient evidence
for unattended use.

## Backup and restore

1. Pause scheduled jobs, lock the wallet, record both commits, synced hash,
   a known test address, confirmed balance, pending transaction IDs and
   selected outpoints. Stop the wallet gracefully and wait for it to exit.
2. Copy the full stopped app directory, including the network's `wallet.db`,
   with permissions preserved. Protect credentials separately. Encrypt and
   checksum the backup, store it away from the node and test retrieval.
   Seed-only recovery can omit imports, labels and non-derived information.
3. Restore a verified copy to a **new** app directory on an isolated test
   host. Check the config for old paths, signers, listeners and jobs.
   Keep the original offline. Use the same version and network, explicit
   restored paths, fresh loopback credentials and automation disabled.
   Do not use `--create` when restoring the database.
4. Allow catch-up or rescan to finish against the matching synchronized
   node. Compare at the recorded hash or reconcile later blocks. Verify
   the known address, transaction history, pending spends, balance, expiry
   list and lock state. Start with a dry run. Never drop transaction history
   on the only copy. If recovery fails, preserve both copies for diagnosis.
5. For an upgrade, rehearse the new build on the copy first. Stop the old
   service before switching. On migration or signing errors restore the
   matching prior build and pre-upgrade backup separately, reconcile any
   transactions since the snapshot and verify sync before resuming.
   Never let two restored copies sign concurrently.

For credential exposure or unexpected spending, disconnect the affected
wallet, halt automation and use the [private reporting guidance](SECURITY.md).
Do not post the database, raw logs, passphrases or address inventory.
