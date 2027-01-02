// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && obtcprunetest && (darwin || linux)

// Verify recovery on each side of the first real 1,536 MiB prune,
// including a committed prune where an old reader still owns the file.
// Only the child of this test is signalled. No external node is used.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

const boundaryHeight = int32(1710)

func stopAtPrune(label string) {
	fmt.Println("PRUNE BOUNDARY " + label)
	var wait [1]byte
	_, _ = os.Stdin.Read(wait[:])
	panic("parent continued the child")
}

type exitOnPrune struct {
	*expiryindex.SharedManager
	action string
	first  chainhash.Hash
}

func (m *exitOnPrune) ConnectBlock(tx database.Tx, b *btcutil.Block, spent []blockchain.SpentTxOut) error {
	if err := m.SharedManager.ConnectBlock(tx, b, spent); err != nil {
		return err
	}
	present, e := tx.HasBlock(&m.first)
	if e != nil || present {
		return fmt.Errorf("prune has not been staged")
	}
	retained, e := sharedutxo.HasGuard(tx, m.first)
	if e != nil || retained {
		return fmt.Errorf("first guard still present")
	}
	if m.action == "staged" {
		stopAtPrune("staged")
	}
	return nil
}

func (m *exitOnPrune) DisconnectBlock(tx database.Tx, b *btcutil.Block, spent []blockchain.SpentTxOut) error {
	if err := m.SharedManager.DisconnectBlock(tx, b, spent); err != nil {
		return err
	}
	if m.action == "undo-staged" {
		stopAtPrune("undo-staged")
	}
	return nil
}

func runPruneChild(t *testing.T, mode string) {
	base, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, "boundary-"+mode, filepath.Base(base))
	marker, err := os.ReadFile(filepath.Join(base, "prune-test"))
	require.NoError(t, err)
	require.Equal(t, mode, string(marker))
	dir := filepath.Join(base, "copy")
	require.FileExists(t, filepath.Join(dir, "obtc-test-shared-v1"))
	p := &chaincfg.ObtcRegTestParams
	db, err := sharedutxo.Open(dir, p)
	require.NoError(t, err)
	defer db.Close()
	idx, err := expiryindex.NewExpiryIndex(db, p)
	require.NoError(t, err)
	m := &exitOnPrune{SharedManager: &expiryindex.SharedManager{ExpiryIndex: idx}, action: mode}
	c, err := blockchain.New(&blockchain.Config{DB: db, ChainParams: p, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
		IndexManager: m, ReapPrefixSource: idx, Prune: 1536 << 20,
		IndexManagerSetup: func(c *blockchain.BlockChain) error {
			idx.SetChainAccessor(blockchain.NewExpiryChainAccessor(c))
			return nil
		}})
	require.NoError(t, err)
	require.Equal(t, boundaryHeight, c.BestSnapshot().Height)
	first, e := c.BlockHashByHeight(1)
	require.NoError(t, e)
	m.first = *first
	raw, e := os.ReadFile(filepath.Join(filepath.Dir(dir), "next.raw"))
	require.NoError(t, e)
	b, e := btcutil.NewBlockFromBytes(raw)
	require.NoError(t, e)
	require.Equal(t, c.BestSnapshot().Hash, b.MsgBlock().Header.PrevBlock)
	var held database.Tx
	if mode == "pending-delete" {
		held, e = db.Begin(false)
		require.NoError(t, e)
		defer held.Rollback()
	}
	main, orphan, e := c.ProcessBlock(b, blockchain.BFNone)
	require.NoError(t, e)
	require.True(t, main && !orphan)
	require.Equal(t, *b.Hash(), c.BestSnapshot().Hash)
	info, e := c.ChainInfo()
	require.NoError(t, e)
	require.EqualValues(t, 571, info.PruneHeight)
	require.NoError(t, db.View(func(tx database.Tx) error {
		has, e := tx.HasBlock(first)
		if e != nil {
			return e
		}
		if has {
			return fmt.Errorf("stale block visible")
		}
		return nil
	}))
	if held != nil {
		body, e := held.FetchBlock(first)
		require.NoError(t, e)
		old, e := btcutil.NewBlockFromBytes(body)
		require.NoError(t, e)
		require.Equal(t, *first, *old.Hash())
		require.Equal(t, b.Transactions()[1].MsgTx().TxIn[0].PreviousOutPoint.Hash, *old.Transactions()[0].Hash())
	}
	if strings.HasPrefix(mode, "undo-") {
		require.NoError(t, c.InvalidateBlock(b.Hash()))
		require.Equal(t, boundaryHeight, c.BestSnapshot().Height)
	}
	require.Contains(t, []string{"pending-delete", "removed", "undo-committed"}, mode)
	stopAtPrune(mode)
}

