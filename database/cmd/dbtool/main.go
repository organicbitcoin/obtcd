// Copyright (c) 2015-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btclog"
	flags "github.com/jessevdk/go-flags"
)

type usageError string

func (e usageError) Error() string { return string(e) }

// run keeps option defaults and output local to one invocation. Help is
// successful, invalid usage returns 2, and operational failures return 1.
func run(name string, args []string, out, errOut io.Writer) int {
	backend := btclog.NewBackend(out)
	cfg := &config{
		DataDir: filepath.Join(btcutil.AppDataDir("btcd", false), "data"),
		DbType:  "ffldb",
		log:     backend.Logger("MAIN"),
		out:     out,
	}
	dbLog := backend.Logger("BCDB")
	dbLog.SetLevel(btclog.LevelDebug)
	database.UseLogger(dbLog)
	parser := flags.NewNamedParser(name, flags.HelpFlag|flags.PassDoubleDash)
	if _, err := parser.AddGroup("Global Options", "", cfg); err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	for _, command := range []struct {
		name, summary, description string
		options                    any
	}{
		{"insecureimport", "Import raw blocks for testing only",
			"WARNING: This test tool does not verify chain rules or build a usable node chain state. Use a disposable database.",
			&importCmd{cfg: cfg, InFile: "bootstrap.dat", Progress: 10}},
		{"loadheaders", "Time loading and checking all block headers", "", &headersCmd{cfg: cfg}},
		{"fetchblock", "Fetch a block by hash", "", &fetchBlockCmd{cfg: cfg}},
		{"fetchblockregion", "Fetch a region of a block", "", &blockRegionCmd{cfg: cfg}},
	} {
		if _, err := parser.AddCommand(command.name, command.summary, command.description, command.options); err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
	}
	_, err := parser.ParseArgs(args)
	if err == nil {
		return 0
	}
	var parseErr *flags.Error
	var usage usageError
	if errors.As(err, &parseErr) {
		if parseErr.Type == flags.ErrHelp {
			parser.WriteHelp(out)
			return 0
		}
		fmt.Fprintln(errOut, err)
		return 2
	}
	fmt.Fprintln(errOut, err)
	if errors.As(err, &usage) {
		return 2
	}
	return 1
}

func main() {
	name := filepath.Base(os.Args[0])
	os.Exit(run(strings.TrimSuffix(name, filepath.Ext(name)), os.Args[1:], os.Stdout, os.Stderr))
}
