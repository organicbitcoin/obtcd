# obtc-fork-rehearsal

Private rehearsal tool for validating OBTC H+1 header rules against a synced BTC
mainnet database at a chosen fork anchor.

This tool is for rehearsal only. It does not publish or modify chain state.

```bash
go build -o ./obtc-fork-rehearsal ./cmd/obtc-fork-rehearsal

./obtc-fork-rehearsal \
  --network=obtcmainnet72h \
  --dbpath=/var/lib/obtcd/mainnet/blocks_ffldb \
  --dbnet=mainnet \
  --fork-height=<btc_anchor_height> \
  --fork-hash=<btc_anchor_hash> \
  --blocks=48 \
  --out=/mnt/obtc-rehearsal/fork-rehearsal-<height>.json
```

## Checks

- Local BTC DB hash at `--fork-height` must exactly match `--fork-hash`.
- H+1 difficulty must reset to `0x1d00ffff`.
- A BTC-style H+1 header that keeps BTC difficulty bits is rejected.
- The tool simulates the requested number of post-fork OBTC headers using
  ForkDAA bootstrap and normal ASERT parameters.

Use this with a cleanly stopped BTC node for the most deterministic DB view.

A run requires a simulated tip and bootstrap interval within signed 32-bit
chain heights. Each timestamp must fit in the unsigned 32-bit header field.
The report records the difficulty calculated for H+1. The control header
must fail specifically with `ErrUnexpectedDifficulty`. When the source
anchor already has the reset bits, use `--btc-next-bits` to provide a
different control value.

The source database closes after the anchor check. The simulation uses
fixed block spacing and looks up the ASERT anchors in memory. The default
`obtcmainnet72h` profile requires its configured fork height. Use
`--network=obtcmainnet` to rehearse a custom height.

Keep `--out` outside the database in an existing directory. The tool
publishes the JSON file with a same-directory rename and writes the same
JSON to stdout. Check the exit status for either kind of write failure.
