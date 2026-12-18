// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Resolving an RPC argument must not pause the peer handler. Other
// commands can still list, add or remove a target while DNS is slow.
func TestOutboundLookupIsolation(t *testing.T) {
	for _, mode := range []string{"success", "failure", "duplicate"} {
		t.Run(mode, func(t *testing.T) {
			s := offlineTargetRPC(t)
			cm := s.cfg.ConnMgr
			const (
				host  = "slow.invalid:18602"
				ip    = "127.0.0.2:18602"
				prior = "127.0.0.1:18602"
			)
			require.NoError(t, cm.Connect(prior, true))
			entered := make(chan struct{})
			resolve := make(chan struct{})
			cfg.lookup = func(string) ([]net.IP, error) {
				close(entered)
				<-resolve
				if mode == "failure" {
					return nil, errors.New("no DNS response")
				}
				return []net.IP{net.ParseIP("127.0.0.2")}, nil
			}
			result := make(chan error, 1)
			go func() { result <- cm.Connect(host, true) }()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				close(resolve)
				t.Fatal("did not start lookup")
			}
			other := make(chan error, 1)
			go func() {
				if err := cm.RemoveByAddr(prior); err != nil {
					other <- err
					return
				}
				if len(cm.PersistentPeers()) != 0 {
					other <- errors.New("target registered before resolution")
					return
				}
				if mode == "duplicate" {
					other <- cm.Connect(ip, true)
					return
				}
				other <- nil
			}()
			select {
			case err := <-other:
				close(resolve)
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				close(resolve)
				<-result
				<-other
				t.Fatal("DNS lookup blocked unrelated peer queries")
			}
			err := <-result
			if mode == "success" {
				require.NoError(t, err)
				require.NoError(t, cm.RemoveByAddr(host))
			} else {
				require.Error(t, err)
				if mode == "duplicate" {
					require.NoError(t, cm.RemoveByAddr(ip))
				}
			}
			require.Empty(t, cm.PersistentPeers())
		})
	}
}
