// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package addrmgr

import (
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPeerLifecycleStopBeforeStart(t *testing.T) {
	a := New(t.TempDir(), nil)
	require.NoError(t, a.Stop())
	a.Start()
	require.NoError(t, a.Stop())
	a.wg.Wait()
	require.NoFileExists(t, a.peersFile)
}

func TestPeerLifecycleStopResult(t *testing.T) {
	for _, scenario := range []string{"success", "unreadable", "write error"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			a := New(dir, nil)
			if scenario == "unreadable" {
				require.NoError(t, os.WriteFile(a.peersFile, []byte("{"), 0600))
			}
			a.Start()
			addr := bucketAddress(7, time.Now())
			a.AddAddress(addr, addr)
			a.Good(addr)
			a.Start()
			if scenario == "write error" {
				require.NoError(t, os.Mkdir(a.peersFile, 0700))
			}

			// Hold back the final write until the first Stop reaches
			// shutdown. All concurrent calls must observe its result.
			a.fileMu.Lock()
			const callers = 16
			results := make(chan error, callers)
			for i := 0; i < callers; i++ {
				go func() {
					err := a.Stop()
					if err == nil && scenario == "success" {
						_, err = os.Stat(a.peersFile)
					}
					results <- err
				}()
				if i == 0 {
					<-a.quit
				}
			}
			a.fileMu.Unlock()
			first := <-results
			for i := 1; i < callers; i++ {
				require.Equal(t, first, <-results)
			}
			require.Equal(t, first, a.Stop())
			switch scenario {
			case "success":
				require.NoError(t, first)
				b := New(dir, nil)
				require.NoError(t, b.loadPeers())
				require.Equal(t, 1, b.nTried)
				require.True(t, b.find(addr).tried)
			case "unreadable":
				require.ErrorIs(t, first, a.loadErr)
				data, err := os.ReadFile(a.peersFile)
				require.NoError(t, err)
				require.Equal(t, "{", string(data))
			case "write error":
				require.Error(t, first)
				require.DirExists(t, a.peersFile)
			}
		})
	}
}

func TestPeerLifecycleConcurrent(t *testing.T) {
	dir := t.TempDir()
	a := New(dir, nil)
	addr := bucketAddress(42, time.Now())
	a.AddAddress(addr, addr)
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				a.Start()
			}
			errs <- a.Stop()
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	// If Stop won the race the handler should never run. Otherwise the
	// saved file must be complete by the time the callers have returned.
	a.wg.Wait()
	if _, err := os.Stat(a.peersFile); os.IsNotExist(err) {
		return
	}
	b := New(dir, nil)
	require.NoError(t, b.loadPeers())
	require.Equal(t, 1, b.nNew)
	require.NotNil(t, b.find(addr))
}
