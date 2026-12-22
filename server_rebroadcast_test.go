// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRebroadcastDelay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input []byte
		want  time.Duration
	}{
		{"earliest", []byte{0, 0}, time.Second},
		{"latest", []byte{7, 7}, 30 * time.Minute},
		{"empty", nil, 5 * time.Minute},
		{"short read", []byte{1}, 5 * time.Minute},
		{"out of range then EOF", []byte{7, 8}, 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, rebroadcastDelay(bytes.NewReader(tc.input)))
		})
	}
}
