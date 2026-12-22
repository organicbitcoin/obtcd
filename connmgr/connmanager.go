// Copyright (c) 2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package connmgr

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// maxFailedAttempts is the maximum number of successive failed connection
// attempts after which network failure is assumed and new connections will
// be delayed by the configured retry duration.
const maxFailedAttempts = 25

// ErrDialNil indicates that the connection manager has no dial function.
var ErrDialNil = errors.New("Config: Dial cannot be nil")

const (
	// maxRetryDuration bounds the linear backoff of a persistent peer.
	maxRetryDuration = 5 * time.Minute

	// defaultRetryDuration is the default duration of time for retrying
	// persistent connections.
	defaultRetryDuration = time.Second * 5

	// defaultTargetOutbound is the default number of outbound connections to
	// maintain.
	defaultTargetOutbound = uint32(8)
)

// ConnState represents the state of the requested connection.
type ConnState uint8

// ConnState can be either pending, established, disconnected or failed.  When
// a new connection is requested, it is attempted and categorized as
// established or failed depending on the connection result.  An established
// connection which was disconnected is categorized as disconnected.
const (
	ConnPending ConnState = iota
	ConnFailing
	ConnCanceled
	ConnEstablished
	ConnDisconnected
)

// ConnReq is the connection request to a network address. If permanent, the
// connection will be retried on disconnection. A request belongs to one
// manager. Use a fresh request when changing managers.
type ConnReq struct {
	// The following variables must only be used atomically.
	id uint64

	Addr      net.Addr
	Permanent bool

	conn       net.Conn
	state      ConnState
	dialing    bool
	registered bool
	// A manager's unique quit channel identifies the owner without
	// retaining its listeners or callbacks for the request's lifetime.
	owner      <-chan struct{}
	retry      *retryRequest
	stateMtx   sync.RWMutex
	retryDelay time.Duration
}

// updateState updates the state of the connection request.
func (c *ConnReq) updateState(state ConnState) {
	c.stateMtx.Lock()
	c.stopRetry()
	c.state = state
	// Registration leaves the initial dial reserved. Release it only
	// when the handler processes its result or cancels the request.
	if state != ConnPending {
		c.dialing = false
	}
	c.stateMtx.Unlock()
}

// beginDial reserves the request before assigning an ID so concurrent
// calls cannot register or dial it twice. Failed attempts can be retried.
func (cm *ConnManager) beginDial(c *ConnReq) bool {
	c.stateMtx.Lock()
	defer c.stateMtx.Unlock()
	if c.owner != nil && c.owner != cm.quit {
		return false
	}
	if c.dialing || (c.state != ConnPending && c.state != ConnFailing) {
		return false
	}
	c.stopRetry()
	c.owner = cm.quit
	c.dialing = true
	return true
}

// stopRetry invalidates both a running timer and an expiration already
// sent to the handler. The caller must hold stateMtx.
func (c *ConnReq) stopRetry() {
	if c.retry != nil {
		c.retry.timer.Stop()
		c.retry = nil
	}
}

// closeSocket releases a socket even if delivery was canceled. A peer can
// already have closed its side of an established connection.
func closeSocket(conn net.Conn) {
	if conn == nil {
		return
	}
	if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Debugf("Closing connection: %v", err)
	}
}

// closeConn releases an established connection. Only the connection
// handler owns this field.
func (c *ConnReq) closeConn() {
	closeSocket(c.conn)
	c.conn = nil
}

// ID returns a unique identifier for the connection request.
func (c *ConnReq) ID() uint64 {
	return atomic.LoadUint64(&c.id)
}

// State is the connection state of the requested connection.
func (c *ConnReq) State() ConnState {
	c.stateMtx.RLock()
	state := c.state
	c.stateMtx.RUnlock()
	return state
}

// String returns a human-readable string for the connection request.
func (c *ConnReq) String() string {
	// An automatic address may still be resolving during cancellation.
	c.stateMtx.RLock()
	addr := c.Addr
	c.stateMtx.RUnlock()
	if addr != nil {
		if name := addr.String(); name != "" {
			return fmt.Sprintf("%s (reqid %d)", name, c.ID())
		}
	}
	return fmt.Sprintf("reqid %d", c.ID())
}

