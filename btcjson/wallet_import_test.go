// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package btcjson

import (
	"encoding/json"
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
