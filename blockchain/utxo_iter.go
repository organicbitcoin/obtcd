// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"fmt"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// UTXOSnapshotEntry is a read-only view of a single unspent transaction output
// as stored in the on-disk UTXO set.
type UTXOSnapshotEntry struct {
	OutPoint    wire.OutPoint
	BlockHeight int32
	Amount      int64
	IsCoinBase  bool
	PkScript    []byte
}

// DBBestSnapshot is the best chain state read directly from the block
// database. UTXOStateHash is the hash recorded when the on-disk UTXO set was
// last flushed, when present.
type DBBestSnapshot struct {
	Hash          chainhash.Hash
	Height        int32
	TotalTxns     uint64
	UTXOStateHash *chainhash.Hash
}

// ForEachUTXO iterates over every unspent transaction output in the database
// and calls fn with the outpoint and the block height at which it was created.
// Iteration stops early if fn returns a non-nil error.
//
// This method is intended for bulk operations such as rebuilding the expiry
// index from scratch. It reads directly from the on-disk UTXO set (not the
// in-memory cache) so the caller should ensure the cache has been flushed
// before calling.
//
// This function is safe for concurrent access (holds chainLock for reading).
func (b *BlockChain) ForEachUTXO(fn func(outpoint wire.OutPoint, height int32) error) error {
	return b.ForEachUTXOWithAmount(func(outpoint wire.OutPoint, height int32, amount int64) error {
		return fn(outpoint, height)
	})
}

// ForEachUTXOWithAmount iterates over every unspent transaction output in the
// database and calls fn with the outpoint, creation height, and amount.
func (b *BlockChain) ForEachUTXOWithAmount(fn func(outpoint wire.OutPoint,
	height int32, amount int64) error) error {

	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	return walkUTXOSet(b.db, func(op wire.OutPoint, entry *UtxoEntry) error {
		return fn(op, entry.BlockHeight(), entry.Amount())
	})
}

// HasChainState reports whether a database contains node chain data.
// Offline index writers must also keep away from incomplete node databases.
func HasChainState(tx database.Tx) bool {
	meta := tx.Metadata()
	return meta.Get(chainStateKeyName) != nil ||
		meta.Bucket(blockIndexBucketName) != nil ||
		meta.Bucket(utxoSetBucketName) != nil
}

// BestSnapshotFromDB returns the best chain state directly from the database.
func BestSnapshotFromDB(db database.DB) (*DBBestSnapshot, error) {
	var snapshot *DBBestSnapshot
	err := db.View(func(dbTx database.Tx) error {
		var err error
		snapshot, err = bestSnapshotInTx(dbTx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return snapshot, nil
}

func bestSnapshotInTx(dbTx database.Tx) (*DBBestSnapshot, error) {
	serializedData := dbTx.Metadata().Get(chainStateKeyName)
	if serializedData == nil {
		return nil, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: "missing best chain state",
		}
	}
	state, err := deserializeBestChainState(serializedData)
	if err != nil {
		return nil, err
	}
	snapshot := &DBBestSnapshot{
		Hash:      state.hash,
		Height:    int32(state.height),
		TotalTxns: state.totalTxns,
	}
	utxoStateHashBytes := dbFetchUtxoStateConsistency(dbTx)
	if utxoStateHashBytes != nil {
		if len(utxoStateHashBytes) != chainhash.HashSize {
			return nil, database.Error{
				ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("corrupt UTXO state consistency hash length %d",
					len(utxoStateHashBytes)),
			}
		}
		var utxoStateHash chainhash.Hash
		copy(utxoStateHash[:], utxoStateHashBytes)
		snapshot.UTXOStateHash = &utxoStateHash
	}
	return snapshot, nil
}

// VerifyUTXOCheckpoint verifies the durable source snapshot within the
// transaction used to publish an index derived from that snapshot.
func VerifyUTXOCheckpoint(tx database.Tx, height int32, hash chainhash.Hash) error {
	snapshot, err := bestSnapshotInTx(tx)
	if err != nil {
		return err
	}
	if snapshot.Height != height || snapshot.Hash != hash ||
		snapshot.UTXOStateHash == nil || *snapshot.UTXOStateHash != hash {
		return fmt.Errorf("UTXO checkpoint does not match block %s at height %d", hash, height)
	}
	return nil
}

// HashByHeightFromDB returns the main-chain block hash at the provided height
// directly from the database height index.
func HashByHeightFromDB(db database.DB, height int32) (*chainhash.Hash, error) {
	var hash *chainhash.Hash
	err := db.View(func(dbTx database.Tx) error {
		var err error
		hash, err = dbFetchHashByHeight(dbTx, height)
		return err
	})
	if err != nil {
		return nil, err
	}
	return hash, nil
}

// HeaderByHeightFromDB returns the main-chain block header at the provided
// height directly from the database.
func HeaderByHeightFromDB(db database.DB, height int32) (*wire.BlockHeader, error) {
	var header *wire.BlockHeader
	err := db.View(func(dbTx database.Tx) error {
		var err error
		header, err = dbFetchHeaderByHeight(dbTx, height)
		return err
	})
	if err != nil {
		return nil, err
	}
	return header, nil
}

// ForEachUTXOInDB iterates over the on-disk UTXO set in database key order.
// It is intended for read-only offline tools that open a synced node database
// without constructing a BlockChain instance.
func ForEachUTXOInDB(db database.DB, fn func(entry UTXOSnapshotEntry) error) error {
	return walkUTXOSet(db, func(op wire.OutPoint, entry *UtxoEntry) error {
		return fn(UTXOSnapshotEntry{
			OutPoint:    op,
			BlockHeight: entry.BlockHeight(),
			Amount:      entry.Amount(),
			IsCoinBase:  entry.IsCoinBase(),
			PkScript:    append([]byte(nil), entry.PkScript()...),
		})
	})
}

// walkUTXOSet keeps decoded entries local to the read transaction. Index
// rebuilds only use the outpoint, creation height and amount. A partial scan
// must never be reported as a successful snapshot.
func walkUTXOSet(db database.DB, fn func(wire.OutPoint, *UtxoEntry) error) error {
	return db.View(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(utxoSetBucketName)
		if b == nil {
			return database.Error{ErrorCode: database.ErrCorruption, Description: "missing UTXO set bucket"}
		}
		c := b.Cursor()
		for ok := c.First(); ok; ok = c.Next() {
			key := c.Key()
			if len(key) < chainhash.HashSize+1 || len(key) > chainhash.HashSize+5 {
				return database.Error{ErrorCode: database.ErrCorruption, Description: "invalid UTXO key length"}
			}
			suffix := key[chainhash.HashSize:]
			index, n := deserializeVLQ(suffix)
			if n != len(suffix) || suffix[n-1]&0x80 != 0 || index > uint64(^uint32(0)) {
				return database.Error{ErrorCode: database.ErrCorruption, Description: "invalid UTXO index encoding"}
			}
			op := wire.OutPoint{Index: uint32(index)}
			copy(op.Hash[:], key[:chainhash.HashSize])
			entry, err := deserializeUtxoEntry(c.Value())
			if err != nil {
				return database.Error{ErrorCode: database.ErrCorruption, Description: fmt.Sprintf("invalid UTXO %s: %v", op, err), Err: err}
			}
			if err := fn(op, entry); err != nil {
				return err
			}
		}
		return nil
	})
}
