// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestFilterBatchLifecycle(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db := createIndexersTestDB(t, params)
	idx := NewCfIndex(db, params)
	require.False(t, CfIndexInitialized(db))
	require.NoError(t, db.Update(idx.Create))
	require.True(t, CfIndexInitialized(db))
	_, a := testAddressAndScript(t, params, 1)
	_, b := testAddressAndScript(t, params, 2)
	first := makeTestBlock(chainhash.Hash{}, 10, 0, makeCoinbaseTx(0, a, 100))
	second := makeTestBlock(*first.Hash(), 11, 1, makeCoinbaseTx(1, b, 200))
	f1, h1, header1 := expectedFilterArtifacts(t, first, nil, chainhash.Hash{})
	f2, h2, header2 := expectedFilterArtifacts(t, second, nil, header1)

	const regular = wire.GCSFilterRegular
	connectSecond := func(tx database.Tx) error { return idx.ConnectBlock(tx, second, nil) }
	// Missing parent header. Neither of the earlier writes may survive.
	require.Error(t, db.Update(connectSecond))
	for _, read := range []func(*chainhash.Hash, wire.FilterType) ([]byte, error){
		idx.FilterByBlockHash, idx.FilterHashByBlockHash, idx.FilterHeaderByBlockHash,
	} {
		data, err := read(second.Hash(), regular)
		require.NoError(t, err)
		require.Nil(t, data)
	}
	require.NoError(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, first, nil) }))
	require.NoError(t, db.Update(connectSecond))

	missing := chainhash.Hash{0xab}
	input := []*chainhash.Hash{second.Hash(), &missing, first.Hash(), second.Hash()}
	for _, tc := range []struct {
		name          string
		single        func(*chainhash.Hash, wire.FilterType) ([]byte, error)
		batch         func([]*chainhash.Hash, wire.FilterType) ([][]byte, error)
		first, second []byte
	}{
		{"filter", idx.FilterByBlockHash, idx.FiltersByBlockHashes, f1, f2},
		{"hash", idx.FilterHashByBlockHash, idx.FilterHashesByBlockHashes, h1[:], h2[:]},
		{"header", idx.FilterHeaderByBlockHash, idx.FilterHeadersByBlockHashes, header1[:], header2[:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, kind := range []wire.FilterType{1, 255} {
				_, err := tc.single(first.Hash(), kind)
				require.ErrorContains(t, err, "unsupported filter type")
				_, err = tc.batch(input, kind)
				require.ErrorContains(t, err, "unsupported filter type")
			}
			empty, err := tc.batch(nil, regular)
			require.NoError(t, err)
			require.Empty(t, empty)
			page, err := tc.batch(input, regular)
			require.NoError(t, err)
			want := [][]byte{tc.second, nil, tc.first, tc.second}
			require.Equal(t, want, page)
			// Duplicate hashes must not share result buffers with each
			// other, the database, or later reads.
			page[0][0] ^= 0xff
			require.Equal(t, tc.second, page[3])
			again, err := tc.single(second.Hash(), regular)
			require.NoError(t, err)
			require.Equal(t, tc.second, again)

			require.NoError(t, db.Update(func(tx database.Tx) error { return idx.DisconnectBlock(tx, second, nil) }))
			detached, err := tc.batch(input, regular)
			require.NoError(t, err)
			require.Equal(t, [][]byte{nil, nil, tc.first, nil}, detached)
			require.Equal(t, tc.second, page[3])
			require.NoError(t, db.Update(connectSecond))
			restored, err := tc.batch(input, regular)
			require.NoError(t, err)
			require.Equal(t, want, restored)
		})
	}
}
