// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btclog"
	"github.com/stretchr/testify/require"
)

// Run the node entry point without public listeners or discovery. Use the
// same private home on every invocation to exercise real database reopen.
func nodeMainArgs(t *testing.T) []string {
	t.Helper()
	if runtime.GOOS == "openbsd" {
		t.Skip("the node drops process-wide filesystem permissions on OpenBSD")
	}
	home := t.TempDir()
	path := filepath.Join(home, "test.conf")
	require.NoError(t, os.WriteFile(path, nil, 0600))
	previousArgs, previousHome := os.Args, defaultHomeDir
	previousNet, previousConfig := activeNetParams, cfg
	previousLog, previousRequests := logRotator, shutdownRequestChannel
	t.Cleanup(func() {
		os.Args, defaultHomeDir = previousArgs, previousHome
		activeNetParams, cfg = previousNet, previousConfig
		logRotator, shutdownRequestChannel = previousLog, previousRequests
	})
	for _, logger := range subsystemLoggers {
		level := logger.Level()
		t.Cleanup(func() { logger.SetLevel(level) })
	}
	defaultHomeDir = home
	logRotator = nil
	shutdownRequestChannel = make(chan struct{})
	return []string{"obtcd", "--configfile=" + path, "--datadir=" + filepath.Join(home, "data"),
		"--logdir=" + filepath.Join(home, "logs"), "--debuglevel=error",
		"--obtcregtest", "--norpc", "--nolisten", "--nodnsseed", "--utxocachemaxsize=8"}
}

func TestNodeMainStartupFailure(t *testing.T) {
	args := nodeMainArgs(t)
	profile := filepath.Join(defaultHomeDir, "profile")
	os.Args = append(args, "--cpuprofile="+profile, "--traceprofile="+profile)
	require.ErrorContains(t, btcdMain(nil), "same file")
	require.Nil(t, logRotator, "a later startup must not reuse a closed log")
	require.NoDirExists(t, filepath.Join(defaultHomeDir, "data"))
	// An existing regular file cannot hold the block database.
	os.Args = append(args, "--datadir="+profile)
	require.Error(t, btcdMain(nil))
	require.Nil(t, logRotator)
	require.FileExists(t, profile)
	os.Args = append(args, "--profile=1")
	require.ErrorContains(t, btcdMain(nil), "profile port")
	require.Nil(t, logRotator)
	os.Args = append(args, "--unknown-option")
	require.ErrorContains(t, btcdMain(nil), "unknown")
	require.Nil(t, logRotator)
}

func TestNodeMainRestart(t *testing.T) {
	os.Args = nodeMainArgs(t)
	for _, waitReady := range []bool{true, false, true} {
		ready := make(chan *server)
		done := make(chan error, 1)
		go func() { done <- btcdMain(ready) }()
		// In the middle run, request shutdown without consuming the
		// service notification. A blocked send must not strand the node.
		if waitReady {
			select {
			case s := <-ready:
				require.NotNil(t, s)
			case err := <-done:
				t.Fatalf("node exited before startup: %v", err)
			case <-time.After(15 * time.Second):
				t.Fatal("node did not start")
			}
		}
		select {
		case shutdownRequestChannel <- struct{}{}:
		case err := <-done:
			t.Fatalf("node exited before shutdown request: %v", err)
		case <-time.After(15 * time.Second):
			t.Fatal("node did not receive shutdown request")
		}
		// A subsystem can still emit a final diagnostic while the node is
		// stopping. The file sink must not be closed underneath a writer.
		line := []byte("last subsystem message\n")
		n, err := (logWriter{}).Write(line)
		require.NoError(t, err)
		require.Equal(t, len(line), n)
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(15 * time.Second):
			t.Fatal("node did not stop")
		}
		require.Nil(t, logRotator)
		require.DirExists(t, blockDbPath(cfg.DbType))
	}
}

func TestNodeMainServerStop(t *testing.T) {
	os.Args = nodeMainArgs(t)
	for _, scheduled := range []bool{true, false} {
		ready := make(chan *server)
		done := make(chan error, 1)
		go func() { done <- btcdMain(ready) }()
		select {
		case s := <-ready:
			if scheduled {
				s.ScheduleShutdown(0)
			} else {
				require.NoError(t, s.Stop())
			}
		case err := <-done:
			t.Fatalf("exited before startup: %v", err)
		case <-time.After(15 * time.Second):
			t.Fatal("waiting for node startup")
		}
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			select {
			case shutdownRequestChannel <- struct{}{}:
				<-done
			case <-done:
			}
			t.Fatal("server stopped but main still needed an interrupt")
		}
		require.Nil(t, logRotator)
	}
}

