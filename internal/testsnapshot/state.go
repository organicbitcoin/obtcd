// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

// Package testsnapshot implements an opt-in, operator-pinned bootstrap
// experiment for small OBTC test chains. No mainnet formats are accepted.
package testsnapshot

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/expiryindex/compact"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

const (
	replayBlocks = 288
	maxHeight    = 1_000_000
	maxRows      = 1_000_000
	maxScripts   = 128 << 20
	maxLocator   = 192 << 20
	maxArchive   = 2 << 30
	maxJournal   = 64 << 20
	maxRewind    = 4096
)

var order = binary.BigEndian

func network(p *chaincfg.Params) error {
	if p != &chaincfg.ObtcTestNetParams && p != &chaincfg.ObtcRegTestParams {
		return errors.New("only stock OBTC testnet and regtest support test snapshots")
	}
	return nil
}

// checkpoint commits separately to amounts, scripts and coinbase flags.
// The pre-existing consensus root by itself only binds outpoints and expiry.
type checkpoint struct {
	Tip       compact.Tip
	TotalTxns uint64
	Rows      uint64
	Root      [32]byte
	Points    [32]byte
	Outputs   [32]byte
}

type coin = blockchain.UTXOSnapshotEntry

// Keep the working set bounded. This is intentionally a small-chain tool.
// Only the in-memory copy changes during rollback on the export side.
type coins struct {
	entries     map[wire.OutPoint]coin
	scriptBytes int
}

func newCoins() *coins { return &coins{entries: make(map[wire.OutPoint]coin)} }

func (c *coins) add(u coin, height int32) error {
	if u.BlockHeight <= 0 || u.BlockHeight > height || u.Amount < 0 || u.Amount > btcutil.MaxSatoshi ||
		txscript.IsUnspendable(u.PkScript) {
		return fmt.Errorf("invalid unspent output %s", u.OutPoint)
	}
	if len(c.entries) >= maxRows || len(u.PkScript) > maxScripts-c.scriptBytes {
		return errors.New("test snapshot output budget exceeded")
	}
	if _, ok := c.entries[u.OutPoint]; ok {
		return fmt.Errorf("duplicate outpoint %s", u.OutPoint)
	}
	c.scriptBytes += len(u.PkScript)
	c.entries[u.OutPoint] = u
	return nil
}

func (c *coins) sorted() []coin {
	out := make([]coin, 0, len(c.entries))
	for _, u := range c.entries {
		out = append(out, u)
	}
	slices.SortFunc(out, func(a, b coin) int {
		if n := bytes.Compare(a.OutPoint.Hash[:], b.OutPoint.Hash[:]); n != 0 {
			return n
		}
		return cmp.Compare(a.OutPoint.Index, b.OutPoint.Index)
	})
	return out
}

func outputHeader(u coin, window uint64) [55]byte {
	var b [55]byte
	copy(b[:], u.OutPoint.Hash[:])
	binary.LittleEndian.PutUint32(b[32:], u.OutPoint.Index)
	order.PutUint64(b[36:], uint64(u.BlockHeight)+window)
	order.PutUint64(b[44:], uint64(u.Amount))
	if u.IsCoinBase {
		b[52] = 1
	}
	order.PutUint16(b[53:], uint16(len(u.PkScript)))
	return b
}

func (c *coins) measure(ctx context.Context, p *chaincfg.Params, tip compact.Tip, total uint64) (checkpoint, error) {
	var zero checkpoint
	mh := expiryindex.NewMuHash()
	points, outputs := sha256.New(), sha256.New()
	outputs.Write([]byte("OBTC-test-outputs-v1"))
	window := chaincfg.GetExpiryParams(p).WindowBlocks
	for _, u := range c.sorted() {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		b := outputHeader(u, window)
		mh.Add(b[:44])
		points.Write(b[:52])
		outputs.Write(b[:])
		outputs.Write(u.PkScript)
	}
	return checkpoint{Tip: tip, TotalTxns: total, Rows: uint64(len(c.entries)), Root: mh.Digest(),
		Points: [32]byte(points.Sum(nil)), Outputs: [32]byte(outputs.Sum(nil))}, ctx.Err()
}

