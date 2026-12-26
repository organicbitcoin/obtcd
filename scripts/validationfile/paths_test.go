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
		for _, suffix := range []string{"out", filepath.Join("reports", "out")} {
			if err := CheckDistinct(filepath.Join(path, suffix), other); err == nil {
				t.Fatalf("accepted a file as an output directory for %q", suffix)
			}
		}
		link := filepath.Join(dir, "file-alias")
		if err := os.Symlink(path, link); err != nil {
			t.Skip(err)
		}
		if _, err := Resolve(filepath.Join(link, "reports", "out")); err == nil {
			t.Fatal("accepted a link to a file as an output directory")
		}
	})
}

func TestParentTraversalBeforeResolvingNewOutputs(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(filepath.Join(data, "blocks"), 0700); err != nil {
		t.Fatal(err)
	}
	want, err := Resolve(filepath.Join(dir, "reports", "a"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := Resolve(data + filepath.FromSlash("/../reports/a"))
	if err != nil || got != want {
		t.Fatalf("ordinary parent %q, want %q (%v)", got, want, err)
	}
	if _, err := Resolve(filepath.Join(dir, "new..directory", "a")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "current")
	if err := os.Symlink(filepath.Join(data, "blocks"), link); err != nil {
		t.Skip(err)
	}
	parent := link + filepath.FromSlash("/..")
	actual, err := os.Stat(parent)
	if err != nil {
		t.Skip(err)
	}
	lexical, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Resolve(parent + filepath.FromSlash("/reports/a"))
	if (err == nil) != os.SameFile(actual, lexical) {
		t.Errorf("wrong traversal result: %v", err)
	}
}
