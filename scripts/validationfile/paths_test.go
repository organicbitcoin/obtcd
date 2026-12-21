// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package validationfile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDistinctPaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "input")
	other := filepath.Join(dir, "other")
	if err := CheckDistinct("", path, "", other); err != nil {
		t.Fatal(err)
	}
	if err := CheckDistinct(path, other, path); err == nil {
		t.Fatal("accepted repeated destination")
	}
	if err := os.WriteFile(path, []byte("input"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Run("hard link", func(t *testing.T) {
		link := filepath.Join(dir, "link")
		if err := os.Link(path, link); err != nil {
			t.Skip(err)
		}
		if err := CheckDistinct(path, other, link); err == nil {
			t.Fatal("accepted hard link to input")
		}
	})
	t.Run("directory symlink", func(t *testing.T) {
		link := filepath.Join(dir, "alias")
		if err := os.Symlink(dir, link); err != nil {
			t.Skip(err)
		}
		if err := CheckDistinct(filepath.Join(link, "new", "out"), filepath.Join(dir, "new", "out")); err == nil {
			t.Fatal("accepted aliases through a parent directory")
		}
	})
	t.Run("dangling link", func(t *testing.T) {
		link := filepath.Join(dir, "dangling")
		if err := os.Symlink(other, link); err != nil {
			t.Skip(err)
		}
		if err := CheckDistinct(link, path); err == nil {
			t.Fatal("accepted a dangling link")
		}
	})
	t.Run("file as parent", func(t *testing.T) {
		if err := CheckDistinct(filepath.Join(path, "out"), other); err == nil {
			t.Fatal("accepted a file as an output directory")
		}
	})
}
