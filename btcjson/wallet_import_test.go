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

func TestImportScriptPubKeyForms(t *testing.T) {
	var key ScriptPubKey
	require.NoError(t, json.Unmarshal([]byte(`"51"`), &key))
	require.Equal(t, "51", key.Value)
	require.NoError(t, json.Unmarshal([]byte(`{"address":"example","extra":false}`), &key))
	require.Equal(t, ScriptPubKeyAddress{Address: "example"}, key.Value)
	for _, raw := range []string{`{}`, `{"address":null}`, `{"address":""}`, `{"address":1}`, `null`, `[]`, `false`} {
		require.Error(t, json.Unmarshal([]byte(raw), &key), raw)
		require.Equal(t, ScriptPubKeyAddress{Address: "example"}, key.Value)
	}
}

func TestImportTimestampPrecision(t *testing.T) {
	var ts TimestampOrNow
	require.NoError(t, json.Unmarshal([]byte(`"now"`), &ts))
	require.Equal(t, "now", ts.Value)
	for _, n := range []int{0, 1, math.MaxInt - 1, math.MaxInt} {
		raw := []byte(strconv.Itoa(n))
		require.NoError(t, json.Unmarshal(raw, &ts))
		require.Equal(t, n, ts.Value)
		encoded, err := json.Marshal(ts)
		require.NoError(t, err)
		require.Equal(t, raw, encoded)
	}
	for _, input := range []string{`null`, `1.25`, `9223372036854775808`, `"0"`, `"later"`, `false`} {
		require.Error(t, json.Unmarshal([]byte(input), &ts), input)
		require.Equal(t, math.MaxInt, ts.Value)
	}
}

func TestImportDescriptorRange(t *testing.T) {
	var bound DescriptorRange
	for _, tc := range []struct {
		raw  string
		want any
	}{
		{`0`, 0}, {`[0,0]`, []int{0, 0}}, {`[4,17]`, []int{4, 17}},
		{strconv.Itoa(math.MaxInt - 1), math.MaxInt - 1},
		{strconv.Itoa(math.MaxInt), math.MaxInt},
	} {
		require.NoError(t, json.Unmarshal([]byte(tc.raw), &bound))
		require.Equal(t, tc.want, bound.Value)
		encoded, err := json.Marshal(bound)
		require.NoError(t, err)
		require.Equal(t, tc.raw, string(encoded))
	}
	for _, input := range []string{
		`null`, `false`, `"1"`, `-1`, `-0.1`, `1.5`, `9223372036854775808`,
		`[]`, `[0]`, `[0,1,2]`, `[1,null]`, `[null,1]`, `["1",2]`,
		`[1.1,2]`, `[1,2.1]`, `[4,2]`, `[-1,4]`, `[0,9223372036854775808]`,
	} {
		require.Error(t, json.Unmarshal([]byte(input), &bound), input)
		require.Equal(t, math.MaxInt, bound.Value)
	}
}
