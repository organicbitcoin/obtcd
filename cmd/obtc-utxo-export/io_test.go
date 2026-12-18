// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func readExportFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func checkGzipHashes(t *testing.T, path, rawHash, fileHash string) []byte {
	t.Helper()
	data := readExportFile(t, path)
	if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != fileHash {
		t.Fatalf("file hash %s, expected %s", got, fileHash)
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if gz.Name != "" {
		t.Errorf("gzip stores local path %q", gz.Name)
	}
	raw, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(raw)); got != rawHash {
		t.Fatalf("contents hash %s, expected %s", got, rawHash)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		t.Errorf("file is accessible to other users (%v)", info.Mode())
	}
	return raw
}

func TestExportPathIndependentGzip(t *testing.T) {
	var first []byte
	for _, name := range []string{"a.gz", "b.gz", "节点快照.gz"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), name)
			w, err := newJSONLGzipWriter(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := w.WriteJSON(42); err != nil {
				_ = w.Close()
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if raw := checkGzipHashes(t, path, w.SHA256(), w.FileSHA256()); string(raw) != "42\n" {
				t.Fatalf("raw JSONL %q", raw)
			}
			data := readExportFile(t, path)
			if first == nil {
				first = data
			} else if !bytes.Equal(first, data) {
				t.Error("compressed snapshot depends on its export path")
			}
		})
	}
}

func checkPreviousSnapshot(t *testing.T, path string) {
	t.Helper()
	if got := string(readExportFile(t, path)); got != "previous" {
		t.Errorf("previous snapshot changed (%d bytes)", len(got))
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("unfinished files %v, %v", entries, err)
	}
}

func TestExportFailedWritePreservesSnapshot(t *testing.T) {
	for _, failure := range []string{"json", "write", "close"} {
		t.Run(failure, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "snapshot.gz")
			if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
				t.Fatal(err)
			}
			w, err := newJSONLGzipWriter(path)
			if err != nil {
				t.Fatal(err)
			}
			if failure == "write" {
				if err := w.file.Close(); err != nil {
					t.Fatal(err)
				}
				if err := w.WriteJSON(1); err == nil {
					t.Error("write to closed file succeeded")
				}
			} else {
				if err := w.WriteJSON(1); err != nil {
					t.Fatal(err)
				}
				if failure == "json" {
					if err := w.WriteJSON(func() {}); err == nil {
						t.Error("encoded a function")
					}
					if err := w.WriteJSON(2); err == nil {
						t.Error("writer resumed after failure")
					}
				} else if err := w.file.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Close(); err == nil {
				t.Error("closed failed writer without an error")
			}
			checkPreviousSnapshot(t, path)
		})
	}
}

func TestExportAbortAndPublish(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot.gz")
	if _, err := newJSONLGzipWriter(filepath.Join(dir, "missing", "test")); err == nil {
		t.Fatal("created output below missing directory")
	}
	if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	w, err := newJSONLGzipWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteJSON(42); err != nil {
		t.Fatal(err)
	}
	if got := string(readExportFile(t, path)); got != "previous" {
		t.Error("exposed partial output")
	}
	w.Abort()
	w.Abort()
	if w.WriteJSON(43) == nil || w.Close() == nil {
		t.Error("aborted writer remained open")
	}
	checkPreviousSnapshot(t, path)
	w, err = newJSONLGzipWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Abort()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w.Abort()
	if len(checkGzipHashes(t, path, w.SHA256(), w.FileSHA256())) != 0 {
		t.Fatal("expected empty stream")
	}
	if w.WriteJSON(44) == nil || w.Close() == nil {
		t.Error("closed writer remained open")
	}

	blocked := filepath.Join(dir, "directory")
	w, err = newJSONLGzipWriter(blocked)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Abort()
	if err := os.Mkdir(blocked, 0700); err != nil {
		t.Fatal(err)
	}
	if w.Close() == nil {
		t.Fatal("replaced a directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("left temporary file %v, %v", entries, err)
	}
}
