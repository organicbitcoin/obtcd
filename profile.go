// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"net"
	"net/http"
	_ "net/http/pprof"
)

// serveProfile owns the listener until shutdown. Keep the redirect local
// to this server so another startup cannot register "/" twice.
func serveProfile(listener net.Listener) func() error {
	mux := http.NewServeMux()
	mux.Handle("/debug/pprof/", http.DefaultServeMux)
	mux.Handle("/", http.RedirectHandler("/debug/pprof", http.StatusSeeOther))
	server := &http.Server{Handler: mux}
	done := make(chan struct{})
	btcdLog.Infof("Profile server listening on %s", listener.Addr())
	go func() {
		defer close(done)
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			btcdLog.Errorf("Profile server: %v", err)
		}
	}()
	return func() error {
		err := server.Close()
		<-done
		return err
	}
}
