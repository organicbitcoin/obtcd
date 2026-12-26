// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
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

func localActionRunners(t testing.TB) (*scriptActionRunner, *testnetLabServer) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash unavailable")
	}
	dir := t.TempDir()
	script := writeLabFixture(t, dir, "local fixture.sh", `
case "$1" in
  show) printf '%s|%s|%s' "$DEVNET_NETWORK" "$DEVNET_NODE_COUNT" "$2" ;;
  fetch-logs) printf 'fixture logs %s' "$2" ;;
  health-check) printf '%s|%s' "$OBTC_NETWORK" "$OBTC_LAB_MANIFEST" ;;
  large) printf '%*s' 1000000 start; printf 'last line\n' >&2 ;;
  *) printf 'diagnostic\n' >&2; exit 9 ;;
esac
`, 0)
	cfg := &config{NetworkName: "obtcregtest", DevnetNodes: 3}
	dev := &scriptActionRunner{cfg: cfg, scriptPath: script, workdir: dir}
	lab := &testnetLabServer{cfg: cfg, manifestPath: "local fixture.json", scriptPath: script, actionTimeout: 5 * time.Second}
	return dev, lab
}

func TestDashboardScriptResults(t *testing.T) {
	dev, lab := localActionRunners(t)
	for _, tc := range []struct {
		name string
		run  func(context.Context, []string) devnetActionResult
		args []string
		want string
	}{
		{"devnet", func(ctx context.Context, args []string) devnetActionResult {
			return dev.Run(ctx, "fixture", devnetActionSpec{Args: args})
		}, []string{"show", "two words"}, "obtcregtest|3|two words"},
		{"lab", func(ctx context.Context, args []string) devnetActionResult {
			return lab.runLabScriptAction(ctx, "fixture", args)
		}, []string{"health-check"}, "obtcregtest|local fixture.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.run(context.Background(), tc.args)
			if !r.Success || r.Output != tc.want || r.Error != "" || r.Action != "fixture" || r.At.IsZero() {
				t.Errorf("script success: %+v", r)
			}
			if r := tc.run(context.Background(), []string{"fail"}); r.Success || r.Output != "diagnostic\n" || r.Error == "" {
				t.Errorf("script failure: %+v", r)
			}
			if r := tc.run(context.Background(), []string{"large"}); !r.Success || len(r.Output) != 12000 || !strings.HasPrefix(r.Output, "...\n") || !strings.HasSuffix(r.Output, "last line\n") {
				t.Errorf("script output len=%d err=%s", len(r.Output), r.Error)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if r := tc.run(ctx, tc.args); r.Success || r.Error == "" {
				t.Errorf("cancellation lost: %+v", r)
			}
		})
	}
	lab.scriptPath += ".missing"
	if r := lab.runLabScriptAction(context.Background(), "fixture", nil); r.Success || !strings.Contains(r.Error, "unavailable") {
		t.Errorf("missing file: %+v", r)
	}
}

func BenchmarkLabScriptOutput(b *testing.B) {
	_, lab := localActionRunners(b)
	b.ReportAllocs()
	for b.Loop() {
		r := lab.runLabScriptAction(context.Background(), "fixture", []string{"large"})
		if !r.Success || !strings.HasSuffix(r.Output, "last line\n") {
			b.Fatal(r.Error)
		}
	}
}

func TestActionTailMatchesCombinedOutput(t *testing.T) {
	body := strings.Repeat("同一条记录\n", 4000) + "end"
	for _, step := range []int{1, 17, 11999, 12000, 12001, 12002, 65536, len(body)} {
		var w actionTail
		for i := 0; i < len(body); i += step {
			end := min(len(body), i+step)
			if n, err := w.Write([]byte(body[i:end])); n != end-i || err != nil {
				t.Fatalf("step %d: n=%d err=%v", step, n, err)
			}
			if step >= 11999 && w.String() != trimActionOutput(body[:end]) {
				t.Fatalf("intermediate step %d end %d", step, end)
			}
		}
		if n, err := w.Write(nil); n != 0 || err != nil {
			t.Fatal(n, err)
		}
		if got := w.String(); got != trimActionOutput(body) || !utf8.ValidString(got) {
			t.Errorf("step %d changed the retained suffix", step)
		}
	}
}

// The script can exit while a helper still owns its output pipe. Keep
// that pipe open deterministically until the test releases the helper.
func TestActionWaitForInheritedPipe(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	// Avoid blocking the suite indefinitely on regression.
	release := time.AfterFunc(4*time.Second, func() { _ = w.Close() })
	defer release.Stop()

	// Pass the reader through standard input on every host. Duplicate it
	// in Bash before starting the background job, which would otherwise
	// have its standard input redirected away from the test pipe.
	cmd := exec.CommandContext(context.Background(), bash, "-c", `exec 3<&0; (read -r line <&3) & printf 'done\n'`)
	cmd.Stdin = r
	output, err := runActionCommand(cmd)
	if !errors.Is(err, exec.ErrWaitDelay) || output != "done\n" {
		t.Errorf("unexpected inherited-pipe result %q, err=%v", output, err)
	}
}