func TestLogRotatorLifecycle(t *testing.T) {
	require.Nil(t, logRotator)
	path := filepath.Join(t.TempDir(), defaultLogFilename)
	t.Cleanup(func() { require.NoError(t, closeLogRotator()) })

	// Concurrent writers share the rotator's byte count. Exercise the
	// writer directly, without relying on a particular logging backend.
	require.NoError(t, initLogRotator(path))
	messages := []string{"database", "peer", "server", "rpc"}
	errs := make(chan error, len(messages))
	for _, message := range messages {
		go func() {
			_, err := (logWriter{}).Write([]byte(message + "\n"))
			errs <- err
		}()
	}
	var writeErr error
	for range messages {
		writeErr = errors.Join(writeErr, <-errs)
	}
	require.NoError(t, writeErr)
	require.NoError(t, closeLogRotator())
	require.NoError(t, closeLogRotator())
	_, err := (logWriter{}).Write([]byte("after shutdown\n"))
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.ElementsMatch(t, messages, strings.Fields(string(data)))
}

func TestNodeMainOutputRetry(t *testing.T) {
	args := nodeMainArgs(t)
	logDir := filepath.Join(defaultHomeDir, "logs", netName(&obtcRegTestParams))
	require.NoError(t, os.MkdirAll(logDir, 0700))
	input := filepath.Join(logDir, defaultLogFilename)
	original := []byte("maxpeers=2\n")
	require.NoError(t, os.WriteFile(input, original, 0600))

	// A maintenance invocation still writes startup diagnostics. The
	// requested log file here is also the configuration being read.
	args = append(args, "--configfile="+input, "--debuglevel=info", "--dropcfindex")
	os.Args = args
	err := btcdMain(nil)
	checkConfig := func() {
		t.Helper()
		got, readErr := os.ReadFile(input)
		require.NoError(t, readErr)
		require.Equal(t, original, got)
		require.Nil(t, logRotator)
	}
	checkConfig()
	require.ErrorContains(t, err, "configuration")
	require.NoDirExists(t, filepath.Join(defaultHomeDir, "data"))

	args = append(args, "--logdir="+filepath.Join(defaultHomeDir, "newlogs"))
	os.Args = append(args, "--memprofile="+input)
	require.ErrorContains(t, btcdMain(nil), "configuration")
	checkConfig()
	require.NoDirExists(t, filepath.Join(defaultHomeDir, "data"))

	os.Args = args
	require.NoError(t, btcdMain(nil))
	checkConfig()
	require.Equal(t, 2, cfg.MaxPeers)
	require.DirExists(t, blockDbPath(cfg.DbType))
}

func TestNodeMainLoggingRetry(t *testing.T) {
	args := nodeMainArgs(t)
	logs := filepath.Join(defaultHomeDir, "logs")
	setLogLevels("warn")
	for _, flag := range []string{"--debuglevel=no-such-level", "--profile=1",
		"--prune=100", "--blockmaxsize=987", "--txindex"} {
		os.Args = append(args, "--droptxindex", flag)
		require.Error(t, btcdMain(nil), flag)
		require.Nil(t, logRotator)
		require.Equal(t, btclog.LevelWarn, peerLog.Level(), flag)
		require.Equal(t, btclog.LevelWarn, btcdLog.Level(), flag)
		require.NoDirExists(t, logs)
	}
	// A subsystem override starts from the node defaults on a fresh
	// invocation, even after a previous run set a global log level.
	os.Args = append(args, "--dropcfindex")
	require.NoError(t, btcdMain(nil))
	require.Equal(t, btclog.LevelError, peerLog.Level())
	os.Args = append(args, "--dropcfindex", "--debuglevel=BTCD=trace")
	require.NoError(t, btcdMain(nil))
	require.Equal(t, btclog.LevelTrace, btcdLog.Level())
	require.Equal(t, btclog.LevelInfo, peerLog.Level())
	require.Nil(t, logRotator)
}

