// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// The mapping schema did not change. A separate marker survives Create when
// the generic index manager is attaching to a pre-existing snapshot.
var keyBIP30Checked = []byte("bip30-checked")

// Record how many overwrites have been accounted for. A database checked
// before the second overwrite still needs an audit if an older binary
// subsequently processed that block.
func bip30Stage(height int32) byte {
	var stage byte
	for _, entry := range blockchain.BIP30Replacements() {
		if height >= entry.RepeatHeight {
			stage++
		}
	}
	return stage
}

// A legacy node may have disconnected a repeat without restoring its
// original. Check back to the earliest original, even at stage zero. Refuse
// a mismatch before a repeat rather than inferring a reorg from the tip.
func needsBIP30History(height int32) bool {
	entries := blockchain.BIP30Replacements()
	return height >= min(entries[0].OriginalHeight, entries[1].OriginalHeight)
}

func dbPutBIP30Stage(tx database.Tx, height int32) error {
	if !needsBIP30History(height) {
		return tx.Metadata().Bucket(bktExpiryMeta).Delete(keyBIP30Checked)
	}
	return dbPutIndexMeta(tx, keyBIP30Checked, []byte{bip30Stage(height)})
}

// The two historical coinbases replace a live output without a spending
// input. The existing mapping writer replaces both index keys. Balance its
// old MuHash contribution in the same transaction, before adding the new one.
func (idx *ExpiryIndex) removeBIP30Contribution(tx database.Tx, block *btcutil.Block, mh *MuHash) error {
	if idx.params.Net != wire.ObtcMainNet {
		return nil
	}
	op, oldHeight, ok := blockchain.BIP30Overwrite(block)
	if !ok {
		return nil
	}
	bucket := tx.Metadata().Bucket(bktOutpoint2Expiry)
	if bucket == nil {
		return fmt.Errorf("missing expiry mapping bucket at BIP30 overwrite")
	}
	// A disconnect removes the repeated coin without resurrecting the
	// original in the UTXO view. It can therefore be absent on reconnect.
	prior := bucket.Get(encodeOutPoint(&op))
	if prior == nil {
		return dbPutBIP30Stage(tx, block.Height())
	}
	ek, err := decodeExpiryKey(prior)
	if err != nil || ek != idx.expiryParams.CalculateExpiryKey(oldHeight) {
		return fmt.Errorf("unexpected expiry mapping for BIP30 outpoint %s at %d", op, block.Height())
	}
	mh.Remove(computeEntryData(&op, ek))
	return dbPutBIP30Stage(tx, block.Height())
}

// The index can lag the chain during startup and catch-up.
func (idx *ExpiryIndex) commitmentsStarted(height int32) bool {
	return idx.isCommitmentActive(height) ||
		(idx.chain != nil && idx.isCommitmentActive(idx.chain.BestHeight()))
}

// checkBIP30State runs before incremental catch-up. A legacy index might
// have replayed both overwrites, rebuilt between them, or started from a
// correct UTXO snapshot. The tip alone cannot distinguish these cases.
func (idx *ExpiryIndex) checkBIP30State(height int32) error {
	if idx.params.Net != wire.ObtcMainNet || !needsBIP30History(height) {
		return nil
	}
	stage := bip30Stage(height)
	activated := idx.commitmentsStarted(height)

	// One writable snapshot keeps verification and publication atomic.
	// The audit is a sequential scan with constant working memory. An
	// interrupt or malformed row leaves the old state and marker untouched.
	return idx.db.Update(func(tx database.Tx) error {
		checked, err := dbGetIndexMeta(tx, keyBIP30Checked)
		if err != nil {
			return err
		}
		if checked != nil {
			if len(checked) != 1 || checked[0] > byte(len(blockchain.BIP30Replacements())) {
				return fmt.Errorf("invalid expiry BIP30 audit marker")
			}
			if checked[0] == stage {
				return nil
			}
		}
		log.Infof("ExpiryIndex: auditing legacy BIP30 accumulator at height %d", height)
		if err := idx.auditBIP30Accumulator(tx, height, activated); err != nil {
			return fmt.Errorf("expiry BIP30 audit at height %d: %w", height, err)
		}
		return dbPutBIP30Stage(tx, height)
	})
}

func (idx *ExpiryIndex) auditBIP30Accumulator(tx database.Tx, height int32, activated bool) error {
	stats, ok, err := dbGetIndexStats(tx)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("missing expiry index statistics")
	}
	bucket := tx.Metadata().Bucket(bktOutpoint2Expiry)
	if bucket == nil {
		return fmt.Errorf("missing outpoint-to-expiry bucket")
	}
	recorded, err := dbGetAccumulatorState(tx)
	if err != nil {
		return err
	}
	actual := NewMuHash()
	cursor := bucket.Cursor()
	var total uint64
	for valid := cursor.First(); valid; valid = cursor.Next() {
		if idx.interruptRequested() {
			return ErrRebuildInterrupted
		}
		op, err := decodeOutPoint(cursor.Key())
		if err != nil {
			return err
		}
		key, err := decodeExpiryKey(cursor.Value())
		if err != nil {
			return err
		}
		actual.Add(computeEntryData(op, key))
		total++
		if total%10_000_000 == 0 {
			log.Infof("ExpiryIndex: audited %d of %d outpoints", total, stats.totalUTXOs)
		}
	}
	if idx.interruptRequested() {
		return ErrRebuildInterrupted
	}
	if total != stats.totalUTXOs {
		return fmt.Errorf("scanned %d outpoints, expected %d", total, stats.totalUTXOs)
	}
	expected := actual.Digest()
	if recorded.Digest() == expected {
		return nil
	}

	// Only the two known stale elements (individually or together) can
	// explain a repair. Never normalize unrelated corruption or silently
	// change the state of a chain that already enforced commitments.
	if activated {
		return fmt.Errorf("accumulator mismatch after activation, preserve the database and verify the committed history")
	}
	if !idx.matchesBIP30Residue(recorded, expected, height) {
		return fmt.Errorf("accumulator mismatch not explained by BIP30, verify the database before rebuilding")
	}
	log.Infof("ExpiryIndex: correcting pre-activation BIP30 accumulator at height %d", height)
	return dbPutAccumulatorState(tx, actual)
}

// Try each nonempty subset of the two historical contributions. Some legacy
// snapshots were rebuilt after the first overwrite but before the second.
func (idx *ExpiryIndex) matchesBIP30Residue(recorded *MuHash, expected [AccumulatorDigestSize]byte, height int32) bool {
	all := blockchain.BIP30Replacements()
	entries := all[:bip30Stage(height)]
	for mask := 1; mask < 1<<len(entries); mask++ {
		candidate := recorded.Clone()
		for i, entry := range entries {
			if mask&(1<<i) == 0 {
				continue
			}
			key := idx.expiryParams.CalculateExpiryKey(entry.OriginalHeight)
			candidate.Remove(computeEntryData(&entry.OutPoint, key))
		}
		if candidate.Digest() == expected {
			return true
		}
	}
	return false
}