// Config holds the configuration options related to the connection manager.
type Config struct {
	// Listeners defines a slice of listeners for which the connection
	// manager will take ownership of and accept connections.  When a
	// connection is accepted, the OnAccept handler will be invoked with the
	// connection.  Since the connection manager takes ownership of these
	// listeners, they will be closed when the connection manager is
	// stopped.
	//
	// This field will not have any effect if the OnAccept field is not
	// also specified.  It may be nil if the caller does not wish to listen
	// for incoming connections.
	Listeners []net.Listener

	// OnAccept is a callback that is fired when an inbound connection is
	// accepted.  It is the caller's responsibility to close the connection.
	// Failure to close the connection will result in the connection manager
	// believing the connection is still active and thus have undesirable
	// side effects such as still counting toward maximum connection limits.
	//
	// This field will not have any effect if the Listeners field is not
	// also specified since there couldn't possibly be any accepted
	// connections in that case.
	OnAccept func(net.Conn)

	// TargetOutbound is the number of outbound network connections to
	// maintain. Defaults to 8.
	TargetOutbound uint32

	// RetryDuration is the duration to wait before retrying connection
	// requests. Defaults to 5s.
	RetryDuration time.Duration

	// OnConnection is a callback that is fired when a new outbound
	// connection is established.
	OnConnection func(*ConnReq, net.Conn)

	// OnDisconnection is a callback that is fired when an outbound
	// connection is disconnected.
	OnDisconnection func(*ConnReq)

	// GetNewAddress is a way to get an address to make a network connection
	// to.  If nil, no new connections will be made automatically.
	GetNewAddress func() (net.Addr, error)

	// Dial connects to the address on the named network. It cannot be nil.
	// The manager owns any returned connection, including one returned
	// alongside an error. Success requires a non-nil connection.
	Dial func(net.Addr) (net.Conn, error)
}

// registerPending is used to register a pending connection attempt. By
// registering pending connection attempts we allow callers to cancel pending
// connection attempts before their successful or in the case they're not
// longer wanted.
type registerPending struct {
	c    *ConnReq
	done chan struct{} // nil for a staged asynchronous dial.
}

func (r registerPending) cancel() {
	r.c.updateState(ConnCanceled)
	if r.done != nil {
		close(r.done)
	}
}

// ConnOption is a functional option type for various connection operations.
type ConnOption func(*connOptions)

// connOptions holds the options for a connection operation.
type connOptions struct {
	triggerReconnect bool
}

// WithTriggerReconnect is a functional option that forces a reconnect attempt
// after disconnection, even for non-permanent peers.
func WithTriggerReconnect() ConnOption {
	return func(opts *connOptions) {
		opts.triggerReconnect = true
	}
}

// handleConnected is used to queue a successful connection.
type handleConnected struct {
	c    *ConnReq
	conn net.Conn
}

// handleDisconnected is used to remove a connection.
type handleDisconnected struct {
	id               uint64
	retry            bool
	triggerReconnect bool
}

// handleFailed is used to remove a pending connection.
type handleFailed struct {
	c   *ConnReq
	err error
}

// ConnManager provides a manager to handle network connections.
type ConnManager struct {
	// The following variables must only be used atomically.
	stop int32

	// Serialize handler registration with Stop. After Stop returns no
	// concurrent Start can add a handler to the wait group.
	lifecycleMu sync.Mutex
	started     bool
	nextID      uint64
	initial     map[uint64]registerPending // Only populated before Start.

	cfg            Config
	wg             sync.WaitGroup
	failedAttempts uint64
	requests       chan interface{}
	quit           chan struct{}
}

// Each expiration belongs to a particular attempt, not just a connection
// ID. A manual retry can succeed while the old timer is still pending.
type retryRequest struct {
	c       *ConnReq
	timer   *time.Timer
	replace bool
}

// scheduleRetry sends expirations through the connection handler so they
// are ordered with removal, dial results and shutdown.
func (cm *ConnManager) scheduleRetry(c *ConnReq, delay time.Duration, replace bool) {
	c.stateMtx.Lock()
	defer c.stateMtx.Unlock()
	if c.dialing {
		// A manual retry already picked up the failed request.
		return
	}
	c.stopRetry()
	req := &retryRequest{c: c, replace: replace}
	c.retry = req
	req.timer = time.AfterFunc(delay, func() {
		select {
		case cm.requests <- req:
		case <-cm.quit:
		}
	})
}

