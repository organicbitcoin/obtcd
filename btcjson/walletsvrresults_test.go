// Copyright (c) 2020 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package btcjson

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/btcsuite/btcd/txscript"
	"github.com/davecgh/go-spew/spew"
	"github.com/stretchr/testify/require"
)

// TestGetAddressInfoResult ensures that custom unmarshalling of
// GetAddressInfoResult works as intended.
func TestGetAddressInfoResult(t *testing.T) {
	t.Parallel()

	// arbitrary script class to use in tests
	nonStandard, _ := txscript.NewScriptClass("nonstandard")

	tests := []struct {
		name    string
		result  string
		want    GetAddressInfoResult
		wantErr error
	}{
		{
			name:   "GetAddressInfoResult - no ScriptType",
			result: `{}`,
			want:   GetAddressInfoResult{},
		},
		{
			name:   "GetAddressInfoResult - ScriptType",
			result: `{"script":"nonstandard","address":"1abc"}`,
			want: GetAddressInfoResult{
				embeddedAddressInfo: embeddedAddressInfo{
					Address:    "1abc",
					ScriptType: nonStandard,
				},
			},
		},
		{
			name:   "GetAddressInfoResult - embedded ScriptType",
			result: `{"embedded": {"script":"nonstandard","address":"121313"}}`,
			want: GetAddressInfoResult{
				Embedded: &embeddedAddressInfo{
					Address:    "121313",
					ScriptType: nonStandard,
				},
			},
		},
		{
			name:    "GetAddressInfoResult - invalid ScriptType",
			result:  `{"embedded": {"script":"foo","address":"121313"}}`,
			wantErr: txscript.ErrUnsupportedScriptType,
		},
	}

	t.Logf("Running %d tests", len(tests))
	for i, test := range tests {
		var out GetAddressInfoResult
		err := json.Unmarshal([]byte(test.result), &out)
		if !errors.Is(err, test.wantErr) {
			t.Errorf("Test #%d (%s) unexpected error: %v, want: %v", i,
				test.name, err, test.wantErr)
			continue
		}

		if !reflect.DeepEqual(out, test.want) {
			t.Errorf("Test #%d (%s) unexpected unmarshalled data - "+
				"got %v, want %v", i, test.name, spew.Sdump(out),
				spew.Sdump(test.want))
			continue
		}
	}
}

// TestGetWalletInfoResult ensures that custom unmarshalling of
// GetWalletInfoResult works as intended.
func TestGetWalletInfoResult(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		result string
		want   GetWalletInfoResult
	}{
		{
			name:   "GetWalletInfoResult - not scanning",
			result: `{"scanning":false}`,
			want: GetWalletInfoResult{
				Scanning: ScanningOrFalse{Value: false},
			},
		},
		{
			name:   "GetWalletInfoResult - scanning",
			result: `{"scanning":{"duration":10,"progress":1.0}}`,
			want: GetWalletInfoResult{
				Scanning: ScanningOrFalse{
					Value: ScanProgress{Duration: 10, Progress: 1.0},
				},
			},
		},
	}

	t.Logf("Running %d tests", len(tests))
	for i, test := range tests {
		var out GetWalletInfoResult
		err := json.Unmarshal([]byte(test.result), &out)
		if err != nil {
			t.Errorf("Test #%d (%s) unexpected error: %v", i,
				test.name, err)
			continue
		}

		if !reflect.DeepEqual(out, test.want) {
			t.Errorf("Test #%d (%s) unexpected unmarshalled data - "+
				"got %v, want %v", i, test.name, spew.Sdump(out),
				spew.Sdump(test.want))
			continue
		}
	}
}

