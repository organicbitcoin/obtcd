// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"

	flags "github.com/jessevdk/go-flags"
)

func main() { os.Exit(runStatus(os.Args[1:], os.Stdout, os.Stderr, http.ListenAndServe)) }

func runStatus(args []string, out, errOut io.Writer, serve func(string, http.Handler) error) int {
	printAndExit := func(message string) int {
		if _, err := fmt.Fprintln(out, message); err != nil {
			_, _ = fmt.Fprintln(errOut, "write output:", err)
			return 1
		}
		return 0
	}

	cfg, err := loadConfig(args)
	if err != nil {
		if e, ok := err.(*flags.Error); ok && e.Type == flags.ErrHelp {
			return printAndExit(err.Error())
		}
		_, _ = fmt.Fprintln(errOut, err)
		return 2
	}
	if cfg.ShowVersion {
		return printAndExit("obtc-status version " + version())
	}
	logger := log.New(errOut, "", log.LstdFlags)
	var handler http.Handler
	if cfg.TestnetLab {
		server, err := newTestnetLabServer(cfg)
		if err != nil {
			logger.Print(err)
			return 1
		}
		handler = server.routes()

		logger.Printf("Starting obtc-status Testnet Lab dashboard on http://%s", cfg.Listen)
		logger.Printf("Lab manifest: %s", cfg.LabManifest)
		logger.Printf("Lab script: %s", cfg.LabScript)
		logger.Printf("JSON endpoint: http://%s/status", cfg.Listen)
		logger.Printf("Alerts endpoint: http://%s/alerts", cfg.Listen)
		logger.Printf("Health endpoint: http://%s/healthz", cfg.Listen)
	} else if cfg.Devnet {
		server, err := newDevnetServer(cfg)
		if err != nil {
			logger.Print(err)
			return 1
		}
		handler = server.routes()

		logger.Printf("Starting obtc-status Devnet dashboard on http://%s", cfg.Listen)
		logger.Printf("Devnet manifest: %s", cfg.DevnetManifest)
		logger.Printf("Devnet script: %s", cfg.DevnetScript)
		logger.Printf("JSON endpoint: http://%s/status", cfg.Listen)
		logger.Printf("Health endpoint: http://%s/healthz", cfg.Listen)
	} else {
		rpcCaller, err := newJSONRPCCaller(cfg)
		if err != nil {
			logger.Print(err)
			return 1
		}

		defer rpcCaller.httpClient.CloseIdleConnections()
		server := &statusServer{
			collector: &statusCollector{
				rpc:       rpcCaller,
				rpcServer: cfg.RPCServer,
				network:   cfg.NetworkName,
			},
			refresh: cfg.Refresh,
			timeout: cfg.RPCTimeout,
		}
		handler = server.routes()

		logger.Printf("Starting obtc-status on http://%s", cfg.Listen)
		logger.Printf("Reading node status from %s", cfg.RPCServer)
		logger.Printf("JSON endpoint: http://%s/status", cfg.Listen)
		logger.Printf("Health endpoint: http://%s/healthz", cfg.Listen)
	}

	if err := serve(cfg.Listen, handler); err != nil {
		logger.Printf("obtc-status listen failed: %v", err)
		return 1
	}
	return 0
}