// take consumes a live expiration. A replacement retires the old ID
// before another caller can try to reuse it.
func (r *retryRequest) take() bool {
	c := r.c
	c.stateMtx.Lock()
	defer c.stateMtx.Unlock()
	if c.retry != r {
		return false
	}
	c.retry = nil
	if r.replace {
		c.state = ConnCanceled
	}
	return true
}

// nextRetryDelay runs on the handler. Limit each increment before adding
// it so even the largest configured duration cannot wrap to an immediate retry.
func (c *ConnReq) nextRetryDelay(interval time.Duration) time.Duration {
	c.retryDelay += min(interval, maxRetryDuration-c.retryDelay)
	return c.retryDelay
}

// retryConn schedules another dial for the same registered request.
func (cm *ConnManager) retryConn(c *ConnReq) {
	if atomic.LoadInt32(&cm.stop) != 0 {
		return
	}
	d := c.nextRetryDelay(cm.cfg.RetryDuration)
	log.Debugf("Retrying connection to %v in %v", c, d)
	cm.scheduleRetry(c, d, false)
}

// handleFailedConn retries permanent requests and replaces a failed
// automatic connection with a new request, backing off on repeated failure.
func (cm *ConnManager) handleFailedConn(c *ConnReq) {
	if atomic.LoadInt32(&cm.stop) != 0 {
		return
	}
	if c.Permanent {
		cm.retryConn(c)
	} else if cm.cfg.GetNewAddress != nil {
		cm.failedAttempts++
		if cm.failedAttempts >= maxFailedAttempts {
			log.Debugf("Max failed connection attempts reached: [%d] "+
				"-- retrying connection in: %v", maxFailedAttempts,
				cm.cfg.RetryDuration)
			cm.scheduleRetry(c, cm.cfg.RetryDuration, true)
		} else {
			cm.scheduleRetry(c, 0, true)
		}
	}
}

// connHandler handles all connection related requests.  It must be run as a
// goroutine.
//
// The connection handler makes sure that we maintain a pool of active outbound
// connections so that we remain connected to the network.  Connection requests
// are processed and mapped by their assigned ids.
func (cm *ConnManager) connHandler(initial map[uint64]registerPending) {
	pending := make(map[uint64]*ConnReq, len(initial))
	conns := make(map[uint64]*ConnReq, cm.cfg.TargetOutbound)
	for id, reg := range initial {
		pending[id] = reg.c
		if reg.done == nil {
			go cm.dial(reg.c)
		} else {
			close(reg.done)
		}
	}

out:
	for {
		select {
		case req := <-cm.requests:
			switch msg := req.(type) {

			case registerPending:
				if cm.acceptRequest(msg.c) {
					pending[msg.c.ID()] = msg.c
				}
				close(msg.done)

			case *retryRequest:
				if !msg.take() {
					continue
				}
				if msg.replace {
					delete(pending, msg.c.ID())
					go cm.NewConnReq()
				} else {
					go cm.Connect(msg.c)
				}

			case handleConnected:
				connReq := msg.c

				id := connReq.ID()
				if pending[id] != connReq || atomic.LoadInt32(&cm.stop) != 0 {
					closeSocket(msg.conn)
					log.Debugf("Ignoring connection for "+
						"canceled connreq=%v", connReq)
					continue
				}

				connReq.updateState(ConnEstablished)
				connReq.conn = msg.conn
				conns[id] = connReq
				log.Debugf("Connected to %v", connReq)
				connReq.retryDelay = 0
				cm.failedAttempts = 0

				delete(pending, id)

				if cm.cfg.OnConnection != nil {
					go cm.cfg.OnConnection(connReq, msg.conn)
				}

			case handleDisconnected:
				connReq, ok := conns[msg.id]
				if !ok {
					connReq, ok = pending[msg.id]
					if !ok {
						log.Errorf("Unknown connid=%d",
							msg.id)
						continue
					}

					// Pending connection was found, remove
					// it from pending map if we should
					// ignore a later, successful
					// connection.
					connReq.updateState(ConnCanceled)
					log.Debugf("Canceling: %v", connReq)
					delete(pending, msg.id)
					continue
				}

				// An existing connection was located, mark as
				// disconnected and execute disconnection
				// callback.
				log.Debugf("Disconnected from %v", connReq)
				delete(conns, msg.id)

				connReq.closeConn()

				// Only a retry of the same request remains pending. A
				// replacement gets its own ID, and an explicit reconnect
				// is independent of the automatic outbound target.
				retry := msg.retry && (connReq.Permanent || msg.triggerReconnect)
				if retry {
					connReq.updateState(ConnPending)
					pending[msg.id] = connReq
				} else {
					connReq.updateState(ConnDisconnected)
				}

				if cm.cfg.OnDisconnection != nil {
					go cm.cfg.OnDisconnection(connReq)
				}
				if retry {
					cm.retryConn(connReq)
				} else if msg.retry && cm.cfg.GetNewAddress != nil &&
					uint32(len(conns)) < cm.cfg.TargetOutbound {

					go cm.NewConnReq()
				}

			case handleFailed:
				connReq := msg.c

				if pending[connReq.ID()] != connReq {
					log.Debugf("Ignoring connection for "+
						"canceled conn req: %v", connReq)
					continue
				}

				connReq.updateState(ConnFailing)
				log.Debugf("Failed to connect to %v: %v",
					connReq, msg.err)
				cm.handleFailedConn(connReq)
			}

		case <-cm.quit:
			break out
		}
	}

	// No new results can reach the handler after it exits. Dials that
	// finish later close their own sockets. Shutdown does not request
	// reconnects or fire per-peer disconnection callbacks.
	for _, c := range pending {
		c.updateState(ConnCanceled)
	}
	for _, c := range conns {
		c.closeConn()
		c.updateState(ConnDisconnected)
	}

	log.Trace("Connection handler done")
	cm.wg.Done()
}

