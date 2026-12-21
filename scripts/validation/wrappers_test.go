// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The fake compiler only writes inside the test's own temporary
// directory. No wrapper test can build a node or use a real RPC server.
const stubBuild = `#!/bin/bash
set -eu
printf '%s\n' "$*" >> "$TRACE.build"
[[ "$1" == build ]] || exit 90
shift
[[ "$1" != -mod=readonly ]] || shift
[[ "$1" == -o && "$2" == "$TMPDIR"/*/* ]] || exit 91
printf '%s\n' "$PWD" "$2" "$3" > "$TRACE.paths"
if [[ -n "$BUILD_STATUS" ]]; then
    printf 'partial' > "$2"
    exit "$BUILD_STATUS"
fi
cat > "$2" <<'STUB'
#!/bin/bash
printf '%s\n' "$PWD" "$@" > "$TRACE.args"
exit "$TOOL_STATUS"
STUB
chmod +x "$2"
`

type wrapperFixture struct {
	bash, dir, caller, tmp, trace, bin string
}

func newWrapperFixture(t *testing.T) *wrapperFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Bash wrappers use POSIX paths")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("Bash is unavailable")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &wrapperFixture{bash: bash, dir: filepath.Join(root, "repo with spaces", "scripts", "validation"),
		caller: filepath.Join(root, "caller dir"), tmp: filepath.Join(root, "private builds"),
		trace: filepath.Join(root, "trace"), bin: filepath.Join(root, "bin")}
	for _, p := range []string{f.caller, f.tmp, f.bin, f.dir} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"quick_validate.sh", "run_tool.sh", "devnet_replay_audit.sh", "demo.sh", "utxo_expiry_validator.go"} {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.dir, name), data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.bin, "go"), []byte(stubBuild), 0700); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *wrapperFixture) run(t *testing.T, script, build, status string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(f.bash, append([]string{filepath.Join(f.dir, script)}, args...)...)
	cmd.Dir = f.caller
	cmd.Env = []string{"PATH=" + f.bin + ":/usr/bin:/bin", "TRACE=" + f.trace, "TMPDIR=" + f.tmp, "BUILD_STATUS=" + build, "TOOL_STATUS=" + status}
	data, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	code := cmd.ProcessState.ExitCode()
	if entries, err := os.ReadDir(f.tmp); err != nil || len(entries) != 0 {
		t.Errorf("temporary files left on exit %d: %v, %v", code, entries, err)
	}
	return code, string(data)
}

func (f *wrapperFixture) read(t *testing.T, suffix string) []string {
	t.Helper()
	data, err := os.ReadFile(f.trace + "." + suffix)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(string(bytes.TrimSuffix(data, []byte("\n"))), "\n")
}

func TestQuickWrapperBuildAndExit(t *testing.T) {
	for _, tc := range []struct {
		name, build, status string
		want                int
	}{
		{"pass", "", "0", 0}, {"failure", "", "23", 23}, {"partial build", "19", "0", 19},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWrapperFixture(t)
			code, out := f.run(t, "quick_validate.sh", tc.build, tc.status, "--rpcuser=user", "--rpcpass=fixture", "-o", "relative report.json")
			if code != tc.want || strings.Contains(out, "fixture") {
				t.Fatalf("exit %d, want %d, output=%q", code, tc.want, out)
			}
			if cmds := f.read(t, "build"); len(cmds) != 1 {
				t.Errorf("built extra programs %v", cmds)
			}
			paths := f.read(t, "paths")
			if len(paths) != 3 || paths[0] != f.dir || filepath.Base(paths[2]) != "utxo_expiry_validator.go" {
				t.Errorf("unexpected build %v", paths)
			}
			if tc.build != "" {
				if _, err := os.Stat(f.trace + ".args"); !os.IsNotExist(err) {
					t.Error("ran a partial binary")
				}
				return
			}
			got := f.read(t, "args")
			if got[0] != f.caller || !slices.Contains(got, "-output=relative report.json") || !slices.Contains(got, "-network=obtcregtest") {
				t.Errorf("wrong working directory or flags %v", got)
			}
		})
	}
}

