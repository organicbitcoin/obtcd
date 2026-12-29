// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/database"
)

// Step is an independently retained transition. Result is the exact
// revision returned by a successful Apply, including its amount-sensitive
// seal. The caller must retain and authenticate both the checkpoint and
// the ordered history outside the experimental DB.
type Step struct {
	Result Revision
	Edits  []Edit
}

// RecoverShadow handles a process exit after a transaction became visible
// but before the database flushed its cache. A local marker can only select
// a checkpoint from the supplied history. OpenShadow verifies the complete
// checkpoint before any writes. Each subsequent transaction must reproduce
// its exact pinned result before commit. Recovery can itself be retried.
func RecoverShadow(ctx context.Context, db database.DB, checkpoint Revision, steps []Step) (*Shadow, error) {
	return recoverShadow(ctx, db, nil, checkpoint, steps)
}

// RecoverOverlay verifies and resumes a shadow that uses an immutable base.
func RecoverOverlay(ctx context.Context, db database.DB, base *Index,
	checkpoint Revision, steps []Step) (*Shadow, error) {

	if base == nil {
		return nil, errors.New("missing compact overlay base")
	}
	return recoverShadow(ctx, db, base, checkpoint, steps)
}

// recoverShadow verifies the most recent matching anchor and replays the
// remaining pinned steps in order.
func recoverShadow(ctx context.Context, db database.DB, base *Index,
	checkpoint Revision, steps []Step) (*Shadow, error) {

	if db == nil {
		return nil, errors.New("missing compact shadow database")
	}
	var seal [32]byte
	err := db.View(func(tx database.Tx) error {
		root := tx.Metadata().Bucket(shadowBucket)
		if root == nil {
			return errors.New("compact shadow absent")
		}
		value := root.Get(markerKey)
		n := binary.Size(shadowState{})
		if base != nil {
			n += 32
		}
		if len(value) != n+len(seal) {
			return errors.New("unpublished compact shadow")
		}
		copy(seal[:], value[n:])
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	anchor, first := checkpoint, 0
	for i, step := range steps {
		if step.Result.Seal == seal {
			anchor, first = step.Result, i+1
		}
	}
	if anchor.Seal != seal {
		return nil, errors.New("compact shadow outside trusted history")
	}
	s, err := openShadow(ctx, db, base, seal)
	if err != nil {
		return nil, err
	}
	if s.Revision() != anchor {
		return nil, errors.New("compact recovery anchor mismatch")
	}
	for i := first; i < len(steps); i++ {
		step := steps[i]
		anchor, err = s.apply(ctx, anchor, step.Result.Tip, step.Edits, step.Result.Root,
			applyOptions{expected: &step.Result})
		if err != nil {
			return nil, fmt.Errorf("compact recovery step %d: %w", i, err)
		}
	}
	return s, nil
}
