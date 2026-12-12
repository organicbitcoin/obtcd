# OBTC Mainnet Parameters

This page records the current `ObtcMainNetParams` values used by `obtcd`.
The code remains the source of truth; this document is an operator and review
checklist for the mainnet-candidate branch.

Source files:

* `chaincfg/params_obtc.go`
* `wire/protocol.go`
* `params.go`
* `cmd/btcctl/config.go`
* companion wallet reference: `obtcwallet/netparams/params.go`

## Network Identity

| Field | Value |
|---|---|
| Chaincfg name | `obtcmainnet` |
| CLI flag | `--obtcmainnet` |
| Wire magic | `0x4F425443` |
| P2P port | `9527` |
| Node RPC port | `9528` |
| Default `btcctl` RPC server | `127.0.0.1:9528` |
| Companion wallet RPC client port | `9528` |
| Companion wallet RPC server port | `9554` |
| Segwit Bech32 HRP | `obtc` |
| DNS seed | `seed.mainnet.organicbitcoin.org` |

The seed name is reserved in code but does not currently resolve to a public
bootstrap service. See the [seed design](mainnet-dns-seed.md) and the
[provisioning task](https://github.com/organicbitcoin/obtcd/issues/2).
It must resolve to reviewed, live TCP `9527` nodes before any seed-backed public
operating network or production launch claim.

## Address And Key Namespaces

| Namespace | Value |
|---|---|
| P2PKH `PubKeyHashAddrID` | `0x47` |
| P2SH `ScriptHashAddrID` | `0x32` |
| WIF `PrivateKeyID` | `0x9A` |
| Witness pubkey hash `WitnessPubKeyHashAddrID` | `0x2A` |
| Witness script hash `WitnessScriptHashAddrID` | `0x2B` |
| HD private key version | `0B47B01E` |
| HD public key version | `0B47B5D4` |
| BIP44 coin type | `20260` |

These values intentionally avoid Bitcoin mainnet, Bitcoin testnet, and OBTC
test/regtest namespaces.

## Consensus Baseline

| Field | Value |
|---|---|
| Genesis block/hash | Bitcoin mainnet genesis |
| Proof-of-work limit bits | `0x1d00ffff` |
| Retargeting | enabled |
| BIP94 enforcement | enabled |
| BIP34 height | `1` |
| BIP65 height | `1` |
| BIP66 height | `1` |
| Coinbase maturity | `100` blocks |
| Subsidy reduction interval | `210000` blocks |
| Target timespan | `14 days` |
| Target block interval | `10 minutes` |
| Retarget adjustment factor | `4` |
| Minimum difficulty reduction | disabled |
| Local mining support | enabled |
| Checkpoints | none |
| Relay non-standard transactions | disabled |

Version-bits deployments:

| Deployment | Mainnet setting |
|---|---|
| CSV | always active from height `1` |
| Segwit | always active from height `1` |
| Taproot | always active from height `1` |
| Miner confirmation window | `2016` blocks |
| Rule change activation threshold | `1916` blocks |

### Difficulty transition

At height 1,000,001 the node resets the required bits to `0x1d00ffff`.
Subsequent blocks through 1,002,016 use ASERT with a one-hour half-life,
anchored at the first independent block. Starting at 1,002,017 the anchor
moves to 1,002,016 and the half-life is 48 hours. See [the parameters](../chaincfg/params_obtc.go)
and [difficulty calculation](../blockchain/difficulty.go). This describes
the implementation and does not announce a network launch.

## OBTC Fork And Expiry Parameters

| Field | Value |
|---|---|
| OBTC mainnet fork height | `1000000` (provisional; may change before final activation) |
| First independent OBTC block height | `1000001` |
| Replay protection height | `1000001` |
| Expiry / REAP / commitment activation height | `1002016` (derived from the provisional fork height) |
| Expiry index start scan height | `0` |
| Expiry enforcement height | `1002016` |
| REAP consensus height | `1002016` |
| Expiry commitment mandatory height | `1002016` |
| Expiry window | `362880` blocks |
| Expiry scan list batch limit | `10000` |
| REAP max inputs | `256` |
| REAP max refundless dust inputs | `1024` |
| REAP max weight (`ReapMaxWeight`) | `400,000` |
| REAP tax | `30 / 100` |
| REAP dust threshold | `720` satoshis |

`400,000 WU` is the current candidate consensus ceiling in
`chaincfg/params_obtc.go`. The planner in `mining/reap/params.go` takes its
weight budget from that value. There is no separate `200,000 WU` soft mainnet
default. Some historical experiments also use `400,000 WU`. That numerical
overlap does not turn historical benchmark results into evidence about the
current network or release readiness.

The OBTC mainnet fork height is a provisional mainnet-candidate planning value.
It may change before final release artifacts are cut.

The current mainnet replay-protection height is derived as:

`ObtcMainNetForkHeight + 1`

The current expiry / REAP / commitment activation height is derived as:

`ObtcMainNetForkHeight + 2016`

With the current candidate fork height, this gives `1002016`.

Replay protection is intentionally earlier than expiry / REAP / commitment
activation. It starts at `ObtcMainNetForkHeight + 1` so the first independent
OBTC block requires OBTC replay-protected signatures.

## Operational Notes

* Keep P2P on `9527`.
* Bind RPC to a private interface, normally `127.0.0.1:9528`.
* Treat unresolved DNS seed records as a blocker for seed-backed public
  operation, not for source-only MC1 external technical review.
* Use explicit `--addpeer` or `--connect` entries for the individual fallback
  seed nodes until aggregate seed discovery is verified.
* Keep this document synchronized when changing `ObtcMainNetParams`, wire
  magic, default RPC ports, wallet net parameters, or OBTC expiry parameters.

## Verification Commands

```bash
rg -n "ObtcMainNetParams|ObtcMainNet|9527|9528|seed.mainnet.organicbitcoin.org|HDCoinType|PrivateKeyID" \
  chaincfg wire params.go cmd

go test ./chaincfg ./wire ./cmd/btcctl ./cmd/obtc-status
```
