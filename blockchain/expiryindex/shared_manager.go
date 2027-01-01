// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package expiryindex

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
)

// SharedManager replaces the normal index manager only on a fresh,
// explicitly selected test database. It never builds the four secondary
// mappings or catches up independently of the UTXO checkpoint.
type SharedManager struct{ *ExpiryIndex }

func (m *SharedManager) BindsSharedUTXO(db database.DB, source blockchain.ReapPrefixSource) bool {
	return m != nil && m.ExpiryIndex != nil && sharedutxo.Managed(db) && db == m.db && source == m.ExpiryIndex
}

func (m *SharedManager) Init(chain *blockchain.BlockChain, stop <-chan struct{}) error {
	if !sharedutxo.Managed(m.db) || m.reindexOnInit || m.disabled || m.expiryParams.StartScanHeight > 1 {
		return errors.New("invalid shared expiry configuration")
	}
	m.SetInterrupt(stop)
	best := chain.BestSnapshot()
	if err := m.db.Update(func(tx database.Tx) error {
		if m.params != sharedutxo.Params(tx) || *m.expiryParams != *GetExpiryParams(m.params) {
			return errors.New("shared expiry network mismatch")
		}
		if err := blockchain.VerifyUTXOCheckpoint(tx, best.Height, best.Hash); err != nil {
			return err
		}
		if !sharedutxo.Fresh(tx) {
			return nil
		}
		if best.Height != 0 || best.Hash != *m.params.GenesisHash {
			return errors.New("shared index must start at genesis")
		}
		if _, err := tx.Metadata().CreateBucket(bktExpiryMeta); err != nil {
			return err
		}
		initial := sharedState{hash: best.Hash, root: NewMuHash(), pages: NewMuHash()}
		return initial.save(tx)
	}); err != nil {
		return err
	}
	return m.db.View(func(tx database.Tx) error {
		if err := m.CheckIndexTip(tx, best.Hash, best.Height); err != nil {
			return err
		}
		_, err := m.auditShared(tx)
		return err
	})
}

// Only the provisional reorg view may attach without a spend journal.
func (m *SharedManager) ConnectBlock(tx database.Tx, block *btcutil.Block, spent []blockchain.SpentTxOut) error {
	if !sharedutxo.Active(tx) {
		return errors.New("shared manager received an ordinary transaction")
	}
	return m.applyShared(tx, block, spent, false, false)
}

func (m *SharedManager) DisconnectBlock(tx database.Tx, block *btcutil.Block, spent []blockchain.SpentTxOut) error {
	if !sharedutxo.Active(tx) {
		return errors.New("shared manager received an ordinary transaction")
	}
	return m.applyShared(tx, block, spent, true, false)
}

var (
	keySharedPages = []byte("shared-page-state-v1")
	keySharedSeal  = []byte("shared-state-checksum-v1")
)

type sharedState struct {
	height int32
	hash   chainhash.Hash
	stats  persistedIndexStats
	// root is the unchanged consensus accumulator. pages is local only
	// and includes the exact scripts, values, flags and route pages.
	root, pages *MuHash
}

// The disk checksum covers the exact serialized accumulator factors.
// Rollback compares the normalized digests, since a removal followed by
// an addition need not restore the individual factors.
func (s *sharedState) checksum(tx database.Tx, normalized bool) [32]byte {
	p := sharedutxo.Params(tx)
	b := binary.BigEndian.AppendUint32([]byte("obtc-shared-v1"), uint32(p.Net))
	b = append(b, p.GenesisHash[:]...)
	b = binary.BigEndian.AppendUint64(b, GetExpiryParams(p).WindowBlocks)
	b = binary.BigEndian.AppendUint32(b, uint32(s.height))
	b = append(b, s.hash[:]...)
	b = binary.BigEndian.AppendUint64(b, s.stats.totalUTXOs)
	b = binary.BigEndian.AppendUint64(b, s.stats.totalExpiryKeys)
	if normalized {
		root, pages := s.root.Digest(), s.pages.Digest()
		b = append(b, root[:]...)
		b = append(b, pages[:]...)
	} else {
		b = append(b, s.root.Serialize()...)
		b = append(b, s.pages.Serialize()...)
	}
	return sha256.Sum256(b)
}

