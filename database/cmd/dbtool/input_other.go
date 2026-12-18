// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build !darwin

package main

import (
	"context"
	"io"
	"os"
)

// These inputs use the normal File.Close interrupt path.
func prepareImportInput(_ context.Context, file *os.File) (io.ReadCloser, error) { return file, nil }