// acceptRequest publishes the ID only when the owner of the pending
// table accepts a request. Before Start this runs under lifecycleMu.
// Afterwards only the connection handler assigns IDs.
func (cm *ConnManager) acceptRequest(c *ConnReq) bool {
	c.stateMtx.Lock()
	defer c.stateMtx.Unlock()
	if atomic.LoadInt32(&cm.stop) != 0 || c.state == ConnCanceled {
		c.state, c.dialing = ConnCanceled, false
		return false
	}
	cm.nextID++
	c.owner, c.registered = cm.quit, true
	atomic.StoreUint64(&c.id, cm.nextID)
	return true
}

// register reserves an ID before resolving the address or dialing. Both
// operations can block, so the handler must be able to cancel them first.
func (cm *ConnManager) register(c *ConnReq) bool {
	reg := registerPending{c: c, done: make(chan struct{})}
	cm.lifecycleMu.Lock()
	started := cm.started
	if !started {
		if !cm.acceptRequest(c) {
			cm.lifecycleMu.Unlock()
			return false
		}
		cm.initial[c.ID()] = reg
	}
	cm.lifecycleMu.Unlock()

	if started {
		select {
		case cm.requests <- reg:
		case <-cm.quit:
			c.updateState(ConnCanceled)
			return false
		}
	}

	select {
	case <-reg.done:
		return atomic.LoadInt32(&cm.stop) == 0 && c.State() != ConnCanceled
	case <-cm.quit:
		// Once accepted, the handler also owns shutdown cleanup.
		return false
	}
}

// reportFailure hands an address or dial failure to the handler so it
// can decide whether to retry a still active request.
func (cm *ConnManager) reportFailure(c *ConnReq, err error) {
	select {
	case cm.requests <- handleFailed{c, err}:
	case <-cm.quit:
	}
}

// NewConnReq creates a new connection request and connects to the
// corresponding address.
func (cm *ConnManager) NewConnReq() {
	if atomic.LoadInt32(&cm.stop) != 0 || cm.cfg.GetNewAddress == nil {
		return
	}

	c := &ConnReq{}
	if !cm.register(c) {
		return
	}

	addr, err := cm.cfg.GetNewAddress()
	if err == nil && addr == nil {
		err = errors.New("address lookup returned no address")
	}
	if err != nil {
		cm.reportFailure(c, err)
		return
	}

	c.stateMtx.Lock()
	if c.state == ConnCanceled {
		c.stateMtx.Unlock()
		return
	}
	c.Addr = addr
	c.stateMtx.Unlock()
	cm.Connect(c)
}

