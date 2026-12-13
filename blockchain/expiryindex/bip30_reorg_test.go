// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"encoding/hex"
	"errors"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// Disconnecting a repeated coinbase removes its output. The original coin
// was overwritten without a spending input, so there is no undo record to
// restore it. A deeper disconnect must not remove its contribution again.
func TestBIP30ReorgParity(t *testing.T) {
	a, b := bip30Fixture(t, 91722), bip30Fixture(t, 91812)
	repeatB, repeatA := bip30Fixture(t, 91842), bip30Fixture(t, 91880)

	// These vectors were calculated independently of the Go index. For
	// each surviving reward, use SHA256(txid in wire order || uint32(0)
	// || BE64(height+362880)) as the OpenSSL ChaCha20 key, zero IV. Multiply
	// the first 384-byte LE keystream integers modulo 2^3072-1103717 and
	// SHA256 the 384-byte LE product (1 for the empty set).
	type state struct {
		root  string
		coins []*btcutil.Block
	}
	empty := state{"c85525462fdcf30a2c18d6f4b92923000974355c2477f59594d2c205a1d25add", nil}
	onlyA := state{"99777773fd8a8d5a1b717d941bec652ddffd936a577cd86834d136b3ac0619df", []*btcutil.Block{a}}
	originals := state{"f6fbb1a2553d4e9a17932996adf9de14323e61daa6ac18d45acff78fce436f8e", []*btcutil.Block{a, b}}
	mixed := state{"329933e544365007280c3897891eda5cbc396e1ed7290feda6a8af23d03ab38a", []*btcutil.Block{a, repeatB}}
	repeats := state{"54cf40101b78e02ea929a1bd09ebdd05a4911d9b8d3b1aa680430d83985d2b1a", []*btcutil.Block{repeatB, repeatA}}
	onlyRepeatB := state{"e277a316dd24c83cfecf7d6493671ec37ab8fcbe52849261fa5de679dd3e2ed2", []*btcutil.Block{repeatB}}

	const (
		connect         = "connect"
		disconnect      = "disconnect"
		abortConnect    = "abort connect"
		abortDisconnect = "abort disconnect"
	)
	steps := []struct {
		action string
		block  *btcutil.Block
		want   state
	}{
		// An original that was never overwritten still needs removal.
		{connect, a, onlyA},
		{disconnect, a, empty},
		{connect, a, onlyA},
		{connect, b, originals},

		// Force the outer DB transaction to abort *after* index updates,
		// then retry on the same live index.
		{abortConnect, repeatB, originals},
		{connect, repeatB, mixed},
		{abortDisconnect, repeatB, mixed},
		{disconnect, repeatB, onlyA},
		{connect, repeatB, mixed},
		{disconnect, repeatB, onlyA},
		{disconnect, b, onlyA},

		// The originals are overwritten in reverse order. Disconnect
		// and reconnect the second overwrite, then unwind past both.
		{connect, b, originals},
		{connect, repeatB, mixed},
		{connect, repeatA, repeats},
		{disconnect, repeatA, onlyRepeatB},
		{connect, repeatA, repeats},
		{disconnect, repeatA, onlyRepeatB},
		{disconnect, repeatB, empty},
		{disconnect, b, empty},
		{disconnect, a, empty},
	}

	db, live := newBIP30TestIndex(t)
	_, rebuilt := newBIP30TestIndex(t)
	errAbort := errors.New("injected abort after indexing")
	var tipHeight int32
	var tipHash chainhash.Hash
	var tip *btcutil.Block
	for i, step := range steps {
		block := step.block
		t.Logf("step %d: %s %d", i, step.action, block.Height())
		abort := step.action == abortConnect || step.action == abortDisconnect
		remove := step.action == disconnect || step.action == abortDisconnect
		err := db.Update(func(tx database.Tx) error {
			update := live.ConnectBlock
			if remove {
				update = live.DisconnectBlock
			}
			if err := update(tx, block, nil); err != nil {
				return err
			}
			if abort {
				return errAbort
			}
			return nil
		})
		switch {
		case abort:
			if !errors.Is(err, errAbort) {
				t.Fatalf("expected injected abort, got %v", err)
			}
		case err != nil:
			t.Fatal(err)
		case remove:
			tipHeight = block.Height() - 1
			tipHash = block.MsgBlock().Header.PrevBlock
			// The actual parent is outside the projected fixtures. Only
			// the rebuild uses a stand-in header, independent of the root.
			tip, _, _ = buildSafetyBlock(t, tipHeight, chainhash.Hash{}, false)
		default:
			tipHeight, tipHash, tip = block.Height(), *block.Hash(), block
		}

		coins := make(map[wire.OutPoint]safetyUTXO)
		for _, reward := range step.want.coins {
			tx := reward.MsgBlock().Transactions[0]
			coins[wire.OutPoint{Hash: tx.TxHash()}] = safetyUTXO{
				height: reward.Height(), amount: tx.TxOut[0].Value,
			}
		}
		rebuilt.chain = &safetyMockChain{
			bestHeight: tipHeight,
			blocks:     map[int32]*btcutil.Block{tipHeight: tip},
			utxos:      coins,
		}
		if err := rebuilt.fastRebuildFromUTXO(tipHeight); err != nil {
			t.Fatal(err)
		}
		wantStats := ExpiryIndexStats{
			TipHeight: tipHeight, TotalUTXOs: len(coins), TotalExpiryKeys: len(coins),
		}
		check := func(name string, idx *ExpiryIndex, hash chainhash.Hash) {
			t.Helper()
			snap, err := idx.GetAccumulatorSnapshot()
			if err != nil || snap.TipHeight != tipHeight || snap.TipHash != hash ||
				hex.EncodeToString(snap.Root[:]) != step.want.root {
				t.Fatalf("%s snapshot %d/%s root %x, want %d/%s root %s, err=%v",
					name, snap.TipHeight, snap.TipHash, snap.Root,
					tipHeight, hash, step.want.root, err)
			}
			gotHash, gotHeight, err := idx.IndexTip()
			if err != nil || gotHeight != tipHeight || gotHash == nil || *gotHash != hash {
				t.Fatalf("%s index tip %d/%v, want %d/%s, err=%v",
					name, gotHeight, gotHash, tipHeight, hash, err)
			}
			stats, err := idx.GetStats()
			if err != nil || *stats != wantStats {
				t.Fatalf("%s stats %+v, want %+v, err=%v", name, stats, wantStats, err)
			}
			audit, err := idx.AuditStats()
			if err != nil || *audit != wantStats {
				t.Fatalf("%s audit %+v, want %+v, err=%v", name, audit, wantStats, err)
			}
		}
		check("live", live, tipHash)
		check("rebuilt", rebuilt, *tip.Hash())
		rows, rebuiltRows := scanSafetyRows(t, live), scanSafetyRows(t, rebuilt)
		if len(rows) != len(coins) || !slices.Equal(rows, rebuiltRows) {
			t.Fatalf("live scan %+v, rebuilt %+v", rows, rebuiltRows)
		}
		// Query past the maximum of two survivors to catch any stale keys.
		const height = chaincfg.ObtcMainNetActivationHeight
		got, err := live.ReapPrefixCandidates(height, 3)
		if err != nil {
			t.Fatal(err)
		}
		want, err := rebuilt.ReapPrefixCandidates(height, 3)
		if err != nil || len(want) != len(coins) || !slices.Equal(got, want) {
			t.Fatalf("live prefix %+v, rebuilt %+v, err=%v", got, want, err)
		}
	}
}
