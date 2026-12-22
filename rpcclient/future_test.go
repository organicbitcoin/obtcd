// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFutureMissingResponse(t *testing.T) {
	closed := make(chan *Response)
	close(closed)
	missing := make(chan *Response, 1)
	missing <- nil
	for _, future := range []chan *Response{closed, missing, nil} {
		_, err := FutureGetBlockCountResult(future).Receive()
		require.Error(t, err)
	}
	var uninitialized FutureGetBlockVerboseResult
	_, err := uninitialized.Receive()
	require.ErrorIs(t, err, ErrInvalidParam)
	_, err = ReceiveFuture(nil)
	require.ErrorIs(t, err, ErrInvalidParam)
	want := errors.New("transport failed")
	_, err = ReceiveFuture(NewFutureError(want))
	require.ErrorIs(t, err, want)
	got, err := ReceiveFuture(newNilFutureResult())
	require.NoError(t, err)
	require.Nil(t, got)
	// A buffered reply remains readable even after channel closure.
	buffered := snapshotResult("1")
	close(buffered)
	value, err := FutureGetBlockCountResult(buffered).Receive()
	require.NoError(t, err)
	require.EqualValues(t, 1, value)
	_, err = ReceiveFuture(buffered)
	require.Error(t, err)
}
