// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"compress/gzip"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime/trace"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProfileServerLifecycle(t *testing.T) {
	client := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodGet, "http://localhost/", nil)
	require.NoError(t, err)
	_, original := http.DefaultServeMux.Handler(req)
	for i := range 4 {
		listener := startupListener(t)
		addr := listener.Addr().String()
		stop := serveProfile(listener)
		t.Cleanup(func() { require.NoError(t, stop()) })
		if i%2 == 0 {
			for _, path := range []string{"/", "/debug/pprof/"} {
				resp, err := client.Get("http://" + addr + path)
				require.NoError(t, err)
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, resp.Body.Close())
				require.NoError(t, err)
				if path == "/" {
					require.Equal(t, http.StatusSeeOther, resp.StatusCode)
					require.Equal(t, "/debug/pprof", resp.Header.Get("Location"))
				} else {
					require.Equal(t, http.StatusOK, resp.StatusCode)
					require.Contains(t, string(body), "goroutine")
				}
			}
		}
		// Also exercise shutdown immediately after launching Serve.
		require.NoError(t, stop())
		checkReleased(t, addr)
		_, pattern := http.DefaultServeMux.Handler(req)
		require.Equal(t, original, pattern)
	}
}

func TestProfileConflicts(t *testing.T) {
	for name, link := range map[string]func(string, string) error{
		"same file": nil, "hard link": os.Link, "symbolic link": os.Symlink,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			first := filepath.Join(dir, "profile")
			require.NoError(t, os.WriteFile(first, []byte("existing"), 0600))
			second := first
			if link != nil {
				second = filepath.Join(dir, "alias")
				if err := link(first, second); err != nil {
					t.Skipf("cannot create link: %v", err)
				}
			}
			for _, c := range []config{
				{CPUProfile: first, MemoryProfile: second},
				{CPUProfile: first, TraceProfile: second},
				{MemoryProfile: first, TraceProfile: second},
			} {
				var p fileProfiles
				err := p.start(&c)
				require.NoError(t, p.stop())
				require.ErrorContains(t, err, "same file")
				buf, err := os.ReadFile(first)
				require.NoError(t, err)
				require.Equal(t, "existing", string(buf))
			}
		})
	}
}

func TestProfileOpenFailure(t *testing.T) {
	dir := t.TempDir()
	before := filepath.Join(dir, "keep")
	require.NoError(t, os.WriteFile(before, []byte("keep"), 0600))
	var p fileProfiles
	err := p.start(&config{MemoryProfile: before, TraceProfile: dir})
	require.NoError(t, p.stop())
	require.ErrorContains(t, err, "open profile outputs")
	require.Nil(t, p.heap.file)
	buf, err := os.ReadFile(before)
	require.NoError(t, err)
	require.Equal(t, "keep", string(buf))
}

func TestProfileOutputFailure(t *testing.T) {
	var p fileProfiles
	path := filepath.Join(t.TempDir(), "profile")
	require.NoError(t, p.start(&config{MemoryProfile: path}))
	require.NoError(t, p.heap.file.Close())
	require.ErrorIs(t, p.stop(), os.ErrClosed)
	require.NoError(t, p.stop())
}

// Running two profilers in the same process must not let the failed
// second startup stop the first. Respect profiling requested by go test.
func TestProfileRuntime(t *testing.T) {
	if opt := flag.Lookup("test.cpuprofile"); trace.IsEnabled() || (opt != nil && opt.Value.String() != "") {
		t.Skip("test process already being profiled")
	}
	dir := t.TempDir()
	c := &config{
		CPUProfile:    filepath.Join(dir, "cpu"),
		MemoryProfile: filepath.Join(dir, "heap"),
		TraceProfile:  filepath.Join(dir, "trace"),
	}
	var p fileProfiles
	t.Cleanup(func() { require.NoError(t, p.stop()) })
	require.NoError(t, p.start(c))
	require.True(t, trace.IsEnabled())
	for _, tc := range []struct {
		opts    config
		message string
	}{
		{config{CPUProfile: filepath.Join(dir, "other.cpu")}, "start CPU profile"},
		{config{TraceProfile: filepath.Join(dir, "other.trace")}, "start execution trace"},
	} {
		var second fileProfiles
		err := second.start(&tc.opts)
		require.NoError(t, second.stop())
		require.ErrorContains(t, err, tc.message)
		require.True(t, trace.IsEnabled())
	}
	require.NoError(t, p.stop())
	require.False(t, trace.IsEnabled())
	for _, path := range []string{c.CPUProfile, c.MemoryProfile} {
		checkProfileFile(t, path)
	}
	data, err := os.ReadFile(c.TraceProfile)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(data, []byte("go 1.")))
}

