// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Keep the admitted requests outstanding while all competitors try to
// reserve a slot, then release them and repeat.
func TestHTTPClientSlots(t *testing.T) {
	old := cfg
	t.Cleanup(func() { cfg = old })
	for _, tc := range []struct {
		name  string
		limit int
	}{
		{"disabled", 0}, {"one", 1}, {"several", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg = &config{RPCMaxClients: tc.limit}
			s := &rpcServer{}
			for range 2 {
				var wg sync.WaitGroup
				start := make(chan struct{})
				const requests = 8
				codes := make(chan int, requests)
				for range requests {
					wg.Add(1)
					go func() {
						defer wg.Done()
						w := httptest.NewRecorder()
						<-start
						if !s.reserveHTTPClient(w, "local") {
							codes <- w.Code
							return
						}
						codes <- http.StatusOK
					}()
				}
				close(start)
				wg.Wait()
				close(codes)
				counts := map[int]int{}
				for code := range codes {
					counts[code]++
				}
				require.Equal(t, tc.limit, counts[http.StatusOK])
				require.Equal(t, requests-tc.limit, counts[http.StatusServiceUnavailable])
				require.EqualValues(t, tc.limit, atomic.LoadInt32(&s.numClients))
				for range tc.limit {
					s.decrementClients()
				}
				require.Zero(t, atomic.LoadInt32(&s.numClients))
			}
		})
	}
}
