// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"fmt"
	"sync"

	"github.com/btcsuite/btcd/database"
)

// Each committed prune closes one group of read snapshots. Later readers
// cannot see the deleted block locations and should not delay file removal.
type pruneReaders struct {
	count int
	end   uint32 // first file retained by this prune
}

type pruneState struct {
	mu       sync.Mutex
	current  *pruneReaders
	waiting  []*pruneReaders
	nextFile uint32
}

func (p *pruneState) acquire() *pruneReaders {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == nil {
		p.current = new(pruneReaders)
	}
	p.current.count++
	return p.current
}

func (p *pruneState) release(store *blockStore, group *pruneReaders) {
	p.mu.Lock()
	defer p.mu.Unlock()
	group.count--
	if group.count == 0 && group.end != 0 {
		p.cleanup(store)
	}
}

// A reader finishing an older snapshot can remove the pruned prefix
// while the next writer is sizing its target. Inspect one file set.
func (p *pruneState) scan(store *blockStore) (int, int, uint32, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	first, last, size, err := scanBlockFiles(store.basePath)
	if err == nil && first > int(p.nextFile) {
		desc := fmt.Sprintf("missing retained block file %d before file %d", p.nextFile, first)
		return 0, 0, 0, makeDbErr(database.ErrCorruption, desc, nil)
	}
	return first, last, size, err
}

func (p *pruneState) covers(end uint32) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.waiting)
	return n > 0 && p.waiting[n-1].end >= end
}

// schedule runs only after the transaction removing the block locations
// has committed to LevelDB. Each prune selects a prefix of the files.
func (p *pruneState) schedule(store *blockStore, start, end uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.waiting) == 0 && p.nextFile < start {
		p.nextFile = start
	}
	if p.current == nil {
		p.current = new(pruneReaders)
	}
	p.current.end = end
	p.waiting = append(p.waiting, p.current)
	p.current = nil
	p.cleanup(store)
}

// cleanup requires mu. A writer never waits for a caller's own read
// transaction. Drain completed groups in order, even when readers release
// in the opposite order.
func (p *pruneState) cleanup(store *blockStore) {
	end := p.nextFile
	for len(p.waiting) > 0 && p.waiting[0].count == 0 {
		end = p.waiting[0].end
		p.waiting[0] = nil
		p.waiting = p.waiting[1:]
	}
	if end <= p.nextFile {
		return
	}
	store.obfMutex.Lock()
	defer store.obfMutex.Unlock()
	for p.nextFile < end {
		num := p.nextFile
		store.lruMutex.Lock()
		if elem := store.fileNumToLRUElem[num]; elem != nil {
			store.openBlocksLRU.Remove(elem)
		}
		store.closeFile(num)
		store.lruMutex.Unlock()

		// Stop on the first failure to preserve a contiguous tail. The
		// next prune will retry. The logical commit cannot be undone.
		if err := store.deleteFileFunc(num); err != nil {
			log.Warnf("Prune committed but could not remove block file %d, will retry on next prune: %v", num, err)
			return
		}
		p.nextFile++
	}
}
