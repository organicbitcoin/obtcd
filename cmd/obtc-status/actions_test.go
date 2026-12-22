// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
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

func TestActionOutputUTF8(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"empty", "", ""},
		{"exact", strings.Repeat("x", 12000), strings.Repeat("x", 12000)},
		{"over", strings.Repeat("x", 12000) + "y", "...\n" + strings.Repeat("x", 11995) + "y"},
		{"across rune", strings.Repeat("a", 7) + "测" + strings.Repeat("z", 11995), "...\n" + strings.Repeat("z", 11995)},
		{"whole rune", strings.Repeat("a", 7) + "试" + strings.Repeat("z", 11993), "...\n试" + strings.Repeat("z", 11993)},
		{"invalid utf8", "x\xffy", "x\ufffdy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := trimActionOutput(tc.in)
			if got != tc.want || !utf8.ValidString(got) || len(got) > 12000 {
				t.Errorf("len %d, want %d, UTF-8=%v", len(got), len(tc.want), utf8.ValidString(got))
			}
		})
	}
}

func TestScriptLabelWidth(t *testing.T) {
	for _, tc := range []struct {
		input string
		width int
		want  string
	}{
		{"abc", 0, "abc"}, {"abc", -2, "abc"}, {"abc", 3, "abc"},
		{"abcdef", 1, "."}, {"abcdef", 2, ".."}, {"abcdef", 3, "..."},
		{"abcdef", 4, "a..."}, {"abcdef", 5, "a...f"}, {"abcdefgh", 6, "ab...h"},
		{"一二三四五六", 5, "一...六"}, {"一二三四", 4, "一二三四"},
	} {
		if got := trimMiddle(tc.input, tc.width); got != tc.want || !utf8.ValidString(got) {
			t.Errorf("trim %q to %d got %q want %q", tc.input, tc.width, got, tc.want)
		}
	}
}
