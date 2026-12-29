// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package testsnapshot

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex/compact"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
)

func syncTree(ctx context.Context, root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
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
		if !d.Type().IsRegular() {
			return errors.New("unexpected file in staged snapshot")
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		return errors.Join(f.Sync(), f.Close())
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := syncDir(dirs[i]); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// prepare never operates on an active database. When dest is empty the
// complete restore is verified and discarded, without publishing anything.
func prepare(ctx context.Context, p *chaincfg.Params, source string, pin Pin, dest string) (v proof, err error) {
	if err := network(p); err != nil {
		return v, err
	}
	if err := ctx.Err(); err != nil {
		return v, err
	}
	parent := os.TempDir()
	if dest != "" {
		parent = filepath.Dir(dest)
	}
	work, err := os.MkdirTemp(parent, ".obtc-restore-*")
	if err != nil {
		return v, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(work)) }()
	archive := filepath.Join(work, "download")
	if err := download(ctx, source, archive, pin); err != nil {
		return v, err
	}
	v, err = verifiedRestore(ctx, archive, work, p, pin)
	if err != nil || dest == "" {
		return v, err
	}
	dbDir := filepath.Join(work, "restored")
	var marker bytes.Buffer
	marker.WriteString(pin.String())
	if err := binary.Write(&marker, order, v); err != nil {
		return v, err
	}
	if err := os.WriteFile(filepath.Join(dbDir, markerName), marker.Bytes(), 0600); err != nil {
		return v, err
	}
	if err := syncTree(ctx, dbDir); err != nil {
		return v, err
	}
	if err := publish(dbDir, dest); err != nil {
		return v, fmt.Errorf("exclusive snapshot publication: %w", err)
	}
	// A post-rename sync failure is reported. Never delete or replace a
	// published database, even if the caller must retry the open.
	return v, errors.Join(syncDir(parent), syncDir(work))
}

// Verify authenticates the compressed bytes and independently reconstructs
// the database, without registering a node or contacting P2P peers.
func Verify(ctx context.Context, p *chaincfg.Params, source string, pin Pin) (Report, error) {
	v, err := prepare(ctx, p, source, pin, "")
	if err != nil {
		return Report{}, err
	}
	return report(p, v, pin), nil
}

func readMarker(path string, p *chaincfg.Params, pin Pin) (v proof, err error) {
	file := filepath.Join(path, markerName)
	st, err := os.Lstat(file)
	prefix := pin.String()
	if err != nil || !st.Mode().IsRegular() || st.Size() != int64(len(prefix)+binary.Size(v)) {
		return v, errors.New("existing database has no matching completion marker")
	}
	f, err := os.Open(file)
	if err != nil {
		return v, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	b := make([]byte, len(prefix))
	if _, err := io.ReadFull(f, b); err != nil {
		return v, err
	}
	if err := binary.Read(f, order, &v); err != nil {
		return v, err
	}
	if string(b) != prefix || v.Network != p.Net || v.Genesis != *p.GenesisHash || v.digest() != pin.state {
		return v, errors.New("existing snapshot selection differs from the requested pin")
	}
	return v, requireEOF(f)
}

// Open bootstraps once, then reopens only a matching completed database.
// Existing data never triggers a new import, repair-by-replacement or
// genesis fallback. A legitimate shallow reorg can change the end block,
// but the first retained block must still anchor the active branch.
func Open(ctx context.Context, path string, p *chaincfg.Params, source string, pin Pin) (database.DB, Report, error) {
	var empty Report
	if err := network(p); err != nil {
		return nil, empty, err
	}
	if path == "" || source == "" {
		return nil, empty, errors.New("missing snapshot source or destination")
	}
	if _, err := ParsePin(pin.String()); err != nil {
		return nil, empty, err
	}
	if err := ctx.Err(); err != nil {
		return nil, empty, err
	}
	st, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, empty, err
		}
		if _, err := prepare(ctx, p, source, pin, path); err != nil {
			return nil, empty, err
		}
	case err != nil:
		return nil, empty, err
	case !st.IsDir():
		return nil, empty, errors.New("refusing existing snapshot path")
	}
	v, err := readMarker(path, p, pin)
	if err != nil {
		return nil, empty, err
	}
	if err := ctx.Err(); err != nil {
		return nil, empty, err
	}
	db, err := database.Open("ffldb", path, p.Net)
	if err != nil {
		return nil, empty, err
	}
	if err := db.View(func(tx database.Tx) error {
		if !bytes.Equal(tx.Metadata().Get([]byte(markerName)), pin.state[:]) || !compact.HasTestMirror(tx) {
			return errors.New("database does not match the pinned completion record")
		}
		pruned, err := tx.BeenPruned()
		if err != nil {
			return err
		}
		if !pruned {
			return errors.New("missing snapshot prune marker")
		}
		return nil
	}); err != nil {
		return nil, empty, errors.Join(err, db.Close())
	}
	hash, err := blockchain.HashByHeightFromDB(db, v.Base.Tip.Height)
	if err == nil && *hash != v.Base.Tip.Hash {
		err = errors.New("snapshot base absent from the active branch")
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return nil, empty, errors.Join(err, db.Close())
	}
	return db, report(p, v, pin), nil
}
