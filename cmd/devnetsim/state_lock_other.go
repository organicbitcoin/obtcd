//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows)

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"os"
)

var errStateLocked = os.ErrExist

// Platforms without the supported advisory locks use exclusive creation.
// An interrupted process can leave a stale lock on these platforms.
func tryStateLock(path string) (func() error, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	return func() error {
		return errors.Join(f.Close(), os.Remove(path))
	}, nil
}
