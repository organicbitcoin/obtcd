// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func loadLegacyConfig(t *testing.T, p legacyPaths, args ...string) (*config, error) {
	t.Helper()
	previousArgs, previousNet, previousLog := os.Args, activeNetParams, logRotator
	activeNetParams = &mainNetParams
	logRotator = nil
	for _, logger := range subsystemLoggers {
		defer logger.SetLevel(logger.Level())
	}
	defer func() {
		os.Args, activeNetParams = previousArgs, previousNet
		rotator := logRotator
		logRotator = previousLog
		if rotator != nil {
			require.NoError(t, rotator.Close())
		}
	}()
	os.Args = append([]string{"obtcd", "--obtcregtest", "--norpc", "--nodnsseed", "--logdir=" + filepath.Join(p.root, "logs")}, args...)
	c, _, err := loadConfig()
	return c, err
}

func TestLegacyHomeFirstStart(t *testing.T) {
	for _, test := range []string{"default", "override option", "existing home", "explicit config", "explicit data", "no old config"} {
		t.Run(test, func(t *testing.T) {
			p := legacyFixture(t)
			oldConf := filepath.Join(p.old, defaultConfigFilename)
			oldData := filepath.Join(p.old, "data", "mainnet", "blocks", "record")
			backup := filepath.Join(p.old, "original.bak")
			if test != "no old config" {
				legacyFile(t, oldConf, "maxpeers=37\n")
			}
			legacyFile(t, oldData, "saved")
			legacyFile(t, backup, "retained")
			legacyFile(t, filepath.Join(p.db, "btcd.db"), "main")
			var args []string
			want := 37
			move := true
			switch test {
			case "override option":
				args = []string{"--maxpeers=15"}
				want = 15
			case "existing home":
				legacyFile(t, defaultConfigFile, "maxpeers=39\n")
				want = 39
				move = false
			case "explicit config":
				custom := filepath.Join(p.root, "custom.conf")
				legacyFile(t, custom, "maxpeers=40\n")
				args = []string{"--configfile=" + custom}
				want = 40
				move = false
			case "explicit data":
				args = []string{"--datadir=" + filepath.Join(p.root, "custom-data")}
				want = defaultMaxPeers
				move = false
			case "no old config":
				want = defaultMaxPeers
			}
			c, err := loadLegacyConfig(t, p, args...)
			require.NoError(t, err)
			require.Equal(t, want, c.MaxPeers)
			cfg = c
			require.NoError(t, doUpgrades())
			checkLegacyFile(t, backup, "retained")
			if !move {
				checkLegacyFile(t, oldConf, "maxpeers=37\n")
				checkLegacyFile(t, oldData, "saved")
				if test == "explicit data" || test == "explicit config" {
					checkLegacyFile(t, filepath.Join(p.db, "btcd.db"), "main")
				}
				return
			}
			require.NoFileExists(t, oldConf)
			require.NoFileExists(t, oldData)
			checkLegacyFile(t, filepath.Join(p.data, "mainnet", "blocks", "record"), "saved")
			checkLegacyFile(t, filepath.Join(p.data, "mainnet", "blocks_sqlite.db"), "main")
			if test != "no old config" {
				checkLegacyFile(t, defaultConfigFile, "maxpeers=37\n")
			}
			c, err = loadLegacyConfig(t, p, args...)
			require.NoError(t, err)
			require.Equal(t, want, c.MaxPeers)
			require.NoError(t, doUpgrades())
		})
	}
}

func TestLegacyHomeEntries(t *testing.T) {
	for _, test := range []string{"config", "data", "both", "no known entries", "existing home", "same path", "config directory", "data file", "blocked parent"} {
		t.Run(test, func(t *testing.T) {
			p := legacyFixture(t)
			conf := filepath.Join(p.old, defaultConfigFilename)
			data := filepath.Join(p.old, "data", "testnet", "record")
			switch test {
			case "no known entries":
				legacyFile(t, filepath.Join(p.old, "unrelated"), "keep")
				require.NoError(t, upgradeDataPaths())
				require.NoDirExists(t, p.home)
				checkLegacyFile(t, filepath.Join(p.old, "unrelated"), "keep")
				return
			case "same path":
				defaultHomeDir = p.old
				legacyFile(t, conf, "old")
				require.NoError(t, upgradeDataPaths())
				checkLegacyFile(t, conf, "old")
				return
			case "existing home":
				legacyFile(t, conf, "old")
				legacyFile(t, defaultConfigFile, "existing")
				require.NoError(t, upgradeDataPaths())
				checkLegacyFile(t, conf, "old")
				checkLegacyFile(t, defaultConfigFile, "existing")
				return
			case "config directory":
				legacyFile(t, filepath.Join(conf, "keep"), "old")
				legacyFile(t, data, "record")
				require.Error(t, upgradeDataPaths())
				checkLegacyFile(t, filepath.Join(conf, "keep"), "old")
				checkLegacyFile(t, data, "record")
				require.NoDirExists(t, p.home)
				return
			case "data file":
				legacyFile(t, conf, "old")
				legacyFile(t, filepath.Join(p.old, "data"), "keep")
				require.Error(t, upgradeDataPaths())
				checkLegacyFile(t, conf, "old")
				checkLegacyFile(t, filepath.Join(p.old, "data"), "keep")
				require.NoDirExists(t, p.home)
				return
			case "blocked parent":
				legacyFile(t, conf, "old")
				legacyFile(t, filepath.Dir(p.home), "obstruction")
				require.Error(t, upgradeDataPaths())
				checkLegacyFile(t, conf, "old")
				return
			}
			if test != "data" {
				legacyFile(t, conf, "old")
			}
			if test != "config" {
				legacyFile(t, data, "record")
			}
			require.NoError(t, upgradeDataPaths())
			require.NoDirExists(t, p.old)
			if test != "data" {
				checkLegacyFile(t, defaultConfigFile, "old")
			}
			if test != "config" {
				checkLegacyFile(t, filepath.Join(p.data, "testnet", "record"), "record")
			}
		})
	}
}