// Connect assigns an id and dials a connection to the address of the
// connection request. Repeated calls for an in-flight, connected or
// closed request are ignored.
func (cm *ConnManager) Connect(c *ConnReq) {
	if atomic.LoadInt32(&cm.stop) != 0 {
		return
	}

	if !cm.beginDial(c) {
		return
	}

	if c.ID() == 0 && !cm.register(c) {
		return
	}
	cm.dial(c)
}

// ConnectAsync requests a connection without waiting for network I/O.
// Before Start, reserve the slot synchronously without launching a worker.
// Use RemoveRequest to withdraw an asynchronous request at any point.
func (cm *ConnManager) ConnectAsync(c *ConnReq) {
	cm.lifecycleMu.Lock()
	defer cm.lifecycleMu.Unlock()
	if atomic.LoadInt32(&cm.stop) != 0 {
		return
	}
	if cm.started {
		go cm.Connect(c)
		return
	}
	if cm.beginDial(c) && cm.acceptRequest(c) {
		cm.initial[c.ID()] = registerPending{c: c}
	}
}

// dial runs only after a request has a slot in the pending table.
func (cm *ConnManager) dial(c *ConnReq) {
	if atomic.LoadInt32(&cm.stop) != 0 || c.State() == ConnCanceled {
		return
	}
	if c.Addr == nil {
		cm.reportFailure(c, errors.New("connection request has no address"))
		return
	}

	log.Debugf("Attempting to connect to %v", c)

	conn, err := cm.cfg.Dial(c.Addr)
	if err == nil && conn == nil {
		err = errors.New("dial returned no connection")
	}
	if err != nil {
		// A dial adapter can fail during setup after opening its socket.
		// Release it even if the request has already been canceled.
		closeSocket(conn)
		cm.reportFailure(c, err)
		return
	}

	select {
	case cm.requests <- handleConnected{c, conn}:
	case <-cm.quit:
		closeSocket(conn)
	}
}

// Disconnect disconnects the connection corresponding to the given connection
// id. Permanent connections are retried with an increasing backoff
// duration. Functional options can be used to modify behavior, such as forcing
// a reconnect attempt via WithTriggerReconnect.
func (cm *ConnManager) Disconnect(id uint64, options ...ConnOption) {
	if cm.cancelBeforeStart(id) {
		return
	}
	opts := connOptions{}
	for _, option := range options {
		option(&opts)
	}

	select {
	case cm.requests <- handleDisconnected{
		id: id, retry: true, triggerReconnect: opts.triggerReconnect,
	}:
	case <-cm.quit:
	}
}

// RemoveRequest withdraws a request even when its asynchronous Connect
// has not registered an ID yet. Once registered, the connection handler
// owns cancellation and socket cleanup as it does for Remove.
func (cm *ConnManager) RemoveRequest(c *ConnReq) {
	c.stateMtx.Lock()
	if c.owner != nil && c.owner != cm.quit {
		c.stateMtx.Unlock()
		return
	}
	if !c.registered {
		c.state = ConnCanceled
		c.dialing = false
		c.stateMtx.Unlock()
		return
	}
	c.stateMtx.Unlock()
	cm.Remove(c.ID())
}

// cancelBeforeStart handles removals while no handler can receive them.
// It returns false once the handler owns the request table.
func (cm *ConnManager) cancelBeforeStart(id uint64) bool {
	cm.lifecycleMu.Lock()
	defer cm.lifecycleMu.Unlock()
	if atomic.LoadInt32(&cm.stop) != 0 {
		return true
	}
	if cm.started {
		return false
	}
	if reg, ok := cm.initial[id]; ok {
		delete(cm.initial, id)
		reg.cancel()
	}
	return true
}

// Remove removes the connection corresponding to the given connection id from
// known connections.
//
// NOTE: This method can also be used to cancel a lingering connection attempt
// that hasn't yet succeeded.
func (cm *ConnManager) Remove(id uint64) {
	if cm.cancelBeforeStart(id) {
		return
	}

	select {
	case cm.requests <- handleDisconnected{id: id, retry: false}:
	case <-cm.quit:
	}
}

