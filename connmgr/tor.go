// Copyright (c) 2013-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package connmgr

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"time"
)

const (
	torSucceeded         = 0x00
	torGeneralError      = 0x01
	torNotAllowed        = 0x02
	torNetUnreachable    = 0x03
	torHostUnreachable   = 0x04
	torConnectionRefused = 0x05
	torTTLExpired        = 0x06
	torCmdNotSupported   = 0x07
	torAddrNotSupported  = 0x08
)

var (
	// ErrTorInvalidAddressResponse indicates an invalid address was
	// returned by the Tor DNS resolver.
	ErrTorInvalidAddressResponse = errors.New("invalid address response")

	// ErrTorInvalidProxyResponse indicates the Tor proxy returned a
	// response in an unexpected format.
	ErrTorInvalidProxyResponse = errors.New("invalid proxy response")

	// ErrTorUnrecognizedAuthMethod indicates the authentication method
	// provided is not recognized.
	ErrTorUnrecognizedAuthMethod = errors.New("invalid proxy authentication method")

	torStatusErrors = map[byte]error{
		torSucceeded:         errors.New("tor succeeded"),
		torGeneralError:      errors.New("tor general error"),
		torNotAllowed:        errors.New("tor not allowed"),
		torNetUnreachable:    errors.New("tor network is unreachable"),
		torHostUnreachable:   errors.New("tor host is unreachable"),
		torConnectionRefused: errors.New("tor connection refused"),
		torTTLExpired:        errors.New("tor TTL expired"),
		torCmdNotSupported:   errors.New("tor command not supported"),
		torAddrNotSupported:  errors.New("tor address type not supported"),
	}
)

// TorLookupIP resolves a host to an IPv4 address. The 30 second timeout
// covers both opening the connection and waiting for the resolver.
func TorLookupIP(host, proxy string) ([]net.IP, error) {
	if len(host) == 0 || len(host) > math.MaxUint8 {
		return nil, fmt.Errorf("invalid resolver host length %d", len(host))
	}
	deadline := time.Now().Add(30 * time.Second)
	dialer := net.Dialer{Deadline: deadline}
	conn, err := dialer.Dial("tcp", proxy)
	if err != nil {
		return nil, err
	}
	return finishTorLookup(conn, host, deadline)
}

func finishTorLookup(conn net.Conn, host string, deadline time.Time) ([]net.IP, error) {
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	return readTorLookup(conn, host)
}

func writeLookupRequest(w io.Writer, request []byte) error {
	n, err := w.Write(request)
	if err == nil && n != len(request) {
		return io.ErrShortWrite
	}
	return err
}

// readTorLookup exchanges one lookup on an established stream.
func readTorLookup(conn io.ReadWriter, host string) ([]net.IP, error) {
	buf := []byte{'\x05', '\x01', '\x00'}
	if err := writeLookupRequest(conn, buf); err != nil {
		return nil, err
	}

	buf = make([]byte, 2)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return nil, err
	}
	if buf[0] != '\x05' {
		return nil, ErrTorInvalidProxyResponse
	}
	if buf[1] != '\x00' {
		return nil, ErrTorUnrecognizedAuthMethod
	}

	buf = make([]byte, 7+len(host))
	buf[0] = 5      // protocol version
	buf[1] = '\xF0' // Tor Resolve
	buf[2] = 0      // reserved
	buf[3] = 3      // Tor Resolve
	buf[4] = byte(len(host))
	copy(buf[5:], host)
	buf[5+len(host)] = 0 // Port 0

	if err := writeLookupRequest(conn, buf); err != nil {
		return nil, err
	}

	buf = make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return nil, err
	}
	if buf[0] != 5 {
		return nil, ErrTorInvalidProxyResponse
	}
	if buf[1] != 0 {
		if err, ok := torStatusErrors[buf[1]]; ok {
			return nil, err
		}
		return nil, ErrTorInvalidProxyResponse
	}
	if buf[3] != 1 {
		err := torStatusErrors[torGeneralError]
		return nil, err
	}

	buf = make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, ErrTorInvalidAddressResponse
		}
		return nil, err
	}
	return []net.IP{net.IPv4(buf[0], buf[1], buf[2], buf[3])}, nil
}
