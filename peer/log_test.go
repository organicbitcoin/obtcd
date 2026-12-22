// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package peer

import (
	"fmt"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestInventorySummaries(t *testing.T) {
	hash := chainhash.Hash{0x18}
	for _, test := range []struct {
		typ   wire.InvType
		label string
	}{
		{wire.InvTypeError, "error"},
		{wire.InvTypeBlock, "block"},
		{wire.InvTypeWitnessBlock, "witness block"},
		{wire.InvTypeFilteredBlock, "filtered block"},
		{wire.InvTypeFilteredWitnessBlock, "filtered witness block"},
		{wire.InvTypeTx, "tx"},
		{wire.InvTypeWitnessTx, "witness tx"},
		{wire.InvType(99), "unknown (99)"},
	} {
		t.Run(test.label, func(t *testing.T) {
			list := []*wire.InvVect{wire.NewInvVect(test.typ, &hash)}
			for _, msg := range []wire.Message{
				&wire.MsgInv{InvList: list}, &wire.MsgGetData{InvList: list}, &wire.MsgNotFound{InvList: list},
			} {
				require.Equal(t, test.label+" "+hash.String(), messageSummary(msg), msg.Command())
			}
			require.Equal(t, "size 2", invSummary(append(list, list[0])))
		})
	}
	require.Equal(t, "empty", messageSummary(&wire.MsgInv{}))
}

func TestNodeMessageSummaries(t *testing.T) {
	end, first := chainhash.Hash{12}, chainhash.Hash{9}
	hashes := []*chainhash.Hash{&first, &end}
	header := &wire.BlockHeader{Version: 3, Timestamp: time.Unix(700000000, 0)}
	block := wire.NewMsgBlock(header)
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: first}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(42, []byte{txscript.OP_TRUE}))
	tx.LockTime = 10
	require.NoError(t, block.AddTransaction(tx))
	for _, tc := range []struct {
		message wire.Message
		want    string
	}{
		{&wire.MsgVerAck{}, ""}, {&wire.MsgGetAddr{}, ""}, {&wire.MsgMemPool{}, ""},
		{&wire.MsgPing{}, ""}, {&wire.MsgPong{}, ""},
		{&wire.MsgVersion{UserAgent: "/node/", ProtocolVersion: 70016, LastBlock: 88}, "agent /node/, pver 70016, block 88"},
		{&wire.MsgAddr{AddrList: []*wire.NetAddress{{}, {}}}, "2 addr"},
		{&wire.MsgAddrV2{AddrList: []*wire.NetAddressV2{{}, {}}}, "2 addr"},
		{tx, fmt.Sprintf("hash %s, 1 inputs, 1 outputs, lock height 10", tx.TxHash())},
		{block, fmt.Sprintf("hash %s, ver 3, 1 tx, %s", block.BlockHash(), header.Timestamp)},
		{&wire.MsgGetBlocks{HashStop: end}, "no locator, stop " + end.String()},
		{&wire.MsgGetHeaders{BlockLocatorHashes: hashes, HashStop: end}, fmt.Sprintf("locator %s, stop %s", first, end)},
		{&wire.MsgHeaders{Headers: []*wire.BlockHeader{header}}, "num 1"},
		{&wire.MsgGetCFilters{StartHeight: 8, StopHash: end}, "start_height=8, stop_hash=" + end.String()},
		{&wire.MsgCFilter{BlockHash: first, Data: []byte{1, 2, 3}}, "block_hash=" + first.String() + ", size=3"},
		{&wire.MsgGetCFHeaders{StartHeight: 7, StopHash: end}, "start_height=7, stop_hash=" + end.String()},
		{&wire.MsgCFHeaders{StopHash: end, FilterHashes: hashes}, "stop_hash=" + end.String() + ", num_filter_hashes=2"},
		{&wire.MsgGetCFCheckpt{StopHash: end}, "stop_hash=" + end.String()},
		{&wire.MsgCFCheckpt{StopHash: end, FilterHeaders: hashes}, "stop_hash=" + end.String() + ", num_filter_headers=2"},
		{&wire.MsgReject{Cmd: wire.CmdBlock, Code: wire.RejectDuplicate, Reason: "duplicate block", Hash: first},
			"cmd block, code REJECT_DUPLICATE, reason duplicate block, hash " + first.String()},
	} {
		t.Run(tc.message.Command(), func(t *testing.T) {
			require.Equal(t, tc.want, messageSummary(tc.message))
		})
	}
	const cut = 500_000_000
	require.Equal(t, fmt.Sprintf("height %d", cut-1), formatLockTime(cut-1))
	require.Equal(t, time.Unix(cut, 0).String(), formatLockTime(cut))
	require.Equal(t, "inbound", directionString(true))
	require.Equal(t, "outbound", directionString(false))
	var calls int
	lazy := newLogClosure(func() string { calls++; return messageSummary(tx) })
	require.Zero(t, calls)
	require.Equal(t, messageSummary(tx), lazy.String())
	require.Equal(t, 1, calls)
}
