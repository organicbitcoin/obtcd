// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"encoding/binary"
	"fmt"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/wire"
)

// AccumulatorDigestSize is the byte length of the MuHash digest (SHA256).
const AccumulatorDigestSize = 32

// computeEntryData builds the 44-byte canonical encoding of a UTXO entry
// for the MuHash accumulator: encodeOutPoint(36B) || encodeExpiryKey(8B).
func computeEntryData(op *wire.OutPoint, expiryKey uint64) []byte {
	data := make([]byte, 44)
	copy(data[0:32], op.Hash[:])
	binary.LittleEndian.PutUint32(data[32:36], op.Index)
	binary.BigEndian.PutUint64(data[36:44], expiryKey)
	return data
}

// dbGetAccumulatorState loads the MuHash accumulator from the metadata bucket.
// Returns identity MuHash if no state has been stored yet.
func dbGetAccumulatorState(dbTx database.Tx) (*MuHash, error) {
	if sharedutxo.Active(dbTx) {
		return sharedAccumulator(dbTx)
	}
	data, err := dbGetIndexMeta(dbTx, keyAccumulatorState)
	if err != nil {
		return nil, fmt.Errorf("failed to read accumulator state: %w", err)
	}

	mh := NewMuHash()
	if data == nil {
		// Identity is valid for an empty, uninitialized index. Returning
		// it for a live set would silently discard every earlier output.
		bucket := dbTx.Metadata().Bucket(bktOutpoint2Expiry)
		if bucket != nil && bucket.Cursor().First() {
			return nil, fmt.Errorf("missing accumulator state for nonempty expiry index")
		}
		return mh, nil
	}

	if err := mh.Deserialize(data); err != nil {
		return nil, fmt.Errorf("failed to deserialize accumulator: %w", err)
	}
	return mh, nil
}

// dbPutAccumulatorState stores the MuHash accumulator in the metadata bucket.
func dbPutAccumulatorState(dbTx database.Tx, mh *MuHash) error {
	return dbPutIndexMeta(dbTx, keyAccumulatorState, mh.Serialize())
}

// AccumulatorSnapshot is an atomic view of the expiry commitment state.
type AccumulatorSnapshot struct {
	Root      [AccumulatorDigestSize]byte
	TipHash   chainhash.Hash
	TipHeight int32
}

func dbGetAccumulatorTipHash(dbTx database.Tx) (chainhash.Hash, error) {
	var hash chainhash.Hash

	data, err := dbGetIndexMeta(dbTx, keyAccumulatorTipHash)
	if err != nil {
		return hash, fmt.Errorf("failed to read accumulator tip hash: %w", err)
	}
	if data == nil {
		height, err := checkedTipHeight(dbTx)
		if err != nil {
			return hash, err
		}
		if height >= 0 {
			return hash, database.Error{
				ErrorCode:   database.ErrCorruption,
				Description: fmt.Sprintf("missing expiry accumulator tip hash at height %d", height),
			}
		}
		return hash, nil
	}
	if len(data) != chainhash.HashSize {
		return hash, fmt.Errorf("invalid accumulator tip hash length: got %d, want %d",
			len(data), chainhash.HashSize)
	}

	copy(hash[:], data)
	return hash, nil
}

// checkedTipHash verifies the pair as stored in one transaction. Raw
// metadata readers allow a missing height on a new index, but a published
// hash must never be treated as an invitation to rebuild from scratch.
func checkedTipHash(tx database.Tx, height int32) (chainhash.Hash, error) {
	hash, err := dbGetAccumulatorTipHash(tx)
	if err != nil {
		return chainhash.Hash{}, err
	}
	if (height == -1) != (hash == (chainhash.Hash{})) {
		return chainhash.Hash{}, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: fmt.Sprintf("inconsistent expiry tip hash %v at height %d", hash, height),
		}
	}
	if height >= 0 && tx.Metadata().Bucket(bktExpiryMeta).Get(keyRebuildWriter) != nil {
		return chainhash.Hash{}, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: "published expiry tip has an unfinished rebuild",
		}
	}
	return hash, nil
}

func dbPutAccumulatorTipHash(dbTx database.Tx, hash *chainhash.Hash) error {
	if hash == nil {
		return dbPutIndexMeta(dbTx, keyAccumulatorTipHash, make([]byte, chainhash.HashSize))
	}
	return dbPutIndexMeta(dbTx, keyAccumulatorTipHash, hash.CloneBytes())
}
