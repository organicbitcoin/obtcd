// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package validationfile

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

type brokenStream struct{ count int }

func (s *brokenStream) Write([]byte) (int, error) {
	s.count++
	return 0, io.ErrClosedPipe
}

func TestPrinterPreservesFirstError(t *testing.T) {
	var out bytes.Buffer
	p := Printer{Out: &out}
	p.Printf("height=%d\n", 7)
	if out.String() != "height=7\n" || p.Err() != nil {
		t.Fatalf("output %q (%v)", out.String(), p.Err())
	}
	var stream brokenStream
	p.Out = &stream
	p.Printf("first failure")
	p.Printf("discarded")
	if !errors.Is(p.Err(), io.ErrClosedPipe) || stream.count != 1 {
		t.Fatalf("writes %d, error %v", stream.count, p.Err())
	}
}
