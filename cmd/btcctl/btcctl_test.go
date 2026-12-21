// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

func TestRunCommand(t *testing.T) {
	for _, tc := range []struct {
		method string
		result string
		output string
	}{
		{"getreapplan", `{"picked":2}`, "{\n  \"picked\": 2\n}\n"},
		{"getrawmempool", `["tx1","tx2"]`, "[\n  \"tx1\",\n  \"tx2\"\n]\n"},
		{"getblockcount", "145", "145\n"},
		{"getbestblockhash", `"abc"`, "abc\n"},
		{"help", `"null"`, "null\n"},
		{"ping", "null", ""},
	} {
		t.Run(tc.method, func(t *testing.T) {
			cfg, requests := rpcFixture(t, 200, `{"id":1,"result":`+tc.result+`}`)
			var out, diagnostics bytes.Buffer
			code := runCommand(cfg, []string{tc.method}, strings.NewReader(""), &out, &diagnostics)
			require.Zero(t, code, diagnostics.String())
			require.Empty(t, diagnostics.String())
			require.Equal(t, tc.output, out.String())
			require.Len(t, requests, 1)
			require.JSONEq(t, `{"jsonrpc":"1.0","id":1,"method":"`+tc.method+`","params":[]}`, <-requests)
		})
	}
}

func TestRunCommandStdin(t *testing.T) {
	cfg, requests := rpcFixture(t, 200, `{"id":1,"result":{"expiring_utxos":[]}}`)
	cursor := strings.Repeat("a", 64) + ":7"
	args := []string{"listexpiring", "-", "150", "20", "-", "-"}
	// Mix CRLF, LF and an unterminated final line.
	in := strings.NewReader("145\r\n" + cursor + "\n1000")
	var out, diagnostics bytes.Buffer
	code := runCommand(cfg, args, in, &out, &diagnostics)
	require.Zero(t, code, diagnostics.String())
	require.Empty(t, diagnostics.String())
	require.JSONEq(t, `{"expiring_utxos":[]}`, out.String())
	require.Len(t, requests, 1)
	require.JSONEq(t, `{"jsonrpc":"1.0","id":1,"method":"listexpiring","params":[145,150,20,"`+cursor+`",1000]}`, <-requests)
}

func TestRunCommandRejectsInvalidInput(t *testing.T) {
	for _, tc := range []struct {
		args []string
		in   io.Reader
		want string
	}{
		{nil, nil, "No command specified"},
		{[]string{"unknownrpc"}, nil, "Unrecognized command"},
		{[]string{"notifyblocks"}, nil, "websockets"},
		{[]string{"getblockhash", "abc"}, nil, "Usage:"},
		{[]string{"getblockhash"}, nil, "Usage:"},
		{[]string{"listexpiring", "-", "-"}, strings.NewReader("145\n"), "Not enough lines"},
		{[]string{"submitblock", "-"}, iotest.ErrReader(errors.New("stdin failed")), "stdin failed"},
	} {
		t.Run(strings.Join(tc.args, "_"), func(t *testing.T) {
			var out, diagnostics bytes.Buffer
			code := runCommand(nil, tc.args, tc.in, &out, &diagnostics)
			require.Equal(t, 1, code)
			require.Empty(t, out.String())
			require.Contains(t, diagnostics.String(), tc.want)
		})
	}
}

type failedOutput struct{}

func (failedOutput) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestRunCommandErrors(t *testing.T) {
	for _, tc := range []struct {
		name, reply, want string
	}{
		{"missing", `{"id":1}`, "missing result"},
		{"wrong id", `{"id":2,"result":145}`, "response id"},
		{"rpc error", `{"id":1,"error":{"code":-8,"message":"invalid height"}}`, "invalid height"},
		{"output", `{"id":1,"result":145}`, "Failed to write result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := rpcFixture(t, 200, tc.reply)
			var out, diagnostics bytes.Buffer
			var w io.Writer = &out
			if tc.name == "output" {
				w = failedOutput{}
			}
			code := runCommand(cfg, []string{"getblockcount"}, nil, w, &diagnostics)
			require.Equal(t, 1, code)
			require.Empty(t, out.String())
			require.Contains(t, diagnostics.String(), tc.want)
		})
	}
}
