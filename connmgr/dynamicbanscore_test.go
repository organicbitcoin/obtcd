// Copyright (c) 2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package connmgr

import (
	"math"
	"testing"
	"time"
)

// TestDynamicBanScoreDecay tests the exponential decay implemented in
// DynamicBanScore.
func TestDynamicBanScoreDecay(t *testing.T) {
	var bs DynamicBanScore
	base := time.Now()

	r := bs.increase(100, 50, base)
	if r != 150 {
		t.Errorf("Unexpected result %d after ban score increase.", r)
	}

	r = bs.int(base.Add(time.Minute))
	if r != 125 {
		t.Errorf("Halflife check failed - %d instead of 125", r)
	}

	r = bs.int(base.Add(7 * time.Minute))
	if r != 100 {
		t.Errorf("Decay after 7m - %d instead of 100", r)
	}
}

// TestDynamicBanScoreLifetime tests that DynamicBanScore properly yields zero
// once the maximum age is reached.
func TestDynamicBanScoreLifetime(t *testing.T) {
	var bs DynamicBanScore
	base := time.Now()

	r := bs.increase(0, math.MaxUint32, base)
	if r != math.MaxUint32 {
		t.Fatalf("initial score = %d, want MaxUint32", r)
	}
	r = bs.int(base.Add(Lifetime * time.Second))
	if r != 3 { // 3, not 4 due to precision loss and truncating 3.999...
		t.Errorf("Pre max age check with MaxUint32 failed - %d", r)
	}
	r = bs.int(base.Add((Lifetime + 1) * time.Second))
	if r != 0 {
		t.Errorf("Zero after max age check failed - %d instead of 0", r)
	}
}

// TestDynamicBanScore tests exported functions of DynamicBanScore. Exponential
// decay or other time based behavior is tested by other functions.
func TestDynamicBanScoreReset(t *testing.T) {
	var bs DynamicBanScore
	if bs.Int() != 0 {
		t.Errorf("Initial state is not zero.")
	}
	bs.Increase(100, 0)
	r := bs.Int()
	if r != 100 {
		t.Errorf("Unexpected result %d after ban score increase.", r)
	}
	bs.Reset()
	if bs.Int() != 0 {
		t.Errorf("Failed to reset ban score.")
	}
}

// TestDynamicBanScoreString
func TestDynamicBanScoreString(t *testing.T) {
	var bs DynamicBanScore
	base := time.Now()

	r := bs.increase(100, 50, base)
	if r != 150 {
		t.Errorf("Unexpected result %d after ban score increase.", r)
	}
	t.Log(bs.String())
}

// Mutating only the persistent score must not restore an expired
// transient component or move the age of the last transient event.
func TestDynamicBanScorePersistentOnly(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	for _, tc := range []struct {
		name string
		dt   time.Duration
		want uint32
	}{
		{"same second", 0, 95},
		{"half life", time.Minute, 55},
		{"two half lives", 2 * time.Minute, 35},
		{"expired", (Lifetime + 1) * time.Second, 15},
		{"earlier clock", -time.Second, 15},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s DynamicBanScore
			s.increase(10, 80, base)
			when := base.Add(tc.dt)
			got := s.increase(5, 0, when)
			if got != tc.want || s.int(when) != got || s.increase(0, 0, when) != got {
				t.Fatalf("increase=%d read=%d want=%d", got, s.int(when), tc.want)
			}
			if s.lastUnix != base.Unix() {
				t.Fatal("persistent update changed the last transient timestamp")
			}
		})
	}
}

func TestDynamicBanScoreFractionalDecay(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	var s DynamicBanScore
	s.increase(0, 1, base)
	if got := s.increase(0, 1, base.Add(time.Minute)); got != 1 {
		t.Fatalf("after one half life got %d, want 1", got)
	}
	if s.transient != 1.5 {
		t.Fatalf("lost fractional score, got %v", s.transient)
	}
	if got := s.increase(0, 2, base.Add((Lifetime+61)*time.Second)); got != 2 {
		t.Fatalf("expired transient score persisted, got %d", got)
	}
}

func TestDynamicBanScoreUpperBound(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	const max = math.MaxUint32
	for _, tc := range []struct {
		name                  string
		persistent, transient uint32
		afterExpiry           uint32
	}{
		{"persistent", max, 0, max},
		{"transient", 0, max, 0},
		{"combined", max / 2, max / 2, max - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s DynamicBanScore
			for i := 0; i < 2; i++ {
				got := s.increase(tc.persistent, tc.transient, now)
				if got < tc.persistent || got < tc.transient {
					t.Fatalf("score decreased on update %d, got %d", i+1, got)
				}
			}
			if got := s.int(now); got != max {
				t.Fatalf("got %d, want %d", got, uint32(max))
			}
			if got := s.int(now.Add((Lifetime + 1) * time.Second)); got != tc.afterExpiry {
				t.Fatalf("after expiry got %d, want %d", got, tc.afterExpiry)
			}
			s.Reset()
			if got := s.Int(); got != 0 {
				t.Fatalf("score after reset = %d", got)
			}
		})
	}
}
