// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package errutil

import (
	"errors"
	"fmt"
	"testing"
)

type resultWithCause struct{ error }

func (r resultWithCause) Unwrap() error { return r.error }

func TestSingleCause(t *testing.T) {
	rule := errors.New("already present")
	stopped := errors.New("interrupted")
	for _, test := range []struct {
		err    error
		single bool
	}{
		{nil, false},
		{rule, true},
		{resultWithCause{}, true},
		{fmt.Errorf("read: %w", rule), true},
		{errors.Join(rule, nil), true},
		{errors.Join(rule, stopped), false},
		{fmt.Errorf("read: %w", errors.Join(stopped, rule)), false},
		{errors.Join(errors.Join(rule, stopped)), false},
		{fmt.Errorf("%w and %w", rule, stopped), false},
	} {
		if got := SingleCause(test.err); got != test.single {
			t.Errorf("SingleCause(%v) = %t, want %t", test.err, got, test.single)
		}
	}
}
