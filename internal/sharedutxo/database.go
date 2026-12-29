// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package sharedutxo

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"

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
}
type transaction struct {
	database.Tx
	db *store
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
	return &transaction{tx, s}, nil
}
func (s *store) View(fn func(database.Tx) error) error {
	return s.DB.View(func(tx database.Tx) error { return fn(&transaction{tx, s}) })
}
func (s *store) Update(fn func(database.Tx) error) error {
	return s.DB.Update(func(tx database.Tx) error { return fn(&transaction{tx, s}) })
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

// SaveGuard binds a retained block to its complete parent state. On
// rollback recompute the digest from the restored pages and compare it
// before committing, including for blocks without expiry commitments.
func SaveGuard(tx database.Tx, hash chainhash.Hash, parent [32]byte) error {
	guards := tx.Metadata().Bucket(guardName)
	if guards == nil || guards.Get(hash[:]) != nil {
		return errors.New("invalid shared rollback guard table or duplicate block")
	}
	return guards.Put(hash[:], parent[:])
}

func CheckGuard(tx database.Tx, hash chainhash.Hash, parent *[32]byte) error {
	guards := tx.Metadata().Bucket(guardName)
	if guards == nil {
		return errors.New("missing shared rollback guard table")
	}
	got := guards.Get(hash[:])
	if len(got) != 32 {
		return errors.New("missing shared rollback guard")
	}
	if parent == nil {
		return nil
	}
	if !bytes.Equal(got, parent[:]) {
		return errors.New("shared rollback does not restore the parent state")
	}
	return guards.Delete(hash[:])
}

// Open never converts, truncates or repopulates an existing directory.
// The marker and the database both bind the format to the selected chain.
func Open(path string, p *chaincfg.Params) (database.DB, error) {
	if p != &chaincfg.ObtcTestNetParams && p != &chaincfg.ObtcRegTestParams {
		return nil, errors.New("shared store requires stock OBTC testnet or regtest")
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("require a clean absolute shared store path")
	}
	m := append([]byte(markerName), key(uint32(p.Net))...)
	m = append(m, p.GenesisHash[:]...)
	marker := filepath.Join(path, markerName)
	st, err := os.Lstat(path)
	fresh := errors.Is(err, os.ErrNotExist)
	switch {
	case fresh:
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
	var db database.DB
	if fresh {
		db, err = database.Create("ffldb", path, p.Net)
	} else {
		db, err = database.Open("ffldb", path, p.Net)
	}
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
	return &store{db, p, fresh}, nil
}
