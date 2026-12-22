// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"sync"
	"testing"
)

func TestDashboardActionSnapshots(t *testing.T) {
	type store interface {
		setLastAction(*devnetActionResult)
		getLastAction() *devnetActionResult
	}
	for name, s := range map[string]store{"devnet": &devnetServer{}, "lab": &testnetLabServer{}} {
		t.Run(name, func(t *testing.T) {
			if s.getLastAction() != nil {
				t.Fatal("unexpected initial action")
			}
			first := &devnetActionResult{Action: "refresh", Args: []string{"refresh"}}
			s.setLastAction(first)
			first.Args[0] = "changed"
			first.Action = "changed"
			got := s.getLastAction()
			if got.Action != "refresh" || got.Args[0] != "refresh" {
				t.Fatalf("caller changed stored action: %+v", got)
			}
			got.Args[0] = "other"
			got.Action = "other"
			if next := s.getLastAction(); next.Action != "refresh" || next.Args[0] != "refresh" {
				t.Fatalf("reader changed stored action: %+v", next)
			}

			var wg sync.WaitGroup
			for i := range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for j := range 32 {
						id := fmt.Sprintf("%d-%d", i, j)
						s.setLastAction(&devnetActionResult{Action: id, Args: []string{id}})
						r := s.getLastAction()
						if r.Action != r.Args[0] {
							t.Errorf("torn snapshot: %+v", r)
						}
						r.Args[0] = "changed"
					}
				}()
			}
			wg.Wait()
		})
	}
}
