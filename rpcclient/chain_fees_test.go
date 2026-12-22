// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

func TestFeeEstimates(t *testing.T) {
	client := scriptedRPC(t,
		rpcStep{"estimatefee", `[1]`, `0.00000001`},
		rpcStep{"estimatefee", `[6]`, `0`},
		rpcStep{"estimatefee", `[10]`, `-1`},
		rpcStep{"estimatesmartfee", `[2]`, `{"blocks":2,"feerate":0}`},
		rpcStep{"estimatesmartfee", `[7,"ECONOMICAL"]`, `{"blocks":6,"feerate":0.00023}`},
		rpcStep{"estimatesmartfee", `[8,"CONSERVATIVE"]`, `{"errors":["insufficient data"],"blocks":8}`},
	)
	for _, tc := range []struct {
		target int64
		value  float64
	}{{1, 1e-8}, {6, 0}, {10, -1}} {
		value, err := client.EstimateFee(tc.target)
		require.NoError(t, err)
		require.Equal(t, tc.value, value)
	}
	smart, err := client.EstimateSmartFee(2, nil)
	require.NoError(t, err)
	require.NotNil(t, smart.FeeRate)
	require.Zero(t, *smart.FeeRate)
	mode := btcjson.EstimateModeEconomical
	smart, err = client.EstimateSmartFee(7, &mode)
	require.NoError(t, err)
	require.EqualValues(t, 6, smart.Blocks)
	require.Equal(t, 0.00023, *smart.FeeRate)
	mode = btcjson.EstimateModeConservative
	smart, err = client.EstimateSmartFee(8, &mode)
	require.NoError(t, err)
	require.Nil(t, smart.FeeRate)
	require.Equal(t, []string{"insufficient data"}, smart.Errors)
}

func TestIncompleteFeeEstimates(t *testing.T) {
	for _, raw := range []string{`null`, `"0.1"`, `-0.01`, `-2`, `1e500`} {
		fee, err := FutureEstimateFeeResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Equal(t, -1.0, fee)
	}
	for _, raw := range []string{
		`null`, `{}`, `[]`, `{"blocks":5}`, `{"blocks":6,"feerate":null}`, `{"errors":[]}`,
		`{"blocks":-1,"feerate":0}`, `{"blocks":2,"feerate":-0.1}`,
	} {
		got, err := FutureEstimateSmartFeeResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, got)
	}
	failure := errors.New("estimator disabled")
	fee, err := FutureEstimateFeeResult(NewFutureError(failure)).Receive()
	require.ErrorIs(t, err, failure)
	require.Equal(t, -1.0, fee)
	smart, err := FutureEstimateSmartFeeResult(NewFutureError(failure)).Receive()
	require.ErrorIs(t, err, failure)
	require.Nil(t, smart)
}
