// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/internal/testsnapshot"
	"github.com/stretchr/testify/require"
)

func snapshotGzip(t *testing.T, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, err := w.Write(plain)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

// Give every changed archive a matching outer length and hash. A forged
// transport receipt alone must not rewrite a separately pinned state.
func TestSnapshotDamagedArchives(t *testing.T) {
	ctx := context.Background()
	net := &chaincfg.ObtcRegTestParams
	const end = 455
	const base = end - 288
	var source string
	var first, early, last []byte
	withRestartNode(t, snapshotArgs(t), func(s *server) {
		source = blockDbPath(cfg.DbType)
		generateRestartBlocks(t, s, end)
		raw := func(h int32) []byte {
			b, err := s.chain.BlockByHeight(h)
			require.NoError(t, err)
			raw, err := b.Bytes()
			require.NoError(t, err)
			return bytes.Clone(raw)
		}
		early, first, last = raw(12), raw(base), raw(end)
	})
	path := filepath.Join(t.TempDir(), "valid.obs")
	r, err := testsnapshot.Pack(ctx, source, path, net, end)
	require.NoError(t, err)
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	z, err := gzip.NewReader(bytes.NewReader(original))
	require.NoError(t, err)
	plain, err := io.ReadAll(z)
	require.NoError(t, z.Close())
	require.NoError(t, err)
	body := bytes.Index(plain, first)
	require.Positive(t, body)
	journal := body + len(first)
	require.Positive(t, binary.BigEndian.Uint32(plain[journal:]))
	header := bytes.Index(plain, early[:80])
	footer := bytes.Index(plain, []byte("OBTCLOC1"))
	tail := bytes.Index(plain, last)
	require.Positive(t, header)
	require.Greater(t, footer, journal)
	require.Greater(t, tail, footer)

	check := func(t *testing.T, changed []byte, state string, p *chaincfg.Params) {
		t.Helper()
		root := t.TempDir()
		tmp := filepath.Join(root, "input")
		require.NoError(t, os.WriteFile(tmp, changed, 0600))
		pin, err := testsnapshot.ParsePin(fmt.Sprintf("%d:%x:%s", len(changed), sha256.Sum256(changed), state))
		require.NoError(t, err)
		dst := filepath.Join(root, "blocks_ffldb")
		db, _, err := testsnapshot.Open(ctx, dst, p, tmp, pin)
		if db != nil {
			require.NoError(t, db.Close())
		}
		require.Error(t, err)
		require.NoDirExists(t, dst)
		files, err := os.ReadDir(root)
		require.NoError(t, err)
		require.Len(t, files, 1)
		require.Equal(t, "input", files[0].Name())
		saved, err := os.ReadFile(tmp)
		require.NoError(t, err)
		require.Equal(t, sha256.Sum256(changed), sha256.Sum256(saved))
	}
	for name, i := range map[string]int{
		"magic": 0, "header-link": header + 4, "first-body": body + len(first) - 1,
		"spend-count": journal + 3, "undo-amount": journal + 15, "locator": footer - 1,
		"link-in-replay": tail + 4, "last-tx": len(plain) - 1,
	} {
		t.Run(name, func(t *testing.T) {
			changed := bytes.Clone(plain)
			changed[i] ^= 1
			check(t, snapshotGzip(t, changed), r.State, net)
		})
	}
	crc := bytes.Clone(original)
	crc[len(crc)-8] ^= 0x40
	for name, data := range map[string][]byte{
		"extra-member":       append(bytes.Clone(original), snapshotGzip(t, []byte("trailing"))...),
		"trailing":           append(bytes.Clone(original), 0),
		"trailing-in-member": snapshotGzip(t, append(bytes.Clone(plain), 0)),
		"truncated":          original[:len(original)-2], "missing-successor": snapshotGzip(t, plain[:tail-4]),
		"bad-crc": crc,
	} {
		t.Run(name, func(t *testing.T) { check(t, data, r.State, net) })
	}
	check(t, original, fmt.Sprintf("%x", sha256.Sum256([]byte("other state"))), net)
	check(t, original, r.State, &chaincfg.ObtcTestNetParams)
	check(t, original, r.State, &chaincfg.ObtcMainNetParams)
	// An unauthenticated mode, a forbidden network and maintenance flags
	// must all fail before creating a database or launching a server.
	opts := SnapshotOptions{SnapshotPin: r.Pin, SnapshotSource: path}
	template := config{SnapshotOptions: opts, DataDir: t.TempDir(), Prune: 1536, ExpiryIndex: true, NoCFilters: true, DbType: "ffldb"}
	_, err = template.snapshotSettings(&mainNetParams)
	require.Error(t, err)
	for _, change := range []func(*config){
		func(c *config) { c.Prune = 0 }, func(c *config) { c.Generate = true },
		func(c *config) { c.ReindexExpiry = true }, func(c *config) { c.NoCFilters = false },
		func(c *config) { c.DropTxIndex = true }, func(c *config) { c.TxIndex = true },
		func(c *config) { c.AddrIndex = true }, func(c *config) { c.ExpiryIndex = false },
		func(c *config) { c.SnapshotPin = "" }, func(c *config) { c.SnapshotSource = "" },
	} {
		c := template
		change(&c)
		_, err := c.snapshotSettings(&obtcRegTestParams)
		require.Error(t, err)
	}
	pin, err := testsnapshot.ParsePin(r.Pin)
	require.NoError(t, err)
	got, err := testsnapshot.Verify(ctx, net, path, pin)
	require.NoError(t, err)
	require.Equal(t, r, got)
}
