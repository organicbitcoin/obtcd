# AGENTS.md

This document describes the recommended directory structure and module
boundaries for the OBTC repository.

## Structure Overview

```
obtcd/ (repo root)
  blockchain/
    expiryindex/       # Index storage, scans and commitment snapshots
    validation_reap.go # REAP consensus validation
  chaincfg/
    params_obtc.go     # OBTC network parameters
  mining/
    reap/              # Selector and blueprint construction
    template_reap.go   # Template integration
  mempool/
    policy.go          # Transaction policy
  rpcserver.go         # Node RPC handlers
  cmd/
    btcctl/            # RPC client
    devnetsim/         # Local simulation tools
    obtc-status/       # Read-only status page
  scripts/
    devnet-up.sh       # Devnet bootstrap
    validation/        # Validation scripts and tools
    phase6/            # Operator tooling
  docs/
    index.md
    getting-started.md
    testnet-join.md
    network-parameters.md
    reference/
    development/
    heritage/
```

## Notes

- The layout above is a recommended placement guide.
- If the live repository layout differs, treat the repository state as the source of truth and update this file when needed.
- Keep new modules grouped by responsibility instead of adding unrelated files at the repository root.
- Keep internal planning, roadmap, and draft strategy documents outside this public node repository.

## Interaction Constraints

- Match the user's language for interactive discussion.
- Use English for commit messages.
- Do not use `--no-verify` to bypass `pre-commit` or `pre-push`.
- If a hook fails, fix the issue or report the blocker instead of bypassing validation.
