// Copyright (c) 2013-2016 The btcsuite developers
// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/internal/testsnapshot"
	"github.com/btcsuite/btcd/limits"
	"github.com/btcsuite/btcd/ossec"
	"github.com/btcsuite/btcd/wire"
	flags "github.com/jessevdk/go-flags"
)

const (
	// blockDbNamePrefix is the prefix for the block database name.  The
	// database type is appended to this value to form the full block
	// database name.
	blockDbNamePrefix = "blocks"
)

var (
	cfg *config
)

// winServiceMain is only invoked on Windows.  It detects when btcd is running
// as a service and reacts accordingly.
var winServiceMain func() (bool, error)

// btcdMain is the real main function for btcd.  It is necessary to work around
// the fact that deferred functions do not run when os.Exit() is called.  The
// optional serverChan parameter is mainly used by the service code to be
// notified with the server once it is setup so it can gracefully stop it when
// requested from the service control manager.
func btcdMain(serverChan chan<- *server) (result error) {
	// Some checks run after log initialization. Close the log on those
	// failures too, even when loadConfig does not return a configuration.
	defer func() {
		if err := closeLogRotator(); err != nil {
			fmt.Fprintln(os.Stderr, "Closing log file:", err)
			result = errors.Join(result, fmt.Errorf("close log file: %w", err))
		}
	}()
	tcfg, args, err := loadConfig()
	if err != nil {
		if err == errCommandComplete {
			return nil
		}
		var parseErr *flags.Error
		if errors.As(err, &parseErr) && parseErr.Type == flags.ErrHelp {
			return nil
		}
		return err
	}
	if len(args) != 0 {
		err := errors.New("obtcd does not accept positional arguments")
		fmt.Fprintln(os.Stderr, err)
		return err
	}
	cfg = tcfg

	// Get a channel that will be closed when a shutdown signal has been
	// triggered either from an OS signal such as SIGINT (Ctrl+C) or from
	// another subsystem such as the RPC server.
	interrupt, stopInterrupts := interruptListener()
	defer stopInterrupts()
	defer btcdLog.Info("Shutdown complete")

	// Show version at startup.
	btcdLog.Infof("Version %s", version())

	// Profiling is optional. A busy port must not prevent node startup.
	if cfg.Profile != "" {
		addr := net.JoinHostPort("", cfg.Profile)
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			btcdLog.Errorf("Unable to start profile server: %v", err)
		} else {
			stop := serveProfile(listener)
			defer func() {
				if err := stop(); err != nil {
					btcdLog.Errorf("Closing profile server: %v", err)
					result = errors.Join(result, fmt.Errorf("close profile server: %w", err))
				}
			}()
		}
	}

	if cfg.DbType == "ffldb" {
		if err := checkProfileDatabase(cfg, blockDbPath(cfg.DbType)); err != nil {
			btcdLog.Errorf("Unable to start profiling: %v", err)
			return err
		}
	}
	var profiles fileProfiles
	defer func() {
		if err := profiles.stop(); err != nil {
			btcdLog.Errorf("Closing profile outputs: %v", err)
			result = errors.Join(result, fmt.Errorf("close profile outputs: %w", err))
		}
	}()
	if err := profiles.start(cfg); err != nil {
		btcdLog.Errorf("Unable to start profiling: %v", err)
		return err
	}

	// Perform upgrades to btcd as new versions require it.
	if err := doUpgrades(); err != nil {
		btcdLog.Errorf("%v", err)
		return err
	}

	// Return now if an interrupt signal was triggered.
	if interruptRequested(interrupt) {
		return nil
	}

	// Load the block database.
	db, err := cfg.openConfiguredDB(interrupt)
	if err != nil {
		btcdLog.Errorf("%v", err)
		return err
	}
	defer func() {
		// Ensure the database is sync'd and closed on shutdown.
		btcdLog.Infof("Gracefully shutting down the database...")
		if err := db.Close(); err != nil {
			btcdLog.Errorf("Closing block database: %v", err)
			result = errors.Join(result, fmt.Errorf("close block database: %w", err))
		}
	}()
	if err := verifyObtcMainNet72hDatabase(db); err != nil {
		btcdLog.Errorf("%v", err)
		return err
	}

	// Return now if an interrupt signal was triggered.
	if interruptRequested(interrupt) {
		return nil
	}

	if cfg.DropAddrIndex || cfg.DropTxIndex || cfg.DropCfIndex {
		drops := indexers.IndexState{
			AddrIndex: cfg.DropAddrIndex,
			TxIndex:   cfg.DropTxIndex,
			CfIndex:   cfg.DropCfIndex,
		}
		err := indexers.DropIndexes(db, drops, interrupt)
		if err != nil {
			btcdLog.Errorf("%v", err)
		}
		return err
	}

	// Check compatibility before resetting any expiry index state.
	if err := checkPruning(db, cfg); err != nil {
		btcdLog.Errorf("%v", err)
		return err
	}

	// The config file is already created if it did not exist and the log
	// file has already been opened by now so we only need to allow
	// creating rpc cert and key files if they don't exist.
	unveilx(cfg.RPCKey, "rwc")
	unveilx(cfg.RPCCert, "rwc")
	unveilx(cfg.DataDir, "rwc")

	// drop unveil and tty
	pledgex("stdio rpath wpath cpath flock dns inet")

	return startNodeServer(db, serverChan, interrupt)
}

