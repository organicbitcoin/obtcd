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
	"os"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/expiryindex/compact"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

const magic = "OBTCPAR1"

// A single gzip member, no paths. The locator owns each outpoint, creation
// height (expiry minus window) and amount. The companion stream holds only
// an exact script and coinbase flag in the locator's expiry-scan order.
type header struct {
	Magic       [8]byte
	Proof       proof
	LocatorSize uint64
	LocatorSeal [32]byte
}

func (h header) validate(p *chaincfg.Params, expected [32]byte) error {
	v := h.Proof
	if err := network(p); err != nil {
		return err
	}
	if string(h.Magic[:]) != magic || v.Network != p.Net || v.Genesis != *p.GenesisHash {
		return errors.New("wrong test snapshot format or network")
	}
	if v.End.Tip.Height > maxHeight || v.Base.Tip.Height < chaincfg.GetExpiryParams(p).ExpiryCommitmentEnableAtHeight ||
		int64(v.Base.Tip.Height)+replayBlocks != int64(v.End.Tip.Height) ||
		v.Base.TotalTxns >= v.End.TotalTxns || v.Base.Rows > maxRows || v.End.Rows > maxRows ||
		h.LocatorSize == 0 || h.LocatorSize > maxLocator {
		return errors.New("invalid test snapshot bounds")
	}
	if v.digest() != expected {
		return errors.New("independent state pin mismatch")
	}
	return nil
}

