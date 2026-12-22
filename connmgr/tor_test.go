// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package connmgr

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"testing/iotest"
	"time"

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

type shortLookupWrite struct {
	failed int
	calls  int
	err    error
}

func (w *shortLookupWrite) Write(p []byte) (int, error) {
	w.calls++
	if w.calls == w.failed {
		return len(p) - 1, w.err
	}
	return len(p), nil
}

func TestLookupWriteCompletion(t *testing.T) {
	failure := errors.New("write failed")
	for _, failed := range []int{1, 2} {
		for _, err := range []error{failure, nil} {
			writer := &shortLookupWrite{failed: failed, err: err}
			reader := bytes.NewReader([]byte{5, 0, 5, 0, 0, 1, 192, 0, 2, 1})
			result, got := readTorLookup(lookupStream{reader, writer}, "example.invalid")
			want := err
			if want == nil {
				want = io.ErrShortWrite
			}
			require.ErrorIs(t, got, want)
			require.Nil(t, result)
			require.Equal(t, failed, writer.calls)
		}
	}
}

func TestLookupHostLength(t *testing.T) {
	for _, size := range []int{0, 256, 512} {
		_, err := TorLookupIP(strings.Repeat("x", size), "missing-port")
		require.ErrorContains(t, err, "host length")
	}
}

func TestExpiredLookupClosesStream(t *testing.T) {
	client, remote := net.Pipe()
	defer func() { _ = remote.Close() }()
	require.NoError(t, remote.SetWriteDeadline(time.Now().Add(time.Second)))
	ips, err := finishTorLookup(client, "example.invalid", time.Now().Add(-time.Second))
	require.Nil(t, ips)
	var timeout net.Error
	require.ErrorAs(t, err, &timeout)
	require.True(t, timeout.Timeout())
	_, err = remote.Write([]byte{0})
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestResolverHostBoundaries(t *testing.T) {
	for _, size := range []int{1, 255} {
		var output bytes.Buffer
		host := strings.Repeat("x", size)
		_, dialErr := TorLookupIP(host, "missing-port")
		var addrErr *net.AddrError
		require.ErrorAs(t, dialErr, &addrErr)
		reader := bytes.NewReader([]byte{5, 0, 5, 0, 0, 1, 192, 0, 2, 1})
		_, err := readTorLookup(lookupStream{reader, &output}, host)
		require.NoError(t, err)
		request := output.Bytes()
		require.Len(t, request, size+10)
		require.Equal(t, byte(size), request[7])
		require.Equal(t, host, string(request[8:8+size]))
	}
}

type failingLookupDeadline struct {
	trackedConn
	err error
}

func (c *failingLookupDeadline) SetDeadline(time.Time) error { return c.err }

func TestLookupDeadlineError(t *testing.T) {
	conn := &failingLookupDeadline{err: errors.New("deadline unavailable")}
	ips, err := finishTorLookup(conn, "example.invalid", time.Now())
	require.ErrorIs(t, err, conn.err)
	require.Nil(t, ips)
	require.Equal(t, int32(1), conn.closes.Load())
}
