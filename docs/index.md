# OBTC documentation

[**What is OBTC?**](https://www.organicbitcoin.org/) · [Project status](https://www.organicbitcoin.org/mainnet-candidate.html) · [**Get involved**](https://www.organicbitcoin.org/get-involved.html)

Start here for both the node and the [wallet](https://github.com/organicbitcoin/obtcwallet).
This guide follows the source revision you are reading. For a reproducible
run, record the commit of **each** repository and open these pages at those
commits. A document on `master` can describe features absent from a release.

**Scope.** Use disposable keys on local regtest or public testnet. The
[MC1 decision](../MAINNET_CANDIDATE_GO_NO_GO.md) covered source review.
The [candidate limitations](../KNOWN_LIMITATIONS.md) still matter. A passing
test or local build does not authorize public mainnet operation or custody.

## Choose a task

| Goal | Start here | What to check |
|---|---|---|
| Verify a change without running a node | [Build and test](engineering.md) | Match both revisions and run the relevant regression tests. |
| See the lifecycle in one local session | [Regtest lab](../RUN_LOCAL_DEMO.md) and [block inspection](../REGTEST_EXPIRY_REAP_DEMO.md) | Follow an output into the expiry queue and compare the plan with the next block. |
| Try an end-to-end transfer and renewal | [Public testnet exercise](limited-public-testnet-user-test.md) | Arrange test coins with the inviting operator first. Verify one confirmation and find the replacement output. |
| Deploy and maintain a test node | [Node operations](../NODE_OPERATOR_RUNBOOK.md) and [testnet peers](testnet-join.md) | Sync without test coins. Check service isolation, recovery and rollback. |
| Evaluate a pinned test snapshot | [Experimental bootstrap](../cmd/obtc-snapshot/README.md) | Verify a trusted checkpoint and recover a disposable test node. |
| Evaluate shared UTXO storage | [Shared test database](../internal/sharedutxo/README.md) | Compare a fresh test node with the native store, including mining, rollback and disk use. |
| Maintain a test wallet | [Wallet operations](../WALLET_OPERATOR_RUNBOOK.md) | Inspect expiry, preview a batch, restore a backup and reconcile transactions. |
| Review mining software | [Miner operations](../MINER_OPERATOR_REAP_NOTES.md) and [template review](mining-review-checklist.md) | Verify the parent, coinbase, commitments, prefix and fees. |
| Triage an incident | [Symptom guide](../TROUBLESHOOTING.md) and [reporting policy](../SECURITY.md) | Pause dependent work, preserve evidence and redact secrets. |
| Plan a future handover | [Candidate requirements](mainnet-join.md), [DNS design](mainnet-dns-seed.md) and [operator acceptance](mainnet-ops-runbook.md) | Identify pending peer, storage, observation and release decisions. |

## Network and tool names

The repositories are `obtcd` and `obtcwallet`. Their default builds here
produce `btcd`, `btcctl`, `btcwallet` and `renewall`. Pass an explicit
OBTC network flag. Keep the node, wallet and each network in separate
directories. Only P2P belongs on a public interface.

| Context | Network flag | Node P2P | Node RPC | Wallet JSON-RPC | Agent gRPC example |
|---|---|---:|---:|---:|---:|
| Disposable local lab | `--obtcregtest` | 29527 | 29528 | 29554 | 29556 |
| Public test coins | `--obtctestnet` | 19527 | 19528 | 19554 | 19556 |
| Candidate design only | `--obtcmainnet` | 9527 | 9528 | 9554 | Unassigned here |

The last column is an explicit listener choice. `renewall` talks to the
wallet agent, not the node. See [network parameters](network-parameters.md),
[candidate parameters](mainnet-params.md) and the [wallet boundary](reference/wallet.md).

## Technical reference

- [Read the code and select tests](engineering.md) · [Test vectors](../REVIEW_TEST_VECTORS.md) · [Fixtures](../REVIEW_FIXTURE_VECTORS.md) · [Test coverage](../CONSENSUS_TEST_COVERAGE.md)
- [Contributor quickstart](contributing/QUICKSTART.md) · [Build requirements](getting-started.md) · [Contributing](../CONTRIBUTING.md) · [Developer resources](development/developer-resources.md)
- [Configuration](reference/configuration.md) · [JSON-RPC](reference/json-rpc-api.md) · [btcctl](reference/controlling.md) · [Mining](reference/mining.md) · [Tor](reference/tor.md) · [Docker](reference/docker.md) · [Update](reference/update.md)
- [Code review guidelines](development/code-contribution-guidelines.md) · [Formatting](development/code-formatting-rules.md) · [Contact](development/contact.md) · [Upstream history](heritage/btcd-notes.md)

## Review and release records

- [Reviewer quickstart](reviewer-quickstart.md) · [External review packet](../EXTERNAL_REVIEW_PACKET.md) · [Security checklist](../SECURITY_REVIEW_CHECKLIST.md)
- [MC1 release notes](../MAINNET_CANDIDATE_RELEASE_NOTES.md) · [Test report](../MAINNET_CANDIDATE_TEST_REPORT.md) · [RC entry criteria](../MAINNET_RC_ENTRY_CRITERIA.md)
- [June 2026 audit](heritage/BASELINE_AUDIT.md) records the historical state. Use current code, runbooks and tests for new work.

Documentation follows the repository [license](../LICENSE).
