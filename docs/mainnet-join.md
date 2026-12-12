# OBTC Mainnet Join Runbook

> Status: technical-review draft; no public mainnet launch date is announced

This runbook describes how to start and validate an OBTC mainnet-candidate node
with the current `obtcd` codebase. It is not a production mainnet launch
guarantee. Seed replacement, public observation, and release hardening are still
active launch work.

Before using this runbook, review [OBTC Mainnet Parameters](mainnet-params.md).

## Network Baseline

| Field | Value |
|---|---|
| Network flag | `--obtcmainnet` |
| Network name | `obtcmainnet` |
| P2P port | `9527` |
| Node RPC port | `9528` |
| Bech32 HRP | `obtc` |
| Wire magic | `0x4F425443` |
| Fork height | `1000000` (provisional; may change before final activation) |
| Replay-protection height | `1000001` (currently fork + 1) |
| Expiry / REAP / commitment activation height | `1002016` (currently fork + 2016) |

The code reserves the aggregate DNS seed `seed.mainnet.organicbitcoin.org`.
The aggregate and proposed fallback names are not published bootstrap services.
Use this runbook for external connectivity once the project publishes a verified
peer list. The [seed validation task](https://github.com/organicbitcoin/obtcd/issues/3)
tracks that work.

## Preparation

Use the [build guide](engineering.md). Before any public deployment,
complete the [operator handover](mainnet-ops-runbook.md). The DNS name in
the code does not establish a working service. A published list may use
`--addpeer` for persistent connections or `--connect` for a restricted
probe. Never combine these modes. A restricted probe cannot demonstrate
automatic DNS discovery.

### Verifying the shared Bitcoin history

An empty `--obtcmainnet` data directory starts at Bitcoin genesis. An OBTC
archival peer must serve the historical blocks using the OBTC network magic.
The node checks Bitcoin mainnet difficulty, block versions and soft-fork votes
through height 1,000,000 inclusive. It uses OBTC difficulty and replay
protection from 1,000,001. The expiry index tracks inherited outputs during
sync, and expiry enforcement starts at 1,002,016.

The following regression replays the first 14,131 historical blocks from
genesis with proof-of-work and script checks enabled. It uses the fixture
shipped in this repository.

```bash
go test ./blockchain -run '^TestOBTCSharedHistory' -count=1
```

## Validate Node Health

Use the [future acceptance procedure](mainnet-ops-runbook.md#fresh-sync-evidence)
and record node, index and commitment state for the same block.
The testnet examples in the daily checklist use different ports and data.

## Seed Node Criteria

A public seed or fallback node candidate should meet the following minimum
criteria before it is listed in release material:

* TCP `9527` reachable from the public Internet.
* RPC bound to localhost or a private management interface.
* `--txindex` and `--expiryindex` enabled for observer nodes.
* Stable host identity, monitoring, log rotation, and disk alerts configured.
* At least one successful fresh-node bootstrap using the advertised peer list.
* Peer count, tip height, and expiry index state captured as release evidence.

## Security Baseline

* Do not expose RPC port `9528` publicly.
* Use strong unique RPC credentials.
* Prefer firewall rules that only expose TCP `9527`.
* Keep node logs and validation snapshots outside public web roots.
* Treat all mainnet-candidate keys, mining endpoints, and operator credentials
  as production-sensitive even before final release.

## Troubleshooting

### No Peers

* Confirm the node was started with `--obtcmainnet`.
* Confirm outbound TCP access to peer port `9527`.
* Confirm inbound TCP `9527` if this node is expected to accept peers.
* Once the project publishes a verified peer list, confirm its entries resolve
  and reach the reviewed nodes. Never substitute testnet peers.
* Use `getaddednodeinfo true` and `getpeerinfo` to inspect connection state.

### RPC Works But Expiry RPC Fails

Restart with `--expiryindex`. If the node already has chain data, use the
documented reindex procedure for rebuilding expiry index state.

### Wrong Network Or Address Prefix

Confirm the run command uses `--obtcmainnet`. Mainnet addresses use Bech32 HRP
`obtc`; testnet and regtest use different namespaces.

## Open Release Checklist

Track these items before promoting this draft to a final public join guide:

* [ ] Confirm Route 53 records for `seed.mainnet.organicbitcoin.org` and
  `seed1`/`seed2`/`seed3` fallback nodes resolve.
* [ ] Publish the initial `--addpeer` or `--connect` peer list.
* [ ] Confirm at least 3 long-lived seed/fallback nodes across independent
  regions or providers.
* [ ] Add final DNS seed and fallback-node policy to release notes.
* [ ] Capture fresh-node sync evidence from a clean data directory.
* [ ] Capture 72-hour public observation evidence.
* [ ] Add signed release artifact and checksum links when releases are cut.
* [ ] Re-run `docs/mainnet-params.md` verification commands after any parameter
  change.
