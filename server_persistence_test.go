// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestShutdownPeerPersistence(t *testing.T) {
	for _, event := range []string{"success", "read failed", "rename failed", "both saves failed"} {
		t.Run(event, func(t *testing.T) {
			db := startupDB(t)
			cfg.DisableListen = true
			cfg.DisableRPC = true
			file := filepath.Join(cfg.DataDir, "peers.json")
			const damaged = "{damaged"
			if event == "read failed" || event == "both saves failed" {
				require.NoError(t, os.WriteFile(file, []byte(damaged), 0o600))
			}
			store := db
			feeErr := errors.New("estimator snapshot failed")
			if event == "both saves failed" {
				store = &estimateFaultDB{db, "put", feeErr}
			}
			s, err := newServer(nil, nil, nil, store, activeNetParams.Params, nil)
			require.NoError(t, err)
			s.Start()
			t.Cleanup(func() { _ = s.Stop(); s.WaitForShutdown() })
			// A query synchronizes with the completed initial address load.
			require.Zero(t, s.ConnectedCount())
			if event == "rename failed" {
				require.NoError(t, os.Mkdir(file, 0o700))
			}
			err = s.Stop()
			s.WaitForShutdown()
			switch event {
			case "success":
				require.NoError(t, err)
				data, readErr := os.ReadFile(file)
				require.NoError(t, readErr)
				require.True(t, json.Valid(data))
			case "read failed", "both saves failed":
				var syntax *json.SyntaxError
				require.ErrorAs(t, err, &syntax)
				data, readErr := os.ReadFile(file)
				require.NoError(t, readErr)
				require.Equal(t, damaged, string(data))
			case "rename failed":
				var rename *os.LinkError
				require.ErrorAs(t, err, &rename)
				require.Equal(t, file, rename.New)
			}
			if event == "both saves failed" {
				require.ErrorIs(t, err, feeErr)
				require.Empty(t, storedEstimate(t, db))
			} else {
				require.NotEmpty(t, storedEstimate(t, db))
			}
			temps, err := filepath.Glob(filepath.Join(cfg.DataDir, ".peers-*.tmp"))
			require.NoError(t, err)
			require.Empty(t, temps)
		})
	}
}
