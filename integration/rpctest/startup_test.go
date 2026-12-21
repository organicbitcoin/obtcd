//go:build !rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpctest

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

// Use the test binary as a local child without starting the tagged
// integration suite's TestMain in the subprocess.
func TestHarnessChild(t *testing.T) {
	if os.Getenv("RPCTEST_CHILD") != "1" {
		return
	}
	if ready := os.Getenv("RPCTEST_CHILD_READY"); ready != "" {
		signal.Ignore(os.Interrupt)
		require.NoError(t, os.WriteFile(ready, []byte("ready"), 0o600))
	}
	time.Sleep(30 * time.Second)
}

func newStartupHarness(t *testing.T) *Harness {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	h, err := New(&chaincfg.SimNetParams, nil, nil, exe)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.TearDown()) })
	cmd := exec.Command(exe, "-test.run=^TestHarnessChild$")
	cmd.Env = append(os.Environ(), "RPCTEST_CHILD=1")
	h.node.cmd = cmd
	return h
}

func TestHarnessConnectFailure(t *testing.T) {
	h := newStartupHarness(t)
	// A real socket with the wrong protocol fails the WebSocket dial,
	// but is a valid address for the lazy HTTP batch client.
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	h.node.config.rpcListen = server.Listener.Addr().String()
	h.MaxConnRetries = 1
	err := h.connectRPCClient()
	require.Error(t, err)
	require.NotContains(t, err.Error(), "%!w")
	require.Error(t, errors.Unwrap(err))
	require.Nil(t, h.Client)
	require.Nil(t, h.BatchClient)
	h.MaxConnRetries = 0
	require.ErrorContains(t, h.connectRPCClient(), "MaxConnRetries")
}

func TestHarnessSetupFailure(t *testing.T) {
	for _, step := range []string{"exec", "pid", "rpc"} {
		t.Run(step, func(t *testing.T) {
			h := newStartupHarness(t)
			h.MaxConnRetries = 1
			h.node.config.rpcListen = "127.0.0.1:99999"
			switch step {
			case "exec":
				h.node.cmd = exec.Command(filepath.Join(h.testNodeDir, "missing"))
			case "pid":
				require.NoError(t, os.Mkdir(filepath.Join(h.testNodeDir, "btcd.pid"), 0o700))
			}
			err := h.SetUp(false, 0)
			require.Error(t, err)
			if step == "rpc" {
				var addrErr *net.AddrError
				require.ErrorAs(t, err, &addrErr)
			}
			if step != "exec" {
				require.NotNil(t, h.node.cmd.ProcessState, "child must be reaped")
			}
			require.NotContains(t, ActiveHarnesses(), h)
			require.NoDirExists(t, h.testNodeDir)
			require.NoError(t, h.TearDown(), "deferred teardown after setup failure")
		})
	}
}

func TestHarnessTearDownTwice(t *testing.T) {
	h := newStartupHarness(t)
	require.NoError(t, h.node.start())
	require.ErrorContains(t, h.SetUp(false, 0), "already started")
	require.FileExists(t, h.node.pidFile)
	require.NoError(t, h.TearDown())
	require.NotNil(t, h.node.cmd.ProcessState)
	require.NoDirExists(t, h.testNodeDir)
	// A repeated teardown must never remove a subsequently reused path.
	require.NoError(t, os.Mkdir(h.testNodeDir, 0o700))
	t.Cleanup(func() { require.NoError(t, os.Remove(h.testNodeDir)) })
	require.NoError(t, h.TearDown())
	require.DirExists(t, h.testNodeDir)
	require.ErrorContains(t, h.SetUp(false, 0), "already torn down")
}

func TestHarnessChildIgnoresInterrupt(t *testing.T) {
	h := newStartupHarness(t)
	ready := filepath.Join(h.testNodeDir, "ready")
	h.node.cmd.Env = append(h.node.cmd.Env, "RPCTEST_CHILD_READY="+ready)
	require.NoError(t, h.node.start())
	require.Eventually(t, func() bool {
		_, err := os.Stat(ready)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, h.node.stopAfter(20*time.Millisecond))
	require.NotNil(t, h.node.cmd.ProcessState)
	require.False(t, h.node.cmd.ProcessState.Success())
}

func TestHarnessBuildError(t *testing.T) {
	// No local compiler means New must report the original error without
	// falling back to an unrelated btcd executable on PATH.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TMP", os.Getenv("TMPDIR"))
	t.Setenv("TEMP", os.Getenv("TMPDIR"))
	dir, err := baseDir()
	require.NoError(t, err)
	h, err := New(&chaincfg.SimNetParams, nil, nil, "")
	if h != nil {
		t.Cleanup(func() { _ = h.TearDown() })
	}
	require.Error(t, err)
	require.ErrorIs(t, err, exec.ErrNotFound)
	require.Nil(t, h)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}
