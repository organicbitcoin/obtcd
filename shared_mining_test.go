// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package main

import "testing"

func TestSharedContinuousMining(t *testing.T) {
	for _, managed := range []bool{false, true} {
		name := "ordinary"
		if managed {
			name = "shared"
		}
		t.Run(name, func(t *testing.T) {
			withRestartNode(t, sharedArgs(t, managed), func(s *server) { checkContinuousMining(t, s, managed) })
		})
	}
}
