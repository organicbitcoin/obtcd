// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestImportCommand(t *testing.T) {
	for _, mode := range []string{"help", "bad-flags", "missing", "directory", "invalid-database", "wrong-network", "truncated", "reopen", "resume", "with-indexes"} {
		t.Run(mode, func(t *testing.T) {
			addBlockTestConfig(t)
			t.Cleanup(database.DisableLog)
			t.Cleanup(blockchain.DisableLog)
			t.Cleanup(indexers.DisableLog)
			home := cfg.DataDir
			file := filepath.Join(home, defaultDataFile)
			first := importFrame(importBytes(t, block1Hex))
			second := importFrame(importBytes(t, block2Hex))
			os.Args = []string{"addblock", "--regtest", "--datadir=" + home, "--infile=" + file, "--progress=0"}
			data := append(first, second...)
			switch mode {
			case "help":
				os.Args = []string{"addblock", "--help"}
				require.NoError(t, realMain())
				return
			case "bad-flags":
				os.Args = append(os.Args, "--simnet")
				require.Error(t, realMain())
				return
			case "missing", "directory":
				if mode == "directory" {
					require.NoError(t, os.Mkdir(file, 0700))
				}
				require.Error(t, realMain())
				require.NoDirExists(t, filepath.Join(home, "regtest", "blocks_ffldb"))
				return
			case "invalid-database":
				require.NoError(t, os.WriteFile(file, nil, 0600))
				require.NoError(t, os.WriteFile(filepath.Join(home, "regtest"), nil, 0600))
				require.Error(t, realMain())
				return
			case "wrong-network":
				data[0] ^= 1
			case "truncated", "resume":
				data = data[:len(data)-1]
			case "with-indexes":
				os.Args = append(os.Args, "--addrindex")
			}
			require.NoError(t, os.WriteFile(file, data, 0600))
			err := realMain()
			switch mode {
			case "wrong-network":
				require.ErrorContains(t, err, "network mismatch")
			case "truncated", "resume":
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			default:
				require.NoError(t, err)
			}
			if mode == "resume" || mode == "reopen" {
				require.NoError(t, os.WriteFile(file, append(first, second...), 0600))
				require.NoError(t, realMain())
			}
			// The command must release the database even on errors.
			db := importDB(t)
			bi, err := newBlockImporter(db, nil)
			require.NoError(t, err)
			want := int32(2)
			if mode == "wrong-network" {
				want = 0
			}
			if mode == "truncated" {
				want = 1
			}
			require.Equal(t, want, bi.chain.BestSnapshot().Height)
		})
	}
}