func TestNodeMainPeerProfileRetry(t *testing.T) {
	args := append(nodeMainArgs(t), "--dropcfindex")
	dir := filepath.Join(defaultHomeDir, "data", netName(&obtcRegTestParams))
	require.NoError(t, os.MkdirAll(dir, 0700))
	peers := filepath.Join(dir, "peers.json")
	os.Args = append(args, "--memprofile="+peers)
	require.ErrorContains(t, btcdMain(nil), "peer snapshot")
	require.NoFileExists(t, peers)
	require.Nil(t, logRotator)

	// A maintenance invocation starts profiling before it opens the
	// database. A conflict must leave the previous snapshot intact.
	require.NoError(t, os.WriteFile(peers, []byte("previous"), 0600))
	require.ErrorContains(t, btcdMain(nil), "peer snapshot")
	require.NoDirExists(t, blockDbPath(cfg.DbType))
	profile := filepath.Join(dir, "heap")
	os.Args = append(args, "--memprofile="+profile)
	require.NoError(t, btcdMain(nil))
	checkProfileFile(t, profile)
	require.DirExists(t, blockDbPath(cfg.DbType))
	data, err := os.ReadFile(peers)
	require.NoError(t, err)
	require.Equal(t, "previous", string(data))
}

// An isolated node with generation enabled waits for a peer. It must still
// report its state, accept worker changes and stop without a readiness event.
func TestNodeMainGenerationRestart(t *testing.T) {
	args := restartMiningArgs(t)
	var previous *server
	for _, start := range [][]string{append(args, "--generate"), args} {
		withRestartNode(t, start, func(s *server) {
			rpc := &rpcServer{cfg: rpcserverConfig{
				Chain: s.chain, ChainParams: s.chainParams, CPUMiner: s.cpuMiner, TxMemPool: s.txMemPool,
			}}
			check := func(running bool) {
				t.Helper()
				got, err := handleGetGenerate(rpc, nil, nil)
				require.NoError(t, err)
				require.Equal(t, running, got)
				speed, err := handleGetHashesPerSec(rpc, nil, nil)
				require.NoError(t, err)
				require.EqualValues(t, 0, speed)
				result, err := handleGetMiningInfo(rpc, nil, nil)
				require.NoError(t, err)
				info := result.(*btcjson.GetMiningInfoResult)
				require.Equal(t, running, info.Generate)
				require.Equal(t, s.cpuMiner.NumWorkers(), info.GenProcLimit)
				require.Zero(t, info.Blocks)
				require.Zero(t, info.PooledTx)
				require.Zero(t, info.HashesPerSec)
			}
			check(previous == nil)
			workers := 0
			_, err := handleSetGenerate(rpc, btcjson.NewSetGenerateCmd(true, &workers), nil)
			require.NoError(t, err)
			check(false)
			workers = 1
			_, err = handleSetGenerate(rpc, btcjson.NewSetGenerateCmd(true, &workers), nil)
			require.NoError(t, err)
			check(true)
			require.EqualValues(t, 1, s.cpuMiner.NumWorkers())
			previous = s
		})
		require.False(t, previous.cpuMiner.IsMining())
		require.Zero(t, previous.cpuMiner.HashesPerSecond())
	}
}

// Profiling starts before the database opens, even for an index command.
// Pointing an output at storage must not truncate an existing block file
// or create a file where ffldb expects to create a directory.
func TestNodeMainDatabaseProfileRetry(t *testing.T) {
	for _, path := range []string{"database root", "block file", "linked block", "metadata", "new block file"} {
		t.Run(path, func(t *testing.T) {
			args := nodeMainArgs(t)
			data := filepath.Join(defaultHomeDir, "data", netName(&obtcRegTestParams))
			require.NoError(t, os.MkdirAll(data, 0700))
			root := filepath.Join(data, "blocks_ffldb")
			output := root
			var before []byte
			if path != "database root" {
				runMaintenanceNode(t, append(args, "--expiryindex"))
				switch path {
				case "block file":
					output = filepath.Join(root, "000000000.fdb")
				case "linked block":
					output = filepath.Join(data, "saved-block")
					require.NoError(t, os.Link(filepath.Join(root, "000000000.fdb"), output))
				case "metadata":
					output = filepath.Join(root, "metadata", "CURRENT")
				case "new block file":
					output = filepath.Join(root, "000000001.fdb")
				}
				if path != "new block file" {
					var err error
					before, err = os.ReadFile(output)
					require.NoError(t, err)
				}
			}
			os.Args = append(args, "--dropcfindex", "--memprofile="+output)
			err := btcdMain(nil)
			require.Nil(t, logRotator)
			if before == nil {
				require.NoFileExists(t, output)
			} else {
				after, err := os.ReadFile(output)
				require.NoError(t, err)
				require.Equal(t, before, after)
			}
			require.ErrorContains(t, err, "block database")
			profile := filepath.Join(data, "blocks_ffldb.heap")
			os.Args = append(args, "--dropcfindex", "--memprofile="+profile)
			require.NoError(t, btcdMain(nil))
			checkProfileFile(t, profile)
			require.DirExists(t, root)
		})
	}
}

