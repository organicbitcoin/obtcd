// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package btcjson

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTemplateLimitsKeepIntegers(t *testing.T) {
	var req TemplateRequest
	input := []byte(`{"mode":"template","sigoplimit":9007199254740993,"sizelimit":9223372036854775807}`)
	require.NoError(t, json.Unmarshal(input, &req))
	require.Equal(t, int64(9007199254740993), req.SigOpLimit)
	require.Equal(t, int64(math.MaxInt64), req.SizeLimit)
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	require.Equal(t, input, raw)

	require.NoError(t, json.Unmarshal([]byte(`{"sigoplimit":false,"sizelimit":-1}`), &req))
	require.Equal(t, TemplateRequest{SigOpLimit: false, SizeLimit: int64(-1)}, req)
	require.NoError(t, json.Unmarshal([]byte(`{"sigoplimit":null,"sizelimit":true}`), &req))
	require.Equal(t, TemplateRequest{SizeLimit: true}, req)
}

func TestTemplateInvalidLimitsKeepRequest(t *testing.T) {
	for _, raw := range []string{`{"sigoplimit":1.5}`, `{"sizelimit":9223372036854775808}`,
		`{"sigoplimit":-9223372036854775809}`, `{"mode":"new","sigoplimit":1,"sizelimit":"1"}`,
		`{"rules":["other"],"sizelimit":[]}`} {
		req := TemplateRequest{Mode: "template", Rules: []string{"test"}}
		var jsonErr Error
		require.ErrorAs(t, json.Unmarshal([]byte(raw), &req), &jsonErr, raw)
		require.Equal(t, ErrInvalidType, jsonErr.ErrorCode)
		require.Equal(t, TemplateRequest{Mode: "template", Rules: []string{"test"}}, req)
	}
}

func TestTemplateNullRequest(t *testing.T) {
	var req TemplateRequest
	require.NoError(t, json.Unmarshal([]byte("null"), &req))
	require.Equal(t, TemplateRequest{}, req)
}
