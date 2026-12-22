// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build !windows && !plan9

package limits

import (
	"errors"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// Use in-memory limits to avoid changing the test process or its children.
func TestSetFileLimit(t *testing.T) {
	readErr := errors.New("read error")
	raiseErr := errors.New("raise error")
	minErr := errors.New("minimum unavailable")
	for _, tc := range []struct {
		name    string
		limit   syscall.Rlimit
		getErr  error
		setErrs []error
		want    []int
		err     error
	}{
		{name: "read failed", getErr: readErr, err: readErr},
		{name: "above target", limit: syscall.Rlimit{Cur: 4096, Max: 8192}},
		{name: "at target", limit: syscall.Rlimit{Cur: 2048, Max: 8192}},
		{name: "at hard limit", limit: syscall.Rlimit{Cur: 1536, Max: 1536}},
		{name: "at minimum and maximum", limit: syscall.Rlimit{Cur: 1024, Max: 1024}},
		{name: "raise to target", limit: syscall.Rlimit{Cur: 256, Max: 4096}, want: []int{2048}},
		{name: "cap at hard limit", limit: syscall.Rlimit{Cur: 512, Max: 1700}, want: []int{1700}},
		{name: "minimum only", limit: syscall.Rlimit{Cur: 512, Max: 1024}, want: []int{1024}},
		{name: "minimum failed", limit: syscall.Rlimit{Cur: 512, Max: 1024}, setErrs: []error{minErr}, want: []int{1024}, err: minErr},
		{name: "fallback", limit: syscall.Rlimit{Cur: 512, Max: 4096}, setErrs: []error{raiseErr}, want: []int{2048, 1024}},
		{name: "failed both", limit: syscall.Rlimit{Cur: 512, Max: 1792}, setErrs: []error{raiseErr, minErr}, want: []int{1792, 1024}, err: minErr},
		{name: "minimum available", limit: syscall.Rlimit{Cur: 1024, Max: 4096}, setErrs: []error{raiseErr}, want: []int{2048}},
		{name: "keep working limit", limit: syscall.Rlimit{Cur: 1536, Max: 4096}, setErrs: []error{raiseErr}, want: []int{2048}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts []int
			reads := 0
			err := setFileLimit(func(resource int, r *syscall.Rlimit) error {
				reads++
				require.Equal(t, syscall.RLIMIT_NOFILE, resource)
				*r = tc.limit
				return tc.getErr
			}, func(resource int, r *syscall.Rlimit) error {
				require.Equal(t, syscall.RLIMIT_NOFILE, resource)
				require.EqualValues(t, tc.limit.Max, r.Max)
				attempts = append(attempts, int(r.Cur))
				if len(attempts) <= len(tc.setErrs) {
					return tc.setErrs[len(attempts)-1]
				}
				return nil
			})
			require.Equal(t, 1, reads)
			require.Equal(t, tc.want, attempts)
			require.ErrorIs(t, err, tc.err)
		})
	}
	t.Run("insufficient hard limit", func(t *testing.T) {
		err := setFileLimit(func(_ int, r *syscall.Rlimit) error {
			r.Cur, r.Max = 128, 1023
			return nil
		}, nil)
		require.ErrorContains(t, err, "at least 1024 file descriptors")
	})
}