// A simultaneous stop must not hide a database or listener failure.
// Follow ordinary context wrappers, but leave joined errors intact so
// a failed cleanup is always reported.
func startupInterrupted(err error, interrupt <-chan struct{}) bool {
	if !interruptRequested(interrupt) || database.IsStorageUnavailable(err) {
		return false
	}
	for ; err != nil; err = errors.Unwrap(err) {
		if err == blockchain.ErrInterruptRequested || err == expiryindex.ErrRebuildInterrupted {
			return true
		}
	}
	return false
}

func startNodeServer(db database.DB, serverChan chan<- *server, interrupt <-chan struct{}) error {
	server, err := newServer(cfg.Listeners, cfg.AgentBlacklist,
		cfg.AgentWhitelist, db, activeNetParams.Params, interrupt)
	if err != nil {
		// A long-running index initialization can return its interrupt error
		// after the operator has requested shutdown.  Treat that as a clean
		// stop instead of a failed node startup.
		if startupInterrupted(err, interrupt) {
			return nil
		}
		btcdLog.Errorf("Unable to start server on %v: %v",
			cfg.Listeners, err)
		return err
	}
	return runNodeServer(server, serverChan, interrupt)
}

// runNodeServer keeps shutdown responsive even when the optional service
// consumer has not yet received the startup notification. Stop returns the
// original storage failure as well as errors from the final flush.
func runNodeServer(s *server, ready chan<- *server, interrupt <-chan struct{}) (result error) {
	defer func() {
		btcdLog.Infof("Gracefully shutting down the server...")
		if err := s.Stop(); err != nil {
			srvrLog.Errorf("Stopping server: %v", err)
			result = err
		}
		s.WaitForShutdown()
		srvrLog.Infof("Server shutdown complete")
	}()
	s.Start()
	var rpcStorageFailed <-chan struct{}
	if s.rpcServer != nil {
		rpcStorageFailed = s.rpcServer.storageFailed
	}
	for {
		select {
		case ready <- s:
			ready = nil // Notify the service exactly once.
		case <-interrupt:
			return nil
		case <-s.quit:
			// Scheduled and direct shutdown both close quit.
			return nil
		case <-s.syncManager.StorageFailed():
			return nil
		case <-rpcStorageFailed:
			return nil
		}
	}
}

// checkPruning reads the pruning flag and the existing indexes in a single
// view. Failure to open the view must not be interpreted as a fresh node.
func checkPruning(db database.DB, c *config) error {
	return db.View(func(tx database.Tx) error {
		pruned, err := tx.BeenPruned()
		if err != nil {
			return err
		}
		if !pruned && c.Prune == 0 {
			return nil
		}
		indexes := indexers.InitializedIndexes(tx)
		switch {
		case pruned && c.Prune == 0:
			return errors.New("--prune cannot be disabled on a previously pruned database")
		case pruned && c.TxIndex:
			return errors.New("--txindex cannot be enabled on a previously pruned database")
		case pruned && c.AddrIndex:
			return errors.New("--addrindex cannot be enabled on a previously pruned database")
		case pruned && indexers.CfIndexDropPending(tx):
			return errors.New("compact filter index drop interrupted on a pruned database, finish with --dropcfindex then restart with --nocfilters")
		case pruned && !indexes.CfIndex && !c.NoCFilters:
			return errors.New("compact filters require unpruned history to initialize, use --nocfilters with this database")
		case indexes.CfIndex && c.NoCFilters:
			return errors.New("pruning requires maintaining the existing compact filter index, remove --nocfilters or run --dropcfindex first")
		// Dropping the transaction index also drops the address index.
		// Require an explicit decision about the latter first.
		case indexes.AddrIndex:
			return errors.New("--prune requires removing the existing address index with --dropaddrindex first")
		case indexes.TxIndex:
			return errors.New("--prune requires removing the existing transaction index with --droptxindex first")
		}
		return nil
	})
}

