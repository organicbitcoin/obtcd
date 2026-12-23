// Copyright (c) 2015-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package database_test

import (
	"errors"
	"syscall"
	"testing"

	"github.com/btcsuite/btcd/database"
)

func TestIsCorruption(t *testing.T) {
	bad := database.Error{ErrorCode: database.ErrCorruption}
	other := database.Error{ErrorCode: database.ErrDriverSpecific}
	combined := errors.Join(other, errors.New("rollback"))
	for _, err := range []error{nil, other, &other, combined, (*database.Error)(nil)} {
		if database.IsCorruption(err) {
			t.Errorf("unexpected corruption for %#v", err)
		}
	}
	other.Err = errors.Join(combined, &bad)
	for _, err := range []error{bad, &bad, other, &other, errors.Join(other, bad)} {
		if !database.IsCorruption(err) {
			t.Errorf("missed corruption for %#v", err)
		}
	}
}

func TestIsStorageError(t *testing.T) {
	var absent *database.Error
	other := errors.New("unrelated result")
	temporary := database.Error{ErrorCode: database.ErrDriverSpecific}
	for _, cause := range []error{temporary, &temporary, syscall.ENOSPC, syscall.EDQUOT} {
		for _, err := range []error{errors.Join(other, cause), errors.Join(cause, other), errors.Join(absent, cause)} {
			if !database.IsStorageError(err) {
				t.Errorf("missing storage cause %v", cause)
			}
		}
	}
	if database.IsStorageError(errors.Join(absent, other)) ||
		database.IsStorageUnavailable(errors.Join(other, temporary)) {
		t.Fatal("unrelated or transient failure misclassified")
	}
}

func TestIsStorageUnavailable(t *testing.T) {
	var absent *database.Error
	for _, cause := range []error{syscall.ENOSPC, syscall.EDQUOT, database.Error{ErrorCode: database.ErrCorruption}} {
		wrapped := &database.Error{ErrorCode: database.ErrDriverSpecific, Err: errors.Join(absent, cause)}
		if !database.IsStorageUnavailable(wrapped) {
			t.Errorf("missed terminal error %v", cause)
		}
	}
	if database.IsStorageUnavailable(errors.Join(absent, errors.New("temporary read error"))) {
		t.Fatal("temporary error classified as terminal")
	}
}

// TestErrorCodeStringer tests the stringized output for the ErrorCode type.
func TestErrorCodeStringer(t *testing.T) {
	tests := []struct {
		in   database.ErrorCode
		want string
	}{
		{database.ErrDbTypeRegistered, "ErrDbTypeRegistered"},
		{database.ErrDbUnknownType, "ErrDbUnknownType"},
		{database.ErrDbDoesNotExist, "ErrDbDoesNotExist"},
		{database.ErrDbExists, "ErrDbExists"},
		{database.ErrDbNotOpen, "ErrDbNotOpen"},
		{database.ErrDbAlreadyOpen, "ErrDbAlreadyOpen"},
		{database.ErrInvalid, "ErrInvalid"},
		{database.ErrCorruption, "ErrCorruption"},
		{database.ErrTxClosed, "ErrTxClosed"},
		{database.ErrTxNotWritable, "ErrTxNotWritable"},
		{database.ErrBucketNotFound, "ErrBucketNotFound"},
		{database.ErrBucketExists, "ErrBucketExists"},
		{database.ErrBucketNameRequired, "ErrBucketNameRequired"},
		{database.ErrKeyRequired, "ErrKeyRequired"},
		{database.ErrKeyTooLarge, "ErrKeyTooLarge"},
		{database.ErrValueTooLarge, "ErrValueTooLarge"},
		{database.ErrIncompatibleValue, "ErrIncompatibleValue"},
		{database.ErrBlockNotFound, "ErrBlockNotFound"},
		{database.ErrBlockExists, "ErrBlockExists"},
		{database.ErrBlockRegionInvalid, "ErrBlockRegionInvalid"},
		{database.ErrDriverSpecific, "ErrDriverSpecific"},

		{0xffff, "Unknown ErrorCode (65535)"},
	}

	// Detect additional error codes that don't have the stringer added.
	if len(tests)-1 != int(database.TstNumErrorCodes) {
		t.Errorf("It appears an error code was added without adding " +
			"an associated stringer test")
	}

	t.Logf("Running %d tests", len(tests))
	for i, test := range tests {
		result := test.in.String()
		if result != test.want {
			t.Errorf("String #%d\ngot: %s\nwant: %s", i, result,
				test.want)
			continue
		}
	}
}

// TestError tests the error output for the Error type.
func TestError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   database.Error
		want string
	}{
		{
			database.Error{Description: "some error"},
			"some error",
		},
		{
			database.Error{Description: "human-readable error"},
			"human-readable error",
		},
		{
			database.Error{
				ErrorCode:   database.ErrDriverSpecific,
				Description: "some error",
				Err:         errors.New("driver-specific error"),
			},
			"some error: driver-specific error",
		},
	}

	t.Logf("Running %d tests", len(tests))
	for i, test := range tests {
		result := test.in.Error()
		if result != test.want {
			t.Errorf("Error #%d\n got: %s want: %s", i, result,
				test.want)
			continue
		}
	}
}

func TestErrorUnwrap(t *testing.T) {
	write := errors.New("write")
	rollback := errors.New("rollback")
	for _, cause := range []error{nil, write, errors.Join(write, rollback)} {
		err := database.Error{ErrorCode: database.ErrDriverSpecific, Err: cause}
		if errors.Unwrap(err) != cause {
			t.Fatalf("unexpected underlying error for %v", cause)
		}
		for _, target := range []error{write, rollback} {
			if errors.Is(err, target) != errors.Is(cause, target) {
				t.Fatalf("lost error %v from %v", target, cause)
			}
		}
	}
}
