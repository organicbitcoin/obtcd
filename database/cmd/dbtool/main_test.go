// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestDBToolNetworks(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	for mask := range 16 {
		t.Run(fmt.Sprintf("%04b", mask), func(t *testing.T) {
			cfg := config{DataDir: root, DbType: "ffldb", RegressionTest: mask&1 != 0, SimNet: mask&2 != 0, TestNet3: mask&4 != 0, TestNet4: mask&8 != 0}
			params := map[int]*chaincfg.Params{0: &chaincfg.MainNetParams, 1: &chaincfg.RegressionNetParams, 2: &chaincfg.SimNetParams, 4: &chaincfg.TestNet3Params, 8: &chaincfg.TestNet4Params}[mask]
			for range 2 {
				target, err := cfg.target()
				require.Equal(t, root, cfg.DataDir)
				if params == nil {
					require.ErrorContains(t, err, "select only one")
					require.Zero(t, target)
					continue
				}
				require.NoError(t, err)
				dir := params.Name
				if mask == 4 {
					dir = "testnet"
				}
				require.Equal(t, dbTarget{net: params.Net, dbType: "ffldb", path: filepath.Join(root, dir, "blocks_ffldb")}, target)
			}
		})
	}
	require.NoDirExists(t, root)
}

type failOutput struct{ err error }

func (w failOutput) Write(p []byte) (int, error) { return 0, w.err }

// Run repeatedly in one process. A prior --bulk or --regtest must
// have no effect on a later invocation using the defaults.
func TestDBToolRun(t *testing.T) {
	root := t.TempDir()
	first, _, a, b := dbToolBlocks(t)
	input := filepath.Join(root, "input.dat")
	var out, stderr bytes.Buffer
	exec := func(want int, args ...string) string {
		t.Helper()
		out.Reset()
		stderr.Reset()
		status := run("dbtool", append([]string{"--datadir=" + root}, args...), &out, &stderr)
		require.Equal(t, want, status, "%v: %s", args, stderr.String())
		if status == 0 {
			require.Empty(t, stderr.String())
		} else {
			require.NotEmpty(t, stderr.String())
		}
		return out.String()
	}
	require.Contains(t, exec(0, "--help"), "loadheaders")
	require.Contains(t, exec(0, "insecureimport", "--help"), "WARNING")
	h := first.Hash().String()
	for _, args := range [][]string{
		nil, {"--unknown"}, {"--datadir=", "loadheaders"}, {"--dbtype=other", "loadheaders"},
		{"--testnet4", "--simnet", "fetchblock", h}, {"loadheaders", "x"},
		{"fetchblock"}, {"fetchblock", "xyz"}, {"fetchblock", strings.Repeat("1", 65)}, {"fetchblock", h, "x"},
		{"fetchblockregion"}, {"fetchblockregion", "xx", "0", "1"}, {"fetchblockregion", h, "xyz", "1"},
		{"fetchblockregion", h, "0", "xyz"}, {"fetchblockregion", h, "0", "0"}, {"fetchblockregion", h, "4294967296", "1"},
		{"fetchblockregion", h, "1", "4294967295"}, {"fetchblockregion", h, "0", "4294967296"},
		{"insecureimport", "--infile="}, {"insecureimport", "--progress=-1"}, {"insecureimport", "extra"},
		{"--simnet", "--testnet4", "insecureimport", "--infile=" + input},
	} {
		require.NotContains(t, exec(2, args...), "Loading block database")
	}
	imp := []string{"--regtest", "insecureimport", "--infile=" + input, "--progress=0"}
	exec(1, imp...)
	require.NoError(t, os.WriteFile(input, nil, 0600))
	require.Contains(t, exec(0, imp...), "0 blocks (0 imported")
	exec(1, "--regtest", "loadheaders")
	require.NoDirExists(t, filepath.Join(root, chaincfg.RegressionNetParams.Name))
	require.NoError(t, os.WriteFile(input, bytes.Join([][]byte{a, b[:5]}, nil), 0600))
	require.NotContains(t, exec(1, imp...), "Processed a total")
	require.Contains(t, exec(0, "--regtest", "loadheaders", "--bulk"), "Loaded 1")
	exec(1, "loadheaders")
	require.NoDirExists(t, filepath.Join(root, chaincfg.MainNetParams.Name))
	require.NoError(t, os.WriteFile(input, bytes.Join([][]byte{a, b}, nil), 0600))
	require.Contains(t, exec(0, imp...), "2 blocks (1 imported, 1 already known)")
	msg := exec(0, "--regtest", "loadheaders")
	require.Contains(t, msg, "Loaded 2")
	require.Contains(t, exec(0, "--regtest", "fetchblock", h), hex.EncodeToString(a[8:]))
	require.Contains(t, exec(0, "--regtest", "fetchblockregion", h, "1", "12"), hex.EncodeToString(a[9:21]))
	exec(1, "--regtest", "fetchblock", "1")
	exec(1, "--regtest", "fetchblockregion", h, "0", "5000")
	// Failure writing the requested data must also produce a nonzero exit.
	writeErr := errors.New("output closed")
	for _, args := range [][]string{{"loadheaders"}, {"fetchblock", h}, {"fetchblockregion", h, "0", "1"}, imp[1:]} {
		stderr.Reset()
		params := append([]string{"--datadir=" + root, "--regtest"}, args...)
		require.Equal(t, 1, run("dbtool", params, failOutput{writeErr}, &stderr))
		require.Contains(t, stderr.String(), writeErr.Error())
	}
	// A failed command must release the database lock.
	require.Contains(t, exec(0, "--regtest", "loadheaders", "--bulk"), "Loaded 2")
}

func TestDBToolOpenFailure(t *testing.T) {
	root := t.TempDir()
	cfg := config{DataDir: root, DbType: "ffldb", RegressionTest: true}
	target, err := cfg.target()
	require.NoError(t, err)
	file := filepath.Join(root, "regular")
	require.NoError(t, os.WriteFile(file, nil, 0600))
	invalid := target
	invalid.path = filepath.Join(file, "child")
	db, err := invalid.open(true)
	require.Error(t, err)
	require.Nil(t, db)
	db, err = target.open(true)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	// Opening a locked DB must not attempt a replacement.
	for _, create := range []bool{false, true} {
		second, err := target.open(create)
		if second != nil {
			_ = second.Close()
		}
		require.Error(t, err)
		require.Nil(t, second)
	}
	require.NoError(t, db.View(func(tx database.Tx) error {
		_, err := loadHeaders(tx, true)
		return err
	}))
}
