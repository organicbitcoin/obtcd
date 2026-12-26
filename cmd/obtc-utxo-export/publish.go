// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/btcsuite/btcd/cmd/internal/reapscan"
	"github.com/btcsuite/btcd/internal/pathutil"
)

func (w *jsonlGzipWriter) publishSnapshot(cfg *config, m *exportManifest) error {
	report := manifestPathFor(cfg.OutDir, m.SnapshotHeight, m.SnapshotHash)
	return w.publishWithReport(report, func() any {
		m.ExportFinishedAt = time.Now().UTC()
		m.DurationSeconds = m.ExportFinishedAt.Sub(m.ExportStartedAt).Seconds()
		m.SHA256, m.FileSHA256 = w.SHA256(), w.FileSHA256()
		return m
	})
}

// Build the report after gzip.Close has included the trailer in the file hash.
func (w *jsonlGzipWriter) publishWithReport(path string, describe func() any) error {
	return w.finish(func(temp string) error {
		return publishPair(temp, w.path, path, describe(), pathutil.ReplaceFile)
	})
}

// publishPair assumes a single writer in the output directory. Stage both
// files before changing either destination. Publish the report last so a
// failed install leaves the old report intact. A pair of renames cannot be
// atomic across a crash, so readers must still check the recorded hashes.
func publishPair(temp, data, report string, value any, rename func(string, string) error) error {
	dir, err := os.MkdirTemp(filepath.Dir(data), ".obtc-publish-*")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	next := filepath.Join(dir, "report.json")
	defer os.Remove(next)
	if err := reapscan.WriteJSON(next, value); err != nil {
		return fmt.Errorf("stage report: %w", err)
	}

	// Renaming the previous stream does not require space for a second
	// copy. Only remove the backup once its replacement is complete.
	previous := filepath.Join(dir, "previous.gz")
	info, err := os.Lstat(data)
	havePrevious := err == nil
	switch {
	case havePrevious:
		if !info.Mode().IsRegular() {
			return fmt.Errorf("data output must be a regular file: %s", data)
		}
		if err := rename(data, previous); err != nil {
			return err
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	installErr := rename(temp, data)
	installedData := installErr == nil
	if installedData {
		installErr = rename(next, report)
	}
	if installErr == nil {
		if havePrevious {
			if err := os.Remove(previous); err != nil {
				return fmt.Errorf("published both files but could not remove backup: %w", err)
			}
		}
		return nil
	}
	if havePrevious {
		if err := rename(previous, data); err != nil {
			return errors.Join(installErr, fmt.Errorf("restore failed, previous data retained at %s: %w", previous, err))
		}
	} else if installedData {
		return errors.Join(installErr, os.Remove(data))
	}
	return installErr
}
