// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build (obtcshared || obtcsnapshot) && (linux || darwin)

package pathutil

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

// PublishNewDir installs a closed, verified database from a private staging
// directory on the same filesystem. An existing destination always wins,
// even an empty directory or a dangling symlink. Never fall back to Rename:
// it could replace a concurrent creator's directory.
func PublishNewDir(ctx context.Context, from, to string) error {
	if err := syncTree(ctx, from); err != nil {
		return err
	}
	if err := renameExclusive(from, to); err != nil {
		return err
	}
	// Report post-rename sync failures, but do not undo a publication. The
	// destination may already have been opened by another process.
	return errors.Join(syncPath(filepath.Dir(to)), syncPath(filepath.Dir(from)))
}

func syncPath(name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func syncTree(ctx context.Context, root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if !d.Type().IsRegular() || path == root {
			return errors.New("unexpected file in staged database")
		}
		return syncPath(path)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := syncPath(dirs[i]); err != nil {
			return err
		}
	}
	return ctx.Err()
}
