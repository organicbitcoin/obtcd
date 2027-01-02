// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package testsnapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/internal/pathutil"
	"github.com/stretchr/testify/require"
)

func testPin(data []byte) Pin {
	return Pin{size: int64(len(data)), file: sha256.Sum256(data), state: sha256.Sum256([]byte("state"))}
}

func TestSnapshotPinsAndTransport(t *testing.T) {
	data := []byte("only the exact pinned length is accepted")
	pin := testPin(data)
	valid, err := ParsePin(pin.String())
	require.NoError(t, err)
	require.Equal(t, pin, valid)
	parts := strings.Split(pin.String(), ":")
	for _, bad := range []string{"", pin.String() + " ", "0" + pin.String(), strings.ToUpper(pin.String()),
		strings.Join(parts[:2], ":"), "-5:" + parts[1] + ":" + parts[2],
		fmt.Sprintf("%d:%s:%s", int64(maxArchive)+1, parts[1], parts[2]), parts[0] + ":" + strings.Repeat("0", 64) + ":" + parts[2]} {
		_, err := ParsePin(bad)
		require.Error(t, err, bad)
	}
	for _, bad := range []string{"file:///tmp/x", "http://host.invalid/file", "http://localhost:10/a", "http://192.0.2.1",
		"http://127.0.0.1@example.invalid/a", "https://user:pass@example.invalid", "https://host.invalid/#fragment", "relative/file"} {
		_, err := remote(bad)
		require.Error(t, err, bad)
	}
	for _, good := range []string{"https://example.invalid/snapshot", "http://127.0.0.1/file", "http://[::1]:8000/archive"} {
		_, err := remote(good)
		require.NoError(t, err)
	}
	var redirects atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("automatic decompression enabled")
		}
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/target", http.StatusTemporaryRedirect)
			return
		case "/target":
			redirects.Add(1)
		case "/gz":
			w.Header().Set("Content-Encoding", "gzip")
		case "/partial":
			w.WriteHeader(http.StatusPartialContent)
		case "/range":
			w.Header().Set("Content-Range", "bytes 0-5/99")
		case "/missing":
			http.NotFound(w, r)
			return
		case "/short":
			_, _ = w.Write(data[:len(data)-1])
			return
		case "/chunked-long":
			w.(http.Flusher).Flush()
			_, _ = w.Write(append(bytes.Clone(data), 1))
			return
		case "/chunked-short":
			w.(http.Flusher).Flush()
			_, _ = w.Write(data[1:])
			return
		case "/wrong":
			_, _ = w.Write(bytes.Repeat([]byte{0}, len(data)))
			return
		}
		_, _ = w.Write(data)
	}))
	defer s.Close()
	ctx := context.Background()
	p := &chaincfg.ObtcTestNetParams
	for _, name := range []string{"redirect", "gz", "partial", "range", "missing", "short", "chunked-long", "chunked-short", "wrong", "not-gzip"} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			path := filepath.Join(parent, "blocks_ffldb")
			db, _, err := Open(ctx, path, p, s.URL+"/"+name, pin)
			require.Error(t, err)
			require.Nil(t, db)
			if name == "wrong" {
				require.ErrorContains(t, err, "SHA-256")
			}
			entries, err := os.ReadDir(parent)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
	require.Zero(t, redirects.Load())
	dst := filepath.Join(t.TempDir(), "file")
	require.NoError(t, download(ctx, s.URL+"/ok", dst, pin))
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, data, got)
	require.ErrorIs(t, download(ctx, s.URL+"/ok", dst, pin), os.ErrExist)
	_, err = Verify(ctx, &chaincfg.ObtcMainNetParams, s.URL+"/target", pin)
	require.Error(t, err)
	require.Zero(t, redirects.Load())
}

func TestSnapshotInterruptAndExclusivePublish(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	serving := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "half")
		w.(http.Flusher).Flush()
		close(serving)
		<-r.Context().Done()
	}))
	defer s.Close()
	root := t.TempDir()
	dst := filepath.Join(root, "db")
	done := make(chan error, 1)
	go func() {
		_, _, err := Open(ctx, dst, &chaincfg.ObtcTestNetParams, s.URL, testPin([]byte("half----")))
		done <- err
	}()
	select {
	case <-serving:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.NoDirExists(t, dst)
	cancel()
	err := <-done
	require.ErrorIs(t, err, context.Canceled)
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, entries)

	other := filepath.Join(root, "racer")
	require.NoError(t, os.Mkdir(other, 0700))
	require.NoError(t, os.Mkdir(dst, 0700))
	// Even an empty directory belonging to another process must survive.
	start, err := os.Stat(dst)
	require.NoError(t, err)
	require.Error(t, pathutil.PublishNewDir(context.Background(), other, dst))
	end, err := os.Stat(dst)
	require.NoError(t, err)
	require.True(t, os.SameFile(start, end))
	_, _, err = Open(context.Background(), dst, &chaincfg.ObtcTestNetParams, s.URL, testPin([]byte("x")))
	require.ErrorContains(t, err, "completion marker")
	require.DirExists(t, other)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}

func TestSnapshotPrivateCopyRejectsLinks(t *testing.T) {
	dir := t.TempDir()
	meta := filepath.Join(dir, "metadata")
	require.NoError(t, os.Mkdir(meta, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(meta, "LOCK"), nil, 0600))
	other := filepath.Join(t.TempDir(), "other")
	require.NoError(t, os.WriteFile(other, []byte("preserve"), 0600))
	require.NoError(t, os.Symlink(other, filepath.Join(dir, "000000000.fdb")))
	dst := filepath.Join(t.TempDir(), "copy")
	require.ErrorContains(t, clone(context.Background(), dir, dst), "links")
	got, err := os.ReadFile(other)
	require.NoError(t, err)
	require.Equal(t, "preserve", string(got))
	require.NoFileExists(t, filepath.Join(dst, "000000000.fdb"))
	_, err = openSource(context.Background(), filepath.Join(dir, "000000000.fdb"), 8)
	require.Error(t, err)
	stop, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = (contextReader{stop, bytes.NewReader(got)}).Read(make([]byte, 1))
	require.ErrorIs(t, err, context.Canceled)
}
