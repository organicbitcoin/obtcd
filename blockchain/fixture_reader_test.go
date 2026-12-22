// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestBlockFixtureReader(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("testdata", 0700))
	_, err := loadBlocks("absent.dat")
	require.Error(t, err)
	var raw bytes.Buffer
	require.NoError(t, chaincfg.MainNetParams.GenesisBlock.Serialize(&raw))
	record := func(network wire.BitcoinNet, size int, data []byte) []byte {
		dst := binary.LittleEndian.AppendUint32(nil, uint32(network))
		dst = binary.LittleEndian.AppendUint32(dst, uint32(size))
		return append(dst, data...)
	}
	block := record(wire.MainNet, raw.Len(), raw.Bytes())
	wrong := record(wire.TestNet, raw.Len(), raw.Bytes())
	padded := append(bytes.Clone(raw.Bytes()), 0)
	for _, tc := range []struct {
		name string
		data []byte
		want int
	}{
		{"complete", block, 1},
		{"pair", bytes.Repeat(block, 2), 2},
		{"zero padding", append(bytes.Clone(block), make([]byte, 65537)...), 1},
		{"record after padding", append(append(bytes.Clone(block), make([]byte, 65537)...), block...), 0},
		{"short network", block[:2], 0},
		{"missing length", block[:4], 0},
		{"short length", block[:7], 0},
		{"oversized", record(wire.MainNet, wire.MaxBlockPayload+1, nil), 0},
		{"wrong network", wrong, 0},
		{"wrong second network", append(bytes.Clone(block), wrong...), 0},
		{"truncated zero byte", block[:len(block)-1], 0},
		{"truncated second record", bytes.Repeat(block, 2)[:len(block)*2-1], 0},
		{"trailing byte", record(wire.MainNet, len(padded), padded), 0},
		{"invalid body", record(wire.MainNet, 3, []byte{1, 2, 3}), 0},
		{"empty body", record(wire.MainNet, 0, nil), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const name = "fixture.dat"
			require.NoError(t, os.WriteFile(filepath.Join("testdata", name), tc.data, 0600))
			blocks, err := loadBlocks(name)
			if tc.want == 0 {
				require.Error(t, err)
				require.Empty(t, blocks)
				return
			}
			require.NoError(t, err)
			require.Len(t, blocks, tc.want)
			for _, b := range blocks {
				require.Equal(t, chaincfg.MainNetParams.GenesisHash, b.Hash())
			}
		})
	}
}
