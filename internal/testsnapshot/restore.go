// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package testsnapshot

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
)

// nativeChain uses the normal v6 fast rebuild, transaction index manager,
// consensus expiry commitments and REAP prefix checks. The compact format
// supplies the data, never a new set of validation rules.
func nativeChain(ctx context.Context, db database.DB, p *chaincfg.Params) (*blockchain.BlockChain, error) {
	idx, err := expiryindex.NewExpiryIndex(db, p)
	if err != nil {
		return nil, err
	}
	manager := indexers.NewManager(db, []indexers.Indexer{idx})
	return blockchain.New(&blockchain.Config{
		DB: db, ChainParams: p, TimeSource: blockchain.NewMedianTime(), Checkpoints: p.Checkpoints,
		IndexManager: WithMirror(db, p, manager, idx), Interrupt: ctx.Done(), ReapPrefixSource: idx, UtxoCacheMaxSize: 32 << 20,
		IndexManagerSetup: func(chain *blockchain.BlockChain) error {
			idx.SetChainAccessor(blockchain.NewExpiryChainAccessor(chain))
			return nil
		},
	})
}

func replay(ctx context.Context, r io.Reader, db database.DB, p *chaincfg.Params, v proof) error {
	chain, err := nativeChain(ctx, db, p)
	if err != nil {
		return fmt.Errorf("initialize expiry at base: %w", err)
	}
	_, installed, err := readState(ctx, db, p)
	if err != nil {
		return err
	}
	if installed != v.Base {
		return errors.New("base differs after native index build")
	}
	for height := v.Base.Tip.Height + 1; height <= v.End.Tip.Height; height++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		b, err := readBlock(r, height)
		if err != nil {
			return fmt.Errorf("read block %d: %w", height, err)
		}
		if b.MsgBlock().Header.PrevBlock != chain.BestSnapshot().Hash {
			return fmt.Errorf("detached replay block %d", height)
		}
		main, orphan, err := chain.ProcessBlock(b, blockchain.BFNone)
		if err != nil {
			return fmt.Errorf("validate block %d: %w", height, err)
		}
		if orphan || !main || chain.BestSnapshot().Hash != *b.Hash() {
			return fmt.Errorf("replay did not advance to block %d", height)
		}
	}
	tip := chain.BestSnapshot()
	if tip.Height != v.End.Tip.Height || tip.Hash != v.End.Tip.Hash || tip.TotalTxns != v.End.TotalTxns {
		return errors.New("replay end mismatch")
	}
	return chain.FlushUtxoCache(blockchain.FlushRequired)
}

// requireEOF forces the gzip checksum read and rejects appended members,
// padding and any unexpected decompressed or outer bytes.
func requireEOF(r io.Reader) error {
	var b [1]byte
	n, err := io.ReadFull(r, b[:])
	if n == 0 && err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("trailing test snapshot bytes")
}

func restore(ctx context.Context, src io.Reader, work string, p *chaincfg.Params, expected [32]byte) (v proof, err error) {
	if err := network(p); err != nil {
		return v, err
	}
	buf := bufio.NewReader(contextReader{ctx, src})
	z, err := gzip.NewReader(buf)
	if err != nil {
		return v, err
	}
	defer func() { err = errors.Join(err, z.Close()) }()
	z.Multistream(false)
	var head header
	if err := binary.Read(z, order, &head); err != nil {
		return v, err
	}
	if err := head.validate(p, expected); err != nil {
		return v, err
	}
	v = head.Proof
	base, err := decodeBase(ctx, z, filepath.Join(work, "base.loc"), head, p)
	if err != nil {
		return v, fmt.Errorf("read snapshot base: %w", err)
	}
	path := filepath.Join(work, "restored")
	db, err := database.Create("ffldb", path, p.Net)
	if err != nil {
		return v, err
	}
	err = func() (err error) {
		defer func() { err = errors.Join(err, db.Close()) }()
		if err := blockchain.InstallTestSnapshotBase(ctx, db, p, base); err != nil {
			return fmt.Errorf("install snapshot base: %w", err)
		}
		if err := seedMirror(ctx, db, p, base.Outputs, v); err != nil {
			return err
		}
		if err := replay(ctx, z, db, p, v); err != nil {
			return err
		}
		if err := requireEOF(z); err != nil {
			return err
		}
		return requireEOF(buf)
	}()
	if err != nil {
		return v, err
	}
	// Check the reopened, durable database, including every regenerated
	// spend record. A matching in-memory best hash would be insufficient.
	check, err := database.Open("ffldb", path, p.Net)
	if err != nil {
		return v, err
	}
	defer func() { err = errors.Join(err, check.Close()) }()
	if err := check.View(func(tx database.Tx) error {
		pruned, err := tx.BeenPruned()
		if err != nil {
			return err
		}
		if !pruned {
			return errors.New("missing snapshot prune marker")
		}
		return nil
	}); err != nil {
		return v, err
	}
	got, err := inspect(ctx, check, p, 0)
	if err != nil {
		return v, err
	}
	if got.mirror == nil || got.proof != v || got.digest() != expected {
		return v, errors.New("state or rollback records differ after replay")
	}
	return v, ctx.Err()
}

// Restore only after authenticating the entire compressed file, including
// the exact byte count. Both passes use the same private file handle.
func verifiedRestore(ctx context.Context, path, work string, p *chaincfg.Params, pin Pin) (v proof, err error) {
	file, err := os.Open(path)
	if err != nil {
		return v, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if err := pin.authenticate(ctx, file); err != nil {
		return v, err
	}
	return restore(ctx, io.NewSectionReader(file, 0, pin.size), work, p, pin.state)
}