func killPruneWorker(t *testing.T, step, path string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	exe, err := os.Executable()
	require.NoError(t, err)
	child := exec.CommandContext(ctx, exe, "-test.run=^TestSharedPruneInterruption$", "-test.v", "-test.count=1", "-test.timeout=150s")
	child.Dir = filepath.Dir(path)
	require.NoError(t, os.WriteFile(filepath.Join(child.Dir, "prune-test"), []byte(step), 0600))
	child.Env = append(os.Environ(), "OBTC_PRUNE_FAULT_STEP="+step)
	hold, e := child.StdinPipe()
	require.NoError(t, e)
	defer hold.Close()
	stream, e := child.StdoutPipe()
	require.NoError(t, e)
	var messages bytes.Buffer
	child.Stderr = &messages
	require.NoError(t, child.Start())
	defer func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	sc := bufio.NewScanner(stream)
	var before []string
	for sc.Scan() {
		if sc.Text() == "PRUNE BOUNDARY "+step {
			require.NoError(t, child.Process.Kill())
			require.Error(t, child.Wait())
			status := child.ProcessState.Sys().(syscall.WaitStatus)
			require.True(t, status.Signaled() && status.Signal() == syscall.SIGKILL)
			return
		}
		before = append(before, sc.Text())
	}
	_ = child.Wait()
	t.Fatalf("worker stopped before boundary %s: %v %s", step, before, messages.String())
}

