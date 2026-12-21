// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"flag"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCommandArguments(t *testing.T) {
	require.ErrorContains(t, run(nil), "missing command")
	require.ErrorContains(t, run([]string{"unknown"}), "unknown command")
	for _, name := range []string{"help", "-h", "--help"} {
		require.NoError(t, run([]string{name}))
	}
	for _, name := range []string{"newaddr", "miningaddr", "status", "prepare", "spam"} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "state.json")
			args := []string{name, "--statefile=" + file}
			err := run(append(args, "extra", "--network=obtcregtest", "--rpcpass=unparsed"))
			require.ErrorContains(t, err, "unexpected positional arguments")
			require.NotContains(t, err.Error(), "unparsed")
			require.ErrorContains(t, run(append(args, "--", "extra")), "unexpected positional arguments")
			require.ErrorContains(t, run(append(args, "--network=invalid")), "unsupported network")
			require.ErrorContains(t, run(append(args, "--no-such-option")), "flag provided")
			require.ErrorIs(t, run(append(args, "--help")), flag.ErrHelp)
			require.NoFileExists(t, file)
			require.NoFileExists(t, file+".lock")
		})
	}
}

func TestCommandAddressRouting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "addresses.json")
	args := []string{"miningaddr", "--network=obtc-regtest", "--statefile=" + path}
	require.NoError(t, run(args))
	require.NoFileExists(t, path)
	args[0] = "newaddr"
	require.NoError(t, run(args))
	state, err := readState(path)
	require.NoError(t, err)
	require.EqualValues(t, 2, state.NextIndex)
}
