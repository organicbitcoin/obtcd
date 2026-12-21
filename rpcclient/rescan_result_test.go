// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRescanBlockReplies(t *testing.T) {
	_, err := scriptedRPC(t).RescanBlocks(nil)
	require.ErrorIs(t, err, ErrWebsocketsRequired)
	empty, err := FutureRescanBlocksResult(snapshotResult(`[]`)).Receive()
	require.NoError(t, err)
	require.NotNil(t, empty)
	require.Empty(t, empty)
	id := strings.Repeat("45", 32)
	legacy, err := rpcTransactionHex(rpcTransaction(false))
	require.NoError(t, err)
	witness, err := rpcTransactionHex(rpcTransaction(true))
	require.NoError(t, err)
	row := fmt.Sprintf(`{"hash":%q,"transactions":[%q,%q]}`, id, legacy, witness)
	blocks, err := FutureRescanBlocksResult(snapshotResult("[" + row + "]")).Receive()
	require.NoError(t, err)
	require.Len(t, blocks, 1)
	require.Equal(t, id, blocks[0].Hash)
	require.Equal(t, []string{legacy, witness}, blocks[0].Transactions)
	for _, bad := range []string{
		`null`, `{}`, fmt.Sprintf(`{"hash":"aa","transactions":[%q]}`, legacy),
		fmt.Sprintf(`{"hash":%q,"transactions":[]}`, id),
		fmt.Sprintf(`{"hash":%q,"transactions":[null]}`, id),
		fmt.Sprintf(`{"hash":%q,"transactions":["zz"]}`, id),
		fmt.Sprintf(`{"hash":%q,"transactions":[%q,%q]}`, id, legacy, witness+"00"),
	} {
		mixed := "[" + row + "," + bad + "]"
		blocks, err := FutureRescanBlocksResult(snapshotResult(mixed)).Receive()
		require.Error(t, err, bad)
		require.Nil(t, blocks)
	}
}
