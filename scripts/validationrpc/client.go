// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package validationrpc provides read-only connection checks shared by
// the expiry validator and replay auditor.
package validationrpc

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/rpcclient"
)

// NewClient uses HTTP POST and enables TLS when a certificate is specified.
func NewClient(host, user, pass, certPath string) (*rpcclient.Client, error) {
	cfg := &rpcclient.ConnConfig{Host: host, User: user, Pass: pass, HTTPPostMode: true, DisableTLS: certPath == ""}
	if certPath != "" {
		cert, err := os.ReadFile(filepath.Clean(certPath))
		if err != nil {
			return nil, fmt.Errorf("read RPC certificate: %w", err)
		}
		if !x509.NewCertPool().AppendCertsFromPEM(cert) {
			return nil, errors.New("no valid PEM certificates in RPC certificate file")
		}
		cfg.Certificates = cert
	}
	return rpcclient.New(cfg, nil)
}

// Height rejects RPC heights that cannot be used as signed block heights.
func Height(client *rpcclient.Client) (int32, error) {
	n, err := client.GetBlockCount()
	if err != nil {
		return 0, err
	}
	if n < 0 || n > math.MaxInt32 {
		return 0, fmt.Errorf("block height out of range: %d", n)
	}
	return int32(n), nil
}

// Chain returns the actual node network without requesting version-specific
// softfork details. A reachable RPC host can still serve the wrong chain.
func Chain(client *rpcclient.Client) (string, error) {
	raw, err := client.RawRequest("getblockchaininfo", nil)
	if err != nil {
		return "", fmt.Errorf("query RPC network: %w", err)
	}
	var info struct {
		Chain string `json:"chain"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return "", fmt.Errorf("decode RPC network: %w", err)
	}
	if info.Chain == "" {
		return "", errors.New("missing RPC chain name")
	}
	return info.Chain, nil
}
