// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build darwin || linux

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btclog"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// An in-memory pipe does not exercise os.File's platform-specific poller.
// Keep the writer open after a full record and stop the blocked read.
func TestDBToolNamedPipe(t *testing.T) {
	_, _, frame, _ := dbToolBlocks(t)
	for _, mode := range []string{"writer closes", "interrupt"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "input.fifo")
			require.NoError(t, unix.Mkfifo(path, 0600))
			// Connect the writer without racing two blocking open calls.
			initial, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
			require.NoError(t, err)
			defer initial.Close()
			writer, err := os.OpenFile(path, os.O_WRONLY, 0)
			require.NoError(t, err)
			defer writer.Close()
			file, err := os.Open(path)
			require.NoError(t, err)
			defer file.Close()
			require.NoError(t, initial.Close())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			input, err := prepareImportInput(ctx, file)
			require.NoError(t, err)
			cfg := &config{log: btclog.Disabled, DbType: "ffldb", DataDir: t.TempDir(), RegressionTest: true}
			cmd := importCmd{cfg: cfg}
			target, err := cfg.target()
			require.NoError(t, err)
			waiting := make(chan struct{})
			remaining := len(frame)
			stream := closeReader{close: input.Close, Reader: readFunc(func(p []byte) (int, error) {
				if remaining == 0 {
					close(waiting)
				}
				n, err := input.Read(p)
				remaining -= n
				return n, err
			})}
			n, err := writer.Write(frame)
			require.NoError(t, err)
			require.Equal(t, len(frame), n)
			done := make(chan error, 1)
			go func() {
				stats, err := cmd.importStream(ctx, stream, target)
				if stats != (importStats{processed: 1, imported: 1}) {
					err = errors.New("missing prefix")
				}
				done <- err
			}()
			select {
			case <-waiting:
			case <-time.After(5 * time.Second):
				t.Fatal("second record read never started")
			}
			if mode == "writer closes" {
				require.NoError(t, writer.Close())
			} else {
				cancel()
			}
			select {
			case err := <-done:
				if mode == "writer closes" {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, context.Canceled)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("named pipe read did not finish")
			}
			db, err := target.open(false)
			require.NoError(t, err)
			require.NoError(t, db.Close())
		})
	}
}
