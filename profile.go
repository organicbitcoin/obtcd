// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"strings"

	"github.com/btcsuite/btcd/addrmgr"
)

// serveProfile owns the listener until shutdown. Keep the redirect local
// to this server so another startup cannot register "/" twice.
func serveProfile(listener net.Listener) func() error {
	mux := http.NewServeMux()
	mux.Handle("/debug/pprof/", http.DefaultServeMux)
	mux.Handle("/", http.RedirectHandler("/debug/pprof", http.StatusSeeOther))
	server := &http.Server{Handler: mux}
	done := make(chan struct{})
	btcdLog.Infof("Profile server listening on %s", listener.Addr())
	go func() {
		defer close(done)
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			btcdLog.Errorf("Profile server: %v", err)
		}
	}()
	return func() error {
		err := server.Close()
		<-done
		return err
	}
}

// The runtime's stop functions do not return write errors. A buffered
// writer retains the first failure until Flush, after the runtime stops.
type profileOutput struct {
	file   *os.File
	writer *bufio.Writer
}

func (o *profileOutput) close() error {
	if o.file == nil {
		return nil
	}
	err := errors.Join(o.writer.Flush(), o.file.Close())
	o.file = nil
	return err
}

type fileProfiles struct {
	cpu, heap, execution                  profileOutput
	cpuRunning, traceRunning, collectHeap bool
}

// Check the directory entry before O_CREATE so even a failed attempt
// cannot leave a new empty peer cache or configuration file behind.
func sameProfileEntry(output, node string) bool {
	if node == "" {
		return false
	}
	a, b := filepath.Base(output), filepath.Base(node)
	foldCase := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	if a != b && (!foldCase || !strings.EqualFold(a, b)) {
		return false
	}
	parent, err := os.Stat(filepath.Dir(output))
	if err != nil {
		return false
	}
	other, err := os.Stat(filepath.Dir(node))
	return err == nil && os.SameFile(parent, other)
}

// A profile is opened before the block database. Keep the entire ffldb
// directory available for block and metadata files, including files that
// will only be created on the next flush.
func checkProfileDatabase(c *config, dbDir string) error {
	for _, path := range []string{c.CPUProfile, c.MemoryProfile, c.TraceProfile} {
		if path == "" {
			continue
		}
		conflict := fmt.Errorf("profile %q uses the block database %q", path, dbDir)
		// The database directory might not exist on a first startup.
		if sameProfileEntry(path, dbDir) {
			return conflict
		}
		db, err := os.Stat(dbDir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
			absolute = resolved
		}
		// Compare actual directories so an operator can use relative
		// paths and a mounted data directory with different spellings.
		for dir := filepath.Dir(absolute); ; dir = filepath.Dir(dir) {
			info, err := os.Stat(dir)
			if err != nil {
				return err
			}
			if os.SameFile(info, db) {
				return conflict
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	return nil
}

// Open all destinations before truncating any. Comparing the open files
// also detects hard links and symlinks to the same output.
func (p *fileProfiles) open(c *config) error {
	if c.CPUProfile == "" && c.MemoryProfile == "" && c.TraceProfile == "" {
		return nil
	}
	outputs := []struct {
		path string
		out  *profileOutput
		info os.FileInfo
	}{
		{path: c.CPUProfile, out: &p.cpu},
		{path: c.MemoryProfile, out: &p.heap},
		{path: c.TraceProfile, out: &p.execution},
	}
	var logPath, peersPath string
	if c.LogDir != "" {
		logPath = filepath.Join(c.LogDir, defaultLogFilename)
	}
	if c.DataDir != "" {
		peersPath = filepath.Join(c.DataDir, addrmgr.PeersFileName)
	}
	nodeFiles := []struct{ name, path string }{
		{"configuration", c.ConfigFile}, {"log", logPath}, {"peer snapshot", peersPath},
	}
	for i, dest := range outputs {
		if dest.path == "" {
			continue
		}
		for _, node := range nodeFiles {
			if sameProfileEntry(dest.path, node.path) {
				return fmt.Errorf("profile %q uses the node %s file", dest.path, node.name)
			}
		}
		file, err := os.OpenFile(dest.path, os.O_CREATE|os.O_WRONLY, 0o666)
		if err != nil {
			return err
		}
		dest.out.file = file
		dest.out.writer = bufio.NewWriter(file)
		info, err := file.Stat()
		if err != nil {
			return err
		}
		for _, prev := range outputs[:i] {
			if prev.info != nil && os.SameFile(prev.info, info) {
				return fmt.Errorf("multiple profiles use the same file %q", dest.path)
			}
		}
		outputs[i].info = info
	}
	// Keep an accidentally reused node file and all previous profiles
	// intact. Compare identities so alternate spellings work as well.
	for _, node := range nodeFiles {
		if node.path == "" {
			continue
		}
		info, err := os.Stat(node.path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		for _, dest := range outputs {
			if dest.info != nil && os.SameFile(info, dest.info) {
				return fmt.Errorf("profile %q uses the node %s file", dest.path, node.name)
			}
		}
	}
	for _, dest := range outputs {
		if dest.info != nil && dest.info.Mode().IsRegular() {
			if err := dest.out.file.Truncate(0); err != nil {
				return err
			}
		}
	}
	return nil
}

// The caller must defer stop before starting, including on partial startup.
func (p *fileProfiles) start(c *config) error {
	if err := p.open(c); err != nil {
		return fmt.Errorf("open profile outputs: %w", err)
	}
	if p.cpu.file != nil {
		if err := pprof.StartCPUProfile(p.cpu.writer); err != nil {
			return fmt.Errorf("start CPU profile: %w", err)
		}
		p.cpuRunning = true
	}
	if p.execution.file != nil {
		if err := trace.Start(p.execution.writer); err != nil {
			return fmt.Errorf("start execution trace: %w", err)
		}
		p.traceRunning = true
	}
	p.collectHeap = p.heap.file != nil
	return nil
}

func (p *fileProfiles) stop() error {
	if p.traceRunning {
		trace.Stop()
		p.traceRunning = false
	}
	var heapErr error
	if p.collectHeap {
		runtime.GC()
		heapErr = pprof.WriteHeapProfile(p.heap.writer)
		p.collectHeap = false
	}
	if p.cpuRunning {
		pprof.StopCPUProfile()
		p.cpuRunning = false
	}
	return errors.Join(heapErr, p.execution.close(), p.heap.close(), p.cpu.close())
}