// listenHandler accepts incoming connections on a given listener.  It must be
// run as a goroutine.
func (cm *ConnManager) listenHandler(listener net.Listener) {
	defer cm.wg.Done()
	if atomic.LoadInt32(&cm.stop) != 0 {
		return
	}
	addr := listener.Addr()
	log.Infof("Server listening on %s", addr)
	var delay time.Duration
	for atomic.LoadInt32(&cm.stop) == 0 {
		conn, err := listener.Accept()
		if conn == nil && err == nil {
			err = errors.New("accept returned no connection")
		}
		if err != nil {
			closeSocket(conn)
			if atomic.LoadInt32(&cm.stop) != 0 || errors.Is(err, net.ErrClosed) {
				break
			}

			// Back off on repeated errors (for example, exhausted file
			// descriptors) without delaying shutdown or other listeners.
			if delay == 0 {
				delay = 5 * time.Millisecond
			} else {
				delay = min(2*delay, time.Second)
			}
			log.Errorf("Can't accept connection: %v (retry in %v)", err, delay)
			select {
			case <-time.After(delay):
			case <-cm.quit:
			}
			continue
		}
		delay = 0
		// A listener can complete an accept concurrently with Close.
		// Do not hand a new socket to the caller during shutdown.
		if atomic.LoadInt32(&cm.stop) != 0 {
			closeSocket(conn)
			break
		}
		go cm.cfg.OnAccept(conn)
	}

	log.Tracef("Listener handler done for %s", addr)
}

// Start launches the connection manager and begins connecting to the network.
func (cm *ConnManager) Start() {
	cm.lifecycleMu.Lock()
	if cm.started || atomic.LoadInt32(&cm.stop) != 0 {
		cm.lifecycleMu.Unlock()
		return
	}
	cm.started = true
	initial := cm.initial
	reserved := len(initial)
	cm.initial = nil
	cm.wg.Add(1 + len(cm.cfg.Listeners))
	cm.lifecycleMu.Unlock()

	log.Trace("Connection manager started")
	go cm.connHandler(initial)

	// New retains listeners only when OnAccept is configured.
	for _, listener := range cm.cfg.Listeners {
		go cm.listenHandler(listener)
	}

	if cm.cfg.GetNewAddress == nil {
		return
	}
	for i := uint64(reserved); i < uint64(cm.cfg.TargetOutbound); i++ {
		go cm.NewConnReq()
	}
}

// Wait blocks until the connection manager halts gracefully.
func (cm *ConnManager) Wait() {
	cm.wg.Wait()
}

// Stop gracefully shuts down the connection manager.
func (cm *ConnManager) Stop() {
	cm.lifecycleMu.Lock()
	stopping := atomic.SwapInt32(&cm.stop, 1) != 0
	for _, reg := range cm.initial {
		reg.cancel()
	}
	cm.initial = nil
	cm.lifecycleMu.Unlock()
	if stopping {
		log.Warnf("Connection manager already stopped")
		return
	}

	// Wake registration, retry and dial waiters before calling into
	// listeners. A listener's Close may itself wait for other activity.
	close(cm.quit)

	// Stop all the listeners.  There will not be any listeners if
	// listening is disabled.
	for _, listener := range cm.cfg.Listeners {
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			log.Warnf("Closing listener: %v", err)
		}
	}

	log.Trace("Connection manager stopped")
}

// New returns a new connection manager without changing cfg. Ownership of
// enabled listeners transfers only on success. Use Start to start connecting.
func New(cfg *Config) (*ConnManager, error) {
	if cfg == nil || cfg.Dial == nil {
		return nil, ErrDialNil
	}
	cm := ConnManager{
		cfg:      *cfg,
		initial:  make(map[uint64]registerPending),
		requests: make(chan interface{}),
		quit:     make(chan struct{}),
	}
	if cm.cfg.RetryDuration <= 0 {
		cm.cfg.RetryDuration = defaultRetryDuration
	}
	if cm.cfg.TargetOutbound == 0 {
		cm.cfg.TargetOutbound = defaultTargetOutbound
	}

	// Own only the listeners that will be served. The caller may
	// reuse its configuration slice immediately after New returns.
	if cm.cfg.OnAccept == nil {
		cm.cfg.Listeners = nil
	} else {
		for i, listener := range cfg.Listeners {
			if listener == nil {
				return nil, fmt.Errorf("connmgr: listener %d is nil", i)
			}
		}
		cm.cfg.Listeners = slices.Clone(cfg.Listeners)
	}
	return &cm, nil
}
