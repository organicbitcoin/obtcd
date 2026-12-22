// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package validationfile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPublishReplacesAfterSuccess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "output")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Fatalf("read %q, %v, want %q", b, err, want)
		}
	}
	failure := errors.New("incomplete")
	err := WriteCache(path, func(w io.Writer) error {
		if _, err := io.WriteString(w, "partial"); err != nil {
			return err
		}
		check("original")
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatalf("lost error: %v", err)
	}
	check("original")
	if err := WriteJSON(path, func() {}); err == nil {
		t.Fatal("encoded an unsupported value")
	}
	check("original")
	if err := WriteJSON(path, 123); err != nil {
		t.Fatal(err)
	}
	check("123\n")
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || files[0].Name() != "output" {
		t.Fatalf("unfinished files %v, %v", files, err)
	}
}

func TestPublishDestinations(t *testing.T) {
	dir := t.TempDir()
	if WriteJSON(dir, 1) == nil || WriteJSON(filepath.Join(dir, "missing", "output"), 2) == nil {
		t.Error("accepted a directory or missing parent")
	}
	target := filepath.Join(dir, "result.json")
	link := filepath.Join(dir, "alias")
	if err := os.Symlink(filepath.Base(target), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := WriteJSON(link, 1); err == nil {
		t.Fatal("replaced a dangling symlink")
	}
	if err := WriteJSON(target, 1); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(link, 2); err != nil {
		t.Fatal(err)
	}
	if dest, err := os.Readlink(link); err != nil || dest != filepath.Base(target) {
		t.Fatalf("changed link %q %v", dest, err)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "2\n" {
		t.Fatalf("wrong target %s, %v", b, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil || info.Mode().Perm()&0077 != 0 {
			t.Fatalf("unexpected permissions %v %v", info, err)
		}
		if err := os.Chmod(target, 0400); err != nil {
			t.Fatal(err)
		}
		if err := WriteJSON(target, 3); err == nil {
			t.Fatal("replaced a read-only file")
		}
	}
}

func TestPublishConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "shared")
	const writers = 8
	ready := make(chan struct{}, writers)
	done := make(chan error, writers)
	start := make(chan struct{})
	for i := range writers {
		go func() {
			ready <- struct{}{}
			<-start
			done <- WriteJSON(path, []string{fmt.Sprint(i), fmt.Sprint(i)})
		}()
	}
	for range writers {
		<-ready
	}
	close(start)
	for range writers {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var values []string
	if err := json.Unmarshal(data, &values); err != nil || len(values) != 2 || values[0] != values[1] {
		t.Fatalf("torn output %q, %v", data, err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Errorf("unfinished files %v %v", files, err)
	}
}
