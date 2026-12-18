// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

type legacyPaths struct {
	root, old, home, data, db string
}

func legacyFixture(t *testing.T) legacyPaths {
	t.Helper()
	root := t.TempDir()
	t.Setenv("APPDATA", "")
	t.Setenv("HOME", root)
	old := filepath.Join(root, ".btcd")
	home := filepath.Join(root, "new-app", "Btcd")
	data := filepath.Join(home, defaultDataDirname)
	previous, previousHome, previousConfig, previousData := cfg, defaultHomeDir, defaultConfigFile, defaultDataDir
	defaultHomeDir, defaultConfigFile, defaultDataDir = home, filepath.Join(home, defaultConfigFilename), data
	cfg = &config{DataDir: filepath.Join(data, "obtcregtest"), ConfigFile: defaultConfigFile}
	t.Cleanup(func() {
		cfg, defaultHomeDir, defaultConfigFile, defaultDataDir = previous, previousHome, previousConfig, previousData
	})
	require.Equal(t, old, oldBtcdHomeDir())
	return legacyPaths{root: root, old: old, home: home, data: data, db: filepath.Join(old, "db")}
}

func legacyFile(t *testing.T, path, contents string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte(contents), 0600))
}
func checkLegacyFile(t *testing.T, path, contents string) {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, contents, string(b))
}

func TestLegacyDBLayout(t *testing.T) {
	for _, test := range []string{"all", "unrecognized sibling", "empty directory", "missing"} {
		t.Run(test, func(t *testing.T) {
			p := legacyFixture(t)
			if test == "missing" {
				require.NoError(t, upgradeDBPaths())
				require.NoDirExists(t, p.old)
				require.NoDirExists(t, p.home)
				return
			}
			require.NoError(t, os.MkdirAll(p.db, 0700))
			if test == "empty directory" {
				require.NoError(t, upgradeDBPaths())
				require.NoDirExists(t, p.db)
				require.NoDirExists(t, p.home)
				return
			}
			legacyFile(t, filepath.Join(p.db, "btcd.db"), "main")
			legacyFile(t, filepath.Join(p.db, "btcd_testnet.db", "CURRENT"), "test")
			legacyFile(t, filepath.Join(p.db, "btcd_regtest.db"), "reg")
			backup := filepath.Join(p.db, "backup", "keep")
			if test == "unrecognized sibling" {
				legacyFile(t, backup, "retained")
			}
			for range 2 {
				require.NoError(t, upgradeDBPaths())
				checkLegacyFile(t, filepath.Join(p.data, "mainnet", "blocks_sqlite.db"), "main")
				checkLegacyFile(t, filepath.Join(p.data, "testnet", "blocks_leveldb", "CURRENT"), "test")
				checkLegacyFile(t, filepath.Join(p.data, "regtest", "blocks_sqlite.db"), "reg")
				require.NoDirExists(t, cfg.DataDir)
				if test == "unrecognized sibling" {
					checkLegacyFile(t, backup, "retained")
				} else {
					require.NoDirExists(t, p.db)
				}
			}
		})
	}
}

