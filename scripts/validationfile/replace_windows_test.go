// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package validationfile

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestRetryReplace(t *testing.T) {
	for _, tc := range []struct {
		name            string
		cause           error
		failures, calls int
	}{
		{"concurrent replacement", windows.ERROR_ACCESS_DENIED, 2, 3},
		{"open destination", windows.ERROR_SHARING_VIOLATION, 1, 2},
		{"persistent failure", windows.ERROR_ACCESS_DENIED, 10, 8},
		{"missing parent", windows.ERROR_PATH_NOT_FOUND, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := retryReplace(func() error {
				calls++
				if calls <= tc.failures {
					return &os.LinkError{Op: "rename", Err: tc.cause}
				}
				return nil
			})
			if calls != tc.calls {
				t.Fatalf("made %d attempts, want %d", calls, tc.calls)
			}
			if calls <= tc.failures {
				if !errors.Is(err, tc.cause) {
					t.Fatalf("lost rename error: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}
