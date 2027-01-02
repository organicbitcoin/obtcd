// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && obtcprunetest && (darwin || linux)

// Make two real prune passes, preserve the first offline database and
// require a full reorg using only the backup's retained suffix and the
// competing branch. No trusted data or node directory is supplied by the
// caller. All files and network parameters belong to private regtest.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Only closed stores under t.TempDir are copied. Never reuse an existing
// destination, including when restoring an earlier pruning horizon.
func copyStoppedFixture(t *testing.T, src, dest string) {
	t.Helper()
	require.NoError(t, os.Mkdir(dest, 0700))
	require.NoError(t, os.CopyFS(dest, os.DirFS(src)))
}

func TestSharedPruneBackupRecovery(t *testing.T) {
	const (
		fork    = 132
		saved   = 152
		stale   = 192
		longer  = 200
		fillers = 1715
	)
	p := &chaincfg.ObtcRegTestParams
	work := sharedArgs(t, true)
	control := append(restartMiningArgs(t), "--nocfilters", "--expiryindex")
	alternative := append(restartMiningArgs(t), "--nocfilters", "--expiryindex")
	addr, err := btcutil.NewAddressPubKeyHash(bytes.Repeat([]byte{9}, 20), p)
	require.NoError(t, err)
	for i, arg := range alternative {
		if strings.HasPrefix(arg, "--miningaddr=") {
			alternative[i] = "--miningaddr=" + addr.EncodeAddress()
		}
	}
	dir := func(args []string) string {
		for _, arg := range args {
			if strings.HasPrefix(arg, "--datadir=") {
				return strings.TrimPrefix(arg, "--datadir=")
			}
		}
		t.Fatal("missing temporary datadir")
		return ""
	}
	// Record every relative path, size and digest in lexical order.
	manifest := func(root string) (string, int64) {
		t.Helper()
		h := sha256.New()
		var total int64
		err := filepath.WalkDir(root, func(name string, d fs.DirEntry, e error) error {
			if e != nil {
				return e
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() {
				return fmt.Errorf("unexpected file %s", d.Name())
			}
			n, e := filepath.Rel(root, name)
			if e != nil {
				return e
			}
			f, e := os.Open(name)
			if e != nil {
				return e
			}
			s := sha256.New()
			size, e := io.Copy(s, f)
			closeErr := f.Close()
			if e != nil {
				return e
			}
			if closeErr != nil {
				return closeErr
			}
			fmt.Fprintf(h, "%q %d %x\n", filepath.ToSlash(n), size, s.Sum(nil))
			total += size
			return nil
		})
		require.NoError(t, err)
		return fmt.Sprintf("%x", h.Sum(nil)), total
	}
	fingerprint := func(x sharedResult) string {
		b, e := json.Marshal(x)
		require.NoError(t, e)
		return fmt.Sprintf("%x", sha256.Sum256(b))
	}
	retained := func(s *server) int32 {
		t.Helper()
		info, e := s.chain.ChainInfo()
		require.NoError(t, e)
		require.True(t, info.Pruned)
		_, e = s.chain.BlockByHeight(info.PruneHeight - 1)
		require.True(t, rpcBlockMissing(e))
		for h := info.PruneHeight; h <= s.chain.BestSnapshot().Height; h++ {
			_, e = s.chain.BlockByHeight(h)
			require.NoError(t, e)
		}
		return info.PruneHeight
	}
	// Fill files with side blocks without changing the active states the
	// full control must validate. Every candidate has a normal regtest PoW.
	fill := func(s *server, until int32) {
		t.Helper()
		policy := mining.Policy{BlockMinWeight: cfg.BlockMinWeight, BlockMaxWeight: cfg.BlockMaxWeight, BlockMinSize: cfg.BlockMinSize, BlockMaxSize: cfg.BlockMaxSize, BlockPrioritySize: cfg.BlockPrioritySize, TxMinFreeFee: cfg.minRelayTxFee}
		gen := mining.NewBlkTmplGenerator(&policy, s.chainParams, s.txMemPool, s.chain, s.timeSource, s.sigCache, s.hashCache)
		gen.SetExpiryCommitmentSource(s.expiryIndex)
		gen.SetREAPIndex(s.expiryIndex)
		tpl, e := gen.NewBlockTemplate(cfg.miningAddrs[0])
		require.NoError(t, e)
		require.Greater(t, until, tpl.Height)
		pad := make([]byte, 940000)
		pad[0], pad[1] = txscript.OP_RETURN, txscript.OP_PUSHDATA4
		binary.LittleEndian.PutUint32(pad[2:], uint32(len(pad)-6))
		tpl.Block.Transactions[0].AddTxOut(wire.NewTxOut(0, pad))
		mineSharedTestBlocks(t, s, uint32(until-tpl.Height+1))
		before := sharedRead(t, s)
		for i := 1; i <= fillers; i++ {
			msg := tpl.Block.Copy()
			require.NoError(t, gen.UpdateExtraNonce(msg, tpl.Height, uint64(i)))
			b := btcutil.NewBlock(msg)
			for blockchain.CheckProofOfWork(b, p.PowLimit) != nil {
				msg.Header.Nonce++
				require.Less(t, msg.Header.Nonce, uint32(1000))
				b = btcutil.NewBlock(msg)
			}
			main, orphan, e := s.chain.ProcessBlock(b, blockchain.BFNone)
			require.NoError(t, e)
			require.False(t, main || orphan)
		}
		require.Equal(t, before, sharedRead(t, s))
		t.Logf("filled %d side blocks at tip %d", fillers, until)
	}
	copyBlocks := func(s *server, blocks []*btcutil.Block, lo, hi int32) {
		t.Helper()
		for h := lo; h <= hi; h++ {
			b, e := s.chain.BlockByHeight(h)
			require.NoError(t, e)
			blocks[h] = btcutil.NewBlock(b.MsgBlock().Copy())
		}
	}
	submit := func(s *server, b *btcutil.Block, expectMain bool) {
		t.Helper()
		main, orphan, e := s.chain.ProcessBlock(btcutil.NewBlock(b.MsgBlock().Copy()), blockchain.BFNone)
		require.NoError(t, e)
		require.False(t, orphan)
		require.Equal(t, expectMain, main)
	}
	original := make([]*btcutil.Block, stale+1)
	replacements := make([]*btcutil.Block, longer+1)
	var previous, current, newTip, next sharedResult
	var early, late int32
	withRestartNode(t, work, func(s *server) {
		generateRestartBlocks(t, s, 2)
		fill(s, 108)
		copyBlocks(s, original, 1, 108)
		mineSharedTestBlocks(t, s, saved-108)
		early = retained(s)
		require.EqualValues(t, 109, early)
		copyBlocks(s, original, 109, saved)
		previous = sharedRead(t, s)
	})
	backup := filepath.Join(t.TempDir(), "offline")
	before, n := manifest(dir(work))
	copyStoppedFixture(t, dir(work), backup)
	verifyBackup := func(path string) {
		t.Helper()
		sum, sz := manifest(path)
		require.Equal(t, n, sz)
		require.Equal(t, before, sum)
	}
	verifyBackup(backup)
	t.Logf("verified stopped backup at %d, first retained %d", saved, early)
	withRestartNode(t, work, func(s *server) {
		require.Equal(t, previous, sharedRead(t, s))
		fill(s, 184)
		copyBlocks(s, original, saved+1, 184)
		mineSharedTestBlocks(t, s, stale-184)
		late = retained(s)
		require.Greater(t, late, int32(saved))
		copyBlocks(s, original, 185, stale)
		current = sharedRead(t, s)
		_, e := s.chain.BlockByHeight(fork)
		require.True(t, rpcBlockMissing(e))
		t.Logf("second prune, first retained %d", late)
	})
	withRestartNode(t, alternative, func(s *server) {
		for h := 1; h <= fork; h++ {
			submit(s, original[h], true)
		}
		mineSharedTestBlocks(t, s, longer-fork)
		copyBlocks(s, replacements, fork+1, longer)
		require.NotEqual(t, original[fork+1].Hash(), replacements[fork+1].Hash())
		newTip = sharedRead(t, s)
	})
	// Independently validate the original history and both ends of a
	// successful deep switch on a node that has every active block.
	withRestartNode(t, control, func(s *server) {
		for h := 1; h <= stale; h++ {
			submit(s, original[h], true)
			if h == saved {
				require.Equal(t, previous, sharedRead(t, s))
			}
		}
		require.Equal(t, current, sharedRead(t, s))
		for h := fork + 1; h <= longer; h++ {
			submit(s, replacements[h], h > stale)
		}
		require.Equal(t, newTip, sharedRead(t, s))
	})
	// The newer store cannot rewind to the fork. The valid competing branch
	// must cause a local missing-body error before the first detach.
	withRestartNode(t, work, func(s *server) {
		require.Equal(t, late, retained(s))
		require.Equal(t, current, sharedRead(t, s))
		for h := fork + 1; h <= stale; h++ {
			submit(s, replacements[h], false)
		}
		main, orphan, e := s.chain.ProcessBlock(btcutil.NewBlock(replacements[stale+1].MsgBlock().Copy()), blockchain.BFNone)
		require.Error(t, e)
		require.True(t, rpcBlockMissing(e), "%v", e)
		require.False(t, main || orphan)
		require.Equal(t, current, sharedRead(t, s))
		t.Log("refused unavailable deep rollback without changing the active state")
	})
	withRestartNode(t, work, func(s *server) { require.Equal(t, current, sharedRead(t, s)); require.Equal(t, late, retained(s)) })
	// Preserve both the blocked node and backup. Restore into a third,
	// previously nonexistent data directory and switch using normal blocks.
	blocked, size := manifest(dir(work))
	restored := sharedArgs(t, true)
	copyStoppedFixture(t, backup, dir(restored))
	verifyBackup(dir(restored))
	var after *btcutil.Block
	withRestartNode(t, restored, func(s *server) {
		require.Equal(t, early, retained(s))
		require.Equal(t, previous, sharedRead(t, s))
		for h := fork + 1; h <= longer; h++ {
			submit(s, replacements[h], h > saved)
			if h == saved {
				require.Equal(t, previous, sharedRead(t, s))
			}
			if h > saved {
				require.Equal(t, *replacements[h].Hash(), s.chain.BestSnapshot().Hash)
			}
		}
		require.Equal(t, newTip, sharedRead(t, s))
		require.Equal(t, early, retained(s))
	})
	withRestartNode(t, restored, func(s *server) {
		require.Equal(t, newTip, sharedRead(t, s))
		after = generateRestartBlocks(t, s, 1)
		require.EqualValues(t, longer+1, after.Height())
		next = sharedRead(t, s)
	})
	withRestartNode(t, control, func(s *server) {
		require.Equal(t, newTip, sharedRead(t, s))
		submit(s, after, true)
		require.Equal(t, next, sharedRead(t, s))
	})
	for _, a := range [][]string{restored, control} {
		withRestartNode(t, a, func(s *server) { require.Equal(t, next, sharedRead(t, s)) })
	}
	verifyBackup(backup)
	end, endSize := manifest(dir(work))
	require.Equal(t, blocked, end)
	require.Equal(t, size, endSize)
	t.Logf("backupRecovery sides=%d saved=%d early=%d bytes=%d stale=%d late=%d fork=%d blockedAt=%d switchedAt=%d caught=%d mined=%d originalManifest=%s blockedManifest=%s savedView=%s staleView=%s newView=%s finalView=%s", 2*fillers, saved, early, n, stale, late, fork, stale+1, saved+1, longer, longer+1, before, blocked, fingerprint(previous), fingerprint(current), fingerprint(newTip), fingerprint(next))
}
