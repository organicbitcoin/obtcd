// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"flag"
	"math"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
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

func TestPreparationBudget(t *testing.T) {
	s := new(simulator) // An invalid request must return before using the RPC client.
	require.NoError(t, s.prepareUTXOs(0, 0, 0, 0))
	for _, tc := range []struct {
		target     int
		value, fee btcutil.Amount
		fanout     int
		want       string
	}{
		{-1, 1500, 1, 1, "target"},
		{1, defaultDustThreshold, 1, 1, "dust"},
		{2, math.MaxInt64, 1, 2, "target value"},
		{1, btcutil.MaxSatoshi, 0, 1, "margin"},
		{math.MaxInt, btcutil.MaxSatoshi, 1, 1, "target value"},
		{1, 1500, -1, 1, "fee rate"},
		{1, 1500, math.MaxInt64, 1, "fee rate"},
		{1, 1500, 0, -1, "fanout"},
		{math.MaxInt, 1500, 0, math.MaxInt, "fanout"},
		{1, 1500, 1, 0, "recipient"},
	} {
		require.ErrorContains(t, s.prepareUTXOs(tc.target, tc.value, tc.fee, tc.fanout), tc.want)
	}
	budget, err := preparationBudget(512, 300000, 10, 200)
	require.NoError(t, err)
	require.EqualValues(t, 512*300000+4*20000, budget)
	budget, err = preparationBudget(1, btcutil.MaxSatoshi-60000, 0, 1)
	require.NoError(t, err)
	require.EqualValues(t, btcutil.MaxSatoshi, budget)
}
