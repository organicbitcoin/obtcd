// Copyright (c) 2013-2016 The btcsuite developers
// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/database"
)

// Limit pending deletes per write, including the two block ID mappings.
const indexDropBatchSize = 50_000

// dropPaths returns children before their parent. A previous attempt may
// already have finished entire trees. Both cursor keys and their containing
// slices must remain valid after this read transaction closes.
func dropPaths(tx database.Tx, roots [][]byte, interrupt <-chan struct{}) ([][][]byte, error) {
	var paths [][][]byte
	var visit func(database.Bucket, [][]byte, []byte) error
	visit = func(parent database.Bucket, path [][]byte, key []byte) error {
		if interruptRequested(interrupt) {
			return errInterruptRequested
		}
		bucket := parent.Bucket(key)
		if bucket == nil {
			if len(path) == 0 {
				return nil
			}
			return fmt.Errorf("missing index sub-bucket %q", key)
		}
		path = append(path[:len(path):len(path)], bytes.Clone(key))
		err := bucket.ForEachBucket(func(child []byte) error {
			return visit(bucket, path, child)
		})
		if err != nil {
			return err
		}
		paths = append(paths, path)
		return nil
	}
	for _, root := range roots {
		if err := visit(tx.Metadata(), nil, root); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

func dropIndexBucket(db database.DB, path [][]byte, batchSize int, interrupt <-chan struct{}) error {
	for {
		if interruptRequested(interrupt) {
			return errInterruptRequested
		}
		deleted := 0
		err := db.Update(func(tx database.Tx) error {
			parent := tx.Metadata()
			for _, name := range path[:len(path)-1] {
				parent = parent.Bucket(name)
				if parent == nil {
					return fmt.Errorf("missing parent during index drop %q", path)
				}
			}
			key := path[len(path)-1]
			bucket := parent.Bucket(key)
			if bucket == nil {
				return fmt.Errorf("missing bucket during index drop %q", path)
			}
			cursor := bucket.Cursor()
			for ok := cursor.First(); ok; ok = cursor.Next() {
				if err := cursor.Delete(); err != nil {
					return err
				}
				deleted++
				if deleted == batchSize {
					return nil
				}
			}
			return parent.DeleteBucket(key)
		})
		if err != nil {
			return err
		}
		if deleted < batchSize {
			return nil
		}
		log.Infof("Deleted %d entries from index bucket %q", deleted, path)
	}
}

// pendingDrop validates both the marker name and the index it names.
func pendingDrop(tips database.Bucket, key []byte, name string) (bool, error) {
	if tips == nil {
		return false, nil
	}
	pending := tips.Get(indexDropKey(key))
	if pending == nil {
		return false, nil
	}
	if !bytes.Equal(pending, key) {
		return false, database.Error{ErrorCode: database.ErrCorruption,
			Description: fmt.Sprintf("invalid drop marker for %s", name)}
	}
	return true, nil
}

// dropIndex drops an optional index in resumable batches. The tip and drop
// marker remain together until all primary and auxiliary buckets are gone.
func dropIndex(db database.DB, key []byte, name string, interrupt <-chan struct{}) error {
	if interruptRequested(interrupt) {
		return errInterruptRequested
	}
	roots := [][]byte{key}
	if bytes.Equal(key, txIndexKey) {
		roots = append(roots, idByHashIndexBucketName, hashByIDIndexBucketName)
	}
	marker := indexDropKey(key)
	var dropping bool
	err := db.Update(func(tx database.Tx) error {
		meta := tx.Metadata()
		tips := meta.Bucket(indexTipsBucketName)
		pending, err := pendingDrop(tips, key, name)
		if err != nil || pending {
			dropping = pending
			return err
		}
		dropping = tips != nil && tips.Get(key) != nil

		// After a partial restore, buckets may survive without a tip.
		// An explicit drop must clear those too or recreation will fail.
		for _, root := range roots {
			if meta.Bucket(root) != nil {
				dropping = true
				break
			}
		}
		if !dropping {
			return nil
		}
		if tips == nil {
			tips, err = meta.CreateBucket(indexTipsBucketName)
			if err != nil {
				return err
			}
		}
		return tips.Put(marker, key)
	})
	if err != nil || !dropping {
		return err
	}
	log.Infof("Dropping all %s entries. This might take a while...", name)
	var paths [][][]byte
	err = db.View(func(tx database.Tx) error {
		var err error
		paths, err = dropPaths(tx, roots, interrupt)
		return err
	})
	if err != nil {
		return err
	}
	for _, path := range paths {
		if err := dropIndexBucket(db, path, indexDropBatchSize, interrupt); err != nil {
			return err
		}
	}
	if interruptRequested(interrupt) {
		return errInterruptRequested
	}
	err = db.Update(func(tx database.Tx) error {
		meta := tx.Metadata()
		for _, root := range roots {
			if meta.Bucket(root) != nil {
				return fmt.Errorf("incomplete drop of %s bucket %q", name, root)
			}
		}
		tips := meta.Bucket(indexTipsBucketName)
		if tips == nil || !bytes.Equal(tips.Get(marker), key) {
			return fmt.Errorf("missing drop marker for %s", name)
		}
		if err := tips.Delete(key); err != nil {
			return err
		}
		return tips.Delete(marker)
	})
	if err != nil {
		return err
	}
	log.Infof("Dropped %s", name)
	return nil
}

// DropIndexes checks the requested maintenance operations together before
// deleting any rows. Transaction index removal always includes the dependent
// address index. Each drop still commits in resumable batches.
func DropIndexes(db database.DB, request IndexState, interrupt <-chan struct{}) error {
	if request == (IndexState{}) {
		return nil
	}
	if interruptRequested(interrupt) {
		return errInterruptRequested
	}

	drops := []struct {
		selected bool
		key      []byte
		name     string
	}{
		{request.AddrIndex || request.TxIndex, addrIndexKey, addrIndexName},
		{request.TxIndex, txIndexKey, txIndexName},
		{request.CfIndex, cfIndexParentBucketKey, cfIndexName},
	}
	err := db.View(func(tx database.Tx) error {
		tips := tx.Metadata().Bucket(indexTipsBucketName)
		for _, drop := range drops {
			if drop.selected {
				if _, err := pendingDrop(tips, drop.key, drop.name); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, drop := range drops {
		if !drop.selected {
			continue
		}
		if err := dropIndex(db, drop.key, drop.name, interrupt); err != nil {
			return err
		}
	}
	return nil
}
