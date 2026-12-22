// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestNotificationMissingInputs(t *testing.T) {
	// No network is needed for validation, and no partial registration
	// should be sent to a client that never connected.
	c := &Client{config: &ConnConfig{}, ntfnHandlers: &NotificationHandlers{}}
	ops := []*wire.OutPoint{{Index: 1}, nil}
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"spent", func() error { return c.NotifySpent(ops) }},
		{"rescan", func() error { return c.Rescan(nil, nil, ops) }},
		{"bounded", func() error { return c.RescanEndHeight(nil, nil, ops, nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) { require.ErrorIs(t, tc.call(), ErrInvalidParam) })
	}
	for i, missing := range []btcutil.Address{nil, (*btcutil.AddressPubKeyHash)(nil)} {
		addrs := []btcutil.Address{rpcAddress(t), missing}
		t.Run(fmt.Sprintf("address %d", i), func(t *testing.T) {
			require.ErrorIs(t, c.NotifyReceived(addrs), ErrInvalidParam)
			require.ErrorIs(t, c.Rescan(nil, addrs, nil), ErrInvalidParam)
			require.ErrorIs(t, c.RescanEndHeight(nil, addrs, nil, nil), ErrInvalidParam)
			require.ErrorIs(t, c.LoadTxFilter(true, addrs, nil), ErrInvalidParam)
		})
	}
}

func TestNotificationTransport(t *testing.T) {
	for _, http := range []bool{false, true} {
		c := &Client{config: &ConnConfig{HTTPPostMode: http}}
		for _, err := range []error{
			c.NotifyBlocks(), c.NotifyNewTransactions(false), c.NotifySpent(nil),
			c.NotifyReceived(nil), c.Rescan(nil, nil, nil), c.RescanEndHeight(nil, nil, nil, nil),
		} {
			if http {
				require.ErrorIs(t, err, ErrWebsocketsRequired)
			} else {
				require.NoError(t, err, "legacy calls without handlers are no-ops")
			}
		}
		if http {
			require.ErrorIs(t, c.LoadTxFilter(true, nil, nil), ErrWebsocketsRequired)
		}
	}
}

func TestNotificationRequestEncoding(t *testing.T) {
	c, accept := wsClient(t, false, &NotificationHandlers{})
	peer := accept()
	verify := func(method, params string, future chan *Response) {
		t.Helper()
		req := peer.read(method)
		require.JSONEq(t, params, replyJSON(t, req.Params))
		peer.reply(req, "null")
		_, err := ReceiveFuture(future)
		require.NoError(t, err)
	}
	first, last := chainhash.Hash{1}, chainhash.Hash{2}
	addr := rpcAddress(t)
	addrs := []btcutil.Address{addr}
	op := wire.OutPoint{Hash: first, Index: 2}
	ops := []*wire.OutPoint{&op}
	addresses := fmt.Sprintf(`[%q]`, addr.String())
	spends := fmt.Sprintf(`[{"hash":%q,"index":2}]`, first.String())
	verify("notifyspent", "["+spends+"]", c.NotifySpentAsync(ops))
	verify("notifyreceived", "["+addresses+"]", c.NotifyReceivedAsync(addrs))
	verify("rescan", `["",[],[]]`, c.RescanAsync(nil, nil, nil))
	verify("rescan", fmt.Sprintf(`[%q,%s,%s,%q]`, first.String(), addresses, spends, last.String()),
		c.RescanEndBlockAsync(&first, addrs, ops, &last))
	verify("rescan", `["",[],[],""]`, c.RescanEndBlockAsync(nil, nil, nil, nil))
	verify("loadtxfilter", fmt.Sprintf(`[true,[%q],%s]`, addr.EncodeAddress(), spends),
		c.LoadTxFilterAsync(true, addrs, []wire.OutPoint{op}))
}