func TestLegacyDBConflict(t *testing.T) {
	for _, test := range []string{"existing file", "existing directory", "blocked parent", "dangling destination", "source link", "root file", "root link"} {
		t.Run(test, func(t *testing.T) {
			p := legacyFixture(t)
			src := filepath.Join(p.db, "btcd.db")
			parent := filepath.Join(p.data, "mainnet")
			dst := filepath.Join(parent, "blocks_sqlite.db")
			retained := filepath.Join(p.root, "unrelated")
			var check func()
			symlink := func(target, path string) {
				t.Helper()
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
				if err := os.Symlink(target, path); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			switch test {
			case "existing file":
				legacyFile(t, src, "old")
				legacyFile(t, dst, "new")
				check = func() { checkLegacyFile(t, dst, "new"); checkLegacyFile(t, src, "old") }
			case "existing directory":
				legacyFile(t, filepath.Join(src, "CURRENT"), "old")
				dst = filepath.Join(parent, "blocks_leveldb")
				legacyFile(t, filepath.Join(dst, "CURRENT"), "new")
				check = func() {
					checkLegacyFile(t, filepath.Join(dst, "CURRENT"), "new")
					checkLegacyFile(t, filepath.Join(src, "CURRENT"), "old")
				}
			case "blocked parent":
				legacyFile(t, src, "old")
				legacyFile(t, parent, "retained")
				check = func() { checkLegacyFile(t, parent, "retained"); checkLegacyFile(t, src, "old") }
			case "dangling destination":
				legacyFile(t, src, "old")
				symlink(retained, dst)
				check = func() {
					got, err := os.Readlink(dst)
					require.NoError(t, err)
					require.Equal(t, retained, got)
					checkLegacyFile(t, src, "old")
				}
			case "source link":
				legacyFile(t, retained, "retained")
				symlink(retained, src)
				check = func() {
					checkLegacyFile(t, retained, "retained")
					checkLegacyFile(t, src, "retained")
					require.NoFileExists(t, dst)
				}
			case "root file":
				legacyFile(t, p.db, "retained")
				check = func() { checkLegacyFile(t, p.db, "retained") }
			case "root link":
				legacyFile(t, filepath.Join(retained, "btcd.db"), "retained")
				symlink(retained, p.db)
				check = func() {
					checkLegacyFile(t, filepath.Join(retained, "btcd.db"), "retained")
					require.NoFileExists(t, dst)
				}
			}
			err := upgradeDBPaths()
			check()
			require.Error(t, err)
		})
	}
}

func TestLegacyDBRetry(t *testing.T) {
	p := legacyFixture(t)
	legacyFile(t, filepath.Join(p.db, "btcd.db"), "first")
	legacyFile(t, filepath.Join(p.db, "btcd_testnet.db"), "second")
	legacyFile(t, filepath.Join(p.db, "btcd_regtest.db"), "third")
	blocked := filepath.Join(p.data, "testnet")
	legacyFile(t, blocked, "other")
	require.Error(t, doUpgrades())
	checkLegacyFile(t, filepath.Join(p.db, "btcd_testnet.db"), "second")
	checkLegacyFile(t, filepath.Join(p.db, "btcd_regtest.db"), "third")
	checkLegacyFile(t, blocked, "other")
	require.NoError(t, os.Rename(blocked, filepath.Join(p.root, "aside")))
	require.NoError(t, doUpgrades())
	for net, want := range map[string]string{"mainnet": "first", "testnet": "second", "regtest": "third"} {
		checkLegacyFile(t, filepath.Join(p.data, net, "blocks_sqlite.db"), want)
	}
	require.NoDirExists(t, p.db)
}

func TestLegacyHomeFallback(t *testing.T) {
	for _, env := range []string{"unset", "relative HOME", "relative APPDATA", "absolute APPDATA"} {
		t.Run(env, func(t *testing.T) {
			p := legacyFixture(t)
			t.Chdir(p.root)
			t.Setenv("HOME", "")
			rel := "."
			switch env {
			case "relative HOME":
				t.Setenv("HOME", "project")
				rel = filepath.Join("project", ".btcd")
			case "relative APPDATA":
				t.Setenv("APPDATA", "project")
				rel = filepath.Join("project", "btcd")
			case "absolute APPDATA":
				t.Setenv("APPDATA", p.root)
				require.Equal(t, filepath.Join(p.root, "btcd"), oldBtcdHomeDir())
				return
			}
			file := filepath.Join(p.root, rel, "db", "btcd.db")
			legacyFile(t, file, "do not move")
			require.NoError(t, doUpgrades())
			checkLegacyFile(t, file, "do not move")
			require.NoDirExists(t, p.home)
		})
	}
}

func TestLegacyExplicitDataDirectory(t *testing.T) {
	p := legacyFixture(t)
	cfg.DataDir = filepath.Join(p.root, "custom", "mainnet")
	src := filepath.Join(p.db, "btcd.db")
	legacyFile(t, src, "existing")
	require.NoError(t, doUpgrades())
	checkLegacyFile(t, src, "existing")
	require.NoDirExists(t, cfg.DataDir)
}

func TestLegacyDBPartialLink(t *testing.T) {
	p := legacyFixture(t)
	src := filepath.Join(p.db, "btcd.db")
	dst := filepath.Join(p.data, "mainnet", "blocks_sqlite.db")
	legacyFile(t, src, "published")
	require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0700))
	if err := os.Link(src, dst); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	require.NoError(t, upgradeDBPaths())
	require.NoDirExists(t, p.db)
	checkLegacyFile(t, dst, "published")
}

func TestLegacyLinkedHome(t *testing.T) {
	p := legacyFixture(t)
	target := filepath.Join(p.root, "user-configured")
	legacyFile(t, filepath.Join(target, "db", "btcd.db"), "retained")
	if err := os.Symlink(target, p.old); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, upgradeDBPaths())
	checkLegacyFile(t, filepath.Join(target, "db", "btcd.db"), "retained")
	require.NoDirExists(t, p.home)
}
