// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build unix

package pathutil

import (
	"os"
	"syscall"
)

func mayHaveLinks(_ string, info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return !ok || stat.Nlink > 1
}
