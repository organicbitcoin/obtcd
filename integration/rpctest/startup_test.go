//go:build !rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpctest

import (
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

// Use the test binary as a local child for startup and shutdown tests.
func TestHarnessChild(t *testing.T) {
	if os.Getenv("RPCTEST_CHILD") == "failure" {
		os.Exit(23)
	}
	if os.Getenv("RPCTEST_CHILD") != "1" {
		return
	}
	if ready := os.Getenv("RPCTEST_CHILD_READY"); ready != "" {
		signal.Ignore(os.Interrupt)
		require.NoError(t, os.WriteFile(ready, []byte("ready"), 0o600))
	}
	time.Sleep(30 * time.Second)
}

// Wait for the child to close its output without collecting its process
// status. The harness must observe that status itself during teardown.
func exitedHarness(t *testing.T) *Harness {
	t.Helper()
	h := newStartupHarness(t)
	h.node.cmd.Env = append(h.node.cmd.Env, "RPCTEST_CHILD=failure")
	stdout, err := h.node.cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, h.node.start())
	_, err = io.Copy(io.Discard, stdout)
	require.NoError(t, err)
	return h
}

func TestHarnessNodeFailure(t *testing.T) {
	h := exitedHarness(t)
	var exit *exec.ExitError
	require.ErrorAs(t, h.TearDown(), &exit)
	require.Equal(t, 23, exit.ExitCode())
	require.NoDirExists(t, h.testNodeDir)
	require.NotContains(t, ActiveHarnesses(), h)
	require.NoError(t, h.TearDown())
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
	err := h.node.stopAfter(20 * time.Millisecond)
	if runtime.GOOS == "windows" {
		require.NoError(t, err) // Windows always requests os.Kill.
	} else {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit, "an unresponsive node needed a forced stop")
	}
	require.NotNil(t, h.node.cmd.ProcessState)
	require.False(t, h.node.cmd.ProcessState.Success())
}

func privateHarnessDir(t *testing.T) string {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TMP", os.Getenv("TMPDIR"))
	t.Setenv("TEMP", os.Getenv("TMPDIR"))
	dir, err := baseDir()
	require.NoError(t, err)
	return dir
}

func TestHarnessBuildError(t *testing.T) {
	// No local compiler means New must report the original error without
	// falling back to an unrelated btcd executable on PATH.
	t.Setenv("PATH", t.TempDir())
	dir := privateHarnessDir(t)
	h, err := New(&chaincfg.SimNetParams, nil, nil, "")
	if h != nil {
		t.Cleanup(func() { require.NoError(t, h.TearDown()) })
	}
	require.Error(t, err)
	require.ErrorIs(t, err, exec.ErrNotFound)
	require.Nil(t, h)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestHarnessExecutableLifetime(t *testing.T) {
	dir := privateHarnessDir(t)
	makeHarness := func(custom string) *Harness {
		t.Helper()
		h, err := New(&chaincfg.SimNetParams, nil, nil, custom)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, h.TearDown()) })
		return h
	}
	first := makeHarness("")
	second := makeHarness("")
	program := first.node.config.exe
	require.FileExists(t, program)
	require.Equal(t, program, second.node.config.exe)
	// Another process may still target the old, shared location.
	// Use a private test root and never replace that other process's file.
	shared := filepath.Join(dir, filepath.Base(program))
	require.NotEqual(t, shared, program)
	require.NoError(t, os.WriteFile(shared, []byte("other checkout"), 0600))

	require.NoError(t, first.TearDown())
	require.FileExists(t, program)
	require.NoError(t, second.TearDown())
	require.NoFileExists(t, program)
	require.NoDirExists(t, filepath.Dir(program))

	// A later group cannot reuse the removed executable, and a custom
	// executable remains the caller's property even after TearDownAll.
	custom := makeHarness(shared)
	require.Equal(t, shared, custom.node.config.exe)
	third := makeHarness("")
	current := third.node.config.exe
	require.NotEqual(t, program, current)
	require.FileExists(t, current)
	require.NoError(t, TearDownAll())
	require.NoFileExists(t, current)
	got, err := os.ReadFile(shared)
	require.NoError(t, err)
	require.Equal(t, "other checkout", string(got))
}

func TestHarnessTearDownAllFailures(t *testing.T) {
	// Whichever child is visited first, its failed exit must not keep
	// the other process or either test directory alive.
	a, b := exitedHarness(t), exitedHarness(t)
	err := TearDownAll()
	var failures interface{ Unwrap() []error }
	require.ErrorAs(t, err, &failures)
	require.Len(t, failures.Unwrap(), 2)
	for _, h := range []*Harness{a, b} {
		require.NotNil(t, h.node.cmd.ProcessState)
		require.Equal(t, 23, h.node.cmd.ProcessState.ExitCode())
		require.NoDirExists(t, h.testNodeDir)
		require.NotContains(t, ActiveHarnesses(), h)
	}
	require.NoError(t, TearDownAll())
}

