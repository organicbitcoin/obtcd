// Copyright (c) 2025-2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
)

// Database bucket names for expiry index
//
// The expiry index uses five buckets to maintain bidirectional mappings
// and metadata for efficient UTXO expiry tracking:
//
// 1. bktExpiryMeta: Stores index metadata (version, tip height, etc.)
// 2. bktOutpoint2Expiry: Maps OutPoint -> ExpiryKey for fast deletion
// 3. bktExpiry2Outpoints: Stores ordered composite keys for scanning
// 4. bktReapStrictCandidates: Stores REAP canonical keys for consensus prefix scans
// 5. bktOutpoint2ReapStrict: Maps OutPoint -> REAP canonical key for deletion
var (
	// bktExpiryMeta stores metadata about the index state
	// Keys: keyTipHeightIndexed, keyIndexVersion
	bktExpiryMeta = []byte("expiry-meta")

	// bktOutpoint2Expiry maps outpoint (36 bytes) -> expiry key (8 bytes)
	// This enables fast lookup when UTXOs are spent or renewed
	bktOutpoint2Expiry = []byte("outpoint-to-expiry")

	// bktExpiry2Outpoints stores one ordered composite-key entry per indexed
	// UTXO: expiry key (8 bytes) || ordered outpoint (36 bytes) -> empty.
	// This enables efficient scanning of UTXOs by expiry order.
	bktExpiry2Outpoints = []byte("expiry-to-outpoints")

	// bktReapStrictCandidates stores one ordered composite-key entry per
	// indexed UTXO: expiry key (8 bytes) || amount (8 bytes) || REAP-order
	// outpoint (36 bytes) -> empty.  This enables bounded consensus scans
	// of the canonical global REAP prefix.
	bktReapStrictCandidates = []byte("reap-strict-candidates")

	// bktOutpoint2ReapStrict maps outpoint (36 bytes) -> strict REAP
	// composite key.  This enables fast deletion from bktReapStrictCandidates.
	bktOutpoint2ReapStrict = []byte("outpoint-to-reap-strict")
)

// Metadata keys within bktExpiryMeta bucket
var (
	// keyTipHeightIndexed tracks the highest block height that has been indexed
	keyTipHeightIndexed = []byte("tip-height")

	// keyIndexVersion tracks the index format version for future upgrades
	keyIndexVersion = []byte("version")

	// keyAccumulatorState stores the MuHash accumulator state (768 bytes)
	// for the expiry commitment. Updated atomically with tip height.
	keyAccumulatorState = []byte("accumulator-state")

	// keyAccumulatorTipHash stores the block hash corresponding to the
	// accumulator/tip-height snapshot.
	keyAccumulatorTipHash = []byte("accumulator-tip-hash")

	// keyStatsTotalUTXOs stores the number of live UTXOs tracked by the
	// index.  It is maintained atomically with the index mappings.
	keyStatsTotalUTXOs = []byte("stats-total-utxos")

	// keyStatsTotalExpiryKeys stores the number of distinct expiry heights
	// represented by the live UTXOs in the index.
	keyStatsTotalExpiryKeys = []byte("stats-total-expiry-keys")

	// keyStatsClearing distinguishes a partially cleared index from a legacy
	// index whose counters have yet to be migrated.
	keyStatsClearing = []byte("stats-clearing")
)

// Index configuration constants
const (
	// CurrentIndexVersion tracks the current index format version
	// Increment this when making breaking changes to the index format
	CurrentIndexVersion = 6

	// DefaultBatchSize is the default number of entries to process in a single
	// database transaction to balance memory usage and transaction overhead
	DefaultBatchSize = 1000
)

// dbPutIndexMeta stores metadata in the expiry index meta bucket
func dbPutIndexMeta(dbTx database.Tx, key, value []byte) error {
	metaBucket := dbTx.Metadata().Bucket(bktExpiryMeta)
	if metaBucket == nil {
		return fmt.Errorf("expiry meta bucket does not exist")
	}
	return metaBucket.Put(key, value)
}