// auditIndex checks all four v6 mappings, then compares every expiry and
// amount against the independent primary store at the exact same tip.
func auditIndex(ctx context.Context, idx *expiryindex.ExpiryIndex, c *coins, p *chaincfg.Params, want checkpoint) error {
	snap, err := idx.GetAccumulatorSnapshot()
	if err != nil {
		return err
	}
	if snap.Root != want.Root || snap.TipHeight != want.Tip.Height || snap.TipHash != want.Tip.Hash {
		return errors.New("expiry root or indexed tip disagrees with UTXO checkpoint")
	}
	stats, err := idx.AuditStats()
	if err != nil {
		return err
	}
	if stats.Disabled || stats.TipHeight != want.Tip.Height || stats.TotalUTXOs != len(c.entries) {
		return errors.New("expiry statistics disagree with UTXO checkpoint")
	}
	window := chaincfg.GetExpiryParams(p).WindowBlocks
	var from uint64
	var after *wire.OutPoint
	var checked int
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, more, err := idx.ScanExpiringUTXOsWithAmounts(from, ^uint64(0), 4096, after, want.Tip.Hash)
		if err != nil {
			return err
		}
		for _, r := range rows {
			u, ok := c.entries[r.OutPoint]
			if !ok || r.Amount != u.Amount || r.ExpiryKey != uint64(u.BlockHeight)+window {
				return fmt.Errorf("expiry mapping disagrees for %s", r.OutPoint)
			}
		}
		checked += len(rows)
		if !more {
			break
		}
		if len(rows) == 0 || checked >= len(c.entries) {
			return errors.New("invalid expiry scan continuation")
		}
		last := rows[len(rows)-1]
		from, after = last.ExpiryKey, &last.OutPoint
	}
	if checked != len(c.entries) {
		return errors.New("incomplete expiry mapping scan")
	}
	return ctx.Err()
}

// readState works only on a stopped copy or an unpublished staging DB
// after FlushRequired. Never silently repair the source or reset its index.
func readState(ctx context.Context, db database.DB, p *chaincfg.Params) (*coins, checkpoint, error) {
	var zero checkpoint
	if err := network(p); err != nil {
		return nil, zero, err
	}
	genesis, err := blockchain.HashByHeightFromDB(db, 0)
	if err != nil {
		return nil, zero, err
	}
	if *genesis != *p.GenesisHash {
		return nil, zero, errors.New("source genesis mismatch")
	}
	best, err := blockchain.BestSnapshotFromDB(db)
	if err != nil {
		return nil, zero, err
	}
	if best.Height < 2 || best.Height > maxHeight {
		return nil, zero, errors.New("unsupported checkpoint height")
	}
	check := func(tx database.Tx) error { return blockchain.VerifyUTXOCheckpoint(tx, best.Height, best.Hash) }
	if err := db.View(check); err != nil {
		return nil, zero, err
	}
	c := newCoins()
	if err := blockchain.ForEachUTXOInDB(db, func(u coin) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return c.add(u, best.Height)
	}); err != nil {
		return nil, zero, err
	}
	state, err := c.measure(ctx, p, compact.Tip{Height: best.Height, Hash: best.Hash}, best.TotalTxns)
	if err != nil {
		return nil, zero, err
	}
	idx, err := expiryindex.NewExpiryIndex(db, p)
	if err != nil {
		return nil, zero, err
	}
	if err := auditIndex(ctx, idx, c, p, state); err != nil {
		return nil, zero, err
	}
	return c, state, db.View(check)
}

// proof covers both endpoints as well as the logical spend journals of
// the whole recoverable interval. It is reproducible on another full node,
// independent of filenames, compression and database layout.
type proof struct {
	Network   wire.BitcoinNet
	Genesis   chainhash.Hash
	Base, End checkpoint
	Undo      [32]byte
}

func (v proof) digest() [32]byte {
	h := sha256.New()
	h.Write([]byte("OBTC-test-pair-v1"))
	// The value consists entirely of fixed-size integer and byte fields.
	if err := binary.Write(h, order, v); err != nil {
		panic(err)
	}
	return [32]byte(h.Sum(nil))
}
