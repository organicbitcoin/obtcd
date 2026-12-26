// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build !windows

package pathutil

import "os"

// ReplaceFile publishes a closed, staged file without first removing the
// destination. On Windows a reader may briefly prevent replacement.
func ReplaceFile(source, target string) error {
	return os.Rename(source, target)
}
