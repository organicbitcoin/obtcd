# OBTCD

[![Build Status](https://github.com/organicbitcoin/obtcd/workflows/Build%20and%20Test/badge.svg)](https://github.com/organicbitcoin/obtcd/actions)
[![ISC License](https://img.shields.io/badge/license-ISC-blue.svg)](http://copyfree.org)
[![Documentation](https://img.shields.io/badge/docs-reference-blue.svg)](docs/index.md)

[**What is OBTC?**](https://www.organicbitcoin.org/) · [Project status](https://www.organicbitcoin.org/mainnet-candidate.html) · [**Get involved**](https://www.organicbitcoin.org/get-involved.html)

**Organic Bitcoin (OBTC) is an independent experiment.** It asks what
happens when a payment expires unless its holder spends or renews it.
Bitcoin itself is unchanged.

This repository contains the OBTC full node. Start with the
[node and wallet handbook](docs/index.md) for setup or the
[security policy](SECURITY.md) for sensitive reports.

## OBTC in one minute

Bitcoin represents wallet value as unspent transaction outputs (UTXOs):
individual pieces of value that remain spendable until used. OBTC tests a
deliberately controversial alternative—giving each output a long lifecycle.
An output's age only measures when it was created onchain; it does **not** show
that its keys are lost or that its value has been abandoned.

Under the current candidate design:

1. The proposed mainnet window for a new output is `362,880` blocks, about
   6.9 years at ten minutes per block. Test networks use shorter windows.
2. Before expiry, its holder can spend it normally or renew it into a fresh
   output.
3. After expiry, ordinary spending is rejected. The output becomes eligible
   for deterministic processing called **REAP** (Reclaim Expired Assets
   Protocol).
4. For an output of at least 720 satoshis, 30% goes to the proof-of-work
   security budget, rounded down to whole satoshis. The rest returns to the
   original locking script. Smaller positive outputs go entirely to that budget.

REAP ordering and limits are consensus rules verified by full nodes; miners do
not choose arbitrary expired outputs. The experiment tests whether this makes
long-lived UTXO state and security funding easier to reason about. Its cost is
equally explicit: holders inherit a maintenance obligation and an expiry risk.
That tradeoff is the question OBTC exists to test, not a settled claim.

## Run it locally

Follow the [first local check](docs/contributing/QUICKSTART.md) to build
and test the node without a wallet, coins or peers. You need Git and Go
1.24.0 or newer.

For a node without coins, follow the [testnet setup guide](docs/testnet-join.md).
Transfers require an invitation. Testnet coins have no real-world value.

## Current status and boundaries

`obtcd` is the OBTC node implementation, derived from
[btcsuite/btcd](https://github.com/btcsuite/btcd). The code and public testnet
are open for technical review. The closed `mainnet-candidate-2026-07` milestone
and published prereleases are historical review artifacts. The project has
announced no public mainnet launch date.

- This is experimental testnet / mainnet-candidate review software, not a
  production financial system or a Bitcoin consensus change proposal.
- The fork height, activation height, and other candidate parameters remain
  provisional until final release artifacts are published.
- OBTC is not an investment project, an adoption request, or a promise of
  miner income.
- Do not import Bitcoin private keys, seed phrases, or wallet files into review
  software.
- The companion wallet implementation is
  [organicbitcoin/obtcwallet](https://github.com/organicbitcoin/obtcwallet).

Useful places to continue:

- **New to the idea:** [plain-language overview](https://www.organicbitcoin.org/overview.html)
- **Technical reviewer:** [external review packet](EXTERNAL_REVIEW_PACKET.md)
  and [reviewer primer](OBTC_REVIEWER_PRIMER.md)
- **Protocol tests:** [review test vectors](REVIEW_TEST_VECTORS.md) and
  [fixture vectors](REVIEW_FIXTURE_VECTORS.md)
- **Known risks:** [known limitations](KNOWN_LIMITATIONS.md) and
  [security review checklist](SECURITY_REVIEW_CHECKLIST.md)
- **Node or wallet operator:** [node runbook](NODE_OPERATOR_RUNBOOK.md),
  [regtest RPC examples](NODE_OPERATOR_RUNBOOK.md#reproduce-an-expiry-and-reap-sample)
  and [wallet runbook](WALLET_OPERATOR_RUNBOOK.md)
- **Mining reviewer:** [mining review checklist](docs/mining-review-checklist.md)

## What is implemented

- OBTC mainnet, testnet, and regtest network parameters.
- Network isolation through distinct magic values, ports, and address prefixes.
- Bitcoin shared-history fork parameters.
- ExpiryIndex state and scan RPC support.
- Expiry commitment support in coinbase data.
- REAP candidate selection, transaction validation, and mining template paths.
- Replay protection and OBTC-specific consensus/policy tests.
- `--reindex-expiry` for rebuilding persisted ExpiryIndex state.
- `obtc-status`, a read-only node status page for operators.
- Devnet traffic simulation and validation scripts.

## Network parameters

Current implementation values are defined in `chaincfg/params_obtc.go`.
The dedicated mainnet checklist is maintained in
[`docs/mainnet-params.md`](docs/mainnet-params.md).
The mainnet-candidate join draft is maintained in
[`docs/mainnet-join.md`](docs/mainnet-join.md).

| Parameter | Mainnet | Testnet | Regtest |
| --- | --- | --- | --- |
| Network magic | `0x4F425443` | `0x4F544553` | `0x4F524547` |
| P2P port | `9527` | `19527` | `29527` |
| RPC port | `9528` | `19528` | `29528` |
| Fork height | `1000000`* | `0`** | `100` |
| Bech32 HRP | `obtc` | `obtct` | `obtcrt` |
| P2PKH prefix | `0x47` | `0x71` | `0x72` |
| P2SH prefix | `0x32` | `0xD1` | `0xD2` |
| BIP44 coin type | `20260` | `20261` | `20262` |

* Mainnet fork height is provisional and may change before final
  mainnet-candidate release artifacts are published. Current mainnet
  replay-protection height is `1000001` (fork + 1). Current expiry / REAP /
  commitment activation height is `1002016` (fork + 2016).

** Testnet fork height `0` is intentional. The public OBTC testnet is an
   independent accelerated test chain, so its fork/activation values are not
   Bitcoin mainnet-derived.

## Requirements

- Go 1.24.0 or newer
- Git

The Go module path remains `github.com/btcsuite/btcd`; binary names retain
`btcd` and `btcctl`. The optional wallet has its own Go requirement. See the
[verification record](docs/contributor-readiness-verification.md) for tested
versions, commands, and limitations.

## Build

```bash
git clone https://github.com/organicbitcoin/obtcd.git
cd obtcd

go build -o ./btcd .
go build -o ./btcctl ./cmd/btcctl
go build -o ./obtc-status ./cmd/obtc-status
```

## Test

```bash
go test ./...
```

Focused OBTC checks:

```bash
go test ./chaincfg ./wire -count=1
go test ./mempool -run 'REAP|RejectREAPSystemTxFromMempool' -count=1
go test ./mining -run 'REAP|Accounting|Witness' -count=1
```

## Public testnet entry

Use the [testnet setup guide](docs/testnet-join.md) for the node
configuration, peer names and ports. Keep RPC on loopback. Syncing a
node requires no test coins.

For a transfer and renewal, arrange coins with the inviting operator
before starting the [node and wallet exercise](docs/limited-public-testnet-user-test.md).
There is no public faucet or open test coin request queue.

## Documentation

Start with the [OBTC handbook](docs/index.md) for the node and wallet,
including [engineering and tests](docs/engineering.md), [service maintenance](NODE_OPERATOR_RUNBOOK.md),
[wallet recovery](WALLET_OPERATOR_RUNBOOK.md#backup-and-restore) and
[future operator handover](docs/mainnet-ops-runbook.md).

For an optional isolated two-node devnet demo and additional scenarios:

```bash
./scripts/devnet-up.sh start
./scripts/devnet-up.sh demo
./scripts/devnet-up.sh scenario feemarket
./scripts/devnet-up.sh scenario conflict
./scripts/devnet-up.sh scenario multisource
./scripts/devnet-up.sh stop
```

## Issues

For node operation, DNS or sponsorship, start with
[Get involved](https://www.organicbitcoin.org/get-involved.html).
Use the [node issue chooser](https://github.com/organicbitcoin/obtcd/issues/new/choose)
for non-sensitive reports or invited testnet follow-up.

Read [the security policy](SECURITY.md) for private reporting and
[the change guidelines](CONTRIBUTING.md) for proposed changes.

## Upstream attribution

`obtcd` is derived from [btcsuite/btcd](https://github.com/btcsuite/btcd). The
upstream project's networking, wallet-adjacent RPC foundations, database
interfaces, and consensus architecture remain visible throughout this
repository. OBTC-specific changes are layered on top for lifecycle rules,
expiry/reclaim validation, network isolation, and launch tooling.

## License

OBTCD is licensed under the [copyfree](http://copyfree.org) ISC License.
