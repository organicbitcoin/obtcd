// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

// BIP30Replacement describes the sole output of a historical coinbase
// repeated before the original was spent. Both occurrences share the outpoint.
type BIP30Replacement struct {
	OutPoint       wire.OutPoint
	OriginalHeight int32
	RepeatHeight   int32
}

// Keep these in repeat order. Block acceptance remains in isBIP0030Node.
// This table only identifies the state overwritten by each exception.
var bip30Replacements = [...]BIP30Replacement{
	{
		OutPoint: wire.OutPoint{
			Hash: *newHashFromStr("d5d27987d2a3dfc724e359870c6644b40e497bdc0589a033220fe15429d88599"),
		},
		OriginalHeight: 91812,
		RepeatHeight:   91842,
	},
	{
		OutPoint: wire.OutPoint{
			Hash: *newHashFromStr("e3bf3d07d4b0375638d5f1db5255fe07ba2c4cb067cd81b84ee974b6585fb468"),
		},
		OriginalHeight: 91722,
		RepeatHeight:   91880,
	},
}

// BIP30Replacements returns a copy for auditing historical index state.
// A height alone is never sufficient to identify a block being connected.
func BIP30Replacements() [2]BIP30Replacement {
	return bip30Replacements
}

var (
	block91812Hash = newHashFromStr("00000000000af0aed4792b1acee3d966af36cf5def14935db8de83d6f9306f2f")
	block91722Hash = newHashFromStr("00000000000271a2dc26e7667f8419f2e15416dc6955e5a6c6cdf3f2574dd08e")
)

// IsBIP30Original reports whether op is one of the two historical coinbase
// outputs in its original block. The repeated transaction alone cannot
// distinguish the original block from the overwrite or a different fork.
func IsBIP30Original(block *btcutil.Block, op wire.OutPoint) bool {
	switch block.Height() {
	case bip30Replacements[0].OriginalHeight:
		return op == bip30Replacements[0].OutPoint &&
			block.Hash().IsEqual(block91812Hash)
	case bip30Replacements[1].OriginalHeight:
		return op == bip30Replacements[1].OutPoint &&
			block.Hash().IsEqual(block91722Hash)
	}
	return false
}

// BIP30OriginalBlockHash identifies the historical transaction location
// shadowed by a repeated coinbase. This is for transaction index undo only.
func BIP30OriginalBlockHash(repeat *btcutil.Block) (chainhash.Hash, bool) {
	_, height, ok := BIP30Overwrite(repeat)
	if !ok {
		return chainhash.Hash{}, false
	}
	switch height {
	case bip30Replacements[0].OriginalHeight:
		return *block91812Hash, true
	case bip30Replacements[1].OriginalHeight:
		return *block91722Hash, true
	}
	return chainhash.Hash{}, false
}

// BIP30Overwrite reports the outpoint and original creation height only for
// the two exact Bitcoin blocks and their original coinbase outputs.
func BIP30Overwrite(block *btcutil.Block) (wire.OutPoint, int32, bool) {
	var entry *BIP30Replacement
	switch block.Height() {
	case bip30Replacements[0].RepeatHeight:
		if block.Hash().IsEqual(block91842Hash) {
			entry = &bip30Replacements[0]
		}
	case bip30Replacements[1].RepeatHeight:
		if block.Hash().IsEqual(block91880Hash) {
			entry = &bip30Replacements[1]
		}
	}
	if entry == nil || len(block.MsgBlock().Transactions) == 0 {
		return wire.OutPoint{}, 0, false
	}
	tx := block.Transactions()[0]
	if !IsCoinBase(tx) || len(tx.MsgTx().TxOut) != 1 || *tx.Hash() != entry.OutPoint.Hash {
		return wire.OutPoint{}, 0, false
	}
	return entry.OutPoint, entry.OriginalHeight, true
}
