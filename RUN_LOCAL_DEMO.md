# Local regtest lab

[OBTC handbook](docs/index.md) · [Block inspection](REGTEST_EXPIRY_REAP_DEMO.md) · [Troubleshooting](TROUBLESHOOTING.md)

This optional exercise starts a **local regtest** node with deterministic
throwaway inputs. No public peer or wallet is needed. If you only want unit
tests, stop at the [engineering guide](docs/engineering.md).

## Run once

Use Bash, Go, Python 3 and Git from the `obtcd` checkout. Keep local ports
29527 and 29528 free. Use a single-user environment with no inherited node
configuration. Never use real keys. Allocate a fresh scratch directory for
each independent run. The script's `RESET=1` removes prior state, so leave
it off and avoid pointing the script at an existing directory.

```bash
umask 077
export OBTC_DEMO_DIR="$(mktemp -d)"
test -d "$OBTC_DEMO_DIR" && RESET=0 KEEP_NODE=0 ./scripts/demo-regtest-expiry-reap.sh
```

The [demo script](scripts/demo-regtest-expiry-reap.sh) builds the node, CLI,
status tool and `devnetsim` under the scratch directory. It mines to 120,
checks the chain and expiry index, advances to 144 and looks for the first
coinbase expiry at 145. It prints a plan for the next block, mines one block,
prints the verbose block and status, then stops the node.

Compare the plan and block against the [inspection guide](REGTEST_EXPIRY_REAP_DEMO.md).
Record the parent, picks, actual refund outputs and coinbase total. If the
tip changed between observations, repeat on a clean lab. A testnet or
production timing claim cannot be derived from this accelerated chain.

## Inspect while running

For manual work, repeat the fresh-directory setup with `KEEP_NODE=1` in
place of `KEEP_NODE=0`. Use the same shell and the disposable default demo
credentials. The following commands assume the default ports.

```bash
obtc_lab_ctl() {
  "$OBTC_DEMO_DIR/bin/btcctl" --obtcregtest --rpcserver=127.0.0.1:29528 \
    --rpcuser=obtc --rpcpass=obtcpass --notls "$@"
}
obtc_lab_ctl getblockchaininfo
obtc_lab_ctl getexpiryindexstats
obtc_lab_ctl getexpirycommitment
obtc_lab_ctl getreapplan
OBTC_NETWORK=obtcregtest ./scripts/status-obtc-demo.sh
```

Confirm the chain is `obtcregtest`. The index tip and commitment hash
should catch up to the node. To view the local page in a second terminal,
use the same scratch path and keep the listener private.

```bash
"$OBTC_DEMO_DIR/bin/obtc-status" --obtcregtest \
  --rpcserver=127.0.0.1:29528 --rpcuser=obtc --rpcpass=obtcpass \
  --notls --listen=127.0.0.1:9680
```

Open `http://127.0.0.1:9680/status` for JSON. For wallet testing use a
separate [disposable wallet](WALLET_OPERATOR_RUNBOOK.md#create-and-connect)
on the regtest ports. The demo mining address belongs to `devnetsim`.
Creating a wallet does not transfer those outputs to it. For a separate
funding exercise use a new local node with `--miningaddr` set to the
wallet's regtest receive address and respect coinbase maturity.

Stop the status page and wallet, then run `obtc_lab_ctl stop`. Confirm
shutdown in the lab log before reusing ports. Retain the directory
privately until the review is complete.
