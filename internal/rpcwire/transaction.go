// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package rpcwire decodes complete objects carried in RPC fields.
// Stream decoders in wire may leave the reader pointing at another object.
package rpcwire

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/wire"
)

// DecodeTx consumes exactly one transaction, including any witness data.
func DecodeTx(data []byte) (*wire.MsgTx, error) {
	var tx wire.MsgTx
	reader := bytes.NewReader(data)
	if err := tx.Deserialize(reader); err != nil {
		return nil, err
	}
	if reader.Len() != 0 {
		return nil, fmt.Errorf("trailing transaction data (%d bytes)", reader.Len())
	}
	return &tx, nil
}

// DecodeDraft also accepts an unsigned legacy template with no inputs.
// Its input count occupies the same position as the witness marker. Never
// reuse fields that the first decoder may already have populated.
func DecodeDraft(data []byte) (*wire.MsgTx, error) {
	tx, err := DecodeTx(data)
	if err == nil {
		return tx, nil
	}
	var draft wire.MsgTx
	reader := bytes.NewReader(data)
	if legacyErr := draft.DeserializeNoWitness(reader); legacyErr != nil ||
		len(draft.TxIn) != 0 || reader.Len() != 0 {
		return nil, err
	}
	return &draft, nil
}
