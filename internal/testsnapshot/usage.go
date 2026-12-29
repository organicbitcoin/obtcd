// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package testsnapshot

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/expiryindex/compact"
	"github.com/btcsuite/btcd/database"
)

// The startup audit must still fit after every committed block. Charge
// the net edits, including same-block spends, in the chain transaction.
// A local capacity error is not a consensus error or database corruption.
var (
	usageKey    = []byte("obtc-test-snapshot-usage-v1")
	errCapacity = errors.New("test snapshot startup audit capacity exceeded")
)

type usage struct {
	tip               compact.Tip
	rows, scriptBytes int64
}

func measured(c *coins, tip compact.Tip) usage {
	return usage{tip: tip, rows: int64(len(c.entries)), scriptBytes: int64(c.scriptBytes)}
}

func (u usage) check() error {
	if u.rows < 0 || u.scriptBytes < 0 || u.tip.Height < 1 {
		return errors.New("invalid test snapshot output accounting")
	}
	if u.tip.Height > maxHeight || u.rows > maxRows || u.scriptBytes > maxScripts {
		return fmt.Errorf("%w at height %d with %d outputs and %d script bytes", errCapacity, u.tip.Height, u.rows, u.scriptBytes)
	}
	return nil
}

// Bind the counts to the exact active block. Both counts fit in uint32
// after check. The seal detects storage errors and stale revisions.
func (u usage) encode() []byte {
	b := order.AppendUint32(nil, uint32(u.rows))
	b = order.AppendUint32(b, uint32(u.scriptBytes))
	seal := sha256.Sum256(append(b, u.tip.Hash[:]...))
	return append(b, seal[:]...)
}

func (m *mirrorManager) readUsage(tx database.Tx, prev compact.Tip) (usage, error) {
	raw := tx.Metadata().Get(usageKey)
	// The initial test build did not persist counts. Only a full startup
	// audit of this exact tip can supply them for the first transition.
	if raw == nil && m.initial.tip == prev {
		return m.initial, m.initial.check()
	}
	if len(raw) != 8+sha256.Size {
		return usage{}, errors.New("missing test snapshot output counts")
	}
	u := usage{tip: prev, rows: int64(order.Uint32(raw)), scriptBytes: int64(order.Uint32(raw[4:]))}
	if !bytes.Equal(raw, u.encode()) {
		return usage{}, errors.New("stale or damaged test snapshot output counts")
	}
	return u, u.check()
}

func (u *usage) apply(full *expiryindex.MuHash, c coin, window uint64, remove bool) {
	if remove {
		u.rows--
		u.scriptBytes -= int64(len(c.PkScript))
	} else {
		u.rows++
		u.scriptBytes += int64(len(c.PkScript))
	}
	updateFull(full, c, window, remove)
}
