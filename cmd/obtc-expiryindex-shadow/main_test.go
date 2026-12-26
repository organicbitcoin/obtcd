// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"io"
	"testing"
)

func TestParseConfigRequiresPathsAndAnchor(t *testing.T) {
	_, err := parseConfig(io.Discard, []string{
		"--source-dbpath=/tmp/source",
		"--index-dbpath=/tmp/index",
		"--fork-height=100",
	})
	if err == nil {
		t.Fatal("expected missing fork hash error")
	}

	cfg, err := parseConfig(io.Discard, []string{
		"--source-dbpath=/tmp/source",
		"--index-dbpath=/tmp/index",
		"--fork-height=100",
		"--fork-hash=0000000000000000000000000000000000000000000000000000000000000001",
		"--reset-index",
	})
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	if !cfg.ResetIndex || cfg.BatchSize <= 0 || cfg.ReapLimit <= 0 || cfg.ListLimit <= 0 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}
