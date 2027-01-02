// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/blockchain/expiryindex/compact"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
)

type shadowResult struct {
	Mode  string `json:"mode"`
	Seal  string `json:"revision_seal"`
	Bytes int64  `json:"bytes_after_close"`
}

type snapshot interface {
	Info() compact.Info
}

// createShadow opens only the new destination with ffldb. Keep an incomplete
// import for inspection and require a new path for any retry.
func createShadow(ctx context.Context, base snapshot, path string, overlay bool) (*shadowResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.Mkdir(path, 0700); err != nil {
		return nil, err
	}
	info := base.Info()
	db, err := database.Create("ffldb", path, info.Network)
	if err != nil {
		return nil, err
	}
	var s *compact.Shadow
	mode := "standalone"
	switch x := base.(type) {
	case *compact.Locator:
		mode = "locator-overlay"
		s, err = compact.CreateLocatorOverlay(ctx, db, x)
	case *compact.Index:
		if overlay {
			mode = "overlay"
			s, err = compact.CreateOverlay(ctx, db, x)
		} else {
			s, err = compact.ImportShadow(ctx, db, x)
		}
	default:
		err = errors.New("unsupported compact source")
	}
	if err = errors.Join(err, db.Close()); err != nil {
		return nil, err
	}
	r := s.Revision()
	var size int64
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return errors.New("unexpected file in new shadow")
		}
		size += st.Size()
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	db, err = database.Open("ffldb", path, info.Network)
	if err != nil {
		return nil, err
	}
	var reopened *compact.Shadow
	switch x := base.(type) {
	case *compact.Locator:
		reopened, err = compact.OpenLocatorOverlay(ctx, db, x, r.Seal)
	case *compact.Index:
		if overlay {
			reopened, err = compact.OpenOverlay(ctx, db, x, r.Seal)
		} else {
			reopened, err = compact.OpenShadow(ctx, db, r.Seal)
		}
	}
	if err = errors.Join(err, db.Close()); err != nil {
		return nil, err
	}
	if reopened.Revision() != r || r.Tip != info.Tip || r.Root != info.Root || r.Rows != info.Rows ||
		r.PointPages != info.Points || r.ExpiryPages != info.Heights {
		return nil, errors.New("shadow did not reopen at the verified snapshot")
	}
	return &shadowResult{Mode: mode, Seal: hex.EncodeToString(r.Seal[:]), Bytes: size}, nil
}
