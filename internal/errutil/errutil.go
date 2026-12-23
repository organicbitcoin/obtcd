// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

// Package errutil assists with reporting results from multi-step operations.
package errutil

// SingleCause reports whether err describes one failure, including when
// wrapped. errors.As alone also matches one branch of a combined failure,
// which cannot establish the outcome of the whole operation.
func SingleCause(err error) bool {
	for err != nil {
		switch e := err.(type) {
		case interface{ Unwrap() []error }:
			causes := e.Unwrap()
			if len(causes) != 1 {
				return false
			}
			err = causes[0]
		case interface{ Unwrap() error }:
			err = e.Unwrap()
			if err == nil {
				return true
			}
		default:
			return true
		}
	}
	return false
}
