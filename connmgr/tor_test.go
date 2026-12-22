// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package connmgr

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

type lookupStream struct {
	io.Reader
	io.Writer
}

func TestLookupResponseChunks(t *testing.T) {
	reply := []byte{5, 0, 5, 0, 0, 1, 192, 0, 2, 1}
	for _, tc := range []struct {
		name   string
		reader io.Reader
	}{
		{"whole", bytes.NewReader(reply)},
		{"one byte", iotest.OneByteReader(bytes.NewReader(reply))},
		{"half", iotest.HalfReader(bytes.NewReader(reply))},
		{"final data and EOF", iotest.DataErrReader(bytes.NewReader(reply))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := lookupStream{tc.reader, io.Discard}
			got, err := readTorLookup(stream, "example.invalid")
			require.NoError(t, err)
			require.Equal(t, []net.IP{net.IPv4(192, 0, 2, 1)}, got)
		})
	}
}

func TestLookupTruncatedResponse(t *testing.T) {
	reply := []byte{5, 0, 5, 0, 0, 1, 192, 0, 2, 1}
	for n := range reply {
		result, err := readTorLookup(lookupStream{bytes.NewReader(reply[:n]), io.Discard}, "example.invalid")
		require.Nil(t, result, "accepted %d bytes", n)
		require.Error(t, err, "accepted %d bytes", n)
		if n > 6 {
			require.ErrorIs(t, err, ErrTorInvalidAddressResponse)
		}
	}
	failure := errors.New("read error")
	_, err := readTorLookup(lookupStream{iotest.ErrReader(failure), io.Discard}, "example.invalid")
	require.ErrorIs(t, err, failure)
}

func TestLookupResponseErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply []byte
		want  error
	}{
		{"greeting version", []byte{4, 0}, ErrTorInvalidProxyResponse},
		{"method", []byte{5, 255}, ErrTorUnrecognizedAuthMethod},
		{"reply version", []byte{5, 0, 4, 0, 0, 1}, ErrTorInvalidProxyResponse},
		{"known status", []byte{5, 0, 5, torTTLExpired, 0, 1}, torStatusErrors[torTTLExpired]},
		{"last status", []byte{5, 0, 5, torAddrNotSupported, 0, 1}, torStatusErrors[torAddrNotSupported]},
		{"unknown status", []byte{5, 0, 5, 9, 0, 1}, ErrTorInvalidProxyResponse},
		{"address type", []byte{5, 0, 5, 0, 0, 4}, torStatusErrors[torGeneralError]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := lookupStream{iotest.OneByteReader(bytes.NewReader(tc.reply)), io.Discard}
			got, err := readTorLookup(stream, "example.invalid")
			require.ErrorIs(t, err, tc.want)
			require.Nil(t, got)
		})
	}
}
