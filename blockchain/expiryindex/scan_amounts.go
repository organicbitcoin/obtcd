// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"bytes"
	"context"
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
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

	check := func(tx database.Tx) error {
		height, err := checkedTipHeight(tx)
		if err != nil {
			return err
		}
		hash, err := checkedTipHash(tx, height)
		if err != nil {
			return err
		}
		// During a rebuild a zero hash can coexist with committed
		// batches. Only serve pages from a published snapshot.
		if height < 0 {
			return fmt.Errorf("expiry index tip is not published")
		}
		if hash != tipHash {
			return fmt.Errorf("expiry index tip changed, retry the scan")
		}
		return nil
	}
	return idx.scanExpiringAmounts(fromKey, toKey, maxResults, startAfter, check, nil)
}

// ScanExpiringAtTip reads one amount page at the supplied chain snapshot.
// The optional interrupted callback must not block or access the database.
// Cancellation discards the entire page and returns context.Canceled.
func (idx *ExpiryIndex) ScanExpiringAtTip(fromKey, toKey uint64, maxResults int,
	startAfter *wire.OutPoint, best *blockchain.BestState, interrupted func() bool) ([]ExpiringAmount, bool, error) {
	if best == nil {
		return nil, false, fmt.Errorf("missing chain snapshot")
	}
	if interrupted != nil && interrupted() {
		return nil, false, context.Canceled
	}
	check := func(tx database.Tx) error { return idx.CheckIndexTip(tx, best.Hash, best.Height) }
	return idx.scanExpiringAmounts(fromKey, toKey, maxResults, startAfter, check, interrupted)
}

func (idx *ExpiryIndex) scanExpiringAmounts(fromKey, toKey uint64, maxResults int,
	startAfter *wire.OutPoint, checkTip func(database.Tx) error, interrupted func() bool) ([]ExpiringAmount, bool, error) {
	var rows []ExpiringAmount
	var mappings *indexMappings
	prepare := func(tx database.Tx) error {
		if err := checkTip(tx); err != nil {
			return err
		}
		if sharedutxo.Active(tx) {
			return nil
		}
		// Check the complete set of buckets even when the first seek
		// has no result. Reads and the cursor share one transaction.
		var err error
		mappings, err = readIndexMappings(tx)
		return err
	}
	more, err := idx.scanExpiringUTXOs(fromKey, toKey, maxResults, startAfter,
		prepare, func(_ database.Tx, row ExpiringUTXO, sharedAmount *int64) error {
			if interrupted != nil && interrupted() {
				return context.Canceled
			}
			if rows == nil {
				// Allocate lazily for empty ranges, and bound the initial
				// allocation even when a caller requests an enormous page.
				rows = make([]ExpiringAmount, 0, min(maxResults, 1024))
			}
			if sharedAmount != nil {
				rows = append(rows, ExpiringAmount{ExpiringUTXO: row, Amount: *sharedAmount})
				return nil
			}
			encoded := encodeOutPoint(&row.OutPoint)
			if !bytes.Equal(mappings.outputs.Get(encoded), encodeExpiryKey(row.ExpiryKey)) {
				return fmt.Errorf("inconsistent expiry mapping for %s", row.OutPoint)
			}
			key := mappings.reverse.Get(encoded)
			amount, err := checkedReapAmount(key, &row.OutPoint, row.ExpiryKey)
			if err != nil {
				return err
			}
			// A stale reverse key can contain a valid amount for the
			// correct outpoint and height but describe a different row.
			if mappings.forward.Get(key) == nil {
				return fmt.Errorf("missing ordered REAP candidate for %s", row.OutPoint)
			}
			rows = append(rows, ExpiringAmount{ExpiringUTXO: row, Amount: amount})
			return nil
		})
	if err != nil {
		return nil, false, err
	}
	// The range can be empty, or cancellation can arrive during the
	// final seek or while the database completes the read transaction.
	if interrupted != nil && interrupted() {
		return nil, false, context.Canceled
	}
	return rows, more, nil
}
