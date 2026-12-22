// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// A client can retry a database failure. An absent block is a different
// result, even if opening the read transaction itself failed.
func TestGetBlockStorageErrors(t *testing.T) {
	s, db := newRescanViewRPC(t, 2)
	tip := s.cfg.Chain.BestSnapshot().Hash
	missing := database.Error{ErrorCode: database.ErrBlockNotFound, Description: "no row"}
	failed := errors.New("temporary block read error")
	for _, v := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(v), func(t *testing.T) {
			cmd := btcjson.NewGetBlockCmd(tip.String(), &v)
			expected, err := handleGetBlock(s, cmd, nil)
			require.NoError(t, err)
			require.NotNil(t, expected)
			for _, tc := range []struct {
				name    string
				failure error
				code    btcjson.RPCErrorCode
			}{
				{"open", failed, btcjson.ErrRPCDatabase},
				{"corruption", database.Error{ErrorCode: database.ErrCorruption}, btcjson.ErrRPCDatabase},
				{"incomplete", errors.Join(missing, failed), btcjson.ErrRPCDatabase},
				{"wrapped", fmt.Errorf("fetch: %w", missing), btcjson.ErrRPCBlockNotFound},
				{"pointer", &missing, btcjson.ErrRPCBlockNotFound},
			} {
				t.Run(tc.name, func(t *testing.T) {
					db.fail = tc.failure
					got, err := handleGetBlock(s, cmd, nil)
					require.Nil(t, got)
					requireQueryCode(t, err, tc.code)
					require.Nil(t, db.fail)
					got, err = handleGetBlock(s, cmd, nil)
					require.NoError(t, err)
					require.Equal(t, expected, got)
				})
			}
			s.cfg.DB = failedFilterView{db}
			got, err := handleGetBlock(s, cmd, nil)
			s.cfg.DB = db
			require.Nil(t, got)
			requireQueryCode(t, err, btcjson.ErrRPCDatabase)
			_, err = handleGetBlock(s, btcjson.NewGetBlockCmd((chainhash.Hash{0xab}).String(), &v), nil)
			requireQueryCode(t, err, btcjson.ErrRPCBlockNotFound)
		})
	}
}

func TestGetTxOutStorageErrors(t *testing.T) {
	s, db := newRescanViewRPC(t, 2)
	first, err := s.cfg.Chain.BlockByHeight(1)
	require.NoError(t, err)
	op := first.Transactions()[0].Hash()
	noPool := false
	for _, vout := range []uint32{0, 1} {
		t.Run(fmt.Sprint(vout), func(t *testing.T) {
			cmd := btcjson.NewGetTxOutCmd(op.String(), vout, &noPool)
			want, err := handleGetTxOut(s, cmd, nil)
			require.NoError(t, err)
			if vout == 0 {
				require.NotNil(t, want)
			} else {
				require.Nil(t, want)
			}
			require.NoError(t, s.cfg.Chain.FlushUtxoCache(blockchain.FlushRequired))
			for _, failure := range []error{errors.New("temporary read failure"), database.Error{ErrorCode: database.ErrCorruption}} {
				db.fail = failure
				got, err := handleGetTxOut(s, cmd, nil)
				require.Nil(t, db.fail)
				require.Nil(t, got)
				requireQueryCode(t, err, btcjson.ErrRPCDatabase)
			}
			got, err := handleGetTxOut(s, cmd, nil)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}
