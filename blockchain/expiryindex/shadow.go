// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"errors"
	"fmt"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// ShadowUTXO is the minimal UTXO data needed to build an expiry index outside
// a live node.
type ShadowUTXO struct {
	OutPoint     wire.OutPoint
	CreateHeight int32
	Amount       int64
	IsCoinBase   bool
}

// ShadowBuildOptions controls a private shadow expiry index build.
type ShadowBuildOptions struct {
	ChainTipHeight       int32
	ChainTipHash         *chainhash.Hash
	BatchSize            int
	ProgressInterval     int64
	SkipImmatureCoinbase bool
	CoinbaseMaturity     int32
	OnProgress           func(ShadowBuildProgress)
}

// ShadowBuildProgress reports periodic build progress.
type ShadowBuildProgress struct {
	SeenUTXOs    int64         `json:"seen_utxos"`
	IndexedUTXOs int64         `json:"indexed_utxos"`
	Elapsed      time.Duration `json:"elapsed"`
	RatePerSec   float64       `json:"rate_per_sec"`
}

// ShadowBuildStats summarizes a private shadow expiry index build.
type ShadowBuildStats struct {
	ChainTipHeight          int32     `json:"chain_tip_height"`
	ChainTipHash            string    `json:"chain_tip_hash"`
	SeenUTXOs               int64     `json:"seen_utxos"`
	IndexedUTXOs            int64     `json:"indexed_utxos"`
	SkippedGenesisCreated   int64     `json:"skipped_genesis_created"`
	SkippedPreStart         int64     `json:"skipped_pre_start"`
	SkippedImmatureCoinbase int64     `json:"skipped_immature_coinbase"`
	BatchSize               int       `json:"batch_size"`
	StartedAt               time.Time `json:"started_at"`
	FinishedAt              time.Time `json:"finished_at"`
	DurationSeconds         float64   `json:"duration_seconds"`
	RatePerSec              float64   `json:"rate_per_sec"`
}

