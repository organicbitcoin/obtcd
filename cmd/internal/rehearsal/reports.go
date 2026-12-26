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

	"github.com/btcsuite/btcd/cmd/internal/outputfile"
	"github.com/btcsuite/btcd/internal/pathutil"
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

// ValidateStorage checks the report and optional shadow destination
// before opening the source database or writing any output.
func ValidateStorage(sourcePath, shadowPath, reportPath string) error {
	source, err := pathutil.Resolve(sourcePath)
	if err != nil {
		return fmt.Errorf("resolve source path: %w", err)
	}
	var shadow string
	if shadowPath != "" {
		shadow, err = pathutil.Resolve(shadowPath)
		if err != nil {
			return fmt.Errorf("resolve shadow path: %w", err)
		}
		if pathutil.Overlap(source, shadow) {
			return errors.New("source and shadow database directories must be disjoint")
		}
	}
	if reportPath == "" {
		return nil
	}
	out, err := pathutil.Resolve(reportPath)
	if err != nil {
		return fmt.Errorf("resolve report path: %w", err)
	}
	if pathutil.Overlap(source, out) ||
		(shadow != "" && pathutil.Overlap(shadow, out)) {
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
		err := outputfile.Publish(filepath.Clean(path), func(w io.Writer) error {
			_, err := w.Write(body)
			return err
		})
		if err != nil {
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
