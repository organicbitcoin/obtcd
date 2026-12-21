//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const errStateLocked = unix.EWOULDBLOCK

// Keep the sidecar inode in place. Removing it after unlocking would
// allow another process to lock a different file under the same name.
func tryStateLock(path string) (func() error, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f.Close, nil
}