// BuildShadowIndexFromUTXO rebuilds the expiry index buckets in db from a UTXO
// source callback. It uses the production expiry index key schema, but is meant
// for private rehearsal databases rather than mutating a synced BTC block DB.
func BuildShadowIndexFromUTXO(db database.DB, params *chaincfg.Params,
	source func(func(ShadowUTXO) error) error, opts ShadowBuildOptions) (*ShadowBuildStats, error) {

	if db == nil {
		return nil, fmt.Errorf("db is nil")
	}
	if params == nil {
		return nil, fmt.Errorf("chain params is nil")
	}
	expiryParams := GetExpiryParams(params)
	if expiryParams == nil {
		return nil, fmt.Errorf("expiry index not supported for network %s", params.Name)
	}
	if source == nil {
		return nil, fmt.Errorf("UTXO source is nil")
	}
	if opts.ChainTipHeight < 0 || opts.ChainTipHash == nil || *opts.ChainTipHash == (chainhash.Hash{}) {
		return nil, fmt.Errorf("shadow index requires a valid snapshot height and tip hash")
	}
	if opts.SkipImmatureCoinbase && opts.CoinbaseMaturity < 0 {
		return nil, fmt.Errorf("negative coinbase maturity %d", opts.CoinbaseMaturity)
	}
	tipHash := *opts.ChainTipHash
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}

	startedAt := time.Now()
	stats := &ShadowBuildStats{
		ChainTipHeight: opts.ChainTipHeight,
		BatchSize:      batchSize,
		StartedAt:      startedAt.UTC(),
	}
	stats.ChainTipHash = tipHash.String()

	err := db.Update(func(dbTx database.Tx) error {
		if blockchain.HasChainState(dbTx) {
			return fmt.Errorf("refusing to build a shadow index in a node database")
		}
		if err := createExpiryIndexBuckets(dbTx); err != nil {
			return err
		}
		return dbPutIndexVersion(dbTx, CurrentIndexVersion)
	})
	if err != nil {
		return nil, err
	}
	if err := clearExpiryIndexBucketsBatched(db, nil); err != nil {
		return nil, err
	}

	mh := NewMuHash()
	expiryKeys := make(map[uint64]struct{})
	type batchEntry struct {
		outpoint  wire.OutPoint
		expiryKey uint64
		amount    int64
	}
	batch := make([]batchEntry, 0, min(batchSize, DefaultBatchSize))
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := db.Update(func(dbTx database.Tx) error {
			for i := range batch {
				entry := batch[i]
				if err := putTxOutMappingWithoutStats(dbTx, &entry.outpoint, entry.expiryKey,
					entry.amount); err != nil {
					return err
				}
			}
			return dbPutIndexStats(dbTx, persistedIndexStats{
				totalUTXOs:      uint64(stats.IndexedUTXOs),
				totalExpiryKeys: uint64(len(expiryKeys)),
			})
		})
		if err != nil {
			return err
		}
		batch = batch[:0]
		return nil
	}

	process := func(utxo ShadowUTXO) error {
		stats.SeenUTXOs++
		if err := checkSnapshotUTXO(utxo.CreateHeight, opts.ChainTipHeight, utxo.Amount); err != nil {
			return err
		}
		if utxo.CreateHeight == 0 {
			stats.SkippedGenesisCreated++
			return nil
		}
		if utxo.CreateHeight < expiryParams.StartScanHeight {
			stats.SkippedPreStart++
			return nil
		}
		if opts.SkipImmatureCoinbase && utxo.IsCoinBase &&
			opts.ChainTipHeight-utxo.CreateHeight < opts.CoinbaseMaturity {

			stats.SkippedImmatureCoinbase++
			return nil
		}

		expiryKey := expiryParams.CalculateExpiryKey(utxo.CreateHeight)
		expiryKeys[expiryKey] = struct{}{}
		mh.Add(computeEntryData(&utxo.OutPoint, expiryKey))
		batch = append(batch, batchEntry{
			outpoint:  utxo.OutPoint,
			expiryKey: expiryKey,
			amount:    utxo.Amount,
		})
		stats.IndexedUTXOs++
		if len(batch) >= batchSize {
			return flush()
		}
		return nil
	}

	var visitErr error
	visit := func(utxo ShadowUTXO) error {
		if visitErr != nil {
			return visitErr
		}
		visitErr = process(utxo)
		if visitErr != nil {
			return visitErr
		}
		// Report progress by source rows, including skipped outputs.
		if opts.OnProgress != nil && opts.ProgressInterval > 0 &&
			stats.SeenUTXOs%opts.ProgressInterval == 0 {

			elapsed := time.Since(startedAt)
			progress := ShadowBuildProgress{
				SeenUTXOs:    stats.SeenUTXOs,
				IndexedUTXOs: stats.IndexedUTXOs,
				Elapsed:      elapsed,
			}
			if elapsed > 0 {
				progress.RatePerSec = float64(stats.SeenUTXOs) / elapsed.Seconds()
			}
			opts.OnProgress(progress)
		}
		return nil
	}

	abort := func(cause error) error {
		if err := resetShadowIndex(db); err != nil {
			return errors.Join(cause, fmt.Errorf("reset incomplete shadow index: %w", err))
		}
		return cause
	}
	sourceErr := source(visit)
	if err := scanResult(visitErr, sourceErr); err != nil {
		return nil, abort(err)
	}
	if err := flush(); err != nil {
		return nil, abort(err)
	}

	err = db.Update(func(dbTx database.Tx) error {
		if err := dbPutAccumulatorState(dbTx, mh); err != nil {
			return err
		}
		if err := dbPutAccumulatorTipHash(dbTx, &tipHash); err != nil {
			return err
		}
		if err := dbPutTipHeightIndexed(dbTx, opts.ChainTipHeight); err != nil {
			return err
		}
		// A completed UTXO build only contains live outpoints.
		if params.Net == wire.ObtcMainNet {
			if err := dbPutBIP30Stage(dbTx, opts.ChainTipHeight); err != nil {
				return err
			}
		}
		return dbPutIndexVersion(dbTx, CurrentIndexVersion)
	})
	if err != nil {
		return nil, abort(err)
	}

	finishedAt := time.Now()
	stats.FinishedAt = finishedAt.UTC()
	stats.DurationSeconds = finishedAt.Sub(startedAt).Seconds()
	if stats.DurationSeconds > 0 {
		stats.RatePerSec = float64(stats.SeenUTXOs) / stats.DurationSeconds
	}
	return stats, nil
}

func resetShadowIndex(db database.DB) error {
	if err := db.Update(func(dbTx database.Tx) error {
		if err := createExpiryIndexBuckets(dbTx); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	return clearExpiryIndexBucketsBatched(db, nil)
}
