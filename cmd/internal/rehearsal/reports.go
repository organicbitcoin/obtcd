// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

// Package rehearsal provides shared file handling for offline node checks.
package rehearsal

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/btcsuite/btcd/wire"
)

// DBNet resolves the network used to open a legacy node database.
func DBNet(network string) (wire.BitcoinNet, error) {
	switch strings.ToLower(strings.TrimSpace(network)) {
	case "mainnet", "main":
		return wire.MainNet, nil
	case "testnet3", "testnet":
		return wire.TestNet3, nil
	case "testnet4":
		return wire.TestNet4, nil
	case "regtest", "regression":
		return wire.TestNet, nil
	case "simnet":
		return wire.SimNet, nil
	default:
		return 0, fmt.Errorf("unsupported --dbnet %q", network)
	}
}

// Resolve existing ancestors too, since an output directory can be new
// and its parent can be a symlink into the source database.
func resolvedPath(path string) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var suffix string
	for {
		_, err := os.Lstat(p)
		if err == nil {
			real, err := filepath.EvalSymlinks(p)
			if err != nil {
				return "", err
			}
			return filepath.Join(real, suffix), nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(p) == p {
			return "", err
		}
		suffix = filepath.Join(filepath.Base(p), suffix)
		p = filepath.Dir(p)
	}
}

func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	// Paths with different spelling can denote the same directory on a
	// case-insensitive filesystem.
	root, err := os.Stat(parent)
	if err != nil {
		return false
	}
	for p := child; ; p = filepath.Dir(p) {
		if info, err := os.Stat(p); err == nil && os.SameFile(root, info) {
			return true
		}
		if p == filepath.Dir(p) {
			return false
		}
	}
}

// ValidateStorage checks the report and optional shadow destination
// before opening the source database or writing any output.
func ValidateStorage(sourcePath, shadowPath, reportPath string) error {
	source, err := resolvedPath(sourcePath)
	if err != nil {
		return fmt.Errorf("resolve source path: %w", err)
	}
	var shadow string
	if shadowPath != "" {
		shadow, err = resolvedPath(shadowPath)
		if err != nil {
			return fmt.Errorf("resolve shadow path: %w", err)
		}
		if containsPath(source, shadow) || containsPath(shadow, source) {
			return errors.New("source and shadow database directories must be disjoint")
		}
	}
	if reportPath == "" {
		return nil
	}
	out, err := resolvedPath(reportPath)
	if err != nil {
		return fmt.Errorf("resolve report path: %w", err)
	}
	if containsPath(source, out) || containsPath(out, source) ||
		(shadow != "" && (containsPath(shadow, out) || containsPath(out, shadow))) {
		return errors.New("report path must be outside database directories")
	}
	parent, err := os.Stat(filepath.Dir(reportPath))
	if err != nil {
		return fmt.Errorf("report path parent: %w", err)
	}
	if !parent.IsDir() {
		return errors.New("report path parent is not a directory")
	}
	info, err := os.Lstat(filepath.Clean(reportPath))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && !info.Mode().IsRegular() {
		return errors.New("existing report must be a regular file")
	}
	return nil
}

// Publish writes identical JSON to the optional private report and stdout.
// Do not print a success result if the requested file was not published.
func Publish(path string, value any, stdout io.Writer) error {
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal result: %w", err)
	}
	body = append(body, '\n')
	if path != "" {
		if err := writeReport(filepath.Clean(path), body); err != nil {
			return fmt.Errorf("write result: %w", err)
		}
	}
	n, err := stdout.Write(body)
	if err == nil && n != len(body) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("write stdout: %w", err)
	}
	return nil
}

// Publish a complete result without truncating an existing file in place.
func writeReport(path string, body []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".obtc-report-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(body)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
