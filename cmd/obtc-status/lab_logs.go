// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

func summarizeLabLog(spec labLog, maxLines int) labLogSummary {
	summary := labLogSummary{Log: spec}
	lines, err := readRecentLogLines(spec.Path, maxLines)
	if err != nil {
		summary.Error = err.Error()
	}
	summary.ScannedLines = len(lines)
	for _, line := range lines {
		lower := strings.ToLower(line)
		// btclog severity tags can be the only indication of a problem.
		// Never discard a fatal line just because it mentions a disconnect.
		switch {
		case strings.Contains(lower, "[crt]") || strings.Contains(lower, "panic") ||
			strings.Contains(lower, "fatal") ||
			strings.Contains(lower, "corrupt"):
			summary.CriticalCount++
			summary.LastError = line
		case isBenignLabLogLine(lower):
			continue
		case strings.Contains(lower, "[err]") || strings.Contains(lower, "error") ||
			strings.Contains(lower, "failed") ||
			strings.Contains(lower, "auth failure"):
			summary.ErrorCount++
			summary.LastError = line
		case strings.Contains(lower, "[wrn]") || strings.Contains(lower, "warn"):
			summary.WarningCount++
			summary.LastWarning = line
		}
	}
	return summary
}

func summarizeLabLogForMode(spec labLog, maxLines int, deferMissing bool) labLogSummary {
	summary := summarizeLabLog(spec, maxLines)
	if !deferMissing || summary.Error == "" {
		return summary
	}
	if _, err := os.Stat(spec.Path); errors.Is(err, os.ErrNotExist) {
		summary.Error = ""
		summary.Deferred = true
	}
	return summary
}

func (s *testnetLabServer) deferMissingLogs() bool {
	return strings.TrimSpace(os.Getenv("OBTC_LAB_LOG_FETCH_SPEC")) != ""
}

func isBenignLabLogLine(lower string) bool {
	return strings.Contains(lower, "transport closed by client") ||
		(strings.Contains(lower, "websocket receive error") &&
			strings.Contains(lower, "unexpected eof"))
}

func readRecentLogLines(path string, maxLines int) ([]string, error) {
	if maxLines <= 0 {
		return nil, nil
	}
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("empty log path")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().IsRegular() {
		return tailFileLines(path, maxLines)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("log source %s is not a regular file or directory", path)
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	type fileInfo struct {
		path    string
		modTime time.Time
	}
	var files []fileInfo
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		} // Rotated between ReadDir and Info.
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		files = append(files, fileInfo{
			path:    filepath.Join(path, entry.Name()),
			modTime: info.ModTime(),
		})
	}
	// ReadDir supplies name order as a deterministic tie breaker when
	// rotations share a modification time.
	sort.SliceStable(files, func(i, j int) bool { return files[i].modTime.After(files[j].modTime) })
	// Read only as far back as needed. Reverse twice so each file's
	// lines, and the complete result, run oldest to newest.
	var lines []string
	var readErr error
	for _, file := range files {
		chunk, err := tailFileLines(file.path, maxLines-len(lines))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			readErr = fmt.Errorf("read %s: %w", file.path, err)
			break
		}
		slices.Reverse(chunk)
		lines = append(lines, chunk...)
		if len(lines) >= maxLines {
			break
		}
	}
	slices.Reverse(lines)
	return lines, readErr
}

func tailFileLines(path string, maxLines int) ([]string, error) {
	if maxLines <= 0 {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("log file %s is not regular", path)
	}
	return readLogTail(f, info.Size(), maxLines)
}

const (
	labLogChunk   = 32 << 10
	maxLabLogLine = 1 << 20
)

// Stop as soon as the requested records are complete. A fixed end offset
// keeps concurrent appends out of the sample. A short read (e.g. truncation
// during rotation) must not be reported as a successful empty scan.
func readLogTail(r io.ReaderAt, size int64, maxLines int) ([]string, error) {
	if maxLines <= 0 || size <= 0 {
		return nil, nil
	}
	buf := make([]byte, min(size, labLogChunk))
	lines := make([]string, 0, min(maxLines, 400))
	var suffix []byte
	for end := size; end > 0 && len(lines) < maxLines; {
		start := max(0, end-int64(len(buf)))
		chunk := buf[:end-start]
		if _, err := r.ReadAt(chunk, start); err != nil {
			return nil, err
		}
		text := string(chunk)
		for len(lines) < maxLines {
			i := strings.LastIndexByte(text, '\n')
			part := text[i+1:]
			if len(part)+len(suffix) > maxLabLogLine {
				return nil, fmt.Errorf("log record exceeds %d bytes", maxLabLogLine)
			}
			if i < 0 && start > 0 {
				// Fragments arrive right to left. Append in reverse so a line
				// spanning many chunks needs only linear work.
				fragment := chunk[:len(part)]
				slices.Reverse(fragment)
				suffix = append(suffix, fragment...)
				break
			}
			// A final newline terminates the previous record. It doesn't add
			// another empty one. Keep all other blank lines, like ScanLines.
			if start+int64(i+1) < size {
				slices.Reverse(suffix)
				line := part + string(suffix)
				lines = append(lines, strings.TrimSuffix(line, "\r"))
				suffix = suffix[:0]
			}
			if i < 0 {
				break
			}
			text = text[:i]
		}
		end = start
	}
	slices.Reverse(lines)
	return lines, nil
}
