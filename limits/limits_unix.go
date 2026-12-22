// Copyright (c) 2013-2014 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build !windows && !plan9
// +build !windows,!plan9

package limits

import (
	"fmt"
	"syscall"
)

const (
	fileLimitWant = 2048
	fileLimitMin  = 1024
)

// SetLimits raises some process limits to values which allow btcd and
// associated utilities to run.
func SetLimits() error {
	return setFileLimit(syscall.Getrlimit, syscall.Setrlimit)
}

func setFileLimit(get, set func(int, *syscall.Rlimit) error) error {
	var current syscall.Rlimit
	if err := get(syscall.RLIMIT_NOFILE, &current); err != nil {
		return err
	}
	if current.Max < fileLimitMin {
		return fmt.Errorf("need at least %v file descriptors", fileLimitMin)
	}
	request := current
	request.Cur = min(fileLimitWant, current.Max)
	if current.Cur >= request.Cur {
		return nil
	}
	err := set(syscall.RLIMIT_NOFILE, &request)
	if err == nil || current.Cur >= fileLimitMin {
		// If the preferred raise failed, keep a usable limit. Retrying
		// with the minimum could lower the existing soft limit.
		return nil
	}
	if request.Cur == fileLimitMin {
		return err
	}
	request.Cur = fileLimitMin
	return set(syscall.RLIMIT_NOFILE, &request)
}
