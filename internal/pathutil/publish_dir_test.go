// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build (obtcshared || obtcsnapshot) && (linux || darwin)

package pathutil

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPublishNewDir(t *testing.T) {
	for _, name := range []string{"complete", "cancel", "link-inside", "dangling-target", "existing-directory", "existing-file", "regular-source"} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			from := filepath.Join(parent, "private", "verified")
			to := filepath.Join(parent, "live")
			marker := filepath.Join(parent, "other")
			require.NoError(t, os.WriteFile(marker, []byte("preserve"), 0600))
			require.NoError(t, os.MkdirAll(filepath.Join(from, "db"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(from, "db", "record"), []byte("new"), 0600))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch name {
			case "cancel":
				cancel()
			case "link-inside":
				require.NoError(t, os.Symlink(marker, filepath.Join(from, "link")))
			case "dangling-target":
				require.NoError(t, os.Symlink(filepath.Join(parent, "absent"), to))
			case "existing-directory":
				require.NoError(t, os.Mkdir(to, 0700))
			case "existing-file":
				require.NoError(t, os.WriteFile(to, []byte("existing"), 0600))
			case "regular-source":
				from = marker
			}
			before, statErr := os.Lstat(to)
			err := PublishNewDir(ctx, from, to)
			if name == "complete" {
				require.NoError(t, err)
				require.NoDirExists(t, from)
				body, err := os.ReadFile(filepath.Join(to, "db", "record"))
				require.NoError(t, err)
				require.Equal(t, "new", string(body))
			} else {
				require.Error(t, err)
				if name == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
				}
				_, err = os.Lstat(from)
				require.NoError(t, err)
				after, err := os.Lstat(to)
				if os.IsNotExist(statErr) {
					require.ErrorIs(t, err, os.ErrNotExist)
				} else {
					require.NoError(t, statErr)
					require.NoError(t, err)
					require.True(t, os.SameFile(before, after))
				}
			}
			body, err := os.ReadFile(marker)
			require.NoError(t, err)
			require.Equal(t, "preserve", string(body))
		})
	}
}
