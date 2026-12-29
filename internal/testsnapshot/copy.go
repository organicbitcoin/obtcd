// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package testsnapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/pathutil"
	"golang.org/x/sys/unix"
)

// A normal ffldb Open can recover a log or reconcile flat files, even for
// View-only callers. Never open the operator's database. Take the same
// nonblocking file lock as LevelDB and clone regular data files into an
// empty private workspace. This requires a stopped, local node.
func clone(ctx context.Context, dir, dest string) (err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	for _, name := range []string{"metadata", "metadata/LOCK"} {
		st, err := root.Lstat(name)
		if err != nil {
			return err
		}
		if name == "metadata" && !st.IsDir() || name != "metadata" && !st.Mode().IsRegular() {
			return errors.New("need regular LevelDB metadata and lock without links")
		}
	}
	lock, err := root.Open("metadata/LOCK")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("need an unlocked, stopped ffldb source: %w", err)
	}
	if err := os.Mkdir(dest, 0700); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(dest, "metadata"), 0700); err != nil {
		return err
	}
	for _, sub := range []string{".", "metadata"} {
		d, err := root.Open(sub)
		if err != nil {
			return err
		}
		entries, err := d.ReadDir(-1)
		err = errors.Join(err, d.Close())
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if e.Type()&os.ModeSymlink != 0 {
				return errors.New("links are not allowed in snapshot sources")
			}
			if sub == "." && !strings.HasSuffix(e.Name(), ".fdb") {
				continue
			}
			if !e.Type().IsRegular() {
				return errors.New("expected a regular database file")
			}
			rel := filepath.Join(sub, e.Name())
			if err := copyRegular(ctx, root, rel, filepath.Join(dest, rel)); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

func copyRegular(ctx context.Context, root *os.Root, rel, dst string) (err error) {
	src, err := root.Open(rel)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, src.Close()) }()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("expected a regular database file")
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	n, err := io.Copy(out, contextReader{ctx, src})
	if err != nil {
		return err
	}
	if n != info.Size() {
		return errors.New("source file size changed during copy")
	}
	return nil
}

// offline resolves the paths before creating any temporary files. No output
// directory inside the source is permitted, including via a symlink.
func offline(ctx context.Context, source, dir string, p *chaincfg.Params, fn func(database.DB, string) error) (err error) {
	if err := network(p); err != nil {
		return err
	}
	if source == "" || dir == "" {
		return errors.New("missing snapshot source or working directory")
	}
	source, err = pathutil.Resolve(source)
	if err != nil {
		return err
	}
	dir, err = pathutil.Resolve(dir)
	if err != nil {
		return err
	}
	if pathutil.Overlap(source, filepath.Join(dir, ".obtc-snapshot-work")) {
		return errors.New("snapshot work directory overlaps the source database")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	work, err := os.MkdirTemp(dir, ".obtc-snapshot-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(work)) }()
	path := filepath.Join(work, "db")
	if err := clone(ctx, source, path); err != nil {
		return err
	}
	db, err := database.Open("ffldb", path, p.Net)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	return fn(db, work)
}