func TestAddressInfoEmbeddedFields(t *testing.T) {
	var result GetAddressInfoResult
	require.NoError(t, json.Unmarshal([]byte(`{"embedded":{}}`), &result))
	require.Equal(t, &embeddedAddressInfo{}, result.Embedded)

	data := []byte(`{"address":"outer","labels":["label"],"script":"scripthash","embedded":{"script":"nonstandard"}}`)
	require.NoError(t, json.Unmarshal(data, &result))
	require.Equal(t, "outer", result.Address)
	require.Equal(t, []string{"label"}, result.Labels)
	require.NotNil(t, result.ScriptType)
	require.Equal(t, txscript.ScriptHashTy, *result.ScriptType)
	require.NotNil(t, result.Embedded)
	require.NotNil(t, result.Embedded.ScriptType)
	require.Equal(t, txscript.NonStandardTy, *result.Embedded.ScriptType)

	for _, raw := range []string{
		`{"address":"new","script":"unknown"}`,
		`{"address":"new","embedded":{"script":"unknown"}}`,
		`{"address":"new","labels":false}`,
	} {
		var original GetAddressInfoResult
		require.NoError(t, json.Unmarshal(data, &original))
		require.Error(t, json.Unmarshal([]byte(raw), &result))
		require.Equal(t, original, result)
	}
	require.NoError(t, json.Unmarshal([]byte(`{"address":"other","embedded":null}`), &result))
	require.Equal(t, GetAddressInfoResult{embeddedAddressInfo: embeddedAddressInfo{Address: "other"}}, result)
}

func TestWalletScanningVariants(t *testing.T) {
	var state ScanningOrFalse
	for _, tc := range []struct {
		input string
		want  any
	}{
		{`false`, false},
		{`true`, true},
		{`{"duration":0,"progress":0}`, ScanProgress{}},
		{`{"progress":0.5,"duration":2,"extra":1}`, ScanProgress{Duration: 2, Progress: 0.5}},
		{`{"progress":1,"duration":2}`, ScanProgress{Duration: 2, Progress: 1}},
	} {
		require.NoError(t, json.Unmarshal([]byte(tc.input), &state))
		require.Equal(t, tc.want, state.Value)
		raw, err := json.Marshal(state)
		require.NoError(t, err)
		var roundTrip ScanningOrFalse
		require.NoError(t, json.Unmarshal(raw, &roundTrip))
		require.Equal(t, state, roundTrip)
	}
	for _, input := range []string{
		`{}`, `null`, `"false"`, `0`, `[]`,
		`{"duration":1}`, `{"progress":0}`,
		`{"duration":null,"progress":0}`, `{"duration":2,"progress":null}`,
		`{"duration":1,"progress":"0.5"}`, `{"duration":true,"progress":1}`,
		`{"duration":1.5,"progress":0}`, `{"duration":1e25,"progress":0}`,
		`{"duration":-1,"progress":0}`, `{"duration":0,"progress":-1}`, `{"duration":1,"progress":1.01}`,
	} {
		before := state
		require.Error(t, json.Unmarshal([]byte(input), &state), input)
		require.Equal(t, before, state, input)
	}
}

func TestAddressInfoScriptRoundTrip(t *testing.T) {
	for _, raw := range []string{
		`{"address":"plain","ismine":true,"labels":["primary"]}`,
		`{"address":"outer","script":"scripthash","embedded":{"address":"inner","script":"witness_v0_keyhash"}}`,
		`{"address":"outer","embedded":{"script":"nonstandard"}}`,
		`{"script":"witness_unknown","embedded":{}}`,
	} {
		var original, roundTrip GetAddressInfoResult
		require.NoError(t, json.Unmarshal([]byte(raw), &original))
		encoded, err := json.Marshal(original)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(encoded, &roundTrip), string(encoded))
		require.Equal(t, original, roundTrip)
	}

	invalid := txscript.ScriptClass(255)
	for _, info := range []GetAddressInfoResult{
		{embeddedAddressInfo: embeddedAddressInfo{ScriptType: &invalid}},
		{Embedded: &embeddedAddressInfo{ScriptType: &invalid}},
	} {
		_, err := json.Marshal(info)
		require.ErrorIs(t, err, txscript.ErrUnsupportedScriptType)
	}
}