func buildLocator(ctx context.Context, path string, p *chaincfg.Params, c *coins, s checkpoint) (compact.Info, error) {
	sorted := c.sorted()
	cfg := compact.Config{Params: p, Tip: s.Tip, InputRows: s.Rows,
		ExpectedRoot: &s.Root, ExpectedPointDigest: &s.Points}
	return compact.BuildLocatorFromUTXO(ctx, path, cfg, func(visit func(expiryindex.ShadowUTXO) error) error {
		for _, u := range sorted {
			if err := visit(expiryindex.ShadowUTXO{OutPoint: u.OutPoint, CreateHeight: u.BlockHeight, Amount: u.Amount, IsCoinBase: u.IsCoinBase}); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}

func writeBlock(w io.Writer, block *btcutil.Block) error {
	raw, err := block.Bytes()
	if err != nil {
		return err
	}
	if len(raw) > wire.MaxBlockPayload {
		return errors.New("oversized test block")
	}
	if err := binary.Write(w, order, uint32(len(raw))); err != nil {
		return err
	}
	_, err = w.Write(raw)
	return err
}

func readBlock(r io.Reader, height int32) (*btcutil.Block, error) {
	var n uint32
	if err := binary.Read(r, order, &n); err != nil {
		return nil, err
	}
	if n <= wire.MaxBlockHeaderPayload || n > wire.MaxBlockPayload {
		return nil, errors.New("invalid test block size")
	}
	raw := make([]byte, n)
	if _, err := io.ReadFull(r, raw); err != nil {
		return nil, err
	}
	b, err := decodeBlock(raw, height)
	if err != nil {
		return nil, err
	}
	canonical, err := b.Bytes()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(raw, canonical) {
		return nil, errors.New("noncanonical test block")
	}
	return b, nil
}

func checkLocator(ctx context.Context, l *compact.Locator, h header) error {
	s, info := h.Proof.Base, l.Info()
	if info.Network != h.Proof.Network || info.Tip != s.Tip || info.Root != s.Root || info.Rows != s.Rows ||
		info.PointDigest != s.Points || uint64(info.Bytes) != h.LocatorSize || info.Seal != h.LocatorSeal {
		return errors.New("locator and checkpoint disagree")
	}
	return l.Verify(ctx)
}

func encode(ctx context.Context, w io.Writer, db database.DB, p *chaincfg.Params, h *history, path string) (err error) {
	info, err := buildLocator(ctx, path, p, h.coins, h.Base)
	if err != nil {
		return err
	}
	head := header{Magic: [8]byte([]byte(magic)), Proof: h.proof, LocatorSize: uint64(info.Bytes), LocatorSeal: info.Seal}
	if err := head.validate(p, h.digest()); err != nil {
		return err
	}
	if err := binary.Write(w, order, head); err != nil {
		return err
	}
	for height := int32(1); height < h.Base.Tip.Height; height++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		bh, err := blockchain.HeaderByHeightFromDB(db, height)
		if err != nil {
			return err
		}
		if err := bh.Serialize(w); err != nil {
			return err
		}
	}
	if err := writeBlock(w, h.block); err != nil {
		return err
	}
	if err := writeUndo(w, h.spent, h.block.Height()); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	n, err := io.Copy(w, contextReader{ctx, f})
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if n != info.Bytes {
		return errors.New("locator size changed during export")
	}
	l, err := compact.OpenLocator(path, info.Seal)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, l.Close()) }()
	if err := checkLocator(ctx, l, head); err != nil {
		return err
	}
	if err := l.WalkExpiring(ctx, func(row compact.Row) error {
		u, ok := h.coins.entries[row.OutPoint]
		if !ok || row.Amount != u.Amount || row.ExpiryKey != uint64(u.BlockHeight)+chaincfg.GetExpiryParams(p).WindowBlocks {
			return errors.New("paired output mismatch")
		}
		length := uint16(len(u.PkScript))
		if u.IsCoinBase {
			length |= 1 << 15
		}
		if err := binary.Write(w, order, length); err != nil {
			return err
		}
		_, err := w.Write(u.PkScript)
		return err
	}); err != nil {
		return err
	}
	for height := h.Base.Tip.Height + 1; height <= h.End.Tip.Height; height++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		b, _, err := activeBlock(db, height)
		if err != nil {
			return err
		}
		if err := writeBlock(w, b); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func decodeCoins(ctx context.Context, r io.Reader, path string, h header, p *chaincfg.Params) (out []coin, err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	_, err = io.CopyN(file, contextReader{ctx, r}, int64(h.LocatorSize))
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, err
	}
	l, err := compact.OpenLocator(path, h.LocatorSeal)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, l.Close()) }()
	if err := checkLocator(ctx, l, h); err != nil {
		return nil, err
	}
	base := h.Proof.Base
	c := newCoins()
	window := chaincfg.GetExpiryParams(p).WindowBlocks
	err = l.WalkExpiring(ctx, func(row compact.Row) error {
		var v uint16
		if err := binary.Read(r, order, &v); err != nil {
			return err
		}
		size := v & 0x7fff
		if size > txscript.MaxScriptSize || row.ExpiryKey <= window || row.ExpiryKey > uint64(base.Tip.Height)+window {
			return errors.New("invalid paired output encoding")
		}
		script := make([]byte, size)
		if _, err := io.ReadFull(r, script); err != nil {
			return err
		}
		return c.add(coin{OutPoint: row.OutPoint, Amount: row.Amount, BlockHeight: int32(row.ExpiryKey - window),
			IsCoinBase: v>>15 == 1, PkScript: script}, base.Tip.Height)
	})
	if err != nil {
		return nil, err
	}
	actual, err := c.measure(ctx, p, base.Tip, base.TotalTxns)
	if err != nil {
		return nil, err
	}
	if actual != base {
		return nil, errors.New("restored primary or expiry data mismatch")
	}
	return c.sorted(), nil
}

func decodeBase(ctx context.Context, r io.Reader, path string, h header, p *chaincfg.Params) (blockchain.TestSnapshotBase, error) {
	var base blockchain.TestSnapshotBase
	s := h.Proof.Base
	base.TotalTxns = s.TotalTxns
	base.Headers = make([]wire.BlockHeader, s.Tip.Height-1)
	for i := range base.Headers {
		if err := ctx.Err(); err != nil {
			return base, err
		}
		if err := base.Headers[i].Deserialize(r); err != nil {
			return base, err
		}
	}
	b, err := readBlock(r, s.Tip.Height)
	if err != nil {
		return base, err
	}
	if *b.Hash() != s.Tip.Hash {
		return base, fmt.Errorf("wrong base block at %d", s.Tip.Height)
	}
	base.Block = b
	base.Spent, err = readUndo(r, b)
	if err != nil {
		return base, err
	}
	base.Outputs, err = decodeCoins(ctx, r, path, h, p)
	return base, err
}
