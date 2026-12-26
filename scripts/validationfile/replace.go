// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build !windows

package validationfile

import "os"

func replaceFile(source, target string) error {
	return os.Rename(source, target)
}
