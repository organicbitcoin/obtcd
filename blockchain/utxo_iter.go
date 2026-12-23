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
		meta.Get(utxoStateConsistencyKeyName) != nil ||
		meta.Get(utxoSetVersionKeyName) != nil ||
		meta.Get(spendJournalVersionKeyName) != nil ||
		meta.Bucket(blockIndexBucketName) != nil ||
		meta.Bucket(hashIndexBucketName) != nil ||
		meta.Bucket(heightIndexBucketName) != nil ||
		meta.Bucket(spendJournalBucketName) != nil ||
		meta.Bucket(legacyUtxoSetBucketName) != nil ||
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

// snapshotUtxoBucket rejects partially migrated data. A migration can
// leave a current-looking checkpoint and just a prefix of the outputs
// in the new bucket. A standalone output table may lack node metadata.
func snapshotUtxoBucket(tx database.Tx) (database.Bucket, error) {
	version, err := dbUtxoVersion(tx)
	if err != nil {
		return nil, err
	}
	if version < latestUtxoSetBucketVersion {
		meta := tx.Metadata()
		if version != 0 || meta.Get(chainStateKeyName) != nil || meta.Bucket(legacyUtxoSetBucketName) != nil {
			return nil, database.Error{ErrorCode: database.ErrInvalid,
				Description: "UTXO migration incomplete, finish node startup before reading the snapshot"}
		}
	}
	return dbUtxoBucket(tx)
}

// VerifyUTXOCheckpoint verifies the durable checkpoint, active block
// mappings and outpoints touched by the tip within one transaction.
// Callers can check the same snapshot before scanning and at publication.
func VerifyUTXOCheckpoint(tx database.Tx, height int32, hash chainhash.Hash) error {
	snapshot, err := bestSnapshotInTx(tx)
	if err != nil {
		return err
	}
	if snapshot.Height != height || snapshot.Hash != hash ||
		snapshot.UTXOStateHash == nil || *snapshot.UTXOStateHash != hash {
		return fmt.Errorf("UTXO checkpoint does not match block %s at height %d", hash, height)
	}
	if err := checkBestMappings(tx, hash, height); err != nil {
		return err
	}
	if _, err := snapshotUtxoBucket(tx); err != nil {
		return err
	}
	return checkUtxoTip(tx, &blockNode{hash: hash, height: height}, nil)
}

// VerifyForkAnchor checks the active-chain anchor, the first block after it
// (when present) and the tip using a single read-only view. A reused node
// database may still need migration or may no longer store old block bodies.
func VerifyForkAnchor(db database.DB, height int32, expected chainhash.Hash, firstBits uint32) error {
	return db.View(func(tx database.Tx) error {
		snapshot, err := bestSnapshotInTx(tx)
		if err != nil {
			return fmt.Errorf("read database state: %w", err)
		}
		if snapshot.Height < height {
			return fmt.Errorf("database height %d is below fork anchor %d", snapshot.Height, height)
		}
		anchor, err := dbFetchIndexedHash(tx, height)
		if err != nil {
			return fmt.Errorf("read fork anchor: %w", err)
		}
		if *anchor != expected {
			return fmt.Errorf("fork anchor mismatch at height %d: got %s want %s", height, anchor, expected)
		}

		tip := *anchor
		if snapshot.Height > height {
			first, err := dbFetchHeaderByHeight(tx, height+1)
			if err != nil {
				return fmt.Errorf("read first block header: %w", err)
			}
			if first.PrevBlock != expected {
				return fmt.Errorf("first block parent %s does not match fork anchor %s", first.PrevBlock, expected)
			}
			if first.Bits != firstBits {
				return fmt.Errorf("first block has bits %08x, want %08x", first.Bits, firstBits)
			}
			tip = first.BlockHash()
			if snapshot.Height > height+1 {
				indexed, err := dbFetchIndexedHash(tx, snapshot.Height)
				if err != nil {
					return fmt.Errorf("read tip at height %d: %w", snapshot.Height, err)
				}
				tip = *indexed
			}
		}
		if snapshot.Hash != tip {
			return corruptBlockIndex("chain tip %s disagrees with active hash %s at height %d", snapshot.Hash, tip, snapshot.Height)
		}
		return nil
	})
}

// HashByHeightFromDB returns the main-chain block hash at the provided height
// after checking both directions of the database index.
func HashByHeightFromDB(db database.DB, height int32) (*chainhash.Hash, error) {
	var hash *chainhash.Hash
	err := db.View(func(dbTx database.Tx) error {
		var err error
		hash, err = dbFetchIndexedHash(dbTx, height)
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
		return walkUTXOSetInTx(tx, fn)
	})
}

// walkUTXOSetInTx lets callers verify the checkpoint and read every row
// from the same database snapshot.
func walkUTXOSetInTx(tx database.Tx, fn func(wire.OutPoint, *UtxoEntry) error) error {
	b, err := snapshotUtxoBucket(tx)
	if err != nil {
		return err
	}
	c := b.Cursor()
	for ok := c.First(); ok; ok = c.Next() {
		op, entry, err := decodeUTXORow(c.Key(), c.Value())
		if err != nil {
			return err
		}
		if err := fn(op, entry); err != nil {
			return err
		}
	}
	return nil
}
