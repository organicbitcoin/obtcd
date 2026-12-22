// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"strings"
	"testing"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestNodeConfigUserAgent(t *testing.T) {
	overhead := len(wire.DefaultUserAgent + userAgentName + ":" + userAgentVersion + "()/")
	budget := wire.MaxUserAgentLen - overhead
	for _, tc := range []struct {
		name     string
		comments []string
		valid    bool
	}{
		{"default", nil, true},
		{"exact", []string{strings.Repeat("x", budget)}, true},
		{"over", []string{strings.Repeat("x", budget+1)}, false},
		{"separator", []string{"a", strings.Repeat("x", budget-3)}, true},
		{"separator over", []string{"a", strings.Repeat("x", budget-2)}, false},
		{"multibyte", []string{strings.Repeat("中", budget/3+1)}, false},
		{"reserved", []string{"node/1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var args []string
			for _, comment := range tc.comments {
				args = append(args, "--uacomment="+comment)
			}
			c, _, err := startupConfig(t, "", args...)
			if !tc.valid {
				require.ErrorContains(t, err, "user agent")
				require.Nil(t, c)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.comments, c.UserAgentComments)
		})
	}
}

func TestNodeConfigUserAgentFile(t *testing.T) {
	overhead := len(wire.DefaultUserAgent + userAgentName + ":" + userAgentVersion + "()/")
	comment := strings.Repeat("x", wire.MaxUserAgentLen-overhead)
	c, _, err := startupConfig(t, "uacomment="+comment+"\n")
	require.NoError(t, err)
	require.Equal(t, []string{comment}, c.UserAgentComments)
	c, _, err = startupConfig(t, "uacomment="+comment+"y\n")
	require.ErrorContains(t, err, "user agent")
	require.Nil(t, c)
}
