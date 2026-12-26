// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package addrmgr

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestPeerSnapshotPublication(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "peers.json")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0600))
	checkOriginal := func() {
		t.Helper()
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "original", string(data))
	}
	failure := errors.New("write interrupted")
	err := writePeerFile(path, func(w io.Writer) error {
		if _, err := io.WriteString(w, "partial"); err != nil {
			return err
		}
		return failure
	})
	require.ErrorIs(t, err, failure)
	checkOriginal()
	err = writePeerFile(path, func(w io.Writer) error {
		// Fail the final sync and close after a successful encode.
		return w.(*os.File).Close()
	})
	require.Error(t, err)
	checkOriginal()
	require.NoError(t, writePeerFile(path, func(w io.Writer) error {
		_, err := io.WriteString(w, "complete")
		checkOriginal()
		return err
	}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "complete", string(data))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Zero(t, info.Mode().Perm()&0077)
	}
	bad := filepath.Join(dir, "occupied")
	require.NoError(t, os.Mkdir(bad, 0700))
	encode := func(io.Writer) error { return nil }
	require.Error(t, writePeerFile(bad, encode))
	require.DirExists(t, bad)
	require.Error(t, writePeerFile(filepath.Join(path, "missing"), encode))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2)
}

func TestPeerSnapshotBlocked(t *testing.T) {
	for _, kind := range []string{"directory", "symlink", "missing target", "not directory", "nested under file"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			a := New(dir, nil)
			other := filepath.Join(dir, "other")
			switch kind {
			case "directory":
				require.NoError(t, os.Mkdir(a.peersFile, 0700))
			case "symlink", "missing target":
				if kind == "symlink" {
					require.NoError(t, os.WriteFile(other, []byte("preserve"), 0600))
				}
				if err := os.Symlink(other, a.peersFile); err != nil {
					if runtime.GOOS == "windows" {
						t.Skip(err)
					}
					t.Fatal(err)
				}
			case "not directory", "nested under file":
				require.NoError(t, os.WriteFile(other, nil, 0600))
				if kind == "nested under file" {
					other = filepath.Join(other, "data")
				}
				a = New(other, nil)
			}
			err := a.loadPeers()
			require.Error(t, err)
			require.ErrorIs(t, a.savePeers(), err)
			if kind == "directory" {
				require.DirExists(t, a.peersFile)
			}
			if kind == "symlink" || kind == "missing target" {
				dst, err := os.Readlink(a.peersFile)
				require.NoError(t, err)
				require.Equal(t, other, dst)
				if kind == "symlink" {
					data, err := os.ReadFile(other)
					require.NoError(t, err)
					require.Equal(t, "preserve", string(data))
				} else {
					require.NoFileExists(t, other)
				}
			}
		})
	}
}

func TestPeerSnapshotConcurrentSave(t *testing.T) {
	dir := t.TempDir()
	a := New(dir, nil)
	require.NoError(t, a.loadPeers())
	addr := bucketAddress(1, time.Now())
	a.AddAddress(addr, addr)
	before := a.snapshotPeers()
	require.NoError(t, a.savePeers())

	// Have independent readers reopen the saved file during updates.
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 10; j++ {
				if i == 0 {
					b := New(dir, nil)
					if err := b.loadPeers(); err != nil {
						errs <- err
						return
					}
					if b.NumAddresses() != 1 || b.find(addr) == nil {
						errs <- errors.New("incomplete peer snapshot")
						return
					}
					continue
				}
				a.Attempt(addr)
				a.SetServices(addr, wire.SFNodeWitness)
				if j == 5 {
					a.Good(addr)
				}
				if err := a.savePeers(); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	require.Equal(t, wire.SFNodeNetwork, before.Addresses[0].Services)
	require.Zero(t, before.Addresses[0].Attempts)
	require.Len(t, before.NewBuckets[a.getNewBucket(addr, addr)], 1)
	require.Empty(t, before.TriedBuckets[a.getTriedBucket(addr)])
	b := New(dir, nil)
	require.NoError(t, b.loadPeers())
	require.Equal(t, 1, b.nTried)
	require.Zero(t, b.nNew)
	require.Equal(t, wire.SFNodeWitness, b.find(addr).Services())
	require.Equal(t, a.find(addr).attempts, b.find(addr).attempts)
}

func TestPeerSnapshotNewDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "node", "data")
	a := New(dir, nil)
	require.NoError(t, a.loadPeers())
	require.NoDirExists(t, dir)
	require.NoError(t, os.MkdirAll(dir, 0700))
	require.NoError(t, a.savePeers())
	require.NoError(t, a.loadPeers())
}

func TestPeerSnapshotDirectoryRetry(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	link := filepath.Join(dir, "current")
	offline := filepath.Join(dir, "offline")
	require.NoError(t, os.Mkdir(data, 0700))
	if err := os.Symlink(data, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip(err)
		}
		t.Fatal(err)
	}

	// A new snapshot below a working directory link is optional.
	a := New(link, nil)
	require.NoError(t, a.loadPeers())
	require.NoError(t, a.savePeers())
	original, err := os.ReadFile(a.peersFile)
	require.NoError(t, err)

	// Losing the directory must block publication even after it returns.
	require.NoError(t, os.Rename(data, offline))
	b := New(link, nil)
	loadErr := b.loadPeers()
	require.Error(t, loadErr)
	require.NoError(t, os.Rename(offline, data))
	require.ErrorIs(t, b.savePeers(), loadErr)
	preserved, err := os.ReadFile(b.peersFile)
	require.NoError(t, err)
	require.Equal(t, original, preserved)
	require.NoError(t, b.loadPeers())
	require.NoError(t, b.savePeers())
	require.NoError(t, New(data, nil).loadPeers())
}
