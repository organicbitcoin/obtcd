// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/stretchr/testify/require"
)

func checkTestGenesis(db database.DB) error {
	s, err := newSharedChain(db, new(sharedFailure))
	if err == nil && (s.chain.BestSnapshot().Height != 0 || s.chain.BestSnapshot().Hash != *chaincfg.ObtcRegTestParams.GenesisHash) {
		return errors.New("wrong initial state")
	}
	return err
}

func reopenTestGenesis(t *testing.T, path string) {
	t.Helper()
	for i := 0; i < 2; i++ {
		db, err := sharedutxo.OpenForNode(path, &chaincfg.ObtcRegTestParams, checkTestGenesis)
		require.NoError(t, err)
		require.NoError(t, db.View(func(tx database.Tx) error {
			require.False(t, sharedutxo.Fresh(tx))
			require.NotEmpty(t, tx.Metadata().Get([]byte("chainstate")))
			require.NotNil(t, tx.Metadata().Bucket([]byte("expiry-meta")))
			return nil
		}))
		require.NoError(t, checkTestGenesis(db))
		require.NoError(t, db.Close())
	}
}

func TestSharedCreationInterrupted(t *testing.T) {
	const key = "OBTC_GENESIS_CHILD_PHASE"
	const code = 53
	p := &chaincfg.ObtcRegTestParams
	if phase := os.Getenv(key); phase != "" {
		base, err := os.Getwd()
		require.NoError(t, err)
		file, err := os.ReadFile(filepath.Join(base, ".private-genesis-test"))
		require.NoError(t, err)
		require.Equal(t, phase, string(file))
		path := filepath.Join(base, "node")
		_, err = sharedutxo.OpenForNode(path, p, func(db database.DB) error {
			switch phase {
			case "pre-genesis":
				os.Exit(code)
			case "before-index":
				return genesisBeforeIndex(db, nil, func() { os.Exit(code) })
			}
			if err := checkTestGenesis(db); err != nil {
				return err
			}
			var fresh bool
			if err := db.View(func(tx database.Tx) error { fresh = sharedutxo.Fresh(tx); return nil }); err != nil {
				return err
			}
			if phase == "post-genesis" && fresh || phase == "rechecked" && !fresh {
				os.Exit(code)
			}
			return nil
		})
		require.NoError(t, err)
		if phase == "published" {
			os.Exit(code)
		}
		t.Fatal("missed the requested initialization phase")
	}
	for _, phase := range []string{"pre-genesis", "before-index", "post-genesis", "rechecked", "published"} {
		t.Run(phase, func(t *testing.T) {
			base := t.TempDir()
			path := filepath.Join(base, "node")
			require.NoError(t, os.WriteFile(filepath.Join(base, ".private-genesis-test"), []byte(phase), 0600))
			exe, err := os.Executable()
			require.NoError(t, err)
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestSharedCreationInterrupted$")
			cmd.Dir = base
			cmd.Env = append(os.Environ(), key+"="+phase)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, code, exit.ExitCode(), "%s", out)
			if phase == "published" {
				require.DirExists(t, path)
			} else {
				require.NoDirExists(t, path)
			}
			leftovers, err := filepath.Glob(filepath.Join(base, ".obtc-new-shared-*"))
			require.NoError(t, err)
			if phase == "published" {
				require.Empty(t, leftovers)
			} else {
				require.Len(t, leftovers, 1)
			}
			reopenTestGenesis(t, path)
			for _, name := range leftovers {
				require.DirExists(t, name)
			}
		})
	}
}

func TestSharedCreationExclusive(t *testing.T) {
	p := &chaincfg.ObtcRegTestParams
	t.Run("two-creators", func(t *testing.T) {
		dst := filepath.Join(t.TempDir(), "store")
		begun := make(chan bool, 2)
		ready := make(chan bool)
		done := make(chan error, 2)
		for i := 0; i < 2; i++ {
			go func() {
				first := true
				db, err := sharedutxo.OpenForNode(dst, p, func(db database.DB) error {
					if first {
						first = false
						begun <- true
						select {
						case <-ready:
						case <-time.After(30 * time.Second):
							return errors.New("barrier timeout")
						}
					}
					return checkTestGenesis(db)
				})
				if err == nil {
					err = db.Close()
				}
				done <- err
			}()
		}
		for i := 0; i < 2; i++ {
			select {
			case <-begun:
			case <-time.After(30 * time.Second):
				t.Fatal("missing second creator")
			}
		}
		require.NoDirExists(t, dst)
		close(ready)
		good, busy := 0, 0
		for i := 0; i < 2; i++ {
			if err := <-done; err == nil {
				good++
			} else {
				require.ErrorIs(t, err, os.ErrExist)
				busy++
			}
		}
		require.Equal(t, 1, good)
		require.Equal(t, 1, busy)
		reopenTestGenesis(t, dst)
	})
	for _, stage := range []string{"empty-dir", "new-file", "before", "after", "reopen", "incomplete"} {
		t.Run(stage, func(t *testing.T) {
			root := t.TempDir()
			dest := filepath.Join(root, "store")
			count := 0
			sentinel := []byte("existing")
			if stage == "incomplete" {
				db, err := sharedutxo.Open(dest, p)
				require.NoError(t, err)
				require.NoError(t, db.Close())
			}
			db, err := sharedutxo.OpenForNode(dest, p, func(db database.DB) error {
				count++
				if count == 1 {
					switch stage {
					case "empty-dir":
						if err := os.Mkdir(dest, 0700); err != nil {
							return err
						}
					case "new-file":
						if err := os.WriteFile(dest, sentinel, 0600); err != nil {
							return err
						}
					case "before":
						return errors.New("injected first open failure")
					}
				}
				if err := checkTestGenesis(db); err != nil {
					return err
				}
				if stage == "after" && count == 1 || stage == "reopen" && count == 2 {
					return errors.New("injected check failure")
				}
				return nil
			})
			if stage == "incomplete" {
				require.NoError(t, err)
				require.Zero(t, count)
				require.ErrorContains(t, checkTestGenesis(db), "missing shared chain state")
				require.NoError(t, db.Close())
				return
			}
			require.Error(t, err)
			switch stage {
			case "empty-dir":
				list, err := os.ReadDir(dest)
				require.NoError(t, err)
				require.Empty(t, list)
			case "new-file":
				data, err := os.ReadFile(dest)
				require.NoError(t, err)
				require.Equal(t, sentinel, data)
			default:
				require.NoDirExists(t, dest)
				reopenTestGenesis(t, dest)
			}
		})
	}
}