func (s *sharedState) save(tx database.Tx) error {
	if err := sharedutxo.FlushOnCommit(tx); err != nil {
		return err
	}
	if s.stats.totalUTXOs > sharedutxo.MaxLiveOutputs || s.height < 0 || s.stats.totalExpiryKeys > uint64(s.height) {
		return errors.New("shared state outside local test limits")
	}
	if err := dbPutIndexStats(tx, s.stats); err != nil {
		return err
	}
	if err := dbPutTipHeightIndexed(tx, s.height); err != nil {
		return err
	}
	if err := dbPutAccumulatorTipHash(tx, &s.hash); err != nil {
		return err
	}
	if err := dbPutAccumulatorState(tx, s.root); err != nil {
		return err
	}
	if err := dbPutIndexMeta(tx, keySharedPages, s.pages.Serialize()); err != nil {
		return err
	}
	sum := s.checksum(tx, false)
	return dbPutIndexMeta(tx, keySharedSeal, sum[:])
}

func loadSharedState(tx database.Tx) (*sharedState, error) {
	meta := tx.Metadata().Bucket(bktExpiryMeta)
	if meta == nil || meta.Get(keyRebuildWriter) != nil || meta.Get(keyIndexVersion) != nil {
		return nil, errors.New("missing or mixed shared expiry metadata")
	}
	stats, found, err := dbGetIndexStats(tx)
	if err != nil {
		return nil, err
	}
	h, err := dbGetTipHeightIndexed(tx)
	if err != nil {
		return nil, err
	}
	if !found || h < 0 || stats.totalUTXOs > sharedutxo.MaxLiveOutputs || stats.totalExpiryKeys > uint64(h) || len(meta.Get(keyAccumulatorTipHash)) != 32 {
		return nil, errors.New("invalid shared metadata")
	}
	hash, err := checkedTipHash(tx, h)
	if err != nil {
		return nil, err
	}
	s := &sharedState{height: h, hash: hash, stats: stats, root: NewMuHash(), pages: NewMuHash()}
	if err := s.root.Deserialize(meta.Get(keyAccumulatorState)); err != nil {
		return nil, err
	}
	if err := s.pages.Deserialize(meta.Get(keySharedPages)); err != nil {
		return nil, err
	}
	sum := s.checksum(tx, false)
	if !bytes.Equal(meta.Get(keySharedSeal), sum[:]) {
		return nil, errors.New("shared metadata checksum mismatch")
	}
	return s, nil
}

// The verified shared record already includes both tip fields. Fetching
// them separately would deserialize and verify the same record twice.
func sharedSnapshot(tx database.Tx) (AccumulatorSnapshot, error) {
	s, err := loadSharedState(tx)
	if err != nil {
		return AccumulatorSnapshot{}, err
	}
	return AccumulatorSnapshot{TipHeight: s.height, TipHash: s.hash, Root: s.root.Digest()}, nil
}

func sharedTipHeight(tx database.Tx) (int32, error) {
	state, err := loadSharedState(tx)
	if err != nil {
		return 0, err
	}
	return state.height, nil
}

func sharedAccumulator(tx database.Tx) (*MuHash, error) {
	state, err := loadSharedState(tx)
	if err != nil {
		return nil, err
	}
	return state.root, nil
}

func checkSharedPresence(tx database.Tx, stats persistedIndexStats, found bool) error {
	for _, name := range expiryDataBuckets {
		if tx.Metadata().Bucket(name) != nil {
			return fmt.Errorf("unexpected secondary expiry mapping %q", name)
		}
	}
	empty, err := sharedutxo.Empty(tx)
	if err != nil {
		return err
	}
	if !found || empty != (stats.totalUTXOs == 0) {
		return errors.New("inconsistent shared output tables")
	}
	return nil
}

func (idx *ExpiryIndex) auditShared(tx database.Tx) (ExpiryIndexStats, error) {
	var zero ExpiryIndexStats
	s, err := loadSharedState(tx)
	if err != nil {
		return zero, err
	}
	if err := checkSharedPresence(tx, s.stats, true); err != nil {
		return zero, err
	}
	if err := blockchain.VerifyUTXOCheckpoint(tx, s.height, s.hash); err != nil {
		return zero, err
	}
	if s.height > 0 {
		ok, err := sharedutxo.HasGuard(tx, s.hash)
		if err != nil {
			return zero, err
		}
		if !ok {
			return zero, errors.New("missing shared rollback guard")
		}
	}
	root, pages := NewMuHash(), NewMuHash()
	count, err := sharedutxo.Audit(tx, s.height, pages, func(c sharedutxo.Coin) error {
		root.Add(computeEntryData(&c.Point, idx.expiryParams.CalculateExpiryKey(c.Height)))
		return nil
	}, idx.interruptRequested)
	if err != nil {
		return zero, err
	}
	if uint64(count.Outputs) != s.stats.totalUTXOs || uint64(count.Heights) != s.stats.totalExpiryKeys ||
		s.root.Digest() != root.Digest() || s.pages.Digest() != pages.Digest() {
		return zero, errors.New("shared audit failed for outputs, heights, expiry or page digest")
	}
	return makeExpiryIndexStats(s.height, s.stats)
}
