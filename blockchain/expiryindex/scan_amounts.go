// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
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
	var amounts database.Bucket
	more, err := idx.scanExpiringUTXOs(fromKey, toKey, maxResults, startAfter,
		&tipHash, func(tx database.Tx, row ExpiringUTXO) error {
			if amounts == nil {
				amounts = tx.Metadata().Bucket(bktOutpoint2ReapStrict)
				if amounts == nil {
					return fmt.Errorf("outpoint-to-REAP-strict bucket does not exist")
				}
				// Allocate lazily for empty ranges, and bound the initial
				// allocation even when a caller requests an enormous page.
				rows = make([]ExpiringAmount, 0, min(maxResults, 1024))
			}
			key := amounts.Get(encodeOutPoint(&row.OutPoint))
			expiry, amount, op, err := decodeReapStrictCompositeKey(key)
			if err != nil {
				return fmt.Errorf("invalid REAP mapping for %s: %w", row.OutPoint, err)
			}
			if expiry != row.ExpiryKey || *op != row.OutPoint {
				return fmt.Errorf("inconsistent REAP mapping for %s", row.OutPoint)
			}
			rows = append(rows, ExpiringAmount{ExpiringUTXO: row, Amount: amount})
			return nil
		})
	if err != nil {
		return nil, false, err
	}
	return rows, more, nil
}
