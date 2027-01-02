// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package testsnapshot

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/expiryindex/compact"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func sampleCoin() coin {
	return coin{OutPoint: wire.OutPoint{Hash: chainhash.Hash{0x30, 9}, Index: 65537}, BlockHeight: 102,
		Amount: 777, IsCoinBase: true, PkScript: []byte{txscript.OP_TRUE}}
}

func TestSnapshotContents(t *testing.T) {
	ctx := context.Background()
	net := &chaincfg.ObtcTestNetParams
	tip := compact.Tip{Height: 320, Hash: chainhash.Hash{1}}
	original := sampleCoin()
	c := newCoins()
	require.NoError(t, c.add(original, tip.Height))
	require.Error(t, c.add(original, tip.Height))
	ref, err := c.measure(ctx, net, tip, 999)
	require.NoError(t, err)
	file := filepath.Join(t.TempDir(), "index")
	info, err := buildLocator(ctx, file, net, c, ref)
	require.NoError(t, err)
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	h := header{Magic: [8]byte([]byte(magic)), Proof: proof{Network: net.Net, Genesis: *net.GenesisHash, Base: ref,
		End: checkpoint{Tip: compact.Tip{Height: tip.Height + replayBlocks, Hash: chainhash.Hash{2}}, TotalTxns: 2000}},
		LocatorSize: uint64(len(data)), LocatorSeal: info.Seal}
	require.NoError(t, h.validate(net, h.Proof.digest()))
	require.Error(t, h.validate(&chaincfg.ObtcRegTestParams, h.Proof.digest()))
	require.Error(t, h.validate(net, [32]byte{}))
	for _, change := range []func(*header){
		func(h *header) { h.Proof.Base.Tip.Height = -1 },
		func(h *header) { h.Proof.End.Tip.Height++ },
		func(h *header) { h.Proof.Base.Rows = maxRows + 1 },
		func(h *header) { h.Proof.End.Rows = maxRows + 1 },
		func(h *header) { h.Proof.Genesis[0] ^= 1 },
		func(h *header) { h.LocatorSize = maxLocator + 1 },
		func(h *header) { h.Magic[0] ^= 1 },
	} {
		changed := h
		change(&changed)
		require.Error(t, changed.validate(net, changed.Proof.digest()))
	}
	companion := []byte{0x80, 1, txscript.OP_TRUE}
	raw := append(bytes.Clone(data), companion...)
	decode := func(b []byte, h header) ([]coin, error) {
		return decodeCoins(ctx, bytes.NewReader(b), filepath.Join(t.TempDir(), "locator"), h, net)
	}
	got, err := decode(raw, h)
	require.NoError(t, err)
	require.Equal(t, []coin{original}, got)
	for _, i := range []int{0, len(data) - 1, len(data), len(data) + 1, len(data) + 2} {
		bad := bytes.Clone(raw)
		bad[i] ^= 0x80
		_, err = decode(bad, h)
		require.Error(t, err, "offset %d", i)
	}
	bad := bytes.Clone(raw)
	bad[len(bad)-1] = txscript.OP_2
	_, err = decode(bad, h)
	require.ErrorContains(t, err, "primary or expiry data mismatch")
	_, err = decode(raw[:len(raw)-1], h)
	require.Error(t, err)
	_, err = decode(raw[:len(data)-1], h)
	require.Error(t, err)
	for _, change := range []func(*coin){
		func(u *coin) { u.IsCoinBase = false },
		func(u *coin) { u.Amount++ },
		func(u *coin) { u.PkScript = []byte{txscript.OP_2} },
	} {
		mutated := original
		change(&mutated)
		other := newCoins()
		require.NoError(t, other.add(mutated, tip.Height))
		alt, err := other.measure(ctx, net, tip, 999)
		require.NoError(t, err)
		require.Equal(t, ref.Root, alt.Root)
		require.NotEqual(t, ref.Outputs, alt.Outputs)
		altHeader := h
		altHeader.Proof.Base = alt
		require.NotEqual(t, h.Proof.digest(), altHeader.Proof.digest())
	}
	for _, change := range []func(*coin){
		func(u *coin) { u.Amount = -1 },
		func(u *coin) { u.Amount = btcutil.MaxSatoshi + 1 },
		func(u *coin) { u.BlockHeight = tip.Height + 1 },
		func(u *coin) { u.BlockHeight = 0 },
		func(u *coin) { u.PkScript = []byte{txscript.OP_RETURN} },
	} {
		mutated := original
		change(&mutated)
		require.Error(t, newCoins().add(mutated, tip.Height))
	}
	require.Error(t, (&coins{scriptBytes: maxScripts}).add(original, tip.Height))
}