func TestProfileNodeFiles(t *testing.T) {
	for _, target := range []string{"configuration", "log", "peer snapshot"} {
		t.Run(target, func(t *testing.T) {
			dir := t.TempDir()
			c := &config{
				ConfigFile: filepath.Join(dir, "node.conf"),
				LogDir:     dir,
				DataDir:    dir,
				CPUProfile: filepath.Join(dir, "old.cpu"),
			}
			logPath := filepath.Join(dir, defaultLogFilename)
			peers := filepath.Join(dir, "peers.json")
			files := []string{c.ConfigFile, logPath, peers, c.CPUProfile}
			for _, path := range files {
				require.NoError(t, os.WriteFile(path, []byte("keep"), 0600))
			}
			switch target {
			case "configuration":
				c.TraceProfile = c.ConfigFile
			case "log":
				c.TraceProfile = logPath
			case "peer snapshot":
				c.TraceProfile = filepath.Join(dir, "trace")
				require.NoError(t, os.Link(peers, c.TraceProfile))
			}
			var p fileProfiles
			err := p.open(c)
			require.NoError(t, p.stop())
			for _, path := range files {
				data, readErr := os.ReadFile(path)
				require.NoError(t, readErr)
				require.Equal(t, "keep", string(data), path)
			}
			require.ErrorContains(t, err, target)
		})
	}
}

func checkProfileFile(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	reader, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	profile, err := io.ReadAll(reader)
	require.NoError(t, reader.Close())
	require.NoError(t, err)
	require.NotEmpty(t, profile)
}

func TestProfileMissingNodeFile(t *testing.T) {
	dir := t.TempDir()
	c := &config{ConfigFile: filepath.Join(dir, "node.conf"), LogDir: dir, DataDir: dir}
	for _, path := range []string{c.ConfigFile, filepath.Join(dir, defaultLogFilename), filepath.Join(dir, "peers.json")} {
		c.MemoryProfile = path
		var p fileProfiles
		err := p.open(c)
		require.NoError(t, p.stop())
		require.ErrorContains(t, err, "uses the node")
		require.NoFileExists(t, path)
	}
}

func TestProfileDistinctPeerDirectories(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "peers.json")
	require.NoError(t, os.WriteFile(path, []byte("saved"), 0600))
	other := filepath.Join(t.TempDir(), "peers.json")
	var profiles fileProfiles
	require.NoError(t, profiles.start(&config{DataDir: dir, MemoryProfile: other}))
	require.NoError(t, profiles.stop())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "saved", string(data))
	checkProfileFile(t, other)
}

func TestProfileNewFileInDatabase(t *testing.T) {
	root := t.TempDir()
	db := filepath.Join(root, "blocks_ffldb")
	metadata := filepath.Join(db, "metadata")
	require.NoError(t, os.MkdirAll(metadata, 0700))
	alias := filepath.Join(root, "index")
	require.NoError(t, os.Symlink(metadata, alias))
	output := filepath.Join(alias, "new.trace")
	cfg := &config{TraceProfile: output}
	require.ErrorContains(t, checkProfileDatabase(cfg, db), "block database")
	require.NoFileExists(t, output)

	cfg.TraceProfile = filepath.Join(root, "blocks_ffldb.backup", "new.trace")
	require.NoError(t, os.Mkdir(filepath.Dir(cfg.TraceProfile), 0700))
	require.NoError(t, checkProfileDatabase(cfg, db))
}
