// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package validationfile

import (
	"fmt"
	"io"
)

// Printer preserves the first output error across a multi-line report.
// Callers can still publish an independent JSON file if stdout fails.
type Printer struct {
	Out io.Writer
	err error
}

// Printf writes one part of a report unless a prior write failed.
func (p *Printer) Printf(format string, args ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.Out, format, args...)
	}
}

// Err returns the first error from Printf.
func (p *Printer) Err() error { return p.err }
