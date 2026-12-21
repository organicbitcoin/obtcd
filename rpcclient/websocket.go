// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"errors"
	"io"
	"net"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/websocket"
)

// Every connection owns its I/O queues. A retiring writer can never consume
// messages intended for the next socket.
type wsConnection struct {
	conn       *websocket.Conn
	out        chan *jsonRequest
	done       chan struct{}
	readerDone chan struct{}
	// Protected by Client.requestLock. During registration new commands
	// stay on the client's request list. During replay they also join the
	// tail for this socket, until the writer has caught up.
	restored   bool
	replayTail []*jsonRequest
}

func (ws *wsConnection) send(req *jsonRequest) bool {
	select {
	case ws.out <- req:
		log.Tracef("Sending command [%s] with id %d", req.method, req.id)
		return true
	case <-ws.done:
		return false
	}
}

// connectSocket performs both initial and automatic connection attempts.
// Zero attempts means retry until shutdown. Only sleep between attempts.
func (c *Client) connectSocket(tries int) (*websocket.Conn, error) {
	var delay time.Duration
	for attempt := 1; ; attempt++ {
		if c.ctx.Err() != nil {
			return nil, ErrClientShutdown
		}
		conn, err := dialContext(c.ctx, c.config)
		if err == nil {
			return conn, nil
		}
		if c.ctx.Err() != nil {
			return nil, ErrClientShutdown
		}
		if attempt == tries {
			return nil, err
		}
		delay = min(delay+connectionRetryInterval, time.Minute)
		log.Infof("Failed to connect to %s: %v. Retrying in %v",
			c.config.Host, err, delay)
		select {
		case <-time.After(delay):
		case <-c.ctx.Done():
			return nil, ErrClientShutdown
		}
	}
}

// startSocket installs a connection under requestLock or during New.
// On reconnect only restoration commands are sent until replay starts.
func (c *Client) startSocket(conn *websocket.Conn, initial bool) *wsConnection {
	ws := &wsConnection{
		conn: conn, out: make(chan *jsonRequest, sendBufferSize),
		done: make(chan struct{}), readerDone: make(chan struct{}),
		restored: initial,
	}
	c.ws = ws
	c.connectedOnce = true
	if !initial {
		c.wsEpoch++
	}

	c.wg.Add(2)
	go c.wsInHandler(ws)
	go c.wsOutHandler(ws)
	if initial {
		if !c.config.DisableAutoReconnect {
			c.wg.Add(1)
			go c.wsReconnectHandler(ws)
		}
		c.notifyConnected(ws)
	}
	return ws
}

func (c *Client) notifyConnected(ws *wsConnection) {
	if c.ntfnHandlers == nil || c.ntfnHandlers.OnClientConnected == nil {
		return
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		select {
		case <-ws.done:
			return
		default:
			c.ntfnHandlers.OnClientConnected()
		}
	}()
}

// On cancellation the dialer and the socket owner can both observe a
// closed connection. Keep a cleanup error from masking the original failure.
func closeSocket(conn io.Closer) {
	if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Debugf("Closing RPC socket: %v", err)
	}
}

// disconnectLocked retires the indicated socket once. The caller must
// hold requestLock. Old handlers cannot disconnect a replacement.
func (c *Client) disconnectLocked(ws *wsConnection) {
	if ws == nil || c.ws != ws {
		return
	}
	c.ws = nil
	close(ws.done)
	closeSocket(ws.conn)
	if c.config.DisableAutoReconnect {
		c.doShutdown()
	}
	for e := c.requestList.Front(); e != nil; {
		next := e.Next()
		req := e.Value.(*jsonRequest)
		// Pending writes still in the queue can go out on a new socket.
		// Internal registrations are rebuilt on every connection.
		if c.config.DisableAutoReconnect || req.restore || req.failOnDisconnect {
			delete(c.requestMap, req.id)
			c.requestList.Remove(e)
			req.responseChan <- &Response{err: ErrClientDisconnect}
		}
		e = next
	}
}

func (c *Client) disconnectSocket(ws *wsConnection) {
	c.requestLock.Lock()
	defer c.requestLock.Unlock()
	c.disconnectLocked(ws)
}

func (c *Client) wsInHandler(ws *wsConnection) {
	defer c.wg.Done()
	defer close(ws.readerDone)
	defer c.disconnectSocket(ws)
	for {
		_, msg, err := ws.conn.ReadMessage()
		if err != nil {
			if c.shouldLogReadError(err) {
				log.Errorf("Websocket receive error from %s: %v", c.config.Host, err)
			}
			return
		}
		c.handleMessage(msg)
	}
}