func TestHarnessNetworkArgs(t *testing.T) {
	// Construct configs only. No process or connection is needed.
	exe, err := os.Executable()
	require.NoError(t, err)
	for _, params := range []*chaincfg.Params{nil, {}} {
		h, err := New(params, nil, nil, exe)
		require.Error(t, err)
		require.Nil(t, h)
	}
	for _, tc := range []struct {
		net  *chaincfg.Params
		flag string
	}{
		{&chaincfg.MainNetParams, ""},
		{&chaincfg.TestNet3Params, "--testnet"},
		{&chaincfg.TestNet4Params, "--testnet4"},
		{&chaincfg.RegressionNetParams, "--regtest"},
		{&chaincfg.SimNetParams, "--simnet"},
		{&chaincfg.ObtcMainNetParams, "--obtcmainnet"},
		{&chaincfg.ObtcMainNet72hParams, "--obtcmainnet72h"},
		{&chaincfg.ObtcTestNetParams, "--obtctestnet"},
		{&chaincfg.ObtcRegTestParams, "--obtcregtest"},
	} {
		t.Run(tc.net.Name, func(t *testing.T) {
			args := []string{"--nolisten", "untouched", "spare"}
			h, err := New(tc.net, nil, args[:1], exe)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, h.TearDown()) })
			require.Equal(t, []string{"--nolisten", "untouched", "spare"}, args)
			args[0] = "--other"
			want := []string{"--nolisten"}
			if tc.flag != "" {
				want = append(want, tc.flag)
			}
			extra := h.node.config.extra
			require.Len(t, extra, len(want)+1)
			require.Equal(t, want, extra[:len(want)])
			require.Contains(t, extra[len(want)], "--miningaddr=")
		})
	}
}

func TestHarnessSetupBounds(t *testing.T) {
	for _, tc := range []struct {
		outputs  uint32
		attempts int
		delay    time.Duration
		err      string
	}{
		{math.MaxUint32, 1, 0, "chain height"},
		{math.MaxInt32 - uint32(chaincfg.SimNetParams.CoinbaseMaturity) + 1, 1, 0, "chain height"},
		{0, 0, 0, "MaxConnRetries"},
		{0, 1, -1, "ConnectionRetryTimeout"},
		{0, 3, math.MaxInt64/2 + 1, "ConnectionRetryTimeout"},
	} {
		h := newStartupHarness(t)
		h.MaxConnRetries = tc.attempts
		h.ConnectionRetryTimeout = tc.delay
		require.ErrorContains(t, h.SetUp(true, tc.outputs), tc.err)
		require.Nil(t, h.node.cmd.Process)
		require.NoDirExists(t, h.testNodeDir)
		require.NotContains(t, ActiveHarnesses(), h)
	}
	h := &Harness{MaxConnRetries: 3, ConnectionRetryTimeout: math.MaxInt64 / 2}
	require.NoError(t, h.checkRetrySchedule())
	h.ConnectionRetryTimeout = 0
	require.NoError(t, h.checkRetrySchedule())
}

func TestHarnessRegistryWhileDraining(t *testing.T) {
	for _, name := range []string{"single", "all"} {
		t.Run(name, func(t *testing.T) {
			h := newStartupHarness(t)
			h.wallet.Start()
			// Hold an accepted update so the teardown is known to be
			// waiting for the syncer, just as it could wait for a callback.
			h.wallet.Lock()
			locked := true
			defer func() {
				if locked {
					h.wallet.Unlock()
				}
			}()
			h.wallet.IngestBlock(1, nil, nil)
			done := make(chan error, 1)
			stop := h.TearDown
			if name == "all" {
				stop = TearDownAll
			}
			go func() { done <- stop() }()
			require.Eventually(t, func() bool {
				h.wallet.chainMtx.Lock()
				defer h.wallet.chainMtx.Unlock()
				return h.wallet.chainStopped
			}, 5*time.Second, time.Millisecond)
			active := make(chan []*Harness, 1)
			go func() { active <- ActiveHarnesses() }()
			select {
			case list := <-active:
				require.Contains(t, list, h)
			case <-time.After(2 * time.Second):
				t.Fatal("registry blocked by an unfinished shutdown")
			}
			again := make(chan error, 1)
			go func() { again <- h.TearDown() }()
			h.wallet.Unlock()
			locked = false
			require.NoError(t, <-done)
			require.NoError(t, <-again)
			require.NotContains(t, ActiveHarnesses(), h)
			require.NoDirExists(t, h.testNodeDir)
			require.EqualValues(t, 1, h.wallet.SyncedHeight())
		})
	}
}
