// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package testsnapshot

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/pathutil"
)

// Pin is provided by the operator, outside the download channel. The last
// field can be computed without seeing the archive on a second trusted node.
type Pin struct {
	size  int64
	file  [32]byte
	state [32]byte
}

func (p Pin) String() string { return fmt.Sprintf("%d:%x:%x", p.size, p.file, p.state) }

// ParsePin accepts one canonical representation and no filenames or URLs.
func ParsePin(s string) (Pin, error) {
	var p Pin
	invalid := errors.New("need snapshot pin BYTES:ARCHIVE_SHA256:STATE_SHA256")
	if len(s) > 150 {
		return p, invalid
	}
	fields := strings.Split(s, ":")
	if len(fields) != 3 || len(fields[1]) != 64 || len(fields[2]) != 64 {
		return p, invalid
	}
	n, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || n < 1 || n > maxArchive {
		return p, invalid
	}
	p.size = n
	if _, err := hex.Decode(p.file[:], []byte(fields[1])); err != nil {
		return Pin{}, invalid
	}
	if _, err := hex.Decode(p.state[:], []byte(fields[2])); err != nil {
		return Pin{}, invalid
	}
	if p.String() != s || p.file == ([32]byte{}) || p.state == ([32]byte{}) {
		return Pin{}, invalid
	}
	return p, nil
}

func (p Pin) authenticate(ctx context.Context, file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != p.size || p.size < 1 || p.size > maxArchive {
		return errors.New("snapshot file size mismatch")
	}
	h := sha256.New()
	n, err := io.Copy(h, contextReader{ctx, io.LimitReader(file, p.size+1)})
	if err != nil {
		return err
	}
	if n != p.size || [32]byte(h.Sum(nil)) != p.file {
		return errors.New("archive SHA-256 mismatch")
	}
	return ctx.Err()
}

// Report is safe to share with an independent verifier. The pin must be
// authenticated through a channel independent of the snapshot server.
type Report struct {
	Mirror   *MirrorReport `json:"source_mirror,omitempty"`
	Network  string        `json:"network"`
	Base     int32         `json:"base_height"`
	BaseHash string        `json:"base_hash"`
	BaseRows uint64        `json:"base_rows"`
	Height   int32         `json:"height"`
	Hash     string        `json:"block_hash"`
	Rows     uint64        `json:"rows"`
	Root     string        `json:"expiry_root"`
	Points   string        `json:"expiry_amounts_sha256"`
	Outputs  string        `json:"outputs_sha256"`
	Undo     string        `json:"undo_sha256"`
	State    string        `json:"state_sha256"`
	Bytes    int64         `json:"bytes,omitempty"`
	Archive  string        `json:"archive_sha256,omitempty"`
	Pin      string        `json:"pin,omitempty"`
}

// MirrorReport describes the live packed pages at the durable source tip,
// which can be newer than the requested verification height.
type MirrorReport struct {
	Height      int32  `json:"height"`
	Hash        string `json:"block_hash"`
	Rows        uint64 `json:"rows"`
	PointPages  uint32 `json:"point_pages"`
	ExpiryPages uint32 `json:"expiry_pages"`
	Root        string `json:"expiry_root"`
	Seal        string `json:"seal"`
}

func report(p *chaincfg.Params, v proof, pin Pin) Report {
	out := Report{Network: p.Name, Base: v.Base.Tip.Height, BaseHash: v.Base.Tip.Hash.String(), BaseRows: v.Base.Rows,
		Height: v.End.Tip.Height, Hash: v.End.Tip.Hash.String(), Rows: v.End.Rows, Root: fmt.Sprintf("%x", v.End.Root),
		Points: fmt.Sprintf("%x", v.End.Points), Outputs: fmt.Sprintf("%x", v.End.Outputs),
		Undo: fmt.Sprintf("%x", v.Undo), State: fmt.Sprintf("%x", v.digest())}
	if pin.size > 0 {
		out.Bytes = pin.size
		out.Archive = fmt.Sprintf("%x", pin.file)
		out.Pin = pin.String()
	}
	return out
}

// State computes the portable state pin directly from a stopped node.
func State(ctx context.Context, source string, p *chaincfg.Params, height int32) (Report, error) {
	var out Report
	err := offline(ctx, source, os.TempDir(), p, func(db database.DB, _ string) error {
		h, err := inspect(ctx, db, p, height)
		if err != nil {
			return err
		}
		out = report(p, h.proof, Pin{})
		if r := h.mirror; r != nil {
			out.Mirror = &MirrorReport{Height: r.Tip.Height, Hash: r.Tip.Hash.String(), Rows: r.Rows,
				PointPages: r.PointPages, ExpiryPages: r.ExpiryPages, Root: fmt.Sprintf("%x", r.Root), Seal: fmt.Sprintf("%x", r.Seal)}
		}
		return nil
	})
	return out, err
}

func compress(ctx context.Context, db database.DB, work string, p *chaincfg.Params, h *history) (pin Pin, err error) {
	f, err := os.OpenFile(filepath.Join(work, "archive"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return pin, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	digest := sha256.New()
	z, err := gzip.NewWriterLevel(io.MultiWriter(f, digest), gzip.BestCompression)
	if err != nil {
		return pin, err
	}
	err = encode(ctx, z, db, p, h, filepath.Join(work, "export.loc"))
	if err = errors.Join(err, z.Close()); err != nil {
		return pin, err
	}
	if err := f.Sync(); err != nil {
		return pin, err
	}
	st, err := f.Stat()
	if err != nil {
		return pin, err
	}
	if st.Size() > maxArchive {
		return pin, errors.New("archive exceeds test size limit")
	}
	return Pin{size: st.Size(), file: [32]byte(digest.Sum(nil)), state: h.digest()}, nil
}

// Pack always runs a complete restore and replay in a disposable database
// before publishing the archive. Linking is atomic and never replaces dst.
func Pack(ctx context.Context, source, dst string, p *chaincfg.Params, height int32) (Report, error) {
	var out Report
	if dst == "" {
		return out, errors.New("missing archive destination")
	}
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = os.ErrExist
		}
		return out, err
	}
	dst, err := pathutil.Resolve(dst)
	if err != nil {
		return out, err
	}
	err = offline(ctx, source, filepath.Dir(dst), p, func(db database.DB, work string) error {
		h, err := inspect(ctx, db, p, height)
		if err != nil {
			return err
		}
		pin, err := compress(ctx, db, work, p, h)
		if err != nil {
			return err
		}
		archive := filepath.Join(work, "archive")
		v, err := verifiedRestore(ctx, archive, work, p, pin)
		if err != nil {
			return fmt.Errorf("self-check snapshot: %w", err)
		}
		if v != h.proof {
			return errors.New("self-check proof mismatch")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Link(archive, dst); err != nil {
			return err
		}
		out = report(p, v, pin)
		return syncDir(filepath.Dir(dst))
	})
	return out, err
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