// An operator may start the same node from a shell and then a service
// with a different environment. Never create an unrelated chain in the
// service's working directory when the data volume variable is missing.
func TestNodeMainDirectoryRetry(t *testing.T) {
	working := t.TempDir()
	t.Chdir(working)
	data := filepath.Join(t.TempDir(), "node state")
	t.Setenv("OBTC_RESTART_VOLUME", data)
	args := append(restartNodeArgs(t), "--datadir=${OBTC_RESTART_VOLUME}")
	var want expiryForkState
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, 4)
		require.Equal(t, filepath.Join(data, netName(&obtcRegTestParams)), cfg.DataDir)
		want = restartExpiryState(t, s)
	})
	require.NoError(t, os.Unsetenv("OBTC_RESTART_VOLUME"))
	require.ErrorContains(t, requireNodeStartupError(t, args), "OBTC_RESTART_VOLUME")
	files, err := os.ReadDir(working)
	require.NoError(t, err)
	require.Empty(t, files)

	t.Setenv("OBTC_RESTART_VOLUME", data)
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, want, restartExpiryState(t, s))
		generateRestartBlocks(t, s, 1)
		require.EqualValues(t, 5, s.chain.BestSnapshot().Height)
	})
}

func TestNodeMainProfileDirectoryRetry(t *testing.T) {
	for _, name := range []string{"base", "network"} {
		t.Run(name, func(t *testing.T) {
			args := nodeMainArgs(t)
			base := filepath.Join(defaultHomeDir, "data")
			network := filepath.Join(base, netName(&obtcRegTestParams))
			output := base
			if name == "network" {
				require.NoError(t, os.Mkdir(base, 0700))
				output = network
			}
			os.Args = append(args, "--dropcfindex", "--memprofile="+output)
			err := btcdMain(nil)
			_, statErr := os.Stat(output)
			require.ErrorIs(t, statErr, os.ErrNotExist, "profile occupied the data directory after %v", err)
			require.ErrorContains(t, err, "block database")
			// A corrected retry must not need manual cleanup.
			profile := filepath.Join(defaultHomeDir, "node.heap")
			os.Args = append(args, "--dropcfindex", "--memprofile="+profile)
			require.NoError(t, btcdMain(nil))
			checkProfileFile(t, profile)
			require.DirExists(t, filepath.Join(network, "blocks_ffldb"))
		})
	}
}

// Logging starts before ffldb opens, including during maintenance. A linked
// log must not append startup diagnostics to an existing data file.
func TestNodeLogDataRetry(t *testing.T) {
	for _, name := range []string{"block", "metadata", "peers", "inside database"} {
		t.Run(name, func(t *testing.T) {
			args := nodeMainArgs(t)
			network := netName(&obtcRegTestParams)
			data := filepath.Join(defaultHomeDir, "data", network)
			db := filepath.Join(data, "blocks_ffldb")
			logs := filepath.Join(defaultHomeDir, "custom")
			var original string
			switch name {
			case "block":
				original = filepath.Join(db, "000000000.fdb")
			case "metadata":
				original = filepath.Join(db, "metadata", "CURRENT")
			case "peers":
				original = filepath.Join(data, "peers.json")
			default:
				logs = db
			}
			logFile := filepath.Join(logs, network, defaultLogFilename)
			if original != "" {
				legacyFile(t, original, "previous")
				require.NoError(t, os.MkdirAll(filepath.Dir(logFile), 0700))
				require.NoError(t, os.Link(original, logFile))
			}
			// Stop at config parsing so a test failure cannot try to
			// open the small fixture as a database.
			os.Args = append(args, "--logdir="+logs, "--debuglevel=info")
			prevNet := activeNetParams
			t.Cleanup(func() { require.NoError(t, closeLogRotator()) })
			_, _, err := loadConfig()
			if original != "" {
				checkLegacyFile(t, original, "previous")
			} else {
				require.NoDirExists(t, db)
			}
			require.ErrorContains(t, err, "log file")
			require.Nil(t, logRotator)
			require.Same(t, prevNet, activeNetParams)
			os.Args = args
			_, _, err = loadConfig()
			require.NoError(t, err)
			require.NotNil(t, logRotator)
		})
	}
}

