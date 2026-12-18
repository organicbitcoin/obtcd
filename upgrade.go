// Copyright (c) 2013-2014 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// dirEmpty returns whether or not the specified directory path is empty.
func dirEmpty(dirPath string) (bool, error) {
	f, err := os.Open(dirPath)
	if err != nil {
		return false, err
	}
	defer f.Close()

	// Read the names of a max of one entry from the directory.  When the
	// directory is empty, an io.EOF error will be returned, so allow it.
	names, err := f.Readdirnames(1)
	if err != nil && err != io.EOF {
		return false, err
	}

	return len(names) == 0, nil
}

// oldBtcdHomeDir returns the OS specific home directory btcd used prior to
// version 0.3.3.  This has since been replaced with btcutil.AppDataDir, but
// this function is still provided for the automatic upgrade path.
func oldBtcdHomeDir() string {
	// Search for Windows APPDATA first.  This won't exist on POSIX OSes.
	appData := os.Getenv("APPDATA")
	if filepath.IsAbs(appData) {
		return filepath.Join(appData, "btcd")
	}

	// Fall back to standard HOME directory that works for most POSIX OSes.
	home := os.Getenv("HOME")
	if filepath.IsAbs(home) {
		return filepath.Join(home, ".btcd")
	}

	// A relative fallback could point at an unrelated working tree.
	return ""
}

// legacyDirectory reports whether the given path is a real directory.
// Never traverse a link when looking for files to migrate automatically.
func legacyDirectory(path string) (bool, error) {
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !fi.IsDir() {
		return false, fmt.Errorf("expected a legacy directory at %q", path)
	}
	return true, nil
}

// removeEmptyLegacyDirectory leaves backups and unrecognized entries in
// place. A concurrent addition also makes the non-recursive removal fail.
func removeEmptyLegacyDirectory(path string) error {
	empty, err := dirEmpty(path)
	if err != nil {
		return err
	}
	if !empty {
		return nil
	}
	return os.Remove(path)
}

// moveLegacyEntry never replaces an existing destination. For a regular
// file, publish a second name before removing the old one. If a previous
// migration stopped between those steps, resume by checking file identity.
func moveLegacyEntry(src, dst string, info os.FileInfo) error {
	existing, err := os.Lstat(dst)
	if err == nil {
		if info.Mode().IsRegular() && os.SameFile(info, existing) {
			return os.Remove(src)
		}
		return fmt.Errorf("cannot move %q to %q: %w", src, dst, os.ErrExist)
	}
	if !os.IsNotExist(err) {
		return err
	}
	if info.IsDir() {
		return os.Rename(src, dst)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("unsupported legacy file %q", src)
	}
	if err := os.Link(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}

// upgradeDBPathNet moves one pre-0.2.0 database. LevelDB used a directory
// and SQLite used a regular file with the same old name.
func upgradeDBPathNet(oldDbPath, netName string) error {
	fi, err := os.Lstat(oldDbPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var name string
	switch {
	case fi.IsDir():
		name = blockDbNamePrefix + "_leveldb"
	case fi.Mode().IsRegular():
		name = blockDbNamePrefix + "_sqlite.db"
	default:
		return fmt.Errorf("unsupported legacy database %q", oldDbPath)
	}
	root := filepath.Join(filepath.Dir(cfg.DataDir), netName)
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	return moveLegacyEntry(oldDbPath, filepath.Join(root, name), fi)
}

// A configured home may be a symlink to a different installation. Only
// migrate entries in a legacy directory with an unambiguous location.
func legacyHome() (string, error) {
	home := oldBtcdHomeDir()
	if home == "" {
		return "", nil
	}
	info, err := os.Lstat(home)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", nil
	}
	return home, nil
}

func upgradeDBPaths() error {
	home, err := legacyHome()
	if err != nil || home == "" {
		return err
	}
	oldDbRoot := filepath.Join(home, "db")
	if ok, err := legacyDirectory(oldDbRoot); err != nil || !ok {
		return err
	}
	for _, db := range []struct{ name, network string }{
		{"btcd.db", "mainnet"},
		{"btcd_testnet.db", "testnet"},
		{"btcd_regtest.db", "regtest"},
	} {
		if err := upgradeDBPathNet(filepath.Join(oldDbRoot, db.name), db.network); err != nil {
			return fmt.Errorf("migrate %s database: %w", db.network, err)
		}
	}
	return removeEmptyLegacyDirectory(oldDbRoot)
}

// upgradeDataPaths moves the pre-0.3.3 application files before startup
// creates or reads the default configuration. An existing installation
// always takes precedence. Check both source types before moving either.
func upgradeDataPaths() error {
	oldHome, err := legacyHome()
	if err != nil || oldHome == "" {
		return err
	}
	newHome := defaultHomeDir
	if !filepath.IsAbs(newHome) || oldHome == newHome {
		return nil
	}
	if _, err := os.Lstat(newHome); !os.IsNotExist(err) {
		return err
	}

	oldConf := filepath.Join(oldHome, defaultConfigFilename)
	info, err := os.Lstat(oldConf)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	haveConf := err == nil
	if haveConf && !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular configuration file at %q", oldConf)
	}
	oldData := filepath.Join(oldHome, defaultDataDirname)
	haveData, err := legacyDirectory(oldData)
	if err != nil || (!haveConf && !haveData) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(newHome), 0700); err != nil {
		return err
	}
	if err := os.Mkdir(newHome, 0700); err != nil {
		return err
	}

	// Keep the original configuration until the data directory is in
	// place. If either step fails, remove only our new entries so the
	// operator can correct the problem and retry.
	newConf := filepath.Join(newHome, defaultConfigFilename)
	if haveConf {
		if err := os.Link(oldConf, newConf); err != nil {
			return errors.Join(err, os.Remove(newHome))
		}
	}
	if haveData {
		newData := filepath.Join(newHome, defaultDataDirname)
		if err := os.Rename(oldData, newData); err != nil {
			if haveConf {
				err = errors.Join(err, os.Remove(newConf))
			}
			return errors.Join(err, os.Remove(newHome))
		}
	}
	if haveConf {
		if err := os.Remove(oldConf); err != nil {
			return err
		}
	}
	return removeEmptyLegacyDirectory(oldHome)
}

// doUpgrades handles databases only after resolving the configured data
// root. An isolated node must leave the default installation alone.
func doUpgrades() error {
	if cfg.ConfigFile != defaultConfigFile || filepath.Dir(cfg.DataDir) != filepath.Clean(defaultDataDir) {
		return nil
	}
	return upgradeDBPaths()
}
