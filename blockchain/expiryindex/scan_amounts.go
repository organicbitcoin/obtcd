// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// ExpiringAmount is a row of the expiry scan with its indexed satoshi amount.
type ExpiringAmount struct {
	ExpiringUTXO
	Amount int64
}

// ScanExpiringUTXOsWithAmounts preserves ScanExpiringUTXOs order and pagination.
// The strict reverse mapping already encodes the amount. Read it alongside the
// cursor at the requested tip, without loading scripts into the UTXO cache.
func (idx *ExpiryIndex) ScanExpiringUTXOsWithAmounts(fromKey, toKey uint64,
	maxResults int, startAfter *wire.OutPoint, tipHash chainhash.Hash) ([]ExpiringAmount, bool, error) {

	var rows []ExpiringAmount
	var amounts, candidates, outputs database.Bucket
	more, err := idx.scanExpiringUTXOs(fromKey, toKey, maxResults, startAfter,
		&tipHash, func(tx database.Tx, row ExpiringUTXO) error {
			if amounts == nil {
				meta := tx.Metadata()
				amounts = meta.Bucket(bktOutpoint2ReapStrict)
				candidates = meta.Bucket(bktReapStrictCandidates)
				outputs = meta.Bucket(bktOutpoint2Expiry)
				if amounts == nil || candidates == nil || outputs == nil {
					return fmt.Errorf("incomplete expiry index buckets")
				}
				// Allocate lazily for empty ranges, and bound the initial
				// allocation even when a caller requests an enormous page.
				rows = make([]ExpiringAmount, 0, min(maxResults, 1024))
			}
			encoded := encodeOutPoint(&row.OutPoint)
			if !bytes.Equal(outputs.Get(encoded), encodeExpiryKey(row.ExpiryKey)) {
				return fmt.Errorf("inconsistent expiry mapping for %s", row.OutPoint)
			}
			key := amounts.Get(encoded)
			amount, err := checkedReapAmount(key, &row.OutPoint, row.ExpiryKey)
			if err != nil {
				return err
			}
			// A stale reverse key can contain a valid amount for the
			// correct outpoint and height but describe a different row.
			if candidates.Get(key) == nil {
				return fmt.Errorf("missing ordered REAP candidate for %s", row.OutPoint)
			}
			rows = append(rows, ExpiringAmount{ExpiringUTXO: row, Amount: amount})
			return nil
		})
	if err != nil {
		return nil, false, err
	}
	return rows, more, nil
}