func TestSnapshotLiveChecksum(t *testing.T) {
	ctx := context.Background()
	p := &chaincfg.ObtcTestNetParams
	c := newCoins()
	u := sampleCoin()
	require.NoError(t, c.add(u, 333))
	base, err := c.measure(ctx, p, compact.Tip{Height: 333, Hash: chainhash.Hash{3}}, 999)
	require.NoError(t, err)
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "db"), p.Net)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	require.NoError(t, db.View(CheckUnmanaged))
	require.NoError(t, seedMirror(ctx, db, p, c.sorted(), proof{Base: base}))
	require.Error(t, db.View(CheckUnmanaged))
	_, err = auditMirror(ctx, db, p, c, base)
	require.NoError(t, err)
	altered := u
	altered.PkScript = []byte{txscript.OP_2}
	c.entries[u.OutPoint] = altered
	_, err = auditMirror(ctx, db, p, c, base)
	require.ErrorContains(t, err, "content checksum")
	c.entries[u.OutPoint] = u
	require.NoError(t, db.Update(func(tx database.Tx) error { return tx.Metadata().Put(fullKey, make([]byte, 768)) }))
	_, err = auditMirror(ctx, db, p, c, base)
	require.Error(t, err)
}

func TestSnapshotUndo(t *testing.T) {
	u := sampleCoin()
	first := wire.NewMsgTx(2)
	first.AddTxOut(wire.NewTxOut(777, []byte{txscript.OP_TRUE}))
	first.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
	second := wire.NewMsgTx(2)
	second.AddTxIn(wire.NewTxIn(&u.OutPoint, nil, nil))
	second.AddTxOut(wire.NewTxOut(700, []byte{txscript.OP_2}))
	third := wire.NewMsgTx(2)
	middle := wire.OutPoint{Hash: second.TxHash()}
	third.AddTxIn(wire.NewTxIn(&middle, nil, nil))
	third.AddTxOut(wire.NewTxOut(690, []byte{txscript.OP_3}))
	b := btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{first, second, third}})
	b.SetHeight(200)
	spent := []blockchain.SpentTxOut{
		{Height: u.BlockHeight, Amount: u.Amount, PkScript: u.PkScript, IsCoinBase: true},
		{Height: 200, Amount: 700, PkScript: []byte{txscript.OP_2}},
	}
	var buf bytes.Buffer
	require.NoError(t, writeUndo(&buf, spent, b.Height()))
	got, err := readUndo(bytes.NewReader(buf.Bytes()), b)
	require.NoError(t, err)
	require.Equal(t, spent, got)
	for _, i := range []int{0, 16, 17} {
		bad := bytes.Clone(buf.Bytes())
		bad[i] ^= 0x80
		_, err = readUndo(bytes.NewReader(bad), b)
		require.Error(t, err)
	}
	for i := 0; i < buf.Len(); i++ {
		_, err = readUndo(bytes.NewReader(buf.Bytes()[:i]), b)
		require.Error(t, err)
	}
	makeEnd := func() *coins {
		c := newCoins()
		for _, n := range []int{0, 2} {
			tx := b.Transactions()[n]
			o := tx.MsgTx().TxOut[0]
			require.NoError(t, c.add(coin{OutPoint: wire.OutPoint{Hash: *tx.Hash()}, BlockHeight: 200,
				PkScript: o.PkScript, Amount: o.Value, IsCoinBase: n == 0}, 200))
		}
		return c
	}
	c := makeEnd()
	require.NoError(t, c.undo(b, spent))
	require.Equal(t, []coin{u}, c.sorted())
	require.Error(t, makeEnd().undo(b, spent[:1]))
	wrong := append([]blockchain.SpentTxOut{}, spent...)
	wrong[1].Amount--
	require.Error(t, makeEnd().undo(b, wrong))
	full := expiryindex.NewMuHash()
	updateFull(full, u, 144, false)
	before := full.Digest()
	counts := usage{rows: 1, scriptBytes: int64(len(u.PkScript))}
	beforeCounts := counts
	forward, err := blockEdits(b, spent, 144, false, full, &counts)
	require.NoError(t, err)
	require.NotEqual(t, before, full.Digest())
	require.EqualValues(t, 2, counts.rows)
	require.EqualValues(t, 2, counts.scriptBytes)
	reverse, err := blockEdits(b, spent, 144, true, full, &counts)
	require.Equal(t, beforeCounts, counts)
	require.NoError(t, err)
	require.Equal(t, before, full.Digest())
	for i, edit := range forward {
		inv := reverse[len(reverse)-1-i]
		require.Equal(t, edit.Row, inv.Row)
		require.NotEqual(t, edit.Remove, inv.Remove)
	}
	_, err = blockEdits(b, spent[:1], 144, false, full, &counts)
	require.Error(t, err)
}

