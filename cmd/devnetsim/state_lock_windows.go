//go:build windows

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

const errStateLocked = windows.ERROR_LOCK_VIOLATION

func tryStateLock(path string) (func() error, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	handle := windows.Handle(f.Fd())
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	var offset windows.Overlapped
	if err := windows.LockFileEx(handle, flags, 0, 1, 0, &offset); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return func() error {
		err := windows.UnlockFileEx(handle, 0, 1, 0, &offset)
		return errors.Join(err, f.Close())
	}, nil
}
