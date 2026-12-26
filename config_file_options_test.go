// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConfigFileReadFailure(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(blocker, []byte("existing"), 0600))
	for _, tc := range []struct{ name, path string }{
		{"directory", dir},
		{"file as parent", filepath.Join(blocker, "btcd.conf")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := activeNetParams
			logs := filepath.Join(dir, "logs")
			c, network, err := startupConfig(t, "", "--configfile="+tc.path, "--logdir="+logs, "--obtcregtest")
			require.ErrorContains(t, err, tc.path)
			require.Nil(t, c)
			require.Same(t, before, network)
			require.NoDirExists(t, logs)
			data, err := os.ReadFile(blocker)
			require.NoError(t, err)
			require.Equal(t, "existing", string(data))
		})
	}
}

func TestNodeConfigFileOptions(t *testing.T) {
	for _, tc := range []struct{ name, ini, flag, problem string }{
		{"unknown ini", "unknown-node-setting=yes\n", "--obtcregtest", "unknown-node-setting"},
		{"non-numeric ini", "maxpeers=abc\n", "--obtcregtest", "test.conf:1:"},
		{"debug level", "", "--debuglevel=loud", "debug level"},
		{"unsupported store", "", "--dbtype=other", "database type"},
		{"subsystem", "", "--debuglevel=SRVR=debug,TESTING=trace", "subsystem"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, err := startupConfig(t, tc.ini, tc.flag)
			require.ErrorContains(t, err, tc.problem)
			require.Nil(t, c)
		})
	}
	t.Run("relay overrides", func(t *testing.T) {
		cfg, _, err := startupConfig(t, "", "--obtcmainnet", "--relaynonstd")
		require.NoError(t, err)
		require.True(t, cfg.RelayNonStd)
		cfg, _, err = startupConfig(t, "rejectnonstd=1\n", "--obtcregtest")
		require.NoError(t, err)
		require.False(t, cfg.RelayNonStd)
	})
	t.Run("connect only", func(t *testing.T) {
		cfg, p, err := startupConfig(t, "connect=127.0.0.1\n", "--obtcregtest", "--connect=127.0.0.1")
		require.NoError(t, err)
		require.True(t, cfg.DisableListen)
		require.True(t, cfg.DisableDNSSeed)
		require.Equal(t, []string{"127.0.0.1:" + p.DefaultPort}, cfg.ConnectPeers)
		cfg, _, err = startupConfig(t, "", "--obtcregtest", "--connect=127.0.0.1", "--listen=127.0.0.1:12349")
		require.NoError(t, err)
		require.False(t, cfg.DisableListen)
		require.Equal(t, []string{"127.0.0.1:12349"}, cfg.Listeners)
	})
	t.Run("regtest overrides ini peers", func(t *testing.T) {
		cfg, _, err := startupConfig(t, "addpeer=127.0.0.1:12346\n", "--regtest", "--addpeer=127.0.0.1:12347")
		require.NoError(t, err)
		require.Equal(t, []string{"127.0.0.1:12347"}, cfg.AddPeers)
	})
	t.Run("expand directories", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("BTCD_TEST_DIR", root)
		c, network, err := startupConfig(t, "", "--obtcregtest", "--datadir=$BTCD_TEST_DIR/extra/../data", "--logdir=${BTCD_TEST_DIR}/logs")
		require.NoError(t, err)
		require.Equal(t, filepath.Join(root, "data", netName(network)), c.DataDir)
		require.Equal(t, filepath.Join(root, "logs", netName(network)), c.LogDir)
	})
}

func TestNodeInfoCommands(t *testing.T) {
	for _, tc := range []struct{ name, arg, want string }{
		{"version", "--version", "obtcd version " + version()},
		{"short version", "-V", "obtcd version " + version()},
		{"subsystems", "--debuglevel=show", "Supported subsystems"},
		{"short subsystems", "-d=show", "Supported subsystems"},
		{"subsystems from file", "", "Supported subsystems"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := legacyFixture(t)
			previousArgs, previousOut, previousLog := os.Args, os.Stdout, logRotator
			previousNet, previousConfig := activeNetParams, cfg
			defer func() {
				os.Args, os.Stdout, logRotator = previousArgs, previousOut, previousLog
				activeNetParams, cfg = previousNet, previousConfig
			}()
			logRotator = nil
			output, err := os.CreateTemp(p.root, "out")
			require.NoError(t, err)
			os.Stdout = output
			if tc.arg != "" {
				os.Args = []string{"obtcd.exe", tc.arg}
			} else {
				path := filepath.Join(p.root, "existing.conf")
				require.NoError(t, os.WriteFile(path, []byte("debuglevel=show\n"), 0600))
				os.Args = []string{"obtcd", "--configfile=" + path}
			}
			err = btcdMain(nil)
			require.NoError(t, output.Close())
			require.NoError(t, err)
			result, err := os.ReadFile(output.Name())
			require.NoError(t, err)
			require.Contains(t, string(result), tc.want)
			require.ErrorIs(t, btcdMain(nil), os.ErrClosed)
			require.NoDirExists(t, p.home)
			require.Same(t, previousNet, activeNetParams)
			require.Same(t, previousConfig, cfg)
			require.Nil(t, logRotator)
		})
	}
}

