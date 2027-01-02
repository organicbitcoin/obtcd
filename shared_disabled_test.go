// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build !obtcshared || (!darwin && !linux)

package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSharedFlagUnavailable(t *testing.T) {
	os.Args = append(nodeMainArgs(t), "--sharedutxo")
	_, _, err := loadConfig()
	require.ErrorContains(t, err, "unknown flag")
}
