// Copyright (c) 2017 The btcsuite developers
// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpctest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// executablePath belongs only to harnesses in this process. A different
// checkout may be building a different revision under the same temp root.
// The harness state lock guards both this path and the live harness set.
var executablePath string

// btcdExecutablePath builds once while harnesses are active. The caller
// must hold harnessStateMtx for writing.
func btcdExecutablePath() (string, error) {
	if executablePath != "" {
		return executablePath, nil
	}

	root, err := baseDir()
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(root, "rpc-build-")
	if err != nil {
		return "", err
	}
	outputPath := filepath.Join(dir, "btcd")
	if runtime.GOOS == "windows" {
		outputPath += ".exe"
	}
	cmd := exec.Command(
		"go", "build", "-o", outputPath, "github.com/btcsuite/btcd",
	)
	if err := cmd.Run(); err != nil {
		return "", errors.Join(fmt.Errorf("build test node: %w", err), os.RemoveAll(dir))
	}

	executablePath = outputPath
	return executablePath, nil
}

// removeUnusedExecutable runs under harnessStateMtx after the last node
// stops, or if the first harness fails to initialize. Custom executables
// are never stored in executablePath.
func removeUnusedExecutable() error {
	if len(testInstances) != 0 || executablePath == "" {
		return nil
	}
	dir := filepath.Dir(executablePath)
	executablePath = ""
	return os.RemoveAll(dir)
}
