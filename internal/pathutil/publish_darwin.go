// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot || obtcshared

package pathutil

import "golang.org/x/sys/unix"

// The directory must appear in one operation and never replace a winner.
func renameExclusive(from, to string) error { return unix.RenamexNp(from, to, unix.RENAME_EXCL) }
