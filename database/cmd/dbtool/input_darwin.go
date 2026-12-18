// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Go does not use kqueue for named FIFOs on Darwin. A blocking FIFO read
// can outlive File.Close when a writer stays open. Use nonblocking reads
// only for these inputs so an interrupt can still stop the import.
func prepareImportInput(ctx context.Context, file *os.File) (io.ReadCloser, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		return file, nil
	}
	if err := unix.SetNonblock(int(file.Fd()), true); err != nil {
		return nil, err
	}
	return fifoInput{File: file, ctx: ctx}, nil
}

type fifoInput struct {
	*os.File
	ctx context.Context
}

func (r fifoInput) Read(p []byte) (int, error) {
	for {
		n, err := r.File.Read(p)
		if n != 0 || !errors.Is(err, unix.EAGAIN) {
			return n, err
		}
		// Only wait when a writer is connected but has no data ready.
		// Closing the last writer produces EOF on the next read.
		select {
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
