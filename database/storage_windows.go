// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package database

import "golang.org/x/sys/windows"

func init() {
	// Windows file operations return native error codes. The portable
	// syscall values do not match these errors on Windows.
	diskSpaceErrors = append(diskSpaceErrors, windows.ERROR_DISK_FULL,
		windows.ERROR_HANDLE_DISK_FULL, windows.ERROR_DISK_QUOTA_EXCEEDED)
}
