// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
)

// Benchmark directory lookup and block decoding separately from consensus
// checks. Repeat one block so that only cache size changes between runs.
func BenchmarkOfflineCacheWalk(b *testing.B) {
	for _, count := range []int32{128, 512, 1024} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			net := &chaincfg.ObtcRegTestParams
			cfg := &config{Offline: true, BlockCacheDir: b.TempDir()}
			for h := range count {
				if err := writeCachedBlock(cfg, net, h, net.GenesisHash, net.GenesisBlock); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				tip, err := indexOfflineCache(cfg, net)
				if err != nil || tip != count-1 {
					b.Fatalf("tip=%d, error=%v", tip, err)
				}
				for h := range count {
					if _, _, err := readCachedBlockAtHeight(cfg, net, h); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

func BenchmarkCacheBlockWrite(b *testing.B) {
	net := &chaincfg.ObtcRegTestParams
	cfg := &config{BlockCacheDir: b.TempDir()}
	b.ReportAllocs()
	for b.Loop() {
		if err := writeCachedBlock(cfg, net, 0, net.GenesisHash, net.GenesisBlock); err != nil {
			b.Fatal(err)
		}
	}
}