// Legacy regtest resets its database on every start. Reject a configuration
// in the reset path while the operator can still move it out of the way.
func TestNodeRegressionConfigRetry(t *testing.T) {
	for _, name := range []string{"database file", "inside database", "file link", "directory link"} {
		t.Run(name, func(t *testing.T) {
			args := nodeMainArgs(t)
			for i, arg := range args {
				if arg == "--obtcregtest" {
					args[i] = "--regtest"
				}
			}
			db := filepath.Join(defaultHomeDir, "data", netName(&regressionNetParams), "blocks_ffldb")
			const settings = "maxpeers=3\n"
			input := db
			moved := filepath.Join(defaultHomeDir, "moved.conf")
			switch name {
			case "file link", "directory link":
				// Resetting the link would invalidate the next startup
				// even though the target itself is outside the database.
				settingsDir := filepath.Join(defaultHomeDir, "settings")
				moved = filepath.Join(settingsDir, "node.conf")
				legacyFile(t, moved, settings)
				require.NoError(t, os.MkdirAll(db, 0700))
				if name == "file link" {
					input = filepath.Join(db, "node.conf")
					require.NoError(t, os.Symlink(moved, input))
				} else {
					link := filepath.Join(db, "settings")
					require.NoError(t, os.Symlink(settingsDir, link))
					input = filepath.Join(link, "node.conf")
				}
			default:
				if name == "inside database" {
					input = filepath.Join(db, "settings", "node.conf")
				}
				legacyFile(t, input, settings)
			}
			os.Args = append(args, "--configfile="+input)
			t.Cleanup(func() { require.NoError(t, closeLogRotator()) })
			_, _, err := loadConfig()
			require.ErrorContains(t, err, "configuration")
			require.ErrorContains(t, err, "block database")
			require.Nil(t, logRotator)
			checkLegacyFile(t, input, settings)

			if name == "database file" || name == "inside database" {
				require.NoError(t, os.Rename(input, moved))
			}
			withRestartNode(t, append(args, "--configfile="+moved), func(s *server) {
				require.Equal(t, 3, cfg.MaxPeers)
				require.Zero(t, s.chain.BestSnapshot().Height)
			})
			checkLegacyFile(t, moved, settings)
			require.DirExists(t, db)
		})
	}
}

func TestNodePeerConfigRetry(t *testing.T) {
	for _, name := range []string{"same path", "linked path"} {
		t.Run(name, func(t *testing.T) {
			args := nodeMainArgs(t)
			dir := filepath.Join(defaultHomeDir, "data", netName(&obtcRegTestParams))
			peers := filepath.Join(dir, "peers.json")
			const settings = "maxpeers=3\n"
			legacyFile(t, peers, settings)
			input := peers
			fixed := filepath.Join(defaultHomeDir, "node.conf")
			if name == "linked path" {
				require.NoError(t, os.Link(peers, fixed))
				input = fixed
			}
			os.Args = append(args, "--configfile="+input)
			t.Cleanup(func() { require.NoError(t, closeLogRotator()) })
			_, _, err := loadConfig()
			require.ErrorContains(t, err, "peer snapshot")
			require.ErrorContains(t, err, "configuration")
			require.Nil(t, logRotator)
			require.NoDirExists(t, filepath.Join(dir, "blocks_ffldb"))
			checkLegacyFile(t, input, settings)

			if name == "same path" {
				require.NoError(t, os.Rename(peers, fixed))
			} else {
				require.NoError(t, os.Remove(peers))
			}
			withRestartNode(t, append(args, "--configfile="+fixed), func(s *server) {
				require.Equal(t, 3, cfg.MaxPeers)
				require.Zero(t, s.chain.BestSnapshot().Height)
			})
			checkLegacyFile(t, fixed, settings)
			data, err := os.ReadFile(peers)
			require.NoError(t, err)
			require.True(t, json.Valid(data))
		})
	}
}
