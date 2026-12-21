// Copyright (c) 2013-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"os"
	"os/signal"
	"sync"
)

// shutdownRequestChannel is used to initiate shutdown from one of the
// subsystems using the same code paths as when an interrupt signal is received.
var shutdownRequestChannel = make(chan struct{})

// interruptSignals defines the default signals to catch in order to do a proper
// shutdown.  This may be modified during init depending on the platform.
var interruptSignals = []os.Signal{os.Interrupt}

// interruptListener notifies the node of the first shutdown request and
// consumes repeated requests while it shuts down. Its caller must stop the
// listener even when startup fails before a signal arrives.
func interruptListener() (<-chan struct{}, func()) {
	interrupt := make(chan struct{})
	signals := make(chan os.Signal, 1)
	requests := shutdownRequestChannel
	stop, done := make(chan struct{}), make(chan struct{})
	signal.Notify(signals, interruptSignals...)

	go func() {
		defer close(done)
		stopping := false
		for {
			var reason string
			select {
			case <-stop:
				return
			case sig := <-signals:
				reason = "Received signal (" + sig.String() + ")"
			case <-requests:
				reason = "Shutdown requested"
			}
			if stopping {
				btcdLog.Infof("%s.  Already shutting down...", reason)
				continue
			}
			btcdLog.Infof("%s.  Shutting down...", reason)
			stopping = true
			close(interrupt)
		}
	}()

	return interrupt, sync.OnceFunc(func() {
		signal.Stop(signals)
		close(stop)
		<-done
	})
}

// interruptRequested returns true when the channel returned by
// interruptListener was closed.  This simplifies early shutdown slightly since
// the caller can just use an if statement instead of a select.
func interruptRequested(interrupted <-chan struct{}) bool {
	select {
	case <-interrupted:
		return true
	default:
	}

	return false
}
