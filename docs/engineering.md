# Building, tracing and testing OBTC

[OBTC handbook](index.md) · [Contributor quickstart](contributing/QUICKSTART.md) · [Test vectors](../REVIEW_TEST_VECTORS.md)

## Build both programs

Install Git, [Go](https://go.dev/doc/install), Python 3 and curl. Use Go
1.24.6 or newer for the pair. Check each `go.mod` when working at a different
revision. Clone into **sibling** directories under an empty workspace. The
wallet resolves the node module through `../obtcd`.

```bash
git clone https://github.com/organicbitcoin/obtcd.git
git clone https://github.com/organicbitcoin/obtcwallet.git
cd obtcd
go version
git rev-parse HEAD
git -C ../obtcwallet rev-parse HEAD
git status --short
git -C ../obtcwallet status --short
(cd ../obtcwallet && go list -m -f '{{.Dir}}' github.com/btcsuite/btcd)
go build -o ./btcd .
go build -o ./btcctl ./cmd/btcctl
go build -o ./obtc-status ./cmd/obtc-status
(cd ../obtcwallet && go build -o ./btcwallet . && go build -o ./renewall ./cmd/renewall)
```

Check the resolved path points to the intended checkout. Record both SHAs,
local changes, Go version and platform. For a repeat run check out the same
two revisions **before** building. These commands do not start a node.
A first build may download dependencies.

## Follow one confirmed output

| Question | Read and compare |
|---|---|
| Which rules apply at this height? | [Network selection and activation](../chaincfg/params_obtc.go), [difficulty](../blockchain/difficulty.go) and [shared-history tests](../blockchain/obtc_shared_history_test.go). Distinguish the parent height from the candidate block. |
| Where is the output indexed? | [Expiry index](../blockchain/expiryindex/expiryindex.go) and [accumulator](../blockchain/expiryindex/accumulator.go). Follow connect, disconnect and [rebuild checks](../blockchain/expiryindex/reorg_safety_test.go). |
| Can the wallet renew it? | [Wallet expiry calculation](https://github.com/organicbitcoin/obtcwallet/blob/master/wallet/expiry.go), [legacy RPC](https://github.com/organicbitcoin/obtcwallet/blob/master/rpc/legacyrpc/obtc_methods.go) and [batch selection](https://github.com/organicbitcoin/obtcwallet/blob/master/cmd/renewall/main.go). Compare the next possible confirmation with the effective expiry. |
| What if it expires? | [Selection](../mining/reap/selector.go), [weight budget](../mining/reap/budget.go) and [template integration](../mining/template_reap.go). The read-only [RPC view](reference/json-rpc-api.md#obtc-node-methods) is a preview. |
| What must every node verify? | [Block checks](../blockchain/validate.go), [REAP rules](../blockchain/validation_reap.go) and [commitments](../blockchain/expiryindex/commitment.go). Trace coinbase fees separately from refunds. |

## Run targeted checks

From the node checkout use the tests below before starting a lab. Retain the
exact invocation, test names, exit status, duration and any skips. A package
with no matching tests gives no evidence about the named behavior.

```bash
go test ./chaincfg ./wire -count=1
go test ./blockchain -run 'TestOBTCSharedHistory|TestOBTCFork|TestCheckReapGlobalPrefix' -count=1
go test ./blockchain ./blockchain/expiryindex -run BIP30 -count=1
go test ./blockchain/expiryindex -run 'Reorg|Rebuild|Commitment|Scan' -count=1
go test ./mining ./mining/reap ./mempool -run 'REAP|Reap|Template|Budget' -count=1
go test . -run 'ListExpiring|GetExpiry|GetReapPlan|PreviewREAP' -count=1
(cd ../obtcwallet && go test ./wallet ./rpc/legacyrpc ./rpc/rpcserver ./cmd/renewall -count=1)
python3 scripts/check_doc_links.py
python3 scripts/check_obtc_parameters.py
python3 -m unittest discover -s scripts -p '*parameter*test*.py'
```

The shared-history fixture covers the first 14,131 blocks. Separate BIP30
fixtures cover the coinbase overwrites at blocks 91842 and 91880. They reuse
outpoints from blocks 91812 and 91722 respectively. The node processes all
four blocks. For each [exact historical match](../blockchain/bip30.go), the
[expiry index](../blockchain/expiryindex/bip30.go) removes the old MuHash
contribution before adding the replacement. The replacement remains live.
Compare the resulting root with a rebuild at the same tip.

These fixtures do not establish a successful full sync. Review missing optional
repositories in the parameter report. For broader coverage see
[consensus tests](../CONSENSUS_TEST_COVERAGE.md)
and [wallet tests](https://github.com/organicbitcoin/obtcwallet/blob/master/WALLET_LIFECYCLE_TESTS.md).
Root-module tests do not automatically traverse nested Go modules.
See the [operator validation guide](../scripts/validation/README.md) for
the separate expiry and replay tests. The [status dashboard guide](../cmd/obtc-status/README.md)
explains the health endpoints and how to verify them with a temporary node.

### Regression and performance review

1. Reproduce the symptom with small synthetic inputs. Include a boundary case,
   a control case and an interrupted or repeated operation. Run against both
   revisions with the same toolchain and fixture.
2. Repeat affected tests with `-race` where supported. Compare ordered outputs,
   pagination cursors, fees, refunds, errors and roots at a matching tip.
3. For performance, compare multiple samples on the same host without race
   instrumentation. Record workload size, cache state, time, bytes and
   allocations per operation. Separate a first database migration from warm
   queries. Do not extrapolate a fixture run to mainnet capacity.

```bash
go test -race ./blockchain/expiryindex -run 'Reorg|Rebuild' -count=1
go test . -run '^$' -bench '^BenchmarkOBTCPreviewRPC$' -benchmem -count=5
```

For an interactive check, use the [local regtest lab](../RUN_LOCAL_DEMO.md).
Keep test data separate from user data. Compare a preview against its actual
parent and block before reporting a difference. Follow the [security
policy](../SECURITY.md) for sensitive findings.
