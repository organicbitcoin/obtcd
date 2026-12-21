// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"math"
	"testing"
)

func TestExplicitHeightBounds(t *testing.T) {
	for _, test := range []struct {
		start, end int32
		fail       bool
	}{
		{0, 0, false},
		{math.MaxInt32, math.MaxInt32, false},
		{0, math.MaxInt32, false},
		{-1, 7, true},
		{7, -1, true},
		{8, 7, true},
	} {
		cfg := &Config{Network: "obtcregtest", RPCUser: "fixture", RPCPass: t.Name(),
			MaxResults: 1, StressIterations: 1, StartSet: true, EndSet: true,
			StartHeight: test.start, EndHeight: test.end}
		if err := validateConfig(cfg); (err != nil) != test.fail {
			t.Errorf("range %d..%d returned %v", test.start, test.end, err)
		}
	}
}

func TestStartOnlyAtHeightLimit(t *testing.T) {
	for _, tc := range []struct{ tip, start, end int32 }{
		{math.MaxInt32, math.MaxInt32 - 1, math.MaxInt32},
		{math.MaxInt32, math.MaxInt32, math.MaxInt32},
		{7, 9, 9},
		{7, 7, 7},
		{2000, 0, 1000},
	} {
		cfg := &Config{StartSet: true, StartHeight: tc.start}
		a, b := resolveRange(&testContext{config: cfg, tipHeight: tc.tip})
		if a != tc.start || b != tc.end {
			t.Errorf("tip %d start %d got %d..%d, want end %d", tc.tip, tc.start, a, b, tc.end)
		}
	}
}

func TestLargeWindowArithmetic(t *testing.T) {
	ctx := &testContext{tipHeight: 250}
	a, b := stressRange(ctx, math.MaxInt32/3+100)
	if a != 0 || b < 25 || b > 49 {
		t.Errorf("wrapped offset %d..%d", a, b)
	}
	a, b = benchmarkWindow(ctx, 1000, math.MaxInt32)
	if a != 0 || b != 1000 {
		t.Errorf("wrapped benchmark %d..%d", a, b)
	}
}