func TestLegacyHomeStartupError(t *testing.T) {
	p := legacyFixture(t)
	oldConf := filepath.Join(p.old, defaultConfigFilename)
	legacyFile(t, oldConf, "maxpeers=37\n")
	oldData := filepath.Join(p.old, "data")
	legacyFile(t, oldData, "unexpected file")
	_, err := loadLegacyConfig(t, p)
	require.ErrorContains(t, err, "migrate legacy node home")
	require.NoDirExists(t, p.home)
	checkLegacyFile(t, oldConf, "maxpeers=37\n")
	checkLegacyFile(t, oldData, "unexpected file")
	require.NoError(t, os.Rename(oldData, filepath.Join(p.root, "recovered")))
	c, err := loadLegacyConfig(t, p)
	require.NoError(t, err)
	require.Equal(t, 37, c.MaxPeers)
}

func TestLegacyHomeSymlinks(t *testing.T) {
	for _, entry := range []string{"config", "data", "destination"} {
		t.Run(entry, func(t *testing.T) {
			p := legacyFixture(t)
			oldConf := filepath.Join(p.old, defaultConfigFilename)
			data := filepath.Join(p.old, defaultDataDirname)
			target := filepath.Join(p.root, "outside")
			legacyFile(t, filepath.Join(target, "unrelated"), "retained")
			path := oldConf
			if entry != "config" {
				legacyFile(t, oldConf, "old")
				path = data
			}
			if entry == "destination" {
				path = p.home
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
			if err := os.Symlink(target, path); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			err := upgradeDataPaths()
			if entry == "destination" {
				require.NoError(t, err)
				require.NoFileExists(t, filepath.Join(target, defaultConfigFilename))
			} else {
				require.Error(t, err)
				require.NoDirExists(t, p.home)
			}
			got, err := os.Readlink(path)
			require.NoError(t, err)
			require.Equal(t, target, got)
			checkLegacyFile(t, filepath.Join(target, "unrelated"), "retained")
			if entry != "config" {
				checkLegacyFile(t, oldConf, "old")
			}
		})
	}
}

func TestLegacyHomeInvalidArguments(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
	}{
		{"positional", []string{"extra"}},
		{"after delimiter", []string{"--", "--testnet"}},
		{"unknown option", []string{"--no-such-option"}},
		{"missing option value", []string{"--maxpeers"}},
		{"bad number", []string{"--maxpeers=bad"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := legacyFixture(t)
			configPath := filepath.Join(p.old, defaultConfigFilename)
			dataPath := filepath.Join(p.old, "data", "testnet", "record")
			legacyFile(t, configPath, "maxpeers=37\n")
			legacyFile(t, dataPath, "saved")
			c, err := loadLegacyConfig(t, p, test.args...)
			require.Error(t, err)
			require.Nil(t, c)
			require.NoDirExists(t, p.home)
			checkLegacyFile(t, configPath, "maxpeers=37\n")
			checkLegacyFile(t, dataPath, "saved")
		})
	}
}

func TestLegacyConfigSourcePath(t *testing.T) {
	p := legacyFixture(t)
	source := filepath.Join(p.old, defaultConfigFilename)
	// An INI setting cannot change which file the command already read.
	// Keep its actual location for upgrades and output-file checks.
	contents := "configfile=other.conf\nmaxpeers=37\n"
	legacyFile(t, source, contents)
	legacyFile(t, filepath.Join(p.db, "btcd.db"), "saved")
	c, err := loadLegacyConfig(t, p)
	require.NoError(t, err)
	require.Equal(t, 37, c.MaxPeers)
	require.Equal(t, defaultConfigFile, c.ConfigFile)
	cfg = c
	require.NoError(t, doUpgrades())
	checkLegacyFile(t, filepath.Join(p.data, "mainnet", "blocks_sqlite.db"), "saved")
	checkLegacyFile(t, defaultConfigFile, contents)
	c.CPUProfile = defaultConfigFile
	var profiles fileProfiles
	err = profiles.open(c)
	require.NoError(t, profiles.stop())
	require.ErrorContains(t, err, "configuration")
	checkLegacyFile(t, defaultConfigFile, contents)
}
