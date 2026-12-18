// Copyright (c) 2017 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package netsync

import "github.com/btcsuite/btclog"

// Logging is disabled until a caller installs a logger with UseLogger.
var log btclog.Logger = btclog.Disabled

// DisableLog disables all library log output.
func DisableLog() {
	log = btclog.Disabled
}

// UseLogger sets the logger for this package.
func UseLogger(logger btclog.Logger) {
	log = logger
}
