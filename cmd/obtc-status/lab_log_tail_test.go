// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestTailFileLines(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("x", 130<<10)
	for _, tc := range []struct {
		name, text string
		want       []string
	}{
		{"empty", "", nil},
		{"one", "a", []string{"a"}},
		{"blank", "\n", []string{""}},
		{"blank last", "a\n\n", []string{"a", ""}},
		{"carriage returns", "a\r\n\r\nb\r", []string{"a", "", "b"}},
		{"terminal newline", "A\nB\nC\n", []string{"A", "B", "C"}},
		{"no terminal newline", "A\nB\nC", []string{"A", "B", "C"}},
		{"large record", long + "\nend", []string{long, "end"}},
		{"large middle", "head\n" + long + "\r\nlast\n", []string{"head", long, "last"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeLabFixture(t, dir, tc.name, tc.text, 0)
			for i := -1; i <= len(tc.want)+2; i++ {
				got, err := tailFileLines(path, i)
				want := tc.want[max(0, len(tc.want)-max(i, 0)):]
				if err != nil || !slices.Equal(got, want) {
					t.Errorf("last %d lines: got %d want %d err=%v", i, len(got), len(want), err)
				}
			}
		})
	}
}

func BenchmarkLabLogTail(b *testing.B) {
	for _, lines := range []int{400, 200000} {
		b.Run(fmt.Sprintf("rows=%d", lines), func(b *testing.B) {
			text := strings.Repeat("2026-01-01 10:11:12 [INF] Processed sample record on local node\n", lines)
			path := writeLabFixture(b, b.TempDir(), "service.log", text, 0)
			b.ReportAllocs()
			for b.Loop() {
				got, err := tailFileLines(path, 400)
				if err != nil || len(got) != 400 {
					b.Fatalf("lines=%d, err=%v", len(got), err)
				}
			}
		})
	}
}

func TestLogTailReadBoundaries(t *testing.T) {
	for _, n := range []int{labLogChunk - 1, labLogChunk, labLogChunk + 1, maxLabLogLine, maxLabLogLine + 1} {
		for _, ending := range []string{"", "\n"} {
			// Use non-repeating byte groups to catch reversal of fragments.
			text := strings.Repeat("abcdefg", n/7+1)[:n]
			body := "old\n" + text + ending
			got, err := readLogTail(strings.NewReader(body), int64(len(body)), 1)
			if n > maxLabLogLine {
				if err == nil || got != nil {
					t.Errorf("accepted %d bytes", n)
				}
			} else if err != nil || len(got) != 1 || got[0] != text {
				t.Errorf("n=%d ending=%q got %d err=%v", n, ending, len(got), err)
			}
		}
	}
	if got, err := readLogTail(strings.NewReader("old\nnext"), 4, 1); err != nil || !slices.Equal(got, []string{"old"}) {
		t.Errorf("included append %q, %v", got, err)
	}
	if got, err := readLogTail(strings.NewReader("old\n"), 10, 1); !errors.Is(err, io.EOF) || got != nil {
		t.Errorf("ignored truncation %q %v", got, err)
	}
	text := strings.Repeat("x", maxLabLogLine+1) + "\nnew\n"
	if got, err := readLogTail(strings.NewReader(text), int64(len(text)), 1); err != nil || !slices.Equal(got, []string{"new"}) {
		t.Errorf("old record read %q, %v", got, err)
	}
}

func FuzzLogTailMatchesScanLines(f *testing.F) {
	for _, s := range []string{"", "\n", "\r", "\r\n", "\n\n", "\x00abc\n \r \n", "a\nb\nc", strings.Repeat("ab\r\n", labLogChunk/4) + "end"} {
		f.Add(s, uint8(2))
	}
	f.Fuzz(func(t *testing.T, body string, n uint8) {
		if len(body) > 4*labLogChunk {
			return
		}
		scanner := bufio.NewScanner(strings.NewReader(body))
		scanner.Buffer(nil, maxLabLogLine)
		var want []string
		for scanner.Scan() {
			want = append(want, scanner.Text())
		}
		if err := scanner.Err(); err != nil {
			t.Fatal(err)
		}
		want = want[max(0, len(want)-int(n)):]
		got, err := readLogTail(strings.NewReader(body), int64(len(body)), int(n))
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("size=%d limit=%d got %d want %d err=%v", len(body), n, len(got), len(want), err)
		}
	})
}