func TestSharedPruneInterruption(t *testing.T) {
	if step := os.Getenv("OBTC_PRUNE_FAULT_STEP"); step != "" {
		runPruneChild(t, step)
		t.Fatal("child missed the expected pruning boundary")
	}
	args := sharedArgs(t, true)
	var source string
	var before, after, following sharedResult
	var next, second *btcutil.Block
	var oldest wire.OutPoint
	var firstHash chainhash.Hash
	var fingerprint = func(s sharedResult) string {
		raw, e := json.Marshal(s)
		require.NoError(t, e)
		return fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	build := func(s *server, first, last int32, reap bool) *btcutil.Block {
		var block *btcutil.Block
		policy := mining.Policy{BlockMinWeight: cfg.BlockMinWeight, BlockMaxWeight: cfg.BlockMaxWeight, BlockMinSize: cfg.BlockMinSize, BlockMaxSize: cfg.BlockMaxSize, BlockPrioritySize: cfg.BlockPrioritySize, TxMinFreeFee: cfg.minRelayTxFee}
		g := mining.NewBlkTmplGenerator(&policy, s.chainParams, s.txMemPool, s.chain, s.timeSource, s.sigCache, s.hashCache)
		g.SetExpiryCommitmentSource(s.expiryIndex)
		if reap {
			g.SetREAPIndex(s.expiryIndex)
		}
		padding := make([]byte, 940000)
		padding[0] = txscript.OP_RETURN
		padding[1] = txscript.OP_PUSHDATA4
		binary.LittleEndian.PutUint32(padding[2:], uint32(len(padding)-6))
		for h := first; h <= last; h++ {
			tpl, e := g.NewBlockTemplate(cfg.miningAddrs[0])
			require.NoError(t, e)
			require.Equal(t, h, tpl.Height)
			msg := tpl.Block
			if reap {
				require.Len(t, msg.Transactions, 2)
			} else {
				require.Len(t, msg.Transactions, 1)
			}
			msg.Transactions[0].AddTxOut(wire.NewTxOut(0, padding))
			require.NoError(t, g.UpdateExtraNonce(msg, h, uint64(h)))
			b := btcutil.NewBlock(msg)
			for blockchain.CheckProofOfWork(b, chaincfg.ObtcRegTestParams.PowLimit) != nil {
				msg.Header.Nonce++
				require.Less(t, msg.Header.Nonce, uint32(1000))
				b = btcutil.NewBlock(msg)
			}
			orphan, e := s.syncManager.ProcessBlock(b, blockchain.BFNone)
			require.NoError(t, e)
			require.False(t, orphan)
			if h == 1 {
				oldest = wire.OutPoint{Hash: *b.Transactions()[0].Hash()}
				firstHash = *b.Hash()
			}
			if h%500 == 0 {
				t.Logf("prepared h=%d", h)
			}
			block = b
		}
		return block
	}
	withRestartNode(t, args, func(s *server) {
		source = blockDbPath(cfg.DbType)
		build(s, 1, boundaryHeight, false)
		before = sharedRead(t, s)
		require.Len(t, before.Coins, int(boundaryHeight))
		info, e := s.chain.ChainInfo()
		require.NoError(t, e)
		require.LessOrEqual(t, info.PruneHeight, int32(1))
	})
	seed := filepath.Join(t.TempDir(), "parent")
	copyStoppedFixture(t, source, seed)
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, before, sharedRead(t, s))
		next = build(s, boundaryHeight+1, boundaryHeight+1, true)
		require.Len(t, next.Transactions()[1].MsgTx().TxIn, 200)
		require.Equal(t, oldest, next.Transactions()[1].MsgTx().TxIn[0].PreviousOutPoint)
		after = sharedRead(t, s)
		second = generateRestartBlocks(t, s, 1)
		following = sharedRead(t, s)
		info, e := s.chain.ChainInfo()
		require.NoError(t, e)
		require.EqualValues(t, 571, info.PruneHeight)
	})
	raw, e := next.Bytes()
	require.NoError(t, e)
	for _, step := range []string{"staged", "pending-delete", "removed", "undo-staged", "undo-committed"} {
		t.Run(step, func(t *testing.T) {
			d := filepath.Join(t.TempDir(), "boundary-"+step)
			require.NoError(t, os.Mkdir(d, 0700))
			dst := filepath.Join(d, "copy")
			copyStoppedFixture(t, seed, dst)
			require.NoError(t, os.WriteFile(filepath.Join(d, "next.raw"), raw, 0600))
			killPruneWorker(t, step, dst)
			firstFile := filepath.Join(dst, "000000000.fdb")
			files, e := filepath.Glob(filepath.Join(dst, "*.fdb"))
			require.NoError(t, e)
			pending := step == "pending-delete"
			atParent := step == "staged" || step == "undo-committed"
			if pending || step == "staged" {
				require.FileExists(t, firstFile)
			} else {
				require.NoFileExists(t, firstFile)
			}
			resumed := after
			if atParent {
				resumed = before
			}
			check := func(s *server, want sharedResult, pruned bool) {
				t.Helper()
				got := sharedRead(t, s)
				require.Equal(t, want, got)
				info, e := s.chain.ChainInfo()
				require.NoError(t, e)
				if pruned {
					require.EqualValues(t, 571, info.PruneHeight)
				} else {
					require.LessOrEqual(t, info.PruneHeight, int32(1))
				}
				require.NoError(t, s.db.View(func(tx database.Tx) error {
					live, e := tx.HasBlock(&firstHash)
					if e != nil {
						return e
					}
					guard, e := sharedutxo.HasGuard(tx, firstHash)
					if e != nil {
						return e
					}
					if live == pruned || guard == pruned {
						return fmt.Errorf("unexpected old block or guard")
					}
					return nil
				}))
				coin, e := s.chain.FetchUtxoEntry(oldest)
				require.NoError(t, e)
				if want.Snapshot.TipHeight == boundaryHeight {
					require.NotNil(t, coin)
					require.False(t, coin.IsSpent())
					require.True(t, coin.IsCoinBase())
					require.EqualValues(t, 1, coin.BlockHeight())
				} else {
					require.True(t, coin == nil || coin.IsSpent())
				}
			}
			open := func(f func(*server)) {
				db, e := sharedutxo.Open(dst, &chaincfg.ObtcRegTestParams)
				require.NoError(t, e)
				defer func() { require.NoError(t, db.Close()) }()
				s, e := newSharedChain(db, new(sharedFailure))
				require.NoError(t, e)
				f(s)
			}
			accept := func(s *server, b *btcutil.Block) {
				main, orphan, e := s.chain.ProcessBlock(btcutil.NewBlock(b.MsgBlock().Copy()), blockchain.BFNone)
				require.NoError(t, e)
				require.True(t, main && !orphan)
			}
			open(func(s *server) {
				check(s, resumed, step != "staged")
				if step == "staged" {
					accept(s, next)
				}
				if step == "undo-committed" {
					require.NoError(t, s.chain.ReconsiderBlock(next.Hash()))
				}
				check(s, after, true)
				require.NoError(t, s.chain.InvalidateBlock(next.Hash()))
				check(s, before, true)
			})
			open(func(s *server) {
				check(s, before, true)
				require.NoError(t, s.chain.ReconsiderBlock(next.Hash()))
				check(s, after, true)
				accept(s, second)
				check(s, following, true)
			})
			open(func(s *server) { check(s, following, true) })
			require.NoFileExists(t, firstFile)
			t.Logf("pruneExit=%s reopenHeight=%d oldFile=%t files=%d restoredHeight=%d reopened=%s restored=%s final=%s", step, resumed.Snapshot.TipHeight, step == "staged" || pending, len(files), before.Snapshot.TipHeight, fingerprint(resumed), fingerprint(before), fingerprint(following))
		})
	}
}
