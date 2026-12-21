// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestZMQNotificationResults(t *testing.T) {
	c := scriptedRPC(t,
		rpcStep{"getzmqnotifications", `[]`, `[]`},
		rpcStep{"getzmqnotifications", `[]`, `[{"type":"pubhashblock","address":"tcp://[::1]:28332","hwm":7}]`},
		rpcStep{"getzmqnotifications", `[]`, `null`},
		rpcStep{"getzmqnotifications", `[]`, `[null]`},
	)
	empty, err := c.GetZmqNotifications()
	require.NoError(t, err)
	require.NotNil(t, empty)
	require.Empty(t, empty)
	got, err := c.GetZmqNotifications()
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "[::1]:28332", got[0].Address.Host)
	require.Equal(t, 7, got[0].HighWaterMark)
	for range 2 {
		got, err = c.GetZmqNotifications()
		require.Error(t, err)
		require.Nil(t, got)
	}
}
