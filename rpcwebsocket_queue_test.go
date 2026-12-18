// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/websocket"
	"github.com/stretchr/testify/require"
)

// A closed transport can fail the current write before the queue is
// drained. That response needs a failure acknowledgement too.
func TestWSWriteAcknowledgements(t *testing.T) {
	for _, failure := range []bool{false, true} {
		name := "success"
		if failure {
			name = "closed transport"
		}
		t.Run(name, func(t *testing.T) {
			peer := make(chan *websocket.Conn, 1)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := websocket.Upgrade(w, r, nil, 0, 0)
				if err != nil {
					t.Error(err)
					return
				}
				peer <- c
			}))
			defer s.Close()
			dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
			conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(s.URL, "http"), nil)
			require.NoError(t, err)
			defer conn.Close()
			remote := <-peer
			defer remote.Close()
			c := newNotificationClient(&rpcServer{})
			c.conn = conn
			c.sendChan = make(chan wsResponse, 3)
			if failure {
				require.NoError(t, conn.Close())
			}
			acks := make([]chan bool, cap(c.sendChan))
			for i := range acks {
				acks[i] = make(chan bool, 2)
				c.SendMessage([]byte{byte('a' + i)}, acks[i])
			}
			c.wg.Add(1)
			go c.outHandler()
			defer c.Disconnect()
			if !failure {
				require.NoError(t, remote.SetReadDeadline(time.Now().Add(5*time.Second)))
				for i := range acks {
					kind, msg, err := remote.ReadMessage()
					require.NoError(t, err)
					require.Equal(t, websocket.TextMessage, kind)
					require.Equal(t, []byte{byte('a' + i)}, msg)
				}
				c.Disconnect()
			}
			stopped := make(chan struct{})
			go func() { c.WaitForShutdown(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("output handler did not exit")
			}
			require.True(t, c.Disconnected())
			for i, ack := range acks {
				require.Len(t, ack, 1, "reply %d", i)
				require.Equal(t, !failure, <-ack)
			}
			require.Empty(t, c.sendChan)
		})
	}
}

// Fill the queue before allowing a reader, then check every position,
// including a nil payload. Closing either input must wake an idle queue.
func TestWSNotificationQueue(t *testing.T) {
	for _, mode := range []string{"drain", "close input", "quit"} {
		t.Run(mode, func(t *testing.T) {
			in := make(chan any)
			out := make(chan any)
			quit := make(chan struct{})
			stopped := make(chan struct{})
			go func() { queueHandler(in, out, quit); close(stopped) }()
			defer func() {
				select {
				case <-quit:
				default:
					close(quit)
				}
			}()
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			for round := range 2 {
				for i := range 2048 {
					var item any = round*2048 + i
					if i == 3 {
						item = nil
					}
					select {
					case in <- item:
					case <-timer.C:
						t.Fatal("queue blocked")
					}
				}
				if mode != "drain" {
					break
				}
				for i := range 2048 {
					select {
					case item, ok := <-out:
						require.True(t, ok)
						var want any = round*2048 + i
						if i == 3 {
							want = nil
						}
						require.Equal(t, want, item)
					case <-timer.C:
						t.Fatal("reader blocked")
					}
				}
			}
			if mode == "quit" {
				close(quit)
			} else {
				close(in)
			}
			// The queue must close without a consumer to drain it.
			select {
			case <-stopped:
			case <-timer.C:
				t.Fatal("queue did not stop")
			}
			_, ok := <-out
			require.False(t, ok)
		})
	}
}

// Keep the consumer busy while a burst of block events arrives.
func BenchmarkWSNotificationBacklog(b *testing.B) {
	const size = 8192
	in, out := make(chan any), make(chan any)
	quit := make(chan struct{})
	go queueHandler(in, out, quit)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for range size {
			in <- true
		}
		for range size {
			<-out
		}
	}
	b.StopTimer()
	close(quit)
	<-out
}

// Mix reads with a sustained stream of new requests, so the queue both
// grows and reclaims consumed entries before it becomes empty.
func TestWSInterleavedNotifications(t *testing.T) {
	in, out := make(chan any), make(chan any)
	quit := make(chan struct{})
	defer close(quit)
	go queueHandler(in, out, quit)
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	sent, seen := 0, 0
	for sent < 8192 || seen < sent {
		var send chan any
		if sent < 8192 {
			send = in
		}
		select {
		case send <- sent:
			sent++
		case item, ok := <-out:
			if !ok || item != seen {
				t.Fatalf("got %v, want %d", item, seen)
			}
			seen++
		case <-timeout.C:
			t.Fatalf("sent %d, received %d", sent, seen)
		}
	}
}

func TestWSNotificationPipeline(t *testing.T) {
	c := newNotificationClient(&rpcServer{})
	c.ntfnChan = make(chan []byte)
	c.wg.Add(1)
	go c.notificationQueueHandler()
	t.Cleanup(func() { close(c.quit); c.WaitForShutdown() })
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	// Hold the first write while more notifications are queued.
	for i := range 64 {
		select {
		case c.ntfnChan <- []byte{byte(i)}:
		case <-timeout.C:
			t.Fatal("a pending write blocked notification producers")
		}
	}
	for i := range 64 {
		select {
		case r := <-c.sendChan:
			require.Equal(t, []byte{byte(i)}, r.msg)
			require.NotNil(t, r.doneChan)
			select {
			case r.doneChan <- true:
			case <-timeout.C:
				t.Fatal("write acknowledgement blocked")
			}
		case <-timeout.C:
			t.Fatalf("missing notification %d", i)
		}
	}
	require.Empty(t, c.sendChan)
}
