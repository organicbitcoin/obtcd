// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot

package testsnapshot

import "golang.org/x/sys/unix"

// The directory must appear in one operation and never replace a winner.
func publish(from, to string) error { return unix.RenamexNp(from, to, unix.RENAME_EXCL) }
