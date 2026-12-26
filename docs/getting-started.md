# Getting Started

Build `obtcd` from this repository.  The executable is still named `btcd`, but
OBTC networks are selected explicitly with `--obtcmainnet`, `--obtctestnet`, or
`--obtcregtest`.

For a first contribution with no peers or wallet, use the
[local contributor quickstart](contributing/QUICKSTART.md). The startup section
below is an optional network test, not a prerequisite for building or testing.

## Requirements

[Go](https://go.dev/doc/install) 1.24.0 or newer for `obtcd`, matching
`obtcd/go.mod`. If you also build the sibling `obtcwallet` repository, use Go
1.24.6 or newer to match `obtcwallet/go.mod`.

## Build From Source

* Install Go according to the [installation instructions](https://go.dev/doc/install).
* Ensure Go was installed properly and is a supported version:

```bash
go version
go env GOROOT GOPATH
```

* Clone and build:

```bash
git clone https://github.com/organicbitcoin/obtcd.git
cd obtcd
go build ./...
go build -o ./btcd .
go build -o ./btcctl ./cmd/btcctl
```

To install into your Go binary directory instead of keeping local build
artifacts:

```bash
go install -v . ./cmd/...
```

## Startup

Run `./btcd --version` or `./btcd --debuglevel=show` to check the build
and list logging subsystems without creating a node home. When using
`--configfile`, point it at a readable file. If the file is absent, the
node tries to create it from the bundled sample. Startup stops if the
selected file still cannot be read, even when its path matches the default.
On a fresh installation without the sample, `btcd.conf` is optional when
you omit `--configfile` and its short form `-C`.

First-run configuration creation uses a hard link in the configuration
directory to publish the complete file without replacing an existing one.
On a filesystem without hard links, prepare the configuration file before
starting the node or `btcctl`.

Choose a [local regtest lab](../RUN_LOCAL_DEMO.md) or
[public testnet configuration](testnet-join.md). The testnet guide includes
explicit peers and [node troubleshooting](testnet-join.md#node-troubleshooting). Use the [OBTC handbook](index.md) for wallet pairing, service
maintenance and incident response.
