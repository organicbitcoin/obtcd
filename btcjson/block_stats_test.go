// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package btcjson

import (
	"encoding/json"
	"math"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHashOrHeightIntegerPrecision(t *testing.T) {
	var selector HashOrHeight
	require.NoError(t, json.Unmarshal([]byte(`"deadbeef"`), &selector))
	require.Equal(t, "deadbeef", selector.Value)
	for _, n := range []int{0, math.MaxInt - 1, math.MaxInt} {
		raw := []byte(strconv.Itoa(n))
		require.NoError(t, json.Unmarshal(raw, &selector))
		require.Equal(t, n, selector.Value)
		encoded, err := json.Marshal(selector)
		require.NoError(t, err)
		require.Equal(t, raw, encoded)
	}
	for _, input := range []string{`null`, `true`, `1.25`, `9223372036854775808`, `{}`, `[]`} {
		require.Error(t, json.Unmarshal([]byte(input), &selector))
		require.Equal(t, math.MaxInt, selector.Value)
	}
}
