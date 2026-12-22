// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"slices"
	"sync"
)

// Both dashboards publish one immutable result. Copy arguments at both
// boundaries so readers can keep and modify their own snapshot.
type lastActionStore struct {
	mu   sync.RWMutex
	last *devnetActionResult
}

func (r *devnetActionResult) clone() *devnetActionResult {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Args = slices.Clone(r.Args)
	return &cp
}

func (s *lastActionStore) setLastAction(r *devnetActionResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = r.clone()
}

func (s *lastActionStore) getLastAction() *devnetActionResult {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.clone()
}