func (c *Client) wsOutHandler(ws *wsConnection) {
	defer c.wg.Done()
	defer c.disconnectSocket(ws)
	for {
		select {
		case req := <-ws.out:
			if req.noReplay || req.method == "rescan" {
				// Order the first possible write against disconnect, without
				// holding the request lock across network I/O. A retired
				// writer must not claim work for the replacement socket.
				c.requestLock.Lock()
				if c.ws != ws {
					c.requestLock.Unlock()
					return
				}
				req.failOnDisconnect = true
				c.requestLock.Unlock()
			}
			if err := ws.conn.WriteMessage(websocket.TextMessage, req.marshalledJSON); err != nil {
				return
			}
		case <-ws.done:
			return
		}
	}
}

// wsReconnectHandler serializes connection replacement, registration, and
// replay. The old reader must finish processing its last response before
// we take a snapshot of subscriptions or outstanding requests.
func (c *Client) wsReconnectHandler(ws *wsConnection) {
	defer c.wg.Done()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ws.readerDone:
		}

		conn, err := c.connectSocket(0)
		if err != nil {
			return
		}
		c.requestLock.Lock()
		if c.ctx.Err() != nil {
			c.requestLock.Unlock()
			closeSocket(conn)
			return
		}
		ws = c.startSocket(conn, false)
		c.requestLock.Unlock()

		if err := c.reregisterNtfns(); err != nil {
			log.Warnf("Unable to re-establish notification state: %v", err)
			c.disconnectSocket(ws)
			// A server can accept the connection but consistently
			// reject a subscription. Avoid dialing in a tight loop.
			if err != ErrClientDisconnect {
				select {
				case <-time.After(connectionRetryInterval):
				case <-c.ctx.Done():
					return
				}
			}
			continue
		}
		c.resendRequests(ws)
	}
}

func (c *Client) resendRequests(ws *wsConnection) {
	// Include requests added during registration exactly once. Keep a
	// single sender until the backlog is queued, even if the socket writer
	// fills up. Never hold requestLock across a blocking send.
	c.requestLock.Lock()
	if ws != c.ws {
		c.requestLock.Unlock()
		return
	}
	pending := make([]*jsonRequest, 0, c.requestList.Len())
	for e := c.requestList.Front(); e != nil; e = e.Next() {
		pending = append(pending, e.Value.(*jsonRequest))
	}
	ws.restored = true
	for len(pending) > 0 {
		ws.replayTail = []*jsonRequest{}
		c.requestLock.Unlock()
		for _, req := range pending {
			if !ws.send(req) {
				return
			}
		}
		c.requestLock.Lock()
		if ws != c.ws {
			c.requestLock.Unlock()
			return
		}
		pending = ws.replayTail
	}
	ws.replayTail = nil
	c.requestLock.Unlock()
	c.notifyConnected(ws)
}

// subscriptionValues returns an array even for an empty filter.
func subscriptionValues[T comparable](set map[T]struct{}) []T {
	values := make([]T, 0, len(set))
	for value := range set {
		values = append(values, value)
	}
	return values
}

// Restore only acknowledged subscriptions. Internal requests belong to a
// single connection and must not be replayed as ordinary caller requests.
func (c *Client) reregisterNtfns() error {
	c.ntfnStateLock.Lock()
	state := c.ntfnState.Copy()
	c.ntfnStateLock.Unlock()

	restore := func(cmd interface{}) error {
		req, err := c.newRequest(cmd, false)
		if err != nil {
			return err
		}
		req.restore = true
		c.sendRequest(req, false)
		_, err = ReceiveFuture(req.responseChan)
		return err
	}

	// Install the explicitly loaded filter before enabling block events.
	if state.filterAddresses != nil {
		cmd := btcjson.NewLoadTxFilterCmd(true,
			subscriptionValues(state.filterAddresses),
			subscriptionValues(state.filterOutPoints))
		if err := restore(cmd); err != nil {
			return err
		}
	}
	if state.notifyBlocks {
		if err := restore(btcjson.NewNotifyBlocksCmd()); err != nil {
			return err
		}
	}
	if state.notifyNewTx {
		if err := restore(btcjson.NewNotifyNewTransactionsCmd(&state.notifyNewTxVerbose)); err != nil {
			return err
		}
	}
	if len(state.notifySpent) != 0 {
		ops := subscriptionValues(state.notifySpent)
		if err := restore(btcjson.NewNotifySpentCmd(ops)); err != nil {
			return err
		}
	}
	if len(state.notifyReceived) != 0 {
		addrs := subscriptionValues(state.notifyReceived)
		return restore(btcjson.NewNotifyReceivedCmd(addrs))
	}
	return nil
}
