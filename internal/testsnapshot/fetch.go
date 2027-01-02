// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package testsnapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// Require an explicit file or HTTPS. Plain HTTP is reserved for loopback
// integration tests. Never follow a redirect, attach credentials, consult a
// proxy, or allow net/http to decompress the body before authentication.
func remote(source string) (*url.URL, error) {
	u, err := url.Parse(source)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return nil, errors.New("invalid snapshot URL")
	}
	if u.Scheme != "https" {
		addr, err := netip.ParseAddr(u.Hostname())
		if u.Scheme != "http" || err != nil || !addr.IsLoopback() || addr.Zone() != "" {
			return nil, errors.New("require HTTPS or literal loopback HTTP for snapshot transport")
		}
	}
	return u, nil
}

func openSource(ctx context.Context, source string, size int64) (io.ReadCloser, error) {
	if filepath.IsAbs(source) {
		st, err := os.Lstat(source)
		if err != nil {
			return nil, err
		}
		if !st.Mode().IsRegular() || st.Size() != size {
			return nil, errors.New("invalid local snapshot file or size")
		}
		return os.Open(source)
	}
	u, err := remote(source)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("invalid snapshot request")
	}
	req.Header.Set("Accept-Encoding", "identity")
	client := http.Client{
		Timeout: 30 * time.Minute,
		Transport: &http.Transport{
			DialContext:       (&net.Dialer{Timeout: 20 * time.Second}).DialContext,
			DisableKeepAlives: true, DisableCompression: true, TLSHandshakeTimeout: 15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Do not leak signed query parameters to logs.
		return nil, errors.New("snapshot request failed")
	}
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Encoding") != "" ||
		res.Header.Get("Content-Range") != "" || res.ContentLength >= 0 && res.ContentLength != size {
		return nil, errors.Join(fmt.Errorf("unexpected snapshot response (HTTP %d, encoding or size)", res.StatusCode), res.Body.Close())
	}
	return res.Body, nil
}

func download(ctx context.Context, source, path string, pin Pin) (err error) {
	if pin.size <= 0 || pin.size > maxArchive {
		return errors.New("invalid snapshot download bound")
	}
	body, err := openSource(ctx, source, pin.size)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, body.Close()) }()
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dst.Close()) }()
	n, err := io.Copy(dst, contextReader{ctx, io.LimitReader(body, pin.size+1)})
	if err != nil {
		return err
	}
	if n != pin.size {
		return errors.New("incomplete or oversized snapshot download")
	}
	return ctx.Err()
}
