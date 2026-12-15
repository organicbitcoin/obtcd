# Mining

Start with the [OBTC miner operator guide](../../MINER_OPERATOR_REAP_NOTES.md)
for REAP selection, custom coinbases, template validation and handover.
See the [node RPC reference](json-rpc-api.md#obtc-node-methods) for the
related calls.

## Preparing the node

- Use an isolated `--obtcregtest` node for local checks. A standalone regtest
  node can serve `getblocktemplate` without any peers.
- Use an authenticated, private RPC connection. Keep TLS certificate
  verification enabled and configure the client to trust the node's
  certificate. The limited RPC user cannot call `getblocktemplate`.
- For `coinbasetxn` configure at least one `--miningaddr` for the selected
  network. For `coinbasevalue`, follow the
  [custom coinbase instructions](../../MINER_OPERATOR_REAP_NOTES.md#building-a-custom-coinbase).
- Set `--expiryindex` for REAP selection and index monitoring. The node still
  supplies and verifies required expiry commitments when this flag is absent.

## Checking templates

Request each capability separately. Check that the previous block hash and
height match the work you intend to build. Submit the final serialization in
`proposal` mode to check your coinbase and selected transactions. With a
different parent, refresh the work and repeat the check.

See the [mining review checklist](../mining-review-checklist.md) for additional
tests before operating a pool.
