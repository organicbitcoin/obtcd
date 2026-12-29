// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

// Command obtc-snapshot creates or verifies pinned test snapshots offline.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/internal/testsnapshot"
)

func run(ctx context.Context, args []string, w, diagnostics io.Writer) error {
	if len(args) == 0 {
		return errors.New("choose pack, state or verify")
	}
	op := args[0]
	f := flag.NewFlagSet(op, flag.ContinueOnError)
	f.SetOutput(diagnostics)
	var net, db, out, source, pin string
	var height int
	f.StringVar(&net, "network", "", "obtctestnet or obtcregtest")
	switch op {
	case "pack", "state":
		f.StringVar(&db, "db", "", "stopped node blocks_ffldb directory (copied before opening)")
		f.IntVar(&height, "height", 0, "export end height or 0 for the durable tip")
		if op == "pack" {
			f.StringVar(&out, "out", "", "new compressed archive path outside the source")
		}
	case "verify":
		f.StringVar(&source, "source", "", "absolute archive path or HTTPS URL")
		f.StringVar(&pin, "pin", "", "trusted bytes:archive-sha256:state-sha256")
	default:
		return errors.New("choose pack, state or verify")
	}
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 || height < 0 || int64(height) > 1<<31-1 {
		return errors.New("invalid arguments or height")
	}
	var p *chaincfg.Params
	switch net {
	case "obtctestnet":
		p = &chaincfg.ObtcTestNetParams
	case "obtcregtest":
		p = &chaincfg.ObtcRegTestParams
	default:
		return errors.New("select --network obtctestnet or obtcregtest")
	}
	var result testsnapshot.Report
	var err error
	switch op {
	case "pack":
		result, err = testsnapshot.Pack(ctx, db, out, p, int32(height))
	case "state":
		result, err = testsnapshot.State(ctx, db, p, int32(height))
	case "verify":
		expected, e := testsnapshot.ParsePin(pin)
		if e != nil {
			return e
		}
		result, err = testsnapshot.Verify(ctx, p, source, expected)
	}
	if err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	cancel()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