// dbGetIndexMeta retrieves metadata from the expiry index meta bucket
func dbGetIndexMeta(dbTx database.Tx, key []byte) ([]byte, error) {
	metaBucket := dbTx.Metadata().Bucket(bktExpiryMeta)
	if metaBucket == nil {
		return nil, fmt.Errorf("expiry meta bucket does not exist")
	}
	return metaBucket.Get(key), nil
}

// dbPutTipHeightIndexed stores the tip height that has been indexed
func dbPutTipHeightIndexed(dbTx database.Tx, height int32) error {
	heightBytes := make([]byte, 4)
	binary.LittleEndian.PutUint32(heightBytes, uint32(height))
	return dbPutIndexMeta(dbTx, keyTipHeightIndexed, heightBytes)
}

// dbGetTipHeightIndexed retrieves the tip height that has been indexed
func dbGetTipHeightIndexed(dbTx database.Tx) (int32, error) {
	heightBytes, err := dbGetIndexMeta(dbTx, keyTipHeightIndexed)
	if err != nil {
		return 0, err
	}
	if heightBytes == nil {
		return -1, nil // No height indexed yet
	}
	if len(heightBytes) != 4 {
		return 0, fmt.Errorf("invalid tip height encoding: got %d bytes", len(heightBytes))
	}
	height := binary.LittleEndian.Uint32(heightBytes)
	return int32(height), nil
}

// checkedTipHeight distinguishes the empty-index marker (-1) from
// impossible negative heights in persisted metadata.
func checkedTipHeight(tx database.Tx) (int32, error) {
	height, err := dbGetTipHeightIndexed(tx)
	if err == nil && height < -1 {
		return 0, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: fmt.Sprintf("invalid expiry tip height %d", height),
		}
	}
	return height, err
}

// dbPutIndexVersion stores the current index version
func dbPutIndexVersion(dbTx database.Tx, version uint16) error {
	versionBytes := make([]byte, 2)
	binary.LittleEndian.PutUint16(versionBytes, version)
	return dbPutIndexMeta(dbTx, keyIndexVersion, versionBytes)
}

// dbGetIndexVersion retrieves the current index version
func dbGetIndexVersion(dbTx database.Tx) (uint16, error) {
	versionBytes, err := dbGetIndexMeta(dbTx, keyIndexVersion)
	if err != nil {
		return 0, err
	}
	if versionBytes == nil {
		return 0, nil // No version set yet (first time initialization)
	}
	if len(versionBytes) != 2 {
		return 0, fmt.Errorf("invalid index version encoding: got %d bytes", len(versionBytes))
	}
	version := binary.LittleEndian.Uint16(versionBytes)
	return version, nil
}

var errMissingIndexVersion = database.Error{
	ErrorCode:   database.ErrCorruption,
	Description: "missing or zero expiry index version, preserve the database and verify the indexed history",
}

// A downgrade cannot assume the layout or reset rules of a future
// schema. Leave it intact for a compatible node to reopen.
func checkedIndexVersion(tx database.Tx) (uint16, error) {
	version, err := dbGetIndexVersion(tx)
	if err != nil {
		return 0, err
	}
	if version > CurrentIndexVersion {
		return 0, fmt.Errorf("expiry index version %d is newer than supported version %d, use a compatible node",
			version, CurrentIndexVersion)
	}
	return version, nil
}

type persistedIndexStats struct {
	totalUTXOs      uint64
	totalExpiryKeys uint64
}

func encodeStatsCounter(value uint64) []byte {
	encoded := make([]byte, 8)
	binary.LittleEndian.PutUint64(encoded, value)
	return encoded
}

func decodeStatsCounter(name string, encoded []byte) (uint64, error) {
	if len(encoded) != 8 {
		return 0, fmt.Errorf("invalid %s encoding: got %d bytes", name, len(encoded))
	}
	return binary.LittleEndian.Uint64(encoded), nil
}