func TestNodeConfigFirstRun(t *testing.T) {
	for _, tc := range []string{"optional default", "explicit path", "explicit default", "unavailable home"} {
		t.Run(tc, func(t *testing.T) {
			p := legacyFixture(t)
			prevArgs, prevLog, prevNet := os.Args, logRotator, activeNetParams
			logRotator = nil
			defer func() {
				require.NoError(t, closeLogRotator())
				os.Args, logRotator, activeNetParams = prevArgs, prevLog, prevNet
			}()
			for _, logger := range subsystemLoggers {
				defer logger.SetLevel(logger.Level())
			}
			// No sample configuration is installed next to this binary.
			os.Args = []string{filepath.Join(p.root, "bin", "obtcd"), "--norpc", "--nodnsseed", "--obtcregtest", "--logdir=" + filepath.Join(p.root, "logs")}
			custom := filepath.Join(p.root, "operator.conf")
			switch tc {
			case "explicit default":
				custom = defaultConfigFile
				os.Args = append(os.Args, "-C", custom)
			case "explicit path":
				os.Args = append(os.Args, "--configfile="+custom)
			case "unavailable home":
				legacyFile(t, p.home, "existing file")
				legacyFile(t, custom, "")
				os.Args = append(os.Args, "--configfile="+custom)
			}
			c, _, err := loadConfig()
			switch tc {
			case "optional default":
				require.NoError(t, err)
				require.True(t, c.ObtcRegTest)
				require.NoFileExists(t, defaultConfigFile)
			case "explicit path", "explicit default":
				require.ErrorContains(t, err, custom)
				require.Nil(t, c)
			case "unavailable home":
				require.ErrorContains(t, err, "home directory")
				require.Nil(t, c)
				checkLegacyFile(t, p.home, "existing file")
			}
		})
	}
}

func TestNodeDirectoryExpansion(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("OBTC_TEST_MISSING_DIR", "")
	require.NoError(t, os.Unsetenv("OBTC_TEST_MISSING_DIR"))
	t.Setenv("OBTC_TEST_EMPTY_DIR", "")
	t.Setenv("OBTC_TEST_BASE_DIR", root)
	for _, opt := range []string{"datadir", "logdir"} {
		for _, tc := range []struct{ name, path string }{
			{"empty path", ""},
			{"unset", "$OBTC_TEST_MISSING_DIR"},
			{"empty", "$OBTC_TEST_EMPTY_DIR"},
			{"absolute", "${OBTC_TEST_BASE_DIR}/${OBTC_TEST_MISSING_DIR}/other"},
			{"relative", "relative/$OBTC_TEST_EMPTY_DIR/db"},
			{"unclosed", "relative/${OBTC_TEST_BASE_DIR/db"},
			{"empty name", "relative/${}/db"},
		} {
			t.Run(opt+"/"+tc.name, func(t *testing.T) {
				before := activeNetParams
				config, network, err := startupConfig(t, "", "--obtcregtest", "--"+opt+"="+tc.path)
				require.ErrorContains(t, err, opt)
				require.Nil(t, config)
				require.Same(t, before, network)
			})
		}
	}
	require.NoDirExists(t, filepath.Join(root, "other"))
	require.NoDirExists(t, filepath.Join(root, "relative"))
	require.NoDirExists(t, filepath.Join(root, netName(&obtcRegTestParams)))
	// An explicit relative path and a corrected variable remain supported.
	t.Setenv("OBTC_TEST_EMPTY_DIR", "archive")
	c, network, err := startupConfig(t, "", "--obtcregtest", "--datadir=.",
		"--logdir=$OBTC_TEST_BASE_DIR/$OBTC_TEST_EMPTY_DIR/../logs")
	require.NoError(t, err)
	require.Equal(t, netName(network), c.DataDir)
	require.Equal(t, filepath.Join(root, "logs", netName(network)), c.LogDir)
}

