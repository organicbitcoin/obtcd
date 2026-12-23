//go:build !windows

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package rpctest

import "os"

func signalNode(child *os.Process) (os.Signal, error) {
	return os.Interrupt, child.Signal(os.Interrupt)
}
