// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package pathutil

import (
	"os"
	"syscall"
)

// FileInfo on Windows omits the link count. Query the existing file
// before deciding whether a walk of the block database is necessary.
func mayHaveLinks(path string, _ os.FileInfo) bool {
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer f.Close()
	var info syscall.ByHandleFileInformation
	err = syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &info)
	return err != nil || info.NumberOfLinks > 1
}