func TestNodeDirectoryLiteralBase(t *testing.T) {
	root := t.TempDir()
	t.Setenv("OBTC_TEST_PATH", "subfolder")
	old := defaultHomeDir
	t.Cleanup(func() { defaultHomeDir = old })
	appBase := filepath.Join(root, "cash$OBTC_TEST_PATH", "Application Support")
	defaultHomeDir = filepath.Join(appBase, "Btcd")
	for _, tc := range []struct{ input, want string }{
		{"~", appBase},
		{"~/data/$OBTC_TEST_PATH", filepath.Join(appBase, "data", "subfolder")},
		{"./$OBTC_TEST_PATH/../logs", "logs"},
	} {
		got, err := cleanAndExpandPath(tc.input)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
}

// A failed first run must leave the destination available for a retry.
// Another startup may create the configuration while the sample is read.
func TestFirstRunConfigPublication(t *testing.T) {
	dir := t.TempDir()
	previous := os.Args
	t.Cleanup(func() { os.Args = previous })
	os.Args = []string{filepath.Join(dir, "obtcd")}
	sample := filepath.Join(dir, sampleConfigFilename)
	dst := filepath.Join(dir, "home", "node.conf")
	require.NoError(t, os.Mkdir(sample, 0700))
	require.Error(t, createDefaultConfigFile(dst))
	require.NoFileExists(t, dst)
	require.NoError(t, os.Remove(sample))

	original := "maxpeers=3\nlogdir=operator-logs"
	require.NoError(t, os.WriteFile(sample, []byte(original), 0600))
	require.NoError(t, createDefaultConfigFile(dst))
	checkLegacyFile(t, dst, original)
	require.NoError(t, os.WriteFile(sample, []byte("maxpeers=8\n"), 0600))
	require.ErrorIs(t, createDefaultConfigFile(dst), os.ErrExist)
	checkLegacyFile(t, dst, original)
	files, err := os.ReadDir(filepath.Dir(dst))
	require.NoError(t, err)
	require.Len(t, files, 1)
}

func TestNodeConfigSampleRetry(t *testing.T) {
	p := legacyFixture(t)
	prevArgs, prevLog, prevNet := os.Args, logRotator, activeNetParams
	logRotator = nil
	defer func() {
		require.NoError(t, closeLogRotator())
		os.Args, logRotator, activeNetParams = prevArgs, prevLog, prevNet
	}()
	for _, logger := range subsystemLoggers {
		defer logger.SetLevel(logger.Level())
	}
	sample := filepath.Join(p.root, sampleConfigFilename)
	require.NoError(t, os.Mkdir(sample, 0700))
	logs := filepath.Join(p.root, "logs")
	os.Args = []string{filepath.Join(p.root, "obtcd"), "--norpc", "--nodnsseed",
		"--obtcregtest", "--logdir=" + logs}
	_, _, err := loadConfig()
	require.ErrorContains(t, err, sampleConfigFilename)
	require.NoFileExists(t, defaultConfigFile)
	require.NoDirExists(t, logs)
	require.Same(t, prevNet, activeNetParams)

	require.NoError(t, os.Remove(sample))
	legacyFile(t, sample, "maxpeers=3\n")
	c, _, err := loadConfig()
	require.NoError(t, err)
	require.Equal(t, 3, c.MaxPeers)
	checkLegacyFile(t, defaultConfigFile, "maxpeers=3\n")
}

// Explicitly selecting the usual config path must work even when a test
// network normally skips loading the operator's default file.
func TestNodeExplicitDefaultPath(t *testing.T) {
	legacyFixture(t)
	legacyFile(t, defaultConfigFile, "maxpeers=37\n")
	for _, flag := range []string{"--regtest", "--simnet", "--signet", "--obtcregtest"} {
		t.Run(flag, func(t *testing.T) {
			c, _, err := startupConfig(t, "", flag, "--configfile="+defaultConfigFile)
			require.NoError(t, err)
			require.Equal(t, defaultConfigFile, c.ConfigFile)
			require.Equal(t, 37, c.MaxPeers)
		})
	}
}

// A service can start the node through PATH from an unrelated directory.
// The sample installed with the executable must be the one that is used.
func TestNodeConfigFromPath(t *testing.T) {
	if len(os.Args) == 4 && os.Args[2] == "--" && os.Args[3] == "first-run" {
		require.Equal(t, filepath.Base(os.Args[0]), os.Args[0])
		require.NoError(t, createDefaultConfigFile("node.conf"))
		return
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	bin, work := t.TempDir(), t.TempDir()
	name := filepath.Base(executable)
	installed := filepath.Join(bin, name)
	in, err := os.Open(executable)
	require.NoError(t, err)
	defer in.Close()
	out, err := os.OpenFile(installed, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	require.NoError(t, err)
	_, err = io.Copy(out, in)
	require.NoError(t, out.Close())
	require.NoError(t, err)

	const bundled = "maxpeers=31\n"
	legacyFile(t, filepath.Join(bin, sampleConfigFilename), bundled)
	legacyFile(t, filepath.Join(work, sampleConfigFilename), "maxpeers=9\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, "-test.run=^TestNodeConfigFromPath$", "--", "first-run")
	cmd.Dir = work
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	checkLegacyFile(t, filepath.Join(work, "node.conf"), bundled)
	checkLegacyFile(t, filepath.Join(work, sampleConfigFilename), "maxpeers=9\n")
}
