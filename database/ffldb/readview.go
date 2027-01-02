// Copyright (c) 2027 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import "sync/atomic"

// Keep the identity separate from the bucket slots. A cache entry can
// outlive its snapshot without retaining the root names. A nonzero size
// makes the address unique for the lifetime of a version.
type readVersion struct{ _ byte }

type rootID struct {
	name string
	id   [4]byte
}

type readView struct {
	version *readVersion
	roots   [8]atomic.Pointer[rootID]
}

func newReadView() *readView {
	return &readView{version: new(readVersion)}
}
