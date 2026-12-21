// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

func TestStateMissingAndLegacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")
	load := func() *keyManager {
		t.Helper()
		km, err := loadKeyManager(path, &chaincfg.ObtcRegTestParams, "primary")
		require.NoError(t, err)
		return km
	}
	km := load()
	require.EqualValues(t, 1, km.nextIndex)
	require.NoDirExists(t, filepath.Dir(path))
	require.NoError(t, km.save(path))
	for _, tc := range []struct {
		raw  string
		want uint32
	}{
		{`{"next_index":0}`, 1},
		{`{"next_index":1}`, 1},
		{`{"next_index":4,"future":true}`, 4},
	} {
		require.NoError(t, os.WriteFile(path, []byte(tc.raw), 0o600))
		restored := load()
		require.Equal(t, tc.want, restored.nextIndex)
		require.Len(t, restored.addrs, int(tc.want))
		require.Len(t, restored.scripts, int(tc.want))
	}
}

func TestStateInvalidPreservesOriginal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	for _, bad := range []string{`{}`, `null`, `{"next_index":null}`, `{"next_index":-1}`,
		`{"next_index":4294967296}`, `{"next_index":"1"}`, `{"next_index":1.5}`, `{"next_index":`, ""} {
		require.NoError(t, os.WriteFile(path, []byte(bad), 0o600))
		km, err := loadKeyManager(path, &chaincfg.ObtcRegTestParams, "primary")
		require.ErrorContains(t, err, "state", bad)
		require.Nil(t, km)
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, bad, string(got))
	}
	_, err := loadKeyManager(dir, &chaincfg.ObtcRegTestParams, "primary")
	require.Error(t, err)
}

func TestStatePublication(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")
	old := []byte("{\"next_index\": 1}\n")
	require.NoError(t, os.WriteFile(target, old, 0o644))
	km, err := loadKeyManager(target, &chaincfg.ObtcRegTestParams, "primary")
	require.NoError(t, err)
	address, index, err := km.newAddress()
	require.NoError(t, err)
	// A reader holding the old file must see all of its original bytes.
	if runtime.GOOS == "windows" {
		// An open reader can prevent replacement on Windows.
		require.NoError(t, km.save(target))
	} else {
		reader, err := os.Open(target)
		require.NoError(t, err)
		defer func() { require.NoError(t, reader.Close()) }()
		require.NoError(t, km.save(target))
		previous, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.Equal(t, old, previous)
	}
	current, err := os.ReadFile(target)
	require.NoError(t, err)
	var state persistedState
	require.NoError(t, json.Unmarshal(current, &state))
	require.EqualValues(t, 2, state.NextIndex)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	restored, err := loadKeyManager(target, &chaincfg.ObtcRegTestParams, "primary")
	require.NoError(t, err)
	require.Equal(t, address, restored.addrs[index])
	require.Error(t, km.save(dir))
	require.Error(t, km.save(filepath.Join(target, "child")))
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
}

func TestStateExistingSymlink(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "state.json")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Base(name), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	km := newTestWallet(t).km
	require.Error(t, km.save(link), "do not overwrite a dangling link")
	require.NoError(t, km.save(name))
	release, err := lockStateFile(link, 0)
	require.NoError(t, err)
	defer release()
	_, err = lockStateFile(name, 0)
	require.ErrorIs(t, err, errStateLocked, "link and target must share the same lock")
	_, _, err = km.newAddress()
	require.NoError(t, err)
	require.NoError(t, km.save(link))
	_, err = lockStateFile(name, 0)
	require.ErrorIs(t, err, errStateLocked, "lock must survive replacement")
	info, err := os.Lstat(link)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)
	got, err := loadKeyManager(name, km.net, "primary")
	require.NoError(t, err)
	require.Equal(t, km.nextIndex, got.nextIndex)
}

func TestAddressOnlyCommandsSkipHistory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	// The counter boundary must not be used to size or populate a cache
	// when all we want is a single address.
	raw := []byte(`{"next_index":4294967295}`)
	require.NoError(t, os.WriteFile(file, raw, 0o600))
	args := []string{"--statefile=" + file, "--network=obtcregtest"}
	require.NoError(t, runMiningAddr(args))
	require.ErrorContains(t, runNewAddr(args), "index exhausted")
	after, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, raw, after)

	km, err := openKeyManager(file, &chaincfg.ObtcRegTestParams, "primary")
	require.NoError(t, err)
	require.LessOrEqual(t, len(km.addrs), 1)
	km.nextIndex = math.MaxUint32 - 1
	_, err = km.newAddresses(2)
	require.ErrorContains(t, err, "index exhausted")
	require.Equal(t, uint32(math.MaxUint32-1), km.nextIndex)
	_, err = openKeyManager(file, nil, "primary")
	require.ErrorContains(t, err, "network")
}

func TestAddressOnlyCommandsPersistIndex(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	args := []string{"--statefile=" + file, "--network=obtc-regtest", "--seed-tag=sample"}
	require.NoError(t, runMiningAddr(args))
	require.NoFileExists(t, file)
	require.NoError(t, runNewAddr(args))
	require.NoError(t, runNewAddr(args))
	km, err := loadKeyManager(file, &chaincfg.ObtcRegTestParams, "sample")
	require.NoError(t, err)
	require.EqualValues(t, 3, km.nextIndex)
	require.Len(t, km.addrs, 3)
	require.Len(t, km.scripts, 3)
	require.NotEqual(t, km.addrs[1], km.addrs[2])
}

