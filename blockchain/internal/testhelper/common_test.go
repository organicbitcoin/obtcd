// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package testhelper

import (
	"bytes"
	"runtime"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain/internal/workmath"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestFixtureTransactions(t *testing.T) {
	cb := CreateCoinbaseTx(500, 5000)
	require.Equal(t, wire.MaxPrevOutIndex, cb.TxIn[0].PreviousOutPoint.Index)
	want, err := StandardCoinbaseScript(500, 0)
	require.NoError(t, err)
	require.Equal(t, want, cb.TxIn[0].SignatureScript)
	spend := MakeSpendableOut(&wire.MsgBlock{Transactions: []*wire.MsgTx{cb}}, 0, 0)
	require.Equal(t, cb.TxHash(), spend.PrevOut.Hash)
	require.Equal(t, btcutil.Amount(5000), spend.Amount)
	tx := CreateSpendTx(&spend, LowFee)
	require.Equal(t, spend.PrevOut, tx.TxIn[0].PreviousOutPoint)
	require.Equal(t, int64(4999), tx.TxOut[0].Value)
	require.Len(t, tx.TxOut[1].PkScript, 10)
	require.True(t, txscript.IsUnspendable(tx.TxOut[1].PkScript))
	_, err = OpReturnScript(make([]byte, txscript.MaxScriptElementSize+1))
	require.Error(t, err)

	// Block tests change individual scripts to construct invalid blocks.
	// These edits must not affect other outputs or future fixtures.
	cb.TxOut[0].PkScript[0] = txscript.OP_FALSE
	require.Equal(t, []byte{txscript.OP_TRUE}, tx.TxOut[0].PkScript)
	tx.TxOut[0].PkScript[0] = txscript.OP_FALSE
	require.Equal(t, []byte{txscript.OP_TRUE}, CreateCoinbaseTx(501, 5000).TxOut[0].PkScript)
}

// Count only the fixture solver's workers, independent of other goroutines
// the runtime and test driver may start.
func solverWorkers() int {
	for size := 32 << 10; ; size *= 2 {
		stacks := make([]byte, size)
		n := runtime.Stack(stacks, true)
		if n < len(stacks) {
			return bytes.Count(stacks[:n], []byte("testhelper.SolveBlock.func"))
		}
	}
}

func TestFixtureSolver(t *testing.T) {
	// At regtest difficulty several workers can find a solution before
	// the first result is consumed.
	first := solverWorkers()
	for i := 0; i < 32; i++ {
		header := wire.BlockHeader{Version: 1, Timestamp: time.Unix(1600000000+int64(i), 0), Bits: 0x207fffff}
		original := header
		require.True(t, SolveBlock(&header))
		require.NotZero(t, header.Nonce)
		hash := header.BlockHash()
		require.LessOrEqual(t, workmath.HashToBig(&hash).Cmp(workmath.CompactToBig(header.Bits)), 0)
		header.Nonce = 0
		require.Equal(t, original, header)
	}
	require.Eventually(t, func() bool { return solverWorkers() <= first }, time.Second, 10*time.Millisecond,
		"workers remained blocked after the solver returned")
}

func TestFixtureUnsolvable(t *testing.T) {
	for _, bits := range []uint32{0, 0x20800001} {
		header := wire.BlockHeader{Bits: bits, Nonce: 123}
		original := header
		require.False(t, SolveBlock(&header))
		require.Equal(t, original, header)
	}
}
