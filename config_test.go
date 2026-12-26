package main

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var (
	rpcuserRegexp = regexp.MustCompile("(?m)^rpcuser=.+$")
	rpcpassRegexp = regexp.MustCompile("(?m)^rpcpass=.+$")
)

func TestCreateDefaultConfigFile(t *testing.T) {
	// Go runs the test in the package directory. runtime.Caller paths
	// are not filesystem paths under -trimpath, and a compiled test
	// binary may live beside an existing operator configuration.
	tmpDir := t.TempDir()
	testpath := filepath.Join(tmpDir, "test.conf")
	data, err := os.ReadFile(sampleConfigFilename)
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Args
	t.Cleanup(func() { os.Args = previous })
	os.Args = []string{filepath.Join(tmpDir, "obtcd")}
	if err := os.WriteFile(filepath.Join(tmpDir, sampleConfigFilename), data, 0600); err != nil {
		t.Fatal(err)
	}

	err = createDefaultConfigFile(testpath)

	if err != nil {
		t.Fatalf("Failed to create a default config file: %v", err)
	}

	content, err := os.ReadFile(testpath)
	if err != nil {
		t.Fatalf("Failed to read generated default config file: %v", err)
	}

	if !rpcuserRegexp.Match(content) {
		t.Error("Could not find rpcuser in generated default config file.")
	}

	if !rpcpassRegexp.Match(content) {
		t.Error("Could not find rpcpass in generated default config file.")
	}
}
