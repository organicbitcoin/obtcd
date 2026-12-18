// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func dbToolRecord(network wire.BitcoinNet, raw []byte) []byte {
	data := make([]byte, 8)
	binary.LittleEndian.PutUint32(data, uint32(network))
	binary.LittleEndian.PutUint32(data[4:], uint32(len(raw)))
	return append(data, raw...)
}

func dbToolBlocks(t *testing.T) (*btcutil.Block, *btcutil.Block, []byte, []byte) {
	t.Helper()
	p := &chaincfg.RegressionNetParams
	first := btcutil.NewBlock(p.GenesisBlock)
	raw, err := first.Bytes()
	require.NoError(t, err)
	next := p.GenesisBlock.Copy()
	next.Header.PrevBlock = *first.Hash()
	next.Header.Nonce++
	second := btcutil.NewBlock(next)
	more, err := second.Bytes()
	require.NoError(t, err)
	return first, second, dbToolRecord(p.Net, raw), dbToolRecord(p.Net, more)
}

func TestDBToolImport(t *testing.T) {
	first, second, a, b := dbToolBlocks(t)
	input := filepath.Join(t.TempDir(), "archive file.dat")
	p := &chaincfg.RegressionNetParams
	write := func(data []byte) { require.NoError(t, os.WriteFile(input, data, 0600)) }
	run := func(t *testing.T, root string, want int) string {
		t.Helper()
		return dbToolCommand(t, root, want, "--regtest", "insecureimport", "--progress=0", "--infile="+input)
	}
	t.Run("duplicates and restart", func(t *testing.T) {
		root := t.TempDir()
		write(bytes.Join([][]byte{a, a, b}, nil))
		msg := run(t, root, 0)
		require.Contains(t, msg, "3 blocks (2 imported, 1 already known)")
		require.NotContains(t, msg, "in the last")
		msg = run(t, root, 0)
		require.Contains(t, msg, "3 blocks (0 imported, 3 already known)")
		for _, block := range []*btcutil.Block{first, second} {
			raw, err := block.Bytes()
			require.NoError(t, err)
			msg = dbToolCommand(t, root, 0, "--regtest", "fetchblock", block.Hash().String())
			require.Contains(t, msg, "Block Hex: "+hex.EncodeToString(raw))
		}
	})
	for _, tc := range []struct {
		name   string
		record []byte
	}{
		{"short magic", a[:2]},
		{"missing length", a[:4]},
		{"short length", a[:6]},
		{"missing data", a[:8]},
		{"short data", a[:len(a)-1]},
		{"empty record", dbToolRecord(p.Net, nil)},
		{"wrong network", dbToolRecord(wire.MainNet, a[8:])},
		{"bad block", dbToolRecord(p.Net, []byte{0})},
		{"trailing data", dbToolRecord(p.Net, append(bytes.Clone(a[8:]), 0))},
		{"two in one", dbToolRecord(p.Net, bytes.Join([][]byte{a[8:], b[8:]}, nil))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "untouched")
			write(tc.record)
			msg := run(t, root, 1)
			require.NotContains(t, msg, "Processed a total")
			require.NoDirExists(t, root)
		})
	}
	t.Run("missing parent", func(t *testing.T) {
		root := t.TempDir()
		write(b)
		require.Contains(t, run(t, root, 1), first.Hash().String())
		dbToolCommand(t, root, 1, "--regtest", "fetchblock", second.Hash().String())
	})
	t.Run("prefix and resume", func(t *testing.T) {
		root := t.TempDir()
		write(bytes.Join([][]byte{a, b[:8]}, nil))
		require.NotContains(t, run(t, root, 1), "Processed a total")
		dbToolCommand(t, root, 0, "--regtest", "fetchblock", first.Hash().String())
		dbToolCommand(t, root, 1, "--regtest", "fetchblock", second.Hash().String())
		write(bytes.Join([][]byte{a, b}, nil))
		require.Contains(t, run(t, root, 0), "2 blocks (1 imported, 1 already known)")
	})
	t.Run("invalid arguments", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "untouched")
		write(a)
		for _, arg := range []string{"--progress=-1", "--progress=9223372036854775807", "extra"} {
			dbToolCommand(t, root, 2, "--regtest", "insecureimport", "--infile="+input, arg)
		}
		dbToolCommand(t, root, 1, "--regtest", "insecureimport", "--infile="+input+".missing")
		dbToolCommand(t, root, 1, "--regtest", "insecureimport", "--infile="+filepath.Dir(input))
		require.NoDirExists(t, root)
	})
}
