// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package rpcwire

import (
	"encoding/json"
	"errors"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
)

// OptionalBlockHash accepts an omitted field from older nodes. An explicit
// value must be a full nonzero block hash. In particular, JSON null cannot
// silently turn a reply with a block identity into an unpinned one.
func OptionalBlockHash(raw json.RawMessage) (string, error) {
	if raw == nil {
		return "", nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return "", err
	}
	return RequiredBlockHash(text)
}

// RequiredBlockHash normalizes a block identifier. A zero previous hash
// marks the start of the chain and cannot identify the current block.
func RequiredBlockHash(text string) (string, error) {
	if len(text) != chainhash.MaxHashStringSize {
		return "", errors.New("expected a full block hash")
	}
	hash, err := chainhash.NewHashFromStr(text)
	if err != nil {
		return "", err
	}
	if *hash == (chainhash.Hash{}) {
		return "", errors.New("expected a nonzero block hash")
	}
	return hash.String(), nil
}
