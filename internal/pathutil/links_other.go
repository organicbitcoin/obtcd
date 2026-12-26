// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build !unix && !windows

package pathutil

import "os"

// The file status may not expose a link count. Compare the file identities.
func mayHaveLinks(string, os.FileInfo) bool { return true }
