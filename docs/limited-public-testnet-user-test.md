# OBTC Public Testnet Self-Test

[OBTC handbook](index.md) · [Troubleshooting](../TROUBLESHOOTING.md)

This is the [canonical public testnet self-test entry](https://github.com/organicbitcoin/obtcd/blob/master/docs/limited-public-testnet-user-test.md).
Testnet coins have no real-world value. Allow time for peer availability,
manual funding and confirmations. The goal is to verify that an operator can
find and renew a confirmed output before its deadline.

## Safety Rules

- Select `--obtctestnet` on the node, wallet and `btcctl`. For `renewall` select the matching testnet agent endpoint.
- Do not use mainnet funds or mainnet wallets.
- Do not post seed phrases, private keys, wallet private passphrases, RPC
  passwords, private IP addresses, local private paths, or screenshots that
  contain secrets.
- If you use an AI assistant, do not paste wallet seed phrases, private keys, or
  wallet private passphrases into the chat.
- Keep node RPC and wallet RPC bound to `127.0.0.1`.
- Do not expose wallet RPC `19554` or wallet agent gRPC `19556` to the public
  internet.
- Mining is not the default path for this test. If you want to test mining,
  please coordinate first and use an agreed time window.

## Install Go

Install [Go](https://go.dev/doc/install) 1.24.6 or newer for the pair, Git,
curl and Python 3. Check `go version` before building.

## Build From Source

From a clean workspace, build both repositories side by side.

```bash
git clone https://github.com/organicbitcoin/obtcd.git
git clone https://github.com/organicbitcoin/obtcwallet.git
(cd obtcd && go build -o ./btcd . && go build -o ./btcctl ./cmd/btcctl)
(cd obtcwallet && go build -o ./btcwallet . && go build -o ./renewall ./cmd/renewall)
```

See the [build and test guide](engineering.md#build-both-programs) for checks.
Record both commits. Use a new `$HOME/obtc-testnet` directory with private
permissions for the files below. Never reuse a directory from another network.

## Start An OBTC Testnet Node

From the node checkout use the [foreground procedure](testnet-join.md).
Verify that the testnet configuration lists these outbound peers.

```ini
addpeer=seed1.testnet.organicbitcoin.org:19527
addpeer=seed2.testnet.organicbitcoin.org:19527
addpeer=seed3.testnet.organicbitcoin.org:19527
```

Leave the process running. Compare its best block with an independent testnet
observer. Check that the expiry index is enabled and caught up. Stop here
if the chain, peer list or checkpoint is uncertain. Use the
[node troubleshooting table](testnet-join.md#node-troubleshooting)
to check peers, RPC access and expiry state. The
[regtest RPC examples](../NODE_OPERATOR_RUNBOOK.md#reproduce-an-expiry-and-reap-sample)
explain the index and REAP fields. Testnet has its own activation heights
and expiry window.

## Create And Start A Wallet

From the wallet checkout follow [create and connect](../WALLET_OPERATOR_RUNBOOK.md#create-and-connect).
Run the `./btcwallet --create` step only once for a fresh test directory.
Confirm a matching tip, a locked wallet and a new testnet receive address.
Use the address only for this test.

## Request Testnet Coins

There is no public faucet or open coin request queue. Invited testers
should agree on a transfer with their coordinator. Use the
[invited follow-up form](https://github.com/organicbitcoin/obtcd/issues/new?template=public_testnet_coin_request.md)
only if requested for that transfer. Public issues expose the test address.
Wait for confirmation before spending. Without funding, report the build,
sync and empty-wallet checks separately.

## Query Expiry State

Use `obtc.getexpiry` for [wallet inspection](../WALLET_OPERATOR_RUNBOOK.md#inspect-expiry-before-signing).
Record the confirmed outpoint, creation and expiry heights, last confirmation
height and any warnings. The ordinary testnet lifetime is 144 blocks. Allow
time for the transaction to confirm.

## Optional batch preview

Use the [selection-only exercise](../WALLET_OPERATOR_RUNBOOK.md#preview-a-batch).
Compare with the wallet list. Record any truncation or exclusion. A preview
does not sign, publish or extend the lifetime.

## Renew One Active UTXO

Follow the `obtc.renew` [single-output renewal steps](../WALLET_OPERATOR_RUNBOOK.md#renew-one-active-test-output).
Wait for the transaction to confirm, then verify the spent input, replacement
outpoint, amount, fee and new expiry. Lock the wallet and stop it gracefully
before stopping the node. To check recovery, follow the
[restore drill](../WALLET_OPERATOR_RUNBOOK.md#backup-and-restore).

## Optional coordinated mining test

Agree on a time window and testnet payout address with the operator first.
Follow [miner operations](../MINER_OPERATOR_REAP_NOTES.md). Record the block
hash, height, parent and node revision. End the test at the agreed time.

## Short Feedback

Please send a short note. A few sentences are enough. You can reply in the same
invited follow-up issue, or open a feedback issue:

```text
https://github.com/organicbitcoin/obtcd/issues/new?template=public_testnet_feedback.md
```

Example:

```text
I was able to build both repos and sync the node to height <height>.
The wallet received testnet coins and obtc.getexpiry worked / did not work.
The renew tx was <txid> and it confirmed / did not confirm.
The confusing part was <one short note>.
```

If something fails, the most helpful details are:

```text
OS and architecture:
Go version:
obtcd commit:
obtcwallet commit:
Node height:
Best block hash:
Peer count:
Command:
Observed error:
Relevant logs with secrets removed:
```

Do not include seed phrases, private keys, wallet private passphrases, or RPC
passwords in your feedback.

For a reproducible bug, use:

```text
https://github.com/organicbitcoin/obtcd/issues/new?template=public_testnet_bug.md
```