func TestStateWalletIdentity(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	require.NoError(t, os.WriteFile(file, []byte(`{"next_index":4}`), 0o600))
	args := []string{"--statefile=" + file, "--network=obtcregtest", "--seed-tag=sample-namespace"}
	require.NoError(t, runNewAddr(args))
	before, err := os.ReadFile(file)
	require.NoError(t, err)
	require.NotContains(t, string(before), "sample-namespace")
	var saved persistedState
	require.NoError(t, json.Unmarshal(before, &saved))
	require.Equal(t, chaincfg.ObtcRegTestParams.Name, saved.Network)
	require.NotEmpty(t, saved.MiningAddress)
	require.EqualValues(t, 5, saved.NextIndex)

	require.ErrorContains(t, runNewAddr([]string{
		"--statefile=" + file, "--network=simnet", "--seed-tag=sample-namespace",
	}), "network")
	require.ErrorContains(t, runNewAddr([]string{
		"--statefile=" + file, "--network=obtcregtest", "--seed-tag=other",
	}), "mining address")
	after, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.NoError(t, runNewAddr(args))
	km, err := loadKeyManager(file, &chaincfg.ObtcRegTestParams, "sample-namespace")
	require.NoError(t, err)
	require.EqualValues(t, 6, km.nextIndex)
}

func TestStateWriterExclusion(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	release, err := lockStateFile(file, 0)
	require.NoError(t, err)
	_, err = lockStateFile(file, 0)
	require.ErrorIs(t, err, errStateLocked)
	km := newTestWallet(t).km
	require.NoError(t, km.save(file))
	_, err = lockStateFile(file, 0)
	require.ErrorIs(t, err, errStateLocked)
	// Readers can inspect the published state during an update.
	require.NoError(t, runMiningAddr([]string{"--statefile=" + file}))
	release()
	again, err := lockStateFile(file, 0)
	require.NoError(t, err)
	again()
}

func TestStateParallelAddressCommands(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	args := []string{"--network=obtcregtest", "--statefile=" + file}
	const writers = 8
	results := make(chan error, writers)
	start := make(chan struct{})
	for range writers {
		go func() {
			<-start
			results <- runNewAddr(args)
		}()
	}
	close(start)
	for range writers {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	saved, err := readState(file)
	require.NoError(t, err)
	require.EqualValues(t, writers+1, saved.NextIndex)
}

func TestStateLockReleasedAfterSetupFailure(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	require.NoError(t, os.WriteFile(file, []byte(`{}`), 0o600))
	_, err := newUpdatingSimulator(cliConfig{network: "obtcregtest", stateFile: file,
		rpcServer: "127.0.0.1:18444", rpcUser: "test", rpcPass: "test"})
	require.ErrorContains(t, err, "next_index")
	release, err := lockStateFile(file, 0)
	require.NoError(t, err)
	release()
}

func TestStateSetupFailureDoesNotPublish(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "source.json")
	args := []string{"--statefile=" + path, "--recipient-statefile=" + dir}
	require.Error(t, runPrepare(args))
	require.NoFileExists(t, path)
	legacy := []byte(`{"next_index":3}`)
	require.NoError(t, os.WriteFile(path, legacy, 0o600))
	require.Error(t, runPrepare(args))
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, legacy, after)
	require.ErrorIs(t, runPrepare([]string{"--statefile=" + path, "--recipient-statefile=" + path}), errStateLocked)
	release, err := lockStateFile(path, 0)
	require.NoError(t, err)
	release()
}

func TestStateSaveAfterPartialFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "recipient.json")
	source := newTestWallet(t).km
	recipient := newTestWallet(t).km
	updates := []stateUpdate{source.trackState(dir), recipient.trackState(path)}
	operationErr := errors.New("operation failed")
	require.ErrorIs(t, saveUpdates(operationErr, updates...), operationErr)
	require.NoFileExists(t, path)
	_, _, err := source.newAddress()
	require.NoError(t, err)
	_, _, err = recipient.newAddress()
	require.NoError(t, err)
	err = saveUpdates(operationErr, updates...)
	require.ErrorIs(t, err, operationErr)
	require.ErrorContains(t, err, "save state")
	require.ErrorContains(t, err, dir)
	// The recipient's cursor must advance even if the primary save fails.
	state, err := readState(path)
	require.NoError(t, err)
	require.EqualValues(t, 2, state.NextIndex)
	require.ErrorContains(t, saveUpdates(nil, updates...), "save state")
	require.NoError(t, saveUpdates(nil, updates[1]))
}

func TestStateUnavailableLock(t *testing.T) {
	_, err := lockStateFile("", 0)
	require.ErrorContains(t, err, "missing state file path")
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	original := []byte(`{"next_index":4}`)
	require.NoError(t, os.WriteFile(path, original, 0o600))
	// A directory at the lock path is not a usable lock file. Never
	// continue to allocation without ownership of the lock.
	require.NoError(t, os.Mkdir(path+".lock", 0o700))
	release, err := lockStateFile(path, 0)
	require.ErrorContains(t, err, "cannot lock state file")
	require.Nil(t, release)
	require.Error(t, runNewAddr([]string{"--statefile=" + path}))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, got)
	require.DirExists(t, path+".lock")
}