// Checking emptiness at the zero boundary costs one seek per bucket
// and keeps an undercount from hiding live outputs after a last removal.
func checkEmptyMappings(tx database.Tx) error {
	for _, name := range expiryDataBuckets {
		bucket := tx.Metadata().Bucket(name)
		if bucket == nil || bucket.Cursor().First() {
			return database.Error{ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("expected empty expiry index bucket %q at zero outputs", name)}
		}
	}
	return nil
}

// A missing counter pair needs migration. A nonempty set always uses
// at least one expiry key, including while a batch is being rebuilt.
func statsForUpdate(tx database.Tx) (persistedIndexStats, error) {
	stats, found, err := dbGetIndexStats(tx)
	if err != nil {
		return stats, fmt.Errorf("failed to load index stats: %w", err)
	}
	if !found {
		return stats, fmt.Errorf("persisted expiry index stats are not initialized")
	}
	if stats.totalUTXOs == 0 {
		return stats, checkEmptyMappings(tx)
	}
	if stats.totalExpiryKeys == 0 {
		return stats, database.Error{ErrorCode: database.ErrCorruption, Description: "expiry index has outputs but no expiry keys"}
	}
	return stats, nil
}

// checkCounts also applies between removal and insertion during a
// replacement. Re-inserting an output can mask an impossible key count.
func (stats persistedIndexStats) checkCounts() error {
	if stats.totalUTXOs != 0 && stats.totalExpiryKeys == 0 {
		return database.Error{ErrorCode: database.ErrCorruption,
			Description: "cannot store expiry index outputs without expiry keys"}
	}
	if stats.totalExpiryKeys > stats.totalUTXOs {
		return database.Error{ErrorCode: database.ErrCorruption,
			Description: fmt.Sprintf("invalid expiry index stats: expiry keys %d exceed UTXOs %d",
				stats.totalExpiryKeys, stats.totalUTXOs)}
	}
	return nil
}

// dbPutIndexStats stores both counters in the same database transaction as
// the index mutation they describe.
func dbPutIndexStats(dbTx database.Tx, stats persistedIndexStats) error {
	if err := stats.checkCounts(); err != nil {
		return err
	}
	if err := dbPutIndexMeta(dbTx, keyStatsTotalUTXOs,
		encodeStatsCounter(stats.totalUTXOs)); err != nil {

		return fmt.Errorf("failed to store total UTXO count: %w", err)
	}
	if err := dbPutIndexMeta(dbTx, keyStatsTotalExpiryKeys,
		encodeStatsCounter(stats.totalExpiryKeys)); err != nil {

		return fmt.Errorf("failed to store total expiry key count: %w", err)
	}
	return nil
}

// A reset writes both fields explicitly. Missing metadata can have
// the same defaults in an ordinary read but cannot confirm a reset.
func hasResetTip(meta database.Bucket) bool {
	if meta == nil {
		return false
	}
	height := meta.Get(keyTipHeightIndexed)
	var zero chainhash.Hash
	return len(height) == 4 && binary.LittleEndian.Uint32(height) == math.MaxUint32 &&
		bytes.Equal(meta.Get(keyAccumulatorTipHash), zero[:])
}

