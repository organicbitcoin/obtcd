// Copyright (c) 2013-2017 The btcsuite developers
// Copyright (c) 2017 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/btcsuite/btcd/addrmgr"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/connmgr"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/mining/cpuminer"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/netsync"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/v2transport"

	"github.com/btcsuite/btclog"
	"github.com/jrick/logrotate/rotator"
)

// logWriter implements an io.Writer that outputs to both standard output and
// the write-end pipe of an initialized log rotator.
type logWriter struct{}

func (logWriter) Write(p []byte) (n int, err error) {
	n, err = os.Stdout.Write(p)
	// The rotator maintains its own byte count. Serialize file writes
	// with one another and with detaching the sink at shutdown.
	logRotatorMu.Lock()
	defer logRotatorMu.Unlock()
	if logRotator != nil {
		_, fileErr := logRotator.Write(p)
		err = errors.Join(err, fileErr)
	}
	return n, err
}

// Loggers per subsystem.  A single backend logger is created and all subsystem
// loggers created from it will write to the backend.  When adding new
// subsystems, add the subsystem logger variable here and to the
// subsystemLoggers map.
//
// Before file logging starts or after it stops, diagnostics still go to
// standard output.
var (
	// backendLog is the logging backend used to create all subsystem loggers.
	backendLog = btclog.NewBackend(logWriter{})

	// logRotatorMu protects the file sink and writes through it.
	logRotatorMu sync.Mutex
	logRotator   *rotator.Rotator

	adxrLog = backendLog.Logger("ADXR")
	amgrLog = backendLog.Logger("AMGR")
	cmgrLog = backendLog.Logger("CMGR")
	bcdbLog = backendLog.Logger("BCDB")
	btcdLog = backendLog.Logger("BTCD")
	chanLog = backendLog.Logger("CHAN")
	discLog = backendLog.Logger("DISC")
	indxLog = backendLog.Logger("INDX")
	minrLog = backendLog.Logger("MINR")
	peerLog = backendLog.Logger("PEER")
	rpcsLog = backendLog.Logger("RPCS")
	scrpLog = backendLog.Logger("SCRP")
	srvrLog = backendLog.Logger("SRVR")
	syncLog = backendLog.Logger("SYNC")
	txmpLog = backendLog.Logger("TXMP")
	v2trLog = backendLog.Logger(v2transport.Subsystem)
)

// Initialize package-global logger variables.
func init() {
	addrmgr.UseLogger(amgrLog)
	connmgr.UseLogger(cmgrLog)
	database.UseLogger(bcdbLog)
	blockchain.UseLogger(chanLog)
	expiryindex.UseLogger(indxLog)
	indexers.UseLogger(indxLog)
	mining.UseLogger(minrLog)
	cpuminer.UseLogger(minrLog)
	reap.UseLogger(minrLog)
	peer.UseLogger(peerLog)
	txscript.UseLogger(scrpLog)
	netsync.UseLogger(syncLog)
	mempool.UseLogger(txmpLog)
	v2transport.UseLogger(v2trLog)
}

// subsystemLoggers maps each subsystem identifier to its associated logger.
var subsystemLoggers = map[string]btclog.Logger{
	"ADXR":                adxrLog,
	"AMGR":                amgrLog,
	"CMGR":                cmgrLog,
	"BCDB":                bcdbLog,
	"BTCD":                btcdLog,
	"CHAN":                chanLog,
	"DISC":                discLog,
	"INDX":                indxLog,
	"MINR":                minrLog,
	"PEER":                peerLog,
	"RPCS":                rpcsLog,
	"SCRP":                scrpLog,
	"SRVR":                srvrLog,
	"SYNC":                syncLog,
	"TXMP":                txmpLog,
	v2transport.Subsystem: v2trLog,
}

// checkLogFile runs before creating the log directory or writing the
// first startup diagnostic. Compare file identities for existing aliases.
func checkLogFile(c *config, network *params, logFile string) error {
	if err := checkDatabaseOutputs(c.blockDbPath(c.DbType, network), "log file", logFile); err != nil {
		return fmt.Errorf("check log directory: %w", err)
	}
	info, err := os.Stat(logFile)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check log file: %w", err)
	}
	for _, node := range []struct{ name, path string }{
		{"configuration", c.ConfigFile},
		{"peer snapshot", filepath.Join(c.DataDir, addrmgr.PeersFileName)},
	} {
		other, err := os.Stat(node.path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("check log file against %s: %w", node.name, err)
		}
		if os.SameFile(info, other) {
			return fmt.Errorf("log file %q is also the %s file", logFile, node.name)
		}
	}
	return nil
}

// initLogRotator enables file logging and rotation in logFile's directory.
func initLogRotator(logFile string) error {
	logDir, _ := filepath.Split(logFile)
	err := os.MkdirAll(logDir, 0700)
	if err != nil {
		return fmt.Errorf("create log directory: %w", err)
	}
	r, err := rotator.New(logFile, 10*1024, false, 3)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}

	logRotatorMu.Lock()
	logRotator = r
	logRotatorMu.Unlock()
	return nil
}

// closeLogRotator waits for an in-flight write and detaches the file so
// late diagnostics cannot race with Close or write to a closed sink.
func closeLogRotator() error {
	logRotatorMu.Lock()
	r := logRotator
	logRotator = nil
	logRotatorMu.Unlock()
	if r == nil {
		return nil
	}
	return r.Close()
}

// setLogLevel sets the logging level for provided subsystem.  Invalid
// subsystems are ignored.  Uninitialized subsystems are dynamically created as
// needed.
func setLogLevel(subsystemID string, logLevel string) {
	// Ignore invalid subsystems.
	logger, ok := subsystemLoggers[subsystemID]
	if !ok {
		return
	}

	// Defaults to info if the log level is invalid.
	level, _ := btclog.LevelFromString(logLevel)
	logger.SetLevel(level)
}

// setLogLevels sets the log level for all subsystem loggers to the passed
// level.  It also dynamically creates the subsystem loggers as needed, so it
// can be used to initialize the logging system.
func setLogLevels(logLevel string) {
	// Configure all sub-systems with the new logging level.  Dynamically
	// create loggers as needed.
	for subsystemID := range subsystemLoggers {
		setLogLevel(subsystemID, logLevel)
	}
}

// directionString is a helper function that returns a string that represents
// the direction of a connection (inbound or outbound).
func directionString(inbound bool) string {
	if inbound {
		return "inbound"
	}
	return "outbound"
}

// pickNoun returns the singular or plural form of a noun depending
// on the count n.
func pickNoun(n uint64, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}
