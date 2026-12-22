// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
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

const maxActionOutput = 12000

// Keep one extra byte to distinguish an exact fit from truncated output.
// The shared writer for stdout and stderr is serialized by os/exec.
type actionTail struct {
	buf        [maxActionOutput + 1]byte
	next, used int
}

func (w *actionTail) Write(p []byte) (int, error) {
	n := len(p)
	if n > len(w.buf) {
		p = p[n-len(w.buf):]
	}
	first := copy(w.buf[w.next:], p)
	copy(w.buf[:], p[first:])
	w.next = (w.next + len(p)) % len(w.buf)
	w.used = min(len(w.buf), w.used+len(p))
	return n, nil
}

func (w *actionTail) String() string {
	if w.used < len(w.buf) {
		return trimActionOutput(string(w.buf[:w.used]))
	}
	return trimActionOutput(string(w.buf[w.next:]) + string(w.buf[:w.next]))
}

func trimActionOutput(output string) string {
	truncated := len(output) > maxActionOutput
	output = strings.ToValidUTF8(output, "\uFFFD")
	if !truncated && len(output) <= maxActionOutput {
		return output
	}
	const prefix = "...\n"
	start := max(0, len(output)-(maxActionOutput-len(prefix)))
	for !utf8.RuneStart(output[start]) {
		start++
	}
	return prefix + output[start:]
}

func runActionCommand(cmd *exec.Cmd) (string, error) {
	var output actionTail
	cmd.Stdout = &output
	cmd.Stderr = &output
	// A background helper may inherit the pipe after the script exits.
	// Bound the drain time after exit or cancellation and surface
	// exec.ErrWaitDelay instead of claiming complete output.
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	return output.String(), err
}