// removeRegressionDB clears the legacy regtest database on startup.
func removeRegressionDB(dbPath string) error {
	if !cfg.RegressionTest {
		return nil
	}
	fi, err := os.Stat(dbPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	btcdLog.Infof("Removing regression test database from '%s'", dbPath)
	if fi.IsDir() {
		return os.RemoveAll(dbPath)
	}
	return os.Remove(dbPath)
}

// blockDbPath returns the path to the block database given a database type.
func blockDbPath(dbType string) string {
	return cfg.blockDbPath(dbType, activeNetParams)
}

// The configuration parser checks output paths before publishing either
// the global configuration or the selected network.
func (c *config) blockDbPath(dbType string, network *params) string {
	// The database name is based on the database type.
	dbName := blockDbNamePrefix + "_" + dbType
	if dbType == "sqlite" {
		dbName = dbName + ".db"
	}
	dbDir := c.DataDir
	if c.reusesMainNetDB(network) {
		dbDir = filepath.Join(filepath.Dir(c.DataDir), netName(&mainNetParams))
	}
	dbPath := filepath.Join(dbDir, dbName)
	return dbPath
}

// blockDbNetwork returns the framing network used by ffldb.  The private 72h
// rehearsal can explicitly reuse a Bitcoin mainnet database at its fork
// anchor, so its storage framing remains Bitcoin mainnet even though its P2P
// network magic is isolated.
func blockDbNetwork() wire.BitcoinNet {
	if reuseMainNetDBForObtcMainNet72h() {
		return wire.MainNet
	}
	return activeNetParams.Net
}

func reuseMainNetDBForObtcMainNet72h() bool {
	return cfg.reusesMainNetDB(activeNetParams)
}

func (c *config) reusesMainNetDB(network *params) bool {
	return c != nil && c.ObtcMainNet72h && c.ReuseMainNetDB72h &&
		network.Net == wire.ObtcMainNet72h
}

func verifyObtcMainNet72hDatabase(db database.DB) error {
	if !reuseMainNetDBForObtcMainNet72h() {
		return nil
	}

	expected, err := chainhash.NewHashFromStr(chaincfg.ObtcMainNet72hForkHash)
	if err != nil {
		return fmt.Errorf("parse obtcmainnet72h fork hash: %w", err)
	}
	err = blockchain.VerifyForkAnchor(db, chaincfg.ObtcMainNet72hForkHeight,
		*expected, chaincfg.ObtcMainNet72hParams.ForkDAAForkResetBits)
	if err != nil {
		return fmt.Errorf("verify obtcmainnet72h database: %w", err)
	}
	return nil
}

// warnMultipleDBs shows a warning if multiple block database types are detected.
// This is not a situation most users want.  It is handy for development however
// to support multiple side-by-side databases.
func warnMultipleDBs() {
	// This is intentionally not using the known db types which depend
	// on the database types compiled into the binary since we want to
	// detect legacy db types as well.
	dbTypes := []string{"ffldb", "leveldb", "sqlite"}
	duplicateDbPaths := make([]string, 0, len(dbTypes)-1)
	for _, dbType := range dbTypes {
		if dbType == cfg.DbType {
			continue
		}

		// Store db path as a duplicate db if it exists.
		dbPath := blockDbPath(dbType)
		if fileExists(dbPath) {
			duplicateDbPaths = append(duplicateDbPaths, dbPath)
		}
	}

	// Warn if there are extra databases.
	if len(duplicateDbPaths) > 0 {
		selectedDbPath := blockDbPath(cfg.DbType)
		btcdLog.Warnf("WARNING: There are multiple block chain databases "+
			"using different database types.\nYou probably don't "+
			"want to waste disk space by having more than one.\n"+
			"Your current database is located at [%v].\nThe "+
			"additional database is located at %v", selectedDbPath,
			duplicateDbPaths)
	}
}

// loadBlockDB loads (or creates when needed) the block database taking into
// account the selected database backend and returns a handle to it.  It also
// contains additional logic such warning the user if there are multiple
// databases which consume space on the file system and ensuring the regression
// test database is clean when in regression test mode.
func loadBlockDB() (database.DB, error) {
	// The memdb backend does not have a file path associated with it, so
	// handle it uniquely.  We also don't want to worry about the multiple
	// database type warnings when running with the memory database.
	if cfg.DbType == "memdb" {
		btcdLog.Infof("Creating block database in memory.")
		db, err := database.Create(cfg.DbType)
		if err != nil {
			return nil, err
		}
		return db, nil
	}

	warnMultipleDBs()

	// The database name is based on the database type.
	dbPath := blockDbPath(cfg.DbType)
	// Check before any regression database cleanup, including when a
	// tagged database directory has been copied to another network.
	if cfg.DbType == "ffldb" {
		if err := sharedutxo.CheckPath(dbPath); err != nil {
			return nil, err
		}
	}
	if cfg.ObtcTestNet || cfg.ObtcRegTest {
		if err := testsnapshot.CheckPath(dbPath); err != nil {
			return nil, err
		}
	}

	// The regression test is special in that it needs a clean database for
	// each run, so remove it now if it already exists.
	if err := removeRegressionDB(dbPath); err != nil {
		return nil, fmt.Errorf("reset regression database: %w", err)
	}

	btcdLog.Infof("Loading block database from '%s'", dbPath)
	db, err := database.Open(cfg.DbType, dbPath, blockDbNetwork())
	if err != nil {
		// An existing directory alone does not imply a usable ffldb.
		// Never fall through to Create on the shared mainnet path.
		if reuseMainNetDBForObtcMainNet72h() {
			return nil, fmt.Errorf("open obtcmainnet72h mainnet database %q: %w", dbPath, err)
		}

		// Return the error if it's not because the database doesn't
		// exist.
		if dbErr, ok := err.(database.Error); !ok || dbErr.ErrorCode !=
			database.ErrDbDoesNotExist {

			return nil, err
		}

		// Create the db if it does not exist.
		err = os.MkdirAll(cfg.DataDir, 0700)
		if err != nil {
			return nil, err
		}
		db, err = database.Create(cfg.DbType, dbPath, blockDbNetwork())
		if err != nil {
			return nil, err
		}
	}

	// The tagged snapshot path opens its own authenticated store. An
	// ordinary test node must not leave the second index behind.
	if cfg.DbType == "ffldb" {
		if err := db.View(sharedutxo.CheckAccess); err != nil {
			return nil, errors.Join(err, db.Close())
		}
	}
	if cfg.ObtcTestNet || cfg.ObtcRegTest {
		if err := db.View(testsnapshot.CheckUnmanaged); err != nil {
			return nil, errors.Join(err, db.Close())
		}
	}
	btcdLog.Info("Block database loaded")
	return db, nil
}

func unveilx(path string, perms string) {
	err := ossec.Unveil(path, perms)
	if err != nil {
		fmt.Fprintf(os.Stderr, "unveil failed: %v\n", err)
		os.Exit(1)
	}
}

func pledgex(promises string) {
	err := ossec.PledgePromises(promises)
	if err != nil {
		fmt.Fprintf(os.Stderr, "pledge failed: %v\n", err)
		os.Exit(1)
	}
}

func init() {
	pledgex("unveil stdio id rpath wpath cpath flock dns inet tty")
}

func main() {
	// If GOGC is not explicitly set, override GC percent.
	if os.Getenv("GOGC") == "" {
		// Block and transaction processing can cause bursty allocations.  This
		// limits the garbage collector from excessively overallocating during
		// bursts.  This value was arrived at with the help of profiling live
		// usage.
		debug.SetGCPercent(10)
	}

	// Up some limits.
	if err := limits.SetLimits(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to set limits: %v\n", err)
		os.Exit(1)
	}

	// Call serviceMain on Windows to handle running as a service.  When
	// the return isService flag is true, exit now since we ran as a
	// service.  Otherwise, just fall through to normal operation.
	if runtime.GOOS == "windows" {
		isService, err := winServiceMain()
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		if isService {
			os.Exit(0)
		}
	}

	// Work around defer not working after os.Exit()
	if err := btcdMain(nil); err != nil {
		os.Exit(1)
	}
}
