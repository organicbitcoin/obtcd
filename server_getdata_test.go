// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"strconv"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type getDataDB struct {
	database.DB
	views  int
	onView func(int)
}

func (db *getDataDB) View(func(database.Tx) error) error {
	db.views++
	db.onView(db.views)
	return errors.New("block not available")
}

func getDataPeer(t testing.TB) *serverPeer {
	t.Helper()
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	cfg = &config{DisableBanning: true}
	sp := newServerPeer(&server{quit: make(chan struct{})}, false)
	sp.Peer = peer.NewInboundPeer(&peer.Config{})
	t.Cleanup(sp.Disconnect)
	return sp
}

func TestGetDataStopsReading(t *testing.T) {
	for _, source := range []string{"node", "handler", "socket"} {
		for _, stopAt := range []int{0, 1, 5, 6} {
			t.Run(source+"/"+strconv.Itoa(stopAt), func(t *testing.T) {
				sp := getDataPeer(t)
				stop := func() {
					switch source {
					case "node":
						close(sp.server.quit)
					case "handler":
						close(sp.quit)
					case "socket":
						sp.Disconnect()
					}
				}
				db := &getDataDB{onView: func(n int) {
					if n == stopAt {
						stop()
					}
				}}
				sp.server.db = db
				batch := wire.NewMsgGetData()
				for i := range 11 {
					require.NoError(t, batch.AddInvVect(wire.NewInvVect(wire.InvTypeBlock, &chainhash.Hash{byte(i)})))
				}
				if stopAt == 0 {
					stop()
				}
				sp.OnGetData(sp.Peer, batch)
				require.Equal(t, stopAt, db.views)
			})
		}
	}
}

// Exercise the five-item completion window on either side of two
// boundaries. Missing inventory is reported once, in request order.
func TestGetDataCompletionBatches(t *testing.T) {
	s, tx, _ := inventoryServer(t)
	c := connectResponsePeer(t, s)
	for _, size := range []int{1, 4, 5, 6, 9, 10, 11} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			req := wire.NewMsgGetData()
			var missing []*wire.InvVect
			var sent int
			for i := range size {
				var iv *wire.InvVect
				switch i % 3 {
				case 0:
					iv = wire.NewInvVect(wire.InvTypeTx, &chainhash.Hash{byte(i + 1)})
					missing = append(missing, iv)
				case 1:
					iv = wire.NewInvVect(wire.InvTypeWitnessTx, tx.Tx.Hash())
					sent++
				case 2:
					// No response is sent without a loaded filter.
					iv = wire.NewInvVect(wire.InvTypeFilteredBlock, &chainhash.Hash{})
				}
				require.NoError(t, req.AddInvVect(iv))
			}
			got := c.exchange(t, req)
			require.Len(t, got, sent+1)
			for _, reply := range got[:sent] {
				require.Equal(t, *tx.Tx.Hash(), reply.(*wire.MsgTx).TxHash())
			}
			require.Equal(t, missing, got[sent].(*wire.MsgNotFound).InvList)
		})
	}
}

func BenchmarkGetDataCompletion(b *testing.B) {
	for _, size := range []int{1, 5, 1000} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			sp := getDataPeer(b)
			batch := wire.NewMsgGetData()
			for i := range size {
				require.NoError(b, batch.AddInvVect(wire.NewInvVect(wire.InvTypeFilteredBlock, &chainhash.Hash{byte(i)})))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				sp.OnGetData(sp.Peer, batch)
			}
		})
	}
}
