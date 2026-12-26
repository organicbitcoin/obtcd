// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"errors"
	"net/http"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStatusCommand(t *testing.T) {
	rpcFlag := "--rpcserver"
	if runtime.GOOS == "windows" {
		rpcFlag = "/rpcserver:"
	}
	for _, tc := range []struct {
		name           string
		args           []string
		code           int
		stdout, stderr string
		serve          bool
	}{
		{"help", []string{"--help"}, 0, rpcFlag, "", false},
		{"version", []string{"--version"}, 0, "obtc-status version " + version(), "", false},
		{"unknown flag", []string{"--not-an-option"}, 2, "", "unknown flag", false},
		{"positional", []string{"ignored"}, 2, "", "argument", false},
		{"bad certificate", []string{"--rpccert=" + filepath.Join(t.TempDir(), "missing")}, 1, "", "unable to read RPC cert", false},
		{"start", []string{"--notls", "--listen=127.0.0.1:0", "--obtcregtest"}, 0, "", "127.0.0.1:29528", true},
		{"listen failure", []string{"--notls", "--listen=127.0.0.1:0"}, 1, "", "listen failed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			called := false
			serve := func(addr string, h http.Handler) error {
				require.Equal(t, "127.0.0.1:0", addr)
				require.NotNil(t, h)
				called = true
				if tc.code != 0 {
					return errors.New("in use")
				}
				return nil
			}
			got := runStatus(tc.args, &out, &errOut, serve)
			require.Equal(t, tc.code, got)
			require.Equal(t, tc.serve, called)
			if tc.stdout == "" {
				require.Empty(t, out.String())
			} else {
				require.Contains(t, out.String(), tc.stdout)
			}
			if tc.stderr == "" {
				require.Empty(t, errOut.String())
			} else {
				require.Contains(t, errOut.String(), tc.stderr)
			}
		})
	}
}
