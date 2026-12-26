// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/cmd/internal/outputfile"
	"github.com/btcsuite/btcd/internal/pathutil"
)

// A snapshot becomes visible only after we finish the gzip stream.
// Callers defer Abort to discard a partial export on any earlier failure.
type jsonlGzipWriter struct {
	file     *os.File
	gz       *gzip.Writer
	rawHash  hash.Hash
	fileHash hash.Hash
	path     string
	err      error
}

func newJSONLGzipWriter(path string) (*jsonlGzipWriter, error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".obtc-export-*")
	if err != nil {
		return nil, err
	}
	fileHash := sha256.New()
	// Leave the gzip name and timestamp unset for path-independent hashes.
	return &jsonlGzipWriter{
		file:    f,
		gz:      gzip.NewWriter(io.MultiWriter(f, fileHash)),
		rawHash: sha256.New(), fileHash: fileHash, path: path,
	}, nil
}

func (w *jsonlGzipWriter) WriteJSON(v any) error {
	if w.file == nil {
		return os.ErrClosed
	}
	if w.err != nil {
		return w.err
	}
	line, err := json.Marshal(v)
	if err == nil {
		line = append(line, '\n')
		if _, err = w.gz.Write(line); err == nil {
			_, _ = w.rawHash.Write(line)
		}
	}
	w.err = err
	return err
}

func (w *jsonlGzipWriter) Abort() {
	if w.file != nil {
		_ = w.file.Close()
		_ = os.Remove(w.file.Name())
		w.file = nil
	}
}

func (w *jsonlGzipWriter) Close() error {
	return w.finish(func(temp string) error { return pathutil.ReplaceFile(temp, w.path) })
}

func (w *jsonlGzipWriter) finish(publish func(string) error) error {
	if w.file == nil {
		return os.ErrClosed
	}
	f := w.file
	w.file = nil
	defer os.Remove(f.Name())
	if err := outputfile.Finish(f, errors.Join(w.err, w.gz.Close())); err != nil {
		return err
	}
	return publish(f.Name())
}

func (w *jsonlGzipWriter) SHA256() string {
	return hex.EncodeToString(w.rawHash.Sum(nil))
}

func (w *jsonlGzipWriter) FileSHA256() string {
	return hex.EncodeToString(w.fileHash.Sum(nil))
}
