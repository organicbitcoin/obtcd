# OBTC Testnet Join Guide

[OBTC handbook](index.md) · [Testnet exercise](limited-public-testnet-user-test.md) · [Node maintenance](../NODE_OPERATOR_RUNBOOK.md)

Use a fresh account and separate test data. Follow the [build guide](engineering.md)
to create `./btcd` and `./btcctl`. Choose a foreground session for the public
exercise or the managed service for a long-running observer.

## Network basics

- Network flag: `--obtctestnet`
- Network name: `obtctestnet`
- Default P2P port: `19527`
- Recommended RPC port for operators: `19528`
- Bech32 HRP: `obtct`
- Public seed peers:
  - `seed1.testnet.organicbitcoin.org:19527`
  - `seed2.testnet.organicbitcoin.org:19527`

If you used all three seeds, remove the old `seed3` entry from your
configuration. Its hostname now points to `seed2` for compatibility.
Keep both peers above so your node can reach two independent hosts.

## Testnet lifecycle parameters

The public OBTC testnet is an independent accelerated test chain. Its lifecycle
values are intentionally short so expiry, renewal, and REAP paths can be tested
on human time scales. They are not Bitcoin mainnet-derived.

| Field | Current testnet value |
|---|---:|
| Fork height | `0` |
| Expiry index start scan height | `0` |
| Expiry enable height | `100` |
| Expiry commitment mandatory height | `100` |
| REAP consensus / hardening height | `120` |
| Replay protection height | `130` |
| Expiry window | `144` blocks |
| Expiry scan list batch limit | `5000` |
| REAP max normal inputs | `500` |
| REAP max refundless dust inputs | `1000` |
| REAP dust threshold | `720 sat` |
| REAP split | `70%` refund / `30%` security budget |

## Configure a test node

From the `obtcd` checkout, create `$HOME/obtc-testnet` with mode `0700`, then an owner-only file at
`$HOME/obtc-testnet/node.conf`. Use a unique random RPC password and replace
the placeholder. The same file can serve as `/etc/obtc-test/node.conf` for the
[managed service](../NODE_OPERATOR_RUNBOOK.md#example-service-on-linux).
For that service add `datadir=/var/lib/obtc-test/data` and
`logdir=/var/lib/obtc-test/logs`. Protect the file and its parent directory.

```ini
listen=127.0.0.1:19527
rpclisten=127.0.0.1:19528
rpcuser=obtc
rpcpass=REPLACE_WITH_NODE_RPC_PASSWORD
notls=1
txindex=1
expiryindex=1
addpeer=seed1.testnet.organicbitcoin.org:19527
addpeer=seed2.testnet.organicbitcoin.org:19527
```

The flag in both startup paths explicitly selects testnet. This configuration
permits outbound peer connections. Change only the P2P listen interface if
you intend to operate a public peer. The cleartext RPC example is for a
single-user loopback test host. Do not mix `--connect` with `--addpeer` or
use `--prune` with `--txindex`. These explicit peer names can be unavailable.
Do not assume DNS seeds are hardcoded into `chaincfg` for testnet.

## Start a foreground node

```bash
umask 077
test -r "$HOME/obtc-testnet/node.conf" &&
  ./btcd --obtctestnet --configfile="$HOME/obtc-testnet/node.conf" \
    --datadir="$HOME/obtc-testnet/data/obtcd" \
    --logdir="$HOME/obtc-testnet/logs/obtcd"
```

In a second terminal create `$HOME/.obtc-test-ctl.conf` with only the
matching `rpcuser` and `rpcpass` lines and mode `0600`. Run the
[daily checks](../NODE_OPERATOR_RUNBOOK.md#daily-checks) from the same
checkout. Confirm `obtctestnet`, live peers, a synced tip and a matching
index before attaching a wallet. If peers are unavailable, check name
resolution, outbound access and any scheduled testnet reset. Pause dependent
tests when the agreed reference tip cannot be verified.

## Node troubleshooting

Use the [loopback testnet configuration](testnet-join.md) and define
[`obtc_test_ctl`](../NODE_OPERATOR_RUNBOOK.md#daily-checks) first. These
are local diagnostics. No public seed availability or public testnet sync
was verified in the [isolated regtest exercise](../NODE_OPERATOR_RUNBOOK.md#reproduce-an-expiry-and-reap-sample).

| Symptom | Local check | Recovery |
|---|---|---|
| Unexpected chain or tip | `obtc_test_ctl getblockchaininfo` | Expect `obtctestnet`. Stop on a mismatch. Check `--obtctestnet`, the data directory and loopback RPC port 19528 on both sides. |
| No peers, name lookup errors | `obtc_test_ctl getconnectioncount`. On Linux try `getent ahosts seed1.testnet.organicbitcoin.org`. | Check the configured `addpeer` names against the join guide and local DNS. Ask the test coordinator for a current peer if those names are unavailable. |
| Names resolve but connections time out | `obtc_test_ctl getpeerinfo` and local connection logs | Check outbound TCP to approved peers on 19527 and the peer's availability. Leave RPC on loopback. Keep raw peer details private. |
| Connection refused or authentication fails | `obtc_test_ctl getblockcount`. On Linux inspect the listener with `ss -ltn 'sport = :19528'`. | Wait for startup, then match the loopback address, TLS setting and private credentials in both configs. Never publish either file. |
| Statistics show `disabled=true` | `obtc_test_ctl getexpiryindexstats` | Enable `--expiryindex` and restart. Missing monitoring access alone does not require a rebuild. |
| Index appears behind | Compare `obtc_test_ctl getblockcount` with `tip_height` and check `obtc_test_ctl getexpirycommitment` on a stable tip. | Let startup finish. For a confirmed index-only failure follow [backup and recovery](../NODE_OPERATOR_RUNBOOK.md#backup-and-recovery) for a one-time `--reindex-expiry` on a stopped copy. Preserve the original. |

## Hand over a public testnet peer

Keep two or three long-lived peers in independent locations, including an
observer with the expiry index. Check public TCP 19527 reachability and
confirm RPC remains private. Replace one peer at a time, validate outbound
sync from a clean test directory, and update the advertised peer list.
After a coordinated reset, compare the agreed genesis and checkpoint, use a
new isolated data directory and retain old test evidence separately.

The [operator scripts](../scripts/phase6/README.md) include configuration
generation, preflight and snapshot collection. Inspect each `--help` and
select `obtctestnet` explicitly. Keep output private until redacted.
