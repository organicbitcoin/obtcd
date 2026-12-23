// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package rpctest

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func signalNode(child *os.Process) (os.Signal, error) {
	err := child.Kill()
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return os.Kill, err
	}

	// TerminateProcess can report access denied for an exited process.
	// The original handle is still open until cmd.Wait. Confirm exit
	// before waiting so a live child remains registered on a real error.
	handle, openErr := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(child.Pid))
	if openErr != nil {
		return os.Kill, err
	}
	defer windows.CloseHandle(handle)
	event, waitErr := windows.WaitForSingleObject(handle, 1000)
	if waitErr == nil && event == windows.WAIT_OBJECT_0 {
		return os.Kill, os.ErrProcessDone
	}
	return os.Kill, err
}