// dbGetIndexStats returns initialized=false only when both counters are
// absent, which identifies a database created before persisted statistics
// were introduced.  A partially present pair is treated as corruption.
func dbGetIndexStats(dbTx database.Tx) (persistedIndexStats, bool, error) {
	var stats persistedIndexStats
	meta := dbTx.Metadata().Bucket(bktExpiryMeta)
	if meta == nil {
		return stats, false, fmt.Errorf("expiry meta bucket does not exist")
	}
	encodedUTXOs := meta.Get(keyStatsTotalUTXOs)
	encodedExpiryKeys := meta.Get(keyStatsTotalExpiryKeys)
	if clearing := meta.Get(keyStatsClearing); clearing != nil {
		// Startup interprets this marker as a request to resume deleting
		// rows. Require the exact reset state written with the marker.
		if len(clearing) != 1 || clearing[0] != 1 ||
			encodedUTXOs != nil || encodedExpiryKeys != nil || !hasResetTip(meta) {
			return stats, false, database.Error{ErrorCode: database.ErrCorruption,
				Description: "inconsistent expiry index clear marker"}
		}
		return stats, false, errIndexClearing
	}
	if encodedUTXOs == nil && encodedExpiryKeys == nil {
		return stats, false, nil
	}
	if encodedUTXOs == nil || encodedExpiryKeys == nil {
		return stats, false, fmt.Errorf("incomplete persisted expiry index stats")
	}

	var err error
	stats.totalUTXOs, err = decodeStatsCounter("total UTXO count", encodedUTXOs)
	if err != nil {
		return stats, false, err
	}
	stats.totalExpiryKeys, err = decodeStatsCounter(
		"total expiry key count", encodedExpiryKeys,
	)
	if err != nil {
		return stats, false, err
	}
	if stats.totalExpiryKeys > stats.totalUTXOs {
		return stats, false, fmt.Errorf("invalid persisted expiry index stats: expiry keys %d exceed UTXOs %d",
			stats.totalExpiryKeys, stats.totalUTXOs)
	}

	return stats, true, nil
}

// createExpiryIndexBuckets creates all the buckets needed for the expiry index
func createExpiryIndexBuckets(dbTx database.Tx) error {
	meta := dbTx.Metadata()

	// Create meta bucket
	_, err := meta.CreateBucketIfNotExists(bktExpiryMeta)
	if err != nil {
		return fmt.Errorf("failed to create expiry meta bucket: %w", err)
	}

	// Create outpoint-to-expiry bucket
	_, err = meta.CreateBucketIfNotExists(bktOutpoint2Expiry)
	if err != nil {
		return fmt.Errorf("failed to create outpoint-to-expiry bucket: %w", err)
	}

	// Create expiry-to-outpoints bucket
	_, err = meta.CreateBucketIfNotExists(bktExpiry2Outpoints)
	if err != nil {
		return fmt.Errorf("failed to create expiry-to-outpoints bucket: %w", err)
	}

	// Create REAP strict candidate bucket.
	_, err = meta.CreateBucketIfNotExists(bktReapStrictCandidates)
	if err != nil {
		return fmt.Errorf("failed to create REAP strict candidate bucket: %w", err)
	}

	// Create outpoint-to-REAP-strict bucket.
	_, err = meta.CreateBucketIfNotExists(bktOutpoint2ReapStrict)
	if err != nil {
		return fmt.Errorf("failed to create outpoint-to-REAP-strict bucket: %w", err)
	}

	return nil
}

// dropExpiryIndexBuckets removes all expiry index buckets from the database
// This is used during index deletion or version upgrades
func dropExpiryIndexBuckets(dbTx database.Tx) error {
	meta := dbTx.Metadata()

	// Drop all buckets in reverse order of creation
	if err := meta.DeleteBucket(bktOutpoint2ReapStrict); err != nil {
		return fmt.Errorf("failed to drop outpoint-to-REAP-strict bucket: %w", err)
	}

	if err := meta.DeleteBucket(bktReapStrictCandidates); err != nil {
		return fmt.Errorf("failed to drop REAP strict candidate bucket: %w", err)
	}

	if err := meta.DeleteBucket(bktExpiry2Outpoints); err != nil {
		return fmt.Errorf("failed to drop expiry-to-outpoints bucket: %w", err)
	}

	if err := meta.DeleteBucket(bktOutpoint2Expiry); err != nil {
		return fmt.Errorf("failed to drop outpoint-to-expiry bucket: %w", err)
	}

	if err := meta.DeleteBucket(bktExpiryMeta); err != nil {
		return fmt.Errorf("failed to drop expiry meta bucket: %w", err)
	}

	return nil
}
