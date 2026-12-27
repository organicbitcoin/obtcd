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

Keep the full checkout, including the `btcutil` directory. The node and
the replay tools use the block and transaction caches from that directory
even with `GOWORK=off`. Go resolves replacements in the main module only.
Another repository importing the node as a dependency must check its
own module selection. Run `make check-btcutil` here to test both the
node and the replay tools against their selected implementations.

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

When a service starts the node by name through `PATH`, the node looks
for `sample-btcd.conf` beside the installed executable. When you
provide the executable path, the node looks in the directory you
specified. For example, `./bin/btcd` looks in `./bin`. To select an
existing service configuration, pass its path to `--configfile`.

The node and `btcctl` use a hard link to publish a complete first-run
configuration without overwriting an existing file. If the filesystem
does not support hard links, prepare the file before starting the program.

Keep logs and profiles outside the block database directory. Use separate
files for the configuration and the peer snapshot (`peers.json`). If the
node reports a path conflict, correct the paths before retrying startup.
The legacy Bitcoin `--regtest` mode resets its block database on startup.
Keep the configuration and any links to it outside that directory.
OBTC's `--obtcregtest` keeps its database across restarts.

Choose a [local regtest lab](../RUN_LOCAL_DEMO.md) or
[public testnet configuration](testnet-join.md). The testnet guide includes
explicit peers and [node troubleshooting](testnet-join.md#node-troubleshooting). Use the [OBTC handbook](index.md) for wallet pairing, service
maintenance and incident response.