func TestQuickWrapperForwardsLiteralOptions(t *testing.T) {
	f := newWrapperFixture(t)
	code, out := f.run(t, "quick_validate.sh", "", "0", "--rpcuser", "user name", "--rpcpass=--fixture*?",
		"obtctestnet", "--rpchost=localhost:1001", "--rpccert", "my cert.pem", "--start", "0", "--end=100",
		"--max=5", "-s", "--stress-iterations", "2", "--bench", "-v", "--output=my report.json")
	if code != 0 || strings.Contains(out, "fixture") {
		t.Fatalf("exit %d: %s", code, out)
	}
	got := f.read(t, "args")
	want := []string{f.caller, "-rpcuser=user name", "-rpcpass=--fixture*?", "-network=obtctestnet",
		"-rpchost=localhost:1001", "-rpccert=my cert.pem", "-start=0", "-end=100", "-max=5",
		"-stress", "-stress-iterations=2", "-bench", "-verbose", "-output=my report.json"}
	if len(got) != len(want) {
		t.Errorf("wrong argument count: %q", got)
	}
	for _, arg := range want {
		if !slices.Contains(got, arg) {
			t.Errorf("missing argument %q in %q", arg, got)
		}
	}
}

func TestQuickWrapperRejectsMalformedOptionsBeforeBuild(t *testing.T) {
	for _, args := range [][]string{
		{"--end"}, {"--output="}, {"--rpccert", "--verbose"}, {"--max", "-s"}, {"--stress-iterations"},
		{"obtctestnet", "obtcmainnet"}, {"--bogus=fixture"}, {"--rpcuser="}, {"--rpcpass", ""},
	} {
		f := newWrapperFixture(t)
		code, out := f.run(t, "quick_validate.sh", "", "0", append([]string{"--rpcuser=a", "--rpcpass=fixture"}, args...)...)
		if code != 2 || strings.TrimSpace(out) == "" || strings.Contains(out, "fixture") {
			t.Errorf("args %q exit %d: %s", args, code, out)
		}
		if _, err := os.Stat(f.trace + ".build"); !os.IsNotExist(err) {
			t.Errorf("built despite invalid arguments %q", args)
		}
	}
	f := newWrapperFixture(t)
	code, out := f.run(t, "quick_validate.sh", "", "0", "--help")
	if code != 0 || !strings.Contains(out, "--rpccert") || !strings.Contains(out, "--stress-iterations") {
		t.Error("help incomplete")
	}
	if _, err := os.Stat(f.trace + ".build"); !os.IsNotExist(err) {
		t.Error("built just to print help")
	}
}

func TestDevnetWrapperKeepsCallerPathsAndOverrides(t *testing.T) {
	f := newWrapperFixture(t)
	code, out := f.run(t, "devnet_replay_audit.sh", "", "27", "-end=20", "-rpchost=localhost:1001",
		"-output=relative path.json", "-block-cache-dir=cache")
	if code != 27 {
		t.Fatalf("exit %d: %s", code, out)
	}
	paths := f.read(t, "paths")
	if len(paths) != 3 || paths[0] != f.dir || paths[2] != "./replay_block_audit" {
		t.Errorf("unexpected build %q", paths)
	}
	got := f.read(t, "args")
	if len(got) < 5 || got[0] != f.caller || !slices.Contains(got, "-network=obtcregtest") ||
		!slices.Contains(got, "-check-reap-selection") || !slices.Contains(got, "-rpchost=127.0.0.1:18556") ||
		!slices.Equal(got[len(got)-4:], []string{"-end=20", "-rpchost=localhost:1001", "-output=relative path.json", "-block-cache-dir=cache"}) {
		t.Error("devnet invocation lost working directory or default/override order")
	}
}

func TestDemoRunsOnlyIsolatedRegtestChecks(t *testing.T) {
	f := newWrapperFixture(t)
	for _, arg := range []string{"--help", "--unknown"} {
		code, _ := f.run(t, "demo.sh", "", "0", arg)
		if (code == 0) != (arg == "--help") {
			t.Errorf("%s exit %d", arg, code)
		}
	}
	if _, err := os.Stat(f.trace + ".build"); !os.IsNotExist(err) {
		t.Error("ran demo for help or an unknown argument")
	}
	// The stub records and refuses non-build invocations. The script
	// should forward the test runner status instead of reporting success.
	code, _ := f.run(t, "demo.sh", "", "0")
	if code != 90 {
		t.Fatalf("expected test runner exit, got %d", code)
	}
	builds := f.read(t, "build")
	if len(builds) != 1 || !strings.HasPrefix(builds[0], "test ") {
		t.Fatalf("unexpected demo commands %v", builds)
	}
	for _, piece := range []string{"-count=1", "-tags=rpctest", "-run", "ExpiryValidatorCLI", "ReplayAuditCLI", "./integration"} {
		if !strings.Contains(builds[0], piece) {
			t.Errorf("missing %q in %v", piece, builds)
		}
	}
}
