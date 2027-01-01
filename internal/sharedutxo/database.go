// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package sharedutxo

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/ffldb"
)

// Only transactions issued by the experimental database are routed here,
// including the writable but always rolled-back prospective reorg view.
type store struct {
	database.DB
	network *chaincfg.Params
	fresh   bool
	points  pointCache
}
type transaction struct {
	database.Tx
	db     *store
	tables atomic.Pointer[tables]
}

// ReadVersion identifies snapshots of the same committed shared contents.
type ReadVersion = ffldb.SharedReadVersion

// Version is nil for writers (including prospective reorgs) and snapshots
// that may overlap a commit.
func Version(tx database.Tx) *ReadVersion {
	if t, ok := tx.(*transaction); ok {
		return ffldb.SharedSnapshot(t.Tx)
	}
	return nil
}

func Active(tx database.Tx) bool             { _, ok := tx.(*transaction); return ok }
func Managed(db database.DB) bool            { _, ok := db.(*store); return ok }
func Fresh(tx database.Tx) bool              { return tx.(*transaction).db.fresh }
func Params(tx database.Tx) *chaincfg.Params { return tx.(*transaction).db.network }

// FlushOnCommit includes cached block data and the checkpoint transaction
// in the normal durable ffldb path before publishing the tip.
func FlushOnCommit(tx database.Tx) error {
	t, ok := tx.(*transaction)
	if !ok {
		return errManaged
	}
	return ffldb.FlushOnCommit(t.Tx)
}

func (s *store) Begin(writable bool) (database.Tx, error) {
	tx, err := s.DB.Begin(writable)
	if err != nil {
		return nil, err
	}
	return &transaction{Tx: tx, db: s}, nil
}
func (s *store) View(fn func(database.Tx) error) error {
	return s.DB.View(func(tx database.Tx) error { return fn(&transaction{Tx: tx, db: s}) })
}
func (s *store) Update(fn func(database.Tx) error) error {
	return s.DB.Update(func(tx database.Tx) error { return fn(&transaction{Tx: tx, db: s}) })
}

func (tx *transaction) PruneBlocks(size uint64) ([]chainhash.Hash, error) {
	deleted, err := tx.Tx.PruneBlocks(size)
	if err != nil {
		return nil, err
	}
	guards := tx.Metadata().Bucket(guardName)
	if guards == nil {
		return nil, errors.New("missing shared rollback guards")
	}
	for i := range deleted {
		if err := guards.Delete(deleted[i][:]); err != nil {
			return nil, err
		}
	}
	return deleted, nil
}

// A guard stores the parent checksum followed by a seal binding it to
// this child, the block body and all the logical spend journal fields.
// The child hash guards against accidentally swapping two valid records.
const guardSize = 2 * sha256.Size

func guardSeal(hash chainhash.Hash, parent, undo [32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("obtc-shared-guard-v1"))
	h.Write(hash[:])
	h.Write(parent[:])
	h.Write(undo[:])
	return [32]byte(h.Sum(nil))
}

func SaveGuard(tx database.Tx, hash chainhash.Hash, parent, undo [32]byte) error {
	guards := tx.Metadata().Bucket(guardName)
	if guards == nil || guards.Get(hash[:]) != nil {
		return errors.New("invalid shared rollback guard table or duplicate block")
	}
	seal := guardSeal(hash, parent, undo)
	return guards.Put(hash[:], append(parent[:], seal[:]...))
}

func HasGuard(tx database.Tx, hash chainhash.Hash) (bool, error) {
	guards := tx.Metadata().Bucket(guardName)
	if guards == nil {
		return false, errors.New("missing shared rollback guards")
	}
	raw := guards.Get(hash[:])
	if raw != nil && len(raw) != guardSize {
		return false, errors.New("invalid shared rollback guard length")
	}
	return raw != nil, nil
}

// CheckGuard verifies retained rollback data on open. A detach must also
// reconstruct the complete parent state before it can consume the guard.
func CheckGuard(tx database.Tx, hash chainhash.Hash, undo [32]byte, parent *[32]byte) error {
	guards := tx.Metadata().Bucket(guardName)
	if guards == nil {
		return errors.New("missing shared rollback guards")
	}
	raw := guards.Get(hash[:])
	if len(raw) != guardSize {
		return errors.New("missing shared rollback guard")
	}
	got := [32]byte(raw)
	if parent != nil && got != *parent {
		return errors.New("shared rollback does not restore the parent state")
	}
	if guardSeal(hash, got, undo) != [32]byte(raw[32:]) {
		return errors.New("shared block or spend journal checksum mismatch")
	}
	if parent == nil {
		return nil
	}
	return guards.Delete(hash[:])
}

// Open is the low-level store API. Node startup must use OpenForNode so a
// directory is only published after the chain and the index are complete.
// Open never converts, truncates or repopulates an existing directory.
// The marker and the database both bind the format to the selected chain.
func Open(path string, p *chaincfg.Params) (database.DB, error) {
	return openStore(path, p, true)
}

func verifyLocation(path string, p *chaincfg.Params) error {
	if p != &chaincfg.ObtcTestNetParams && p != &chaincfg.ObtcRegTestParams {
		return errors.New("shared store requires stock OBTC testnet or regtest")
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("require a clean absolute shared store path")
	}
	return nil
}

func openStore(path string, p *chaincfg.Params, allowCreate bool) (database.DB, error) {
	if err := verifyLocation(path, p); err != nil {
		return nil, err
	}
	m := append([]byte(markerName), key(uint32(p.Net))...)
	m = append(m, p.GenesisHash[:]...)
	// Earlier private fixtures used transaction-count splits or did
	// not seal journal data. Never interpret them as this layout.
	m = append(m, 3)
	marker := filepath.Join(path, markerName)
	st, err := os.Lstat(path)
	fresh := errors.Is(err, os.ErrNotExist)
	switch {
	case fresh:
		if !allowCreate {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}
		if err := os.Mkdir(path, 0700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		_, err = f.Write(m)
		if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	case !st.IsDir():
		return nil, errManaged
	default:
		info, err := os.Lstat(marker)
		if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(m)) {
			return nil, errors.New("missing shared database format marker")
		}
		data, err := os.ReadFile(marker)
		if err != nil || !bytes.Equal(data, m) {
			return nil, errors.New("shared database marker or network mismatch")
		}
	}
	db, err := ffldb.OpenShared(path, p.Net, fresh)
	if err != nil {
		return nil, err
	}
	if fresh {
		err = db.Update(func(tx database.Tx) error {
			if err := CreateTables(tx); err != nil {
				return err
			}
			if _, err := tx.Metadata().CreateBucket(guardName); err != nil {
				return err
			}
			return tx.Metadata().Put([]byte(markerName), m)
		})
	} else {
		err = db.View(func(tx database.Tx) error {
			if !bytes.Equal(tx.Metadata().Get([]byte(markerName)), m) || tx.Metadata().Bucket(guardName) == nil {
				return errors.New("incomplete or mismatched shared database")
			}
			_, err := openTables(tx)
			return err
		})
	}
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &store{DB: db, network: p, fresh: fresh}, nil
}
