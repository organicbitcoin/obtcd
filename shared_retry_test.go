// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package main

import (
	"net"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/stretchr/testify/require"
)

// btcdMain opens the database before binding peer listeners. A port collision
// on the first attempt must leave a store that a normal restart can use.
func TestSharedFirstStartRetry(t *testing.T) {
	for _, managed := range []bool{false, true} {
		name := "ordinary"
		if managed {
			name = "shared"
		}
		t.Run(name, func(t *testing.T) {
			args := slices.DeleteFunc(sharedArgs(t, managed), func(a string) bool { return a == "--nolisten" })
			busy, err := net.Listen("tcp4", "127.0.0.1:0")
			require.NoError(t, err)
			defer busy.Close()
			args = append(args, "--listen="+busy.Addr().String())
			os.Args = args
			ready := make(chan *server)
			done := make(chan error, 1)
			go func() { done <- btcdMain(ready) }()
			select {
			case err := <-done:
				require.ErrorContains(t, err, "no valid listen address")
			case s := <-ready:
				_ = s.Stop()
				<-done
				t.Fatal("started on an occupied peer port")
			case <-time.After(30 * time.Second):
				t.Fatal("startup did not return after failing to bind the peer port")
			}
			require.NoError(t, busy.Close())
			require.DirExists(t, blockDbPath(cfg.DbType))
			var expected sharedResult
			withRestartNode(t, args, func(s *server) {
				require.Equal(t, managed, sharedutxo.Managed(s.db))
				require.Zero(t, s.chain.BestSnapshot().Height)
				generateRestartBlocks(t, s, 1)
				expected = sharedRead(t, s)
			})
			withRestartNode(t, args, func(s *server) {
				require.Equal(t, expected, sharedRead(t, s))
			})
		})
	}
}