func FuzzSnapshotHeader(f *testing.F) {
	net := &chaincfg.ObtcTestNetParams
	h := header{Magic: [8]byte([]byte(magic)), Proof: proof{Network: net.Net, Genesis: *net.GenesisHash,
		Base: checkpoint{Tip: compact.Tip{Height: 200}, TotalTxns: 200}, End: checkpoint{Tip: compact.Tip{Height: 488}, TotalTxns: 900}}, LocatorSize: 100}
	var b bytes.Buffer
	if err := binary.Write(&b, order, h); err != nil {
		f.Fatal(err)
	}
	f.Add(b.Bytes())
	f.Add([]byte("OBTCPAR1"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		var v header
		if binary.Read(bytes.NewReader(raw), order, &v) != nil {
			return
		}
		if err := v.validate(net, v.Proof.digest()); err != nil {
			return
		}
		if v.Proof.Base.Tip.Height < 100 || v.Proof.End.Tip.Height > maxHeight ||
			v.Proof.End.Tip.Height-v.Proof.Base.Tip.Height != replayBlocks || v.LocatorSize > maxLocator ||
			v.Proof.End.Rows > maxRows || v.Proof.Base.Rows > maxRows {
			t.Error("out of bounds")
		}
	})
}

func TestSnapshotLiveLimits(t *testing.T) {
	limit := usage{tip: compact.Tip{Height: maxHeight, Hash: chainhash.Hash{0x21}}, rows: maxRows, scriptBytes: maxScripts}
	require.NoError(t, limit.check())
	for _, grow := range []func(*usage){
		func(u *usage) { u.tip.Height++ },
		func(u *usage) { u.rows++ },
		func(u *usage) { u.scriptBytes++ },
	} {
		next := limit
		grow(&next)
		require.ErrorIs(t, next.check(), errCapacity)
	}
	require.Error(t, (usage{tip: limit.tip, rows: -1}).check())
	require.Error(t, (usage{tip: limit.tip, scriptBytes: -1}).check())

	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "limits"), chaincfg.ObtcRegTestParams.Net)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	m := mirrorManager{initial: limit}
	other := limit.tip
	other.Hash[0]++
	check := func(prev compact.Tip) error {
		return db.View(func(tx database.Tx) error {
			got, err := m.readUsage(tx, prev)
			if err == nil {
				require.Equal(t, limit, got)
			}
			return err
		})
	}
	// A legacy store has no counters. Only its audited tip can supply them.
	require.NoError(t, check(limit.tip))
	require.Error(t, check(other))
	save := func(raw []byte) error {
		return db.Update(func(tx database.Tx) error { return tx.Metadata().Put(usageKey, raw) })
	}
	data := limit.encode()
	require.NoError(t, save(data))
	require.NoError(t, check(limit.tip))
	require.Error(t, check(other))
	for _, i := range []int{0, 7, len(data) - 1} {
		bad := bytes.Clone(data)
		bad[i] ^= 1
		require.NoError(t, save(bad))
		require.Error(t, check(limit.tip))
	}
	require.NoError(t, save(data[:8]))
	require.Error(t, check(limit.tip))
}
