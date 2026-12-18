// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"context"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// Exercise the actual command, including exit status, without building
// an extra binary or sharing process state between invocations.
func TestDBToolProcess(t *testing.T) {
	if os.Getenv("OBTC_DBTOOL_TEST_PROCESS") != "1" {
		return
	}
	i := slices.Index(os.Args, "--")
	require.Positive(t, i)
	os.Args = append([]string{"dbtool"}, os.Args[i+1:]...)
	main()
}

func dbToolCommand(t *testing.T, root string, want int, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	bin, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, bin, append([]string{"-test.run=^TestDBToolProcess$", "--", "--datadir=" + root}, args...)...)
	cmd.Env = append(os.Environ(), "OBTC_DBTOOL_TEST_PROCESS=1", "GORACE=atexit_sleep_ms=0")
	output, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err())
	if want == 0 {
		require.NoError(t, err, "%s", output)
	} else {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit, "%s", output)
		require.Equal(t, want, exit.ExitCode(), "%s", output)
	}
	return string(output)
}

func dbToolFixture(t *testing.T) (string, string, []byte) {
	t.Helper()
	p := &chaincfg.RegressionNetParams
	root := t.TempDir()
	db, err := database.Create("ffldb", filepath.Join(root, p.Name, "blocks_ffldb"), p.Net)
	require.NoError(t, err)
	genesis := btcutil.NewBlock(p.GenesisBlock)
	err = db.Update(func(tx database.Tx) error { return tx.StoreBlock(genesis) })
	require.NoError(t, db.Close())
	require.NoError(t, err)
	raw, err := genesis.Bytes()
	require.NoError(t, err)
	return root, genesis.Hash().String(), raw
}

func TestDBToolMissingDatabase(t *testing.T) {
	h := chaincfg.RegressionNetParams.GenesisHash.String()
	for _, args := range [][]string{{"loadheaders"}, {"loadheaders", "--bulk"}, {"fetchblock", h}, {"fetchblockregion", h, "0", "80"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "absent")
			dbToolCommand(t, root, 1, append([]string{"--regtest"}, args...)...)
			require.NoDirExists(t, root)
		})
	}
}

func TestDBToolReadCommands(t *testing.T) {
	root, h, raw := dbToolFixture(t)
	for _, args := range [][]string{{"loadheaders"}, {"loadheaders", "--bulk"}} {
		output := dbToolCommand(t, root, 0, append([]string{"--regtest"}, args...)...)
		require.Contains(t, output, "Loaded 1 headers")
	}
	got := dbToolCommand(t, root, 0, "--regtest", "fetchblock", h)
	require.Contains(t, got, "Block Hex: "+hex.EncodeToString(raw))
	size := strconv.Itoa(len(raw))
	for _, r := range [][2]int{{0, 80}, {0, len(raw)}, {len(raw) - 1, 1}} {
		result := dbToolCommand(t, root, 0, "--regtest", "fetchblockregion", h, strconv.Itoa(r[0]), strconv.Itoa(r[1]))
		region := raw[r[0] : r[0]+r[1]]
		require.Contains(t, result, "Region Hex: "+hex.EncodeToString(region))
		require.Contains(t, result, "Double Hash: "+chainhash.DoubleHashH(region).String())
	}
	for _, args := range [][]string{{"fetchblock", strings.Repeat("a", 64)}, {"fetchblockregion", h, size, "1"}} {
		msg := dbToolCommand(t, root, 1, append([]string{"--regtest"}, args...)...)
		require.NotContains(t, msg, " Hex:")
	}
	for _, args := range [][]string{
		{"loadheaders", "extra"}, {"fetchblock", h, "extra"}, {"fetchblockregion", h, "0", "80", "extra"},
		{"fetchblockregion", h, "0", "0"}, {"fetchblockregion", h, "4294967295", "1"},
		{"fetchblock", ""}, {"fetchblockregion", "", "0", "1"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			result := dbToolCommand(t, root, 2, append([]string{"--regtest"}, args...)...)
			require.NotContains(t, result, "Loading block database")
		})
	}
}

func TestDBToolUsage(t *testing.T) {
	root := filepath.Join(t.TempDir(), "absent")
	for _, args := range [][]string{{"--help"}, {"insecureimport", "--help"}, {"loadheaders", "--help"}, {"fetchblock", "--help"}, {"fetchblockregion", "--help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			result := dbToolCommand(t, root, 0, args...)
			require.Contains(t, result, "Usage")
			if args[0] == "insecureimport" {
				require.Contains(t, result, "WARNING")
			}
		})
	}
	for _, args := range [][]string{{}, {"--unknown"}, {"missing"}, {"--dbtype=missing", "loadheaders"}, {"--testnet", "--testnet4", "loadheaders"}} {
		t.Run("reject "+strings.Join(args, " "), func(t *testing.T) {
			require.NotEmpty(t, dbToolCommand(t, root, 2, args...))
		})
	}
	require.NoDirExists(t, root)
}
