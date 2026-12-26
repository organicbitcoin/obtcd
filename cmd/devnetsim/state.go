// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/btcsuite/btcd/internal/pathutil"
)

type persistedState struct {
	NextIndex     uint32 `json:"next_index"`
	Network       string `json:"network,omitempty"`
	MiningAddress string `json:"mining_address,omitempty"`
}

// Resolve a final symlink before replacing the file. A dangling link
// must not be mistaken for an unused state path.
func resolveStateFile(path string) (string, error) {
	if path == "" {
		return "", errors.New("missing state file path")
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		info, err = os.Stat(path)
		if err != nil {
			return "", err
		}
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("state file %q is not a regular file", path)
	}
	return path, nil
}

func readState(path string) (persistedState, error) {
	path, err := resolveStateFile(path)
	if err != nil {
		return persistedState{}, fmt.Errorf("resolve state file: %w", err)
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return persistedState{NextIndex: 1}, nil
	}
	if err != nil {
		return persistedState{}, fmt.Errorf("read state file: %w", err)
	}
	var saved struct {
		persistedState
		NextIndex *uint32 `json:"next_index"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		return persistedState{}, fmt.Errorf("decode state file: %w", err)
	}
	if saved.NextIndex == nil {
		return persistedState{}, errors.New("missing next_index in state file")
	}
	// Legacy zero means fresh state. Index zero is the mining address.
	saved.persistedState.NextIndex = max(*saved.NextIndex, 1)
	return saved.persistedState, nil
}

// Publish a fully written file in a single rename. Existing readers see
// either their old snapshot or the new one, never truncated JSON.
func (km *keyManager) save(path string) error {
	path, err := resolveStateFile(path)
	if err != nil {
		return err
	}
	miner, err := km.miningAddress()
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".devnetsim-state-*")
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	err = enc.Encode(persistedState{
		NextIndex: km.nextIndex, Network: km.net.Name, MiningAddress: miner.EncodeAddress(),
	})
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err == nil {
		err = pathutil.ReplaceFile(f.Name(), path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	return nil
}

// lockStateFile protects the whole read, allocate and publish sequence.
// A lock on the state file itself would be lost on the first rename.
// Read-only operations can use the last published snapshot without a lock.
func lockStateFile(path string, wait time.Duration) (func(), error) {
	path, err := resolveStateFile(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	// Short address allocations can wait for one another. Operations
	// that may need two files never wait while holding the first lock.
	deadline := time.Now().Add(wait)
	for {
		release, err := tryStateLock(path + ".lock")
		if err == nil {
			// A lock cleanup failure does not roll back a published cursor.
			// Report it without telling the caller to repeat the operation.
			return func() {
				if err := release(); err != nil {
					_, _ = fmt.Fprintf(os.Stderr, "devnetsim: release state lock %q: %v\n", path, err)
				}
			}, nil
		}
		if !errors.Is(err, errStateLocked) || time.Until(deadline) <= 0 {
			return nil, fmt.Errorf("cannot lock state file %q: %w", path, err)
		}
		time.Sleep(min(10*time.Millisecond, time.Until(deadline)))
	}
}

// Remember the cursor before a command starts using addresses.
type stateUpdate struct {
	km      *keyManager
	path    string
	initial uint32
}

func (km *keyManager) trackState(path string) stateUpdate {
	return stateUpdate{km: km, path: path, initial: km.nextIndex}
}

// Save every affected wallet while its lock is held, even when another
// save fails. An operation that fails after publishing an address still
// has to advance its cursor. Leave untouched files alone on failure.
func saveUpdates(operationErr error, updates ...stateUpdate) error {
	result := operationErr
	for _, update := range updates {
		if operationErr != nil && update.initial == update.km.nextIndex {
			continue
		}
		if err := update.km.save(update.path); err != nil {
			result = errors.Join(result, fmt.Errorf("save state %q: %w", update.path, err))
		}
	}
	return result
}
