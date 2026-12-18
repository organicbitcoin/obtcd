// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

// Package reapscan reads private UTXO snapshots and replays offline REAP
// projections. It does not open a node database or modify chain state.
package reapscan

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
)

// Row holds the fields of a single exported UTXO.
type Row struct {
	TxID                  string `json:"txid"`
	Vout                  uint32 `json:"vout"`
	Outpoint              string `json:"outpoint"`
	AmountSat             int64  `json:"amount_sat"`
	CreateHeight          uint64 `json:"create_height"`
	ExpiryHeight          uint64 `json:"expiry_height"`
	BlocksToExpiry        int64  `json:"blocks_to_expiry"`
	SnapshotHeight        int32  `json:"snapshot_height"`
	SnapshotHash          string `json:"snapshot_hash"`
	IsCoinbase            bool   `json:"is_coinbase"`
	ScriptType            string `json:"script_type"`
	ScriptPubKeyLength    int    `json:"script_pubkey_length"`
	ScriptPubKeySHA256Hex string `json:"script_pubkey_sha256"`
}

// Metadata identifies the snapshot and bounds all projected amounts.
type Metadata struct {
	Height     int32
	Hash       string
	Rows       int64
	AmountSat  int64
	FileSHA256 string
}

func (m *Metadata) add(r Row) error {
	switch {
	case r.SnapshotHeight < 0 || strings.TrimSpace(r.SnapshotHash) == "":
		return errors.New("invalid or missing snapshot identity")
	case r.AmountSat < 0:
		return errors.New("negative or missing amount_sat")
	case r.ExpiryHeight == math.MaxUint64:
		return errors.New("invalid or missing expiry_height")
	case m.AmountSat > math.MaxInt64-r.AmountSat:
		return errors.New("snapshot amount exceeds int64")
	}
	if m.Rows == 0 {
		m.Height, m.Hash = r.SnapshotHeight, r.SnapshotHash
	} else if m.Height != r.SnapshotHeight || m.Hash != r.SnapshotHash {
		return errors.New("input contains mixed snapshots")
	}
	m.Rows++
	m.AmountSat += r.AmountSat
	return nil
}

// Read checks the gzip stream, snapshot identity and amount total during
// the same pass that supplies rows to visit. Empty snapshots are allowed.
func Read(path string, visit func(Row) error) (Metadata, error) {
	var meta Metadata
	f, err := os.Open(path)
	if err != nil {
		return meta, err
	}
	defer f.Close()
	digest := sha256.New()
	gz, err := gzip.NewReader(io.TeeReader(f, digest))
	if err != nil {
		return meta, err
	}
	defer gz.Close()
	dec := json.NewDecoder(gz)
	meta.Hash = "empty"
	for {
		// Use sentinels so an omitted or null numeric field cannot look
		// like an explicitly recorded zero.
		row := Row{SnapshotHeight: -1, AmountSat: -1, ExpiryHeight: math.MaxUint64}
		err := dec.Decode(&row)
		if err == io.EOF {
			meta.FileSHA256 = hex.EncodeToString(digest.Sum(nil))
			return meta, nil
		}
		if err != nil {
			return meta, fmt.Errorf("read row %d: %w", meta.Rows+1, err)
		}
		if err := meta.add(row); err != nil {
			return meta, fmt.Errorf("row %d: %w", meta.Rows+1, err)
		}
		if visit != nil {
			if err := visit(row); err != nil {
				return meta, err
			}
		}
	}
}
