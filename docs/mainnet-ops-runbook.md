# Mainnet operator handover and acceptance

[OBTC handbook](index.md) · [Candidate join requirements](mainnet-join.md) · [DNS design](mainnet-dns-seed.md)

**Planning only.** This is an unsigned checklist for a future release. The
source-review milestone did not authorize deployment. Leave unresolved
fields pending. Operators must obtain the reviewed release, peer policy and
separate authorization before any production work. Rehearse the procedures
on [testnet](../NODE_OPERATOR_RUNBOOK.md) first.

## Ownership and prerequisites

| Deliverable | Responsible role | Required verification | Handover |
|---|---|---|---|
| Release identity | Maintainer | Tag, both source commits, build toolchain, signed manifest, binary checksums and known limitations | Pending |
| Infrastructure | Operator | Independent sites, storage growth forecast, restore rehearsal, alert destination and rollback owner | Pending |
| Discovery | DNS administrator | Approved A/AAAA targets, TTL, fallback peer list, rotation and withdrawal process | Pending |
| P2P service | Seed operators | At least three long-lived peers in independent regions or providers, including archival access to shared history | Pending |
| Chain agreement | Independent observer | Cold sync, common hash, indexed tip and commitment, observation window and incident record | Pending |
| Mining | Template operator | Parent, payout, commitments, submission outcome and agreed stop conditions | Pending |
| Wallet | Wallet operator | Supported signing paths, recovery drill, limits and remaining gaps | Pending |

Keep actual IP allocations, access details and private contact data in a
restricted operations record. Publish only verified public endpoints.
Record who accepts each role, when and for which revision.

## Deployment and service boundary

Follow the [host, backup, monitoring and rollback procedure](../NODE_OPERATOR_RUNBOOK.md)
with a separately reviewed candidate configuration. Never reuse test data,
keys, ports or service units. Verify the [network identity](mainnet-params.md),
`--obtcmainnet` selection, a dedicated writable home and volumes, and an
authenticated private RPC endpoint. The only public node port is P2P
`9527/tcp`. Keep `9528/tcp`, dashboards, wallet and mining interfaces private.
Use `--expiryindex` and `--txindex` on an unpruned observer.

Validate a new peer in isolation before advertising it. Check its version,
history availability, clock, resource headroom, tip, index and restart.
During replacement, introduce one healthy peer, confirm discovery and
traffic, then withdraw the previous address. Allow for DNS caching. Preserve
a working bootstrap path across every change. Remove a failing address
promptly and retest discovery separately from explicit peers.

## Fresh sync evidence

A fresh probe has an empty data directory and no cached peers. Verify the
approved discovery path from an independent site. For the DNS check, do
not preconfigure peers. For the fallback test, use only verified endpoints
and record the mode. Confirm that at least one OBTC peer can actually serve
the required history. Capture UTC times for startup, first peer, header
catch-up and complete block validation. Record the common height and hash,
index tip, root, warnings, elapsed time and storage growth. Do not count
a restored snapshot or an accelerated rehearsal as a fresh sync.

## 72h Observation Template

Record one row at start and then at least every 12 hours.

| Time UTC | Node | Height | Best hash | Peers | Mempool tx | Chain tips | Expiry index | CPU/RAM/disk | Notes |
|---|---|---:|---|---:|---:|---|---|---|---|
| T+0h | seed-1 |  |  |  |  |  |  |  |  |
| T+12h | seed-1 |  |  |  |  |  |  |  |  |
| T+24h | seed-1 |  |  |  |  |  |  |  |  |
| T+36h | seed-1 |  |  |  |  |  |  |  |  |
| T+48h | seed-1 |  |  |  |  |  |  |  |  |
| T+60h | seed-1 |  |  |  |  |  |  |  |  |
| T+72h | seed-1 |  |  |  |  |  |  |  |  |

For pre-activation periods, REAP production and backlog metrics are
`N/A (pre-activation)` unless the chain has reached the expiry / REAP /
commitment activation height `1002016`.

Compare at least two independently operated nodes at matching heights.
Record each build change, restart, gap, incident and resolution. A collection
gap needs an explanation and replacement observation time. For a schedule
preview only, run `scripts/phase6/collect_72h_observation.sh --plan`. This
does not collect evidence. Keep raw samples private and redact shared reports.

## After handover

Use the [daily checks](../NODE_OPERATOR_RUNBOOK.md#daily-checks),
[incident process](../NODE_OPERATOR_RUNBOOK.md#incident-handover) and
[rolling upgrade procedure](../NODE_OPERATOR_RUNBOOK.md#rolling-upgrade-and-rollback)
with the approved service names and endpoints. Repeat the common-height
comparison before and after each change. Hand over the last healthy sample,
outstanding incidents and next review time at each shift.

## Go / No-Go

No-Go conditions:

* fresh sync cannot connect using the published bootstrap policy;
* seed nodes disagree on best hash at the same height;
* unexplained reorg depth is greater than 1;
* RPC is reachable from the public Internet unintentionally;
* node data corruption or expiry index rebuild failures are unexplained;
* release docs still contain placeholder peer policy or stale parameters.

Allowed limitations for a first candidate:

* DNS seed may be `N/A` if explicit peer bootstrap is published and tested;
* external miner validation may be pending if release notes say so;
* wallet funded renewal evidence may be pending if wallet claims remain limited.
