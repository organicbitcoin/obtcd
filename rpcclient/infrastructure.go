// Copyright (c) 2014-2017 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"bytes"
	"container/list"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/websocket"
	"golang.org/x/net/proxy"
)

var (
	// ErrInvalidAuth is an error to describe the condition where the client
	// is either unable to authenticate or the specified endpoint is
	// incorrect.
	ErrInvalidAuth = errors.New("authentication failure")

	// ErrInvalidEndpoint is an error to describe the condition where the
	// websocket handshake failed with the specified endpoint.
	ErrInvalidEndpoint = errors.New("the endpoint either does not support " +
		"websockets or does not exist")

	// ErrClientNotConnected is an error to describe the condition where a
	// websocket client has been created, but the connection was never
	// established.  This condition differs from ErrClientDisconnect, which
	// represents an established connection that was lost.
	ErrClientNotConnected = errors.New("the client was never connected")

	// ErrClientDisconnect is an error to describe the condition where the
	// client has been disconnected from the RPC server. Outstanding
	// requests return it if automatic reconnect is disabled or if the
	// command cannot be replayed after a disconnect.
	ErrClientDisconnect = errors.New("the client has been disconnected")

	// ErrClientShutdown is an error to describe the condition where the
	// client is either already shutdown, or in the process of shutting
	// down.  Any outstanding futures when a client shutdown occurs will
	// return this error as will any new requests.
	ErrClientShutdown = errors.New("the client has been shutdown")

	// ErrNotWebsocketClient is an error to describe the condition of
	// calling a Client method intended for a websocket client when the
	// client has been configured to run in HTTP POST mode instead.
	ErrNotWebsocketClient = errors.New("client is not configured for " +
		"websockets")

	// ErrClientAlreadyConnected is an error to describe the condition where
	// a new client connection cannot be established due to a websocket
	// client having already connected to the RPC server.
	ErrClientAlreadyConnected = errors.New("websocket client has already " +
		"connected")

	// ErrEmptyBatch is an error to describe that there is nothing to send.
	ErrEmptyBatch = errors.New("batch is empty")
)

const (
	// sendBufferSize is the number of elements the websocket send channel
	// can queue before blocking.
	sendBufferSize = 50

	// sendPostBufferSize is the number of elements the HTTP POST send
	// channel can queue before blocking.
	sendPostBufferSize = 100

	// connectionRetryInterval is the amount of time to wait in between
	// retries when automatically reconnecting to an RPC server.
	connectionRetryInterval = time.Second * 5

	// requestRetryInterval is the initial amount of time to wait in between
	// retries when sending HTTP POST requests.
	requestRetryInterval = time.Millisecond * 500

	// defaultHTTPTimeout is the default timeout for an http request, so the
	// request does not block indefinitely.
	defaultHTTPTimeout = time.Minute
)

// jsonRequest holds information about a json request that is used to properly
// detect, interpret, and deliver a reply to it.
type jsonRequest struct {
	id             uint64
	method         string
	onAck          func(*notificationState)
	marshalledJSON []byte
	responseChan   chan *Response
	replyContext
	isBatch          bool // HTTP envelope containing multiple RPCs
	noReplay         bool // may allocate new resources or repeat a payment
	restore          bool // connection-specific subscription restoration
	failOnDisconnect bool // set under requestLock when a non-repeatable write begins
}

// Client represents a Bitcoin RPC client which allows easy access to the
// various RPC methods available on a Bitcoin RPC server.  Each of the wrapper
// functions handle the details of converting the passed and return types to and
// from the underlying JSON types which are required for the JSON-RPC
// invocations
//
// The client provides each RPC in both synchronous (blocking) and asynchronous
// (non-blocking) forms.  The asynchronous forms are based on the concept of
// futures where they return an instance of a type that promises to deliver the
// result of the invocation at some future time.  Invoking the Receive method on
// the returned future will block until the result is available if it's not
// already.
type Client struct {
	id uint64 // atomic, so must stay 64-bit aligned

	// config holds the connection configuration associated with this client.
	config *ConnConfig

	// chainParams holds the params for the chain that this client is using,
	// and is used for many wallet methods.
	chainParams *chaincfg.Params

	// httpClient is the underlying HTTP client to use when running in HTTP
	// POST mode.
	httpClient *http.Client
	postURL    string

	// The version cache belongs to one connection. Only version probes
	// acquire backendVersionMu, never the reconnect handler.
	backendVersionMu    sync.Mutex
	backendVersion      BackendVersion
	backendVersionEpoch uint64

	// requestLock protects the socket and pending requests together. A
	// caller either uses the current socket or joins the next replay.
	ws            *wsConnection
	wsEpoch       uint64
	connectedOnce bool
	connecting    bool

	// Batch clients keep unsent commands in requestList. Each Send
	// detaches the current list so later requests form a new batch.
	batch bool

	// requestLock protects outstanding commands. Only WebSocket replies
	// need the shared lookup by ID. HTTP batches match replies locally.
	requestLock sync.Mutex
	requestMap  map[uint64]*list.Element
	requestList *list.List

	// Notifications.
	ntfnHandlers  *NotificationHandlers
	ntfnStateLock sync.Mutex
	ntfnState     *notificationState

	// Networking infrastructure.
	sendPostChan chan *jsonRequest
	ctx          context.Context
	cancel       context.CancelFunc

	// postMu serializes enqueueing with closure of sendPostChan. Shutdown
	// cancels ctx first so a sender blocked on a full queue can exit.
	postMu sync.Mutex
	wg     sync.WaitGroup
}

// NextID returns the next id to be used when sending a JSON-RPC message.  This
// ID allows responses to be associated with particular requests per the
// JSON-RPC specification.  Typically the consumer of the client does not need
// to call this function, however, if a custom request is being created and used
// this function should be used to ensure the ID is unique amongst all requests
// being made.
func (c *Client) NextID() uint64 {
	return atomic.AddUint64(&c.id, 1)
}

// addRequest tracks the command and selects its socket atomically. A nil
// socket with no error leaves the command queued for a batch or reconnect.
func (c *Client) addRequest(req *jsonRequest) (*wsConnection, error) {
	c.requestLock.Lock()
	defer c.requestLock.Unlock()

	if c.ctx.Err() != nil {
		return nil, ErrClientShutdown
	}
	if c.batch {
		c.requestList.PushBack(req)
		return nil, nil
	}
	if !c.connectedOnce {
		return nil, ErrClientNotConnected
	}
	if req.restore && c.ws == nil {
		return nil, ErrClientDisconnect
	}

	c.requestMap[req.id] = c.requestList.PushBack(req)
	if c.ws != nil && c.ws.replayTail != nil {
		c.ws.replayTail = append(c.ws.replayTail, req)
		return nil, nil
	}
	if c.ws != nil && (c.ws.restored || req.restore) {
		return c.ws, nil
	}
	return nil, nil
}

// removeRequest returns and removes the jsonRequest which contains the response
// channel and original method associated with the passed id or nil if there is
// no association.
//
// This function is safe for concurrent access.
func (c *Client) removeRequest(id uint64) *jsonRequest {
	c.requestLock.Lock()
	defer c.requestLock.Unlock()

	element, ok := c.requestMap[id]
	if !ok {
		return nil
	}

	delete(c.requestMap, id)

	return c.requestList.Remove(element).(*jsonRequest)
}

// removeAllRequests removes all the jsonRequests which contain the response
// channels for outstanding requests.
//
// This function MUST be called with the request lock held.
func (c *Client) removeAllRequests() {
	c.requestMap = make(map[uint64]*list.Element)
	c.requestList.Init()
}

// FutureGetBulkResult is the legacy untyped bulk response API.
type FutureGetBulkResult chan *Response

// Receive returns a map keyed by request ID. This API has no caller-provided
// ID set, so a missing or ambiguous key invalidates the entire map.
func (r FutureGetBulkResult) Receive() (BulkResult, error) {
	replies, err := receiveJSON[[]rpcReply](r)
	if err != nil {
		return nil, err
	}
	results := make(BulkResult, len(replies))
	for i, reply := range replies {
		if reply.ID == nil {
			return nil, fmt.Errorf("missing bulk response id at index %d", i)
		}
		id := *reply.ID
		if _, ok := results[id]; ok {
			return nil, fmt.Errorf("duplicate bulk response id %d", id)
		}
		entry := IndividualBulkResult{Id: id, Error: reply.Error}
		if reply.Result != nil {
			// Keep the legacy interface{} representation for callers.
			if err := json.Unmarshal(reply.Result, &entry.Result); err != nil {
				return nil, fmt.Errorf("bulk result for id %d: %w", id, err)
			}
		} else if reply.Error == nil {
			return nil, fmt.Errorf("empty bulk response for id %d", id)
		}
		results[id] = entry
	}
	return results, nil
}

// IndividualBulkResult represents one result from the bulk RPC API.
type IndividualBulkResult struct {
	Result interface{}       `json:"result"`
	Error  *btcjson.RPCError `json:"error"`
	Id     uint64            `json:"id"`
}

type BulkResult = map[uint64]IndividualBulkResult

// inMessage is the first type that an incoming message is unmarshaled
// into. It supports both requests (for notification support) and
// responses.  The partially-unmarshaled message is a notification if
// the embedded ID (from the response) is nil.  Otherwise, it is a
// response.
type inMessage struct {
	ID *uint64 `json:"id"`
	*rawNotification
	*rawResponse
}

// rawNotification is a partially-unmarshaled JSON-RPC notification.
type rawNotification struct {
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

// rawResponse is a partially-unmarshaled JSON-RPC response.  For this
// to be valid (according to JSON-RPC 1.0 spec), ID may not be nil.
type rawResponse struct {
	Result json.RawMessage   `json:"result"`
	Error  *btcjson.RPCError `json:"error"`
}

type rpcReply struct {
	ID *uint64 `json:"id"`
	rawResponse
}

// Response is the raw bytes of a JSON-RPC result, or the error if the response
// error object was non-null.
type Response struct {
	result []byte
	err    error
	replyContext
}

// Channel-backed futures cannot store request parameters themselves.
// Keep the values needed for typed decoding independent of transport and
// reply order. Raw requests continue to receive the original JSON.
type replyContext struct {
	expiry          *btcjson.ListExpiringCmd
	requestedHash   string
	requestedCount  *int64
	requestedHeight *int64
	selection       []string // Ordered block hashes or explicitly requested statistics.
	singleHeader    bool
	proposal        bool
}

// snapshotParam preserves the value sent by an asynchronous request
// even when the caller reuses the variable for its next query.
func snapshotParam[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (r *jsonRequest) deliver(response *Response) {
	response.replyContext = r.replyContext
	r.responseChan <- response
}

// result checks whether the unmarshaled response contains a non-nil error,
// returning an unmarshaled btcjson.RPCError (or an unmarshalling error) if so.
// If the response is not an error, the raw bytes of the request are
// returned for further unmashaling into specific result types.
func (r rawResponse) result() (result []byte, err error) {
	if r.Error != nil {
		return nil, r.Error
	}
	return r.Result, nil
}

// handleMessage is the main handler for incoming notifications and responses.
func (c *Client) handleMessage(msg []byte) {
	// Attempt to unmarshal the message as either a notification or
	// response.
	var in inMessage
	in.rawResponse = new(rawResponse)
	in.rawNotification = new(rawNotification)
	err := json.Unmarshal(msg, &in)
	if err != nil {
		// If the ID is valid we can still fail that one future. Leaving
		// it queued could hang a caller or retry it on the next socket.
		in.ID = decodeReplyID(msg)
		if in.ID == nil {
			log.Warnf("Remote server sent invalid message: %v", err)
			return
		}
	}

	// JSON-RPC 1.0 notifications are requests with a null id.
	if in.ID == nil {
		ntfn := in.rawNotification
		if ntfn == nil {
			log.Warn("Malformed notification: missing " +
				"method and parameters")
			return
		}
		if ntfn.Method == "" {
			log.Warn("Malformed notification: missing method")
			return
		}
		// params are not optional: nil isn't valid (but len == 0 is)
		if ntfn.Params == nil {
			log.Warn("Malformed notification: missing params")
			return
		}
		// Deliver the notification.
		log.Tracef("Received notification [%s]", in.Method)
		c.handleNotification(in.rawNotification)
		return
	}

	id := *in.ID
	log.Tracef("Received response for id %d (result %s)", id, in.Result)
	request := c.removeRequest(id)

	// Nothing more to do if there is no request associated with this reply.
	if request == nil || request.responseChan == nil {
		log.Warnf("Received unexpected reply: %s (id %d)", in.Result,
			id)
		return
	}

	var result []byte
	if err != nil {
		err = fmt.Errorf("invalid websocket RPC response for id %d: %w", id, err)
	} else {
		result, err = in.result()
		if err == nil && result == nil {
			err = errors.New("missing websocket RPC result")
		}
	}
	if err == nil && request.onAck != nil {
		c.ntfnStateLock.Lock()
		request.onAck(c.ntfnState)
		c.ntfnStateLock.Unlock()
	}
	request.deliver(&Response{result: result, err: err})
}

// shouldLogReadError returns whether or not the passed error, which is expected
// to have come from reading from the websocket connection in wsInHandler,
// should be logged.
func (c *Client) shouldLogReadError(err error) bool {
	// No logging when the connection is being forcibly disconnected.
	select {
	case <-c.ctx.Done():
		return false
	default:
	}

	// No logging when the connection has been disconnected.
	if err == io.EOF {
		return false
	}
	if opErr, ok := err.(*net.OpError); ok && !opErr.Temporary() {
		return false
	}

	return true
}

// noAutomaticReplay covers commands where executing the same arguments
// twice can create additional payments, reserve more resources, or generate
// more blocks. This policy applies equally to typed and raw RPC calls.
// Custom methods retain their existing retry behavior.
func noAutomaticReplay(method string) bool {
	switch method {
	case "generate", "generatetoaddress",
		"getnewaddress", "getrawchangeaddress",
		"move", "sendfrom", "sendmany", "sendtoaddress",
		"fundrawtransaction", "walletcreatefundedpsbt":
		return true
	}
	return false
}

// sendPost retries eligible requests on transport failures until shutdown
// or the retry limit. A missing reply does not tell us if the node ran it.
func (c *Client) sendPost(jReq *jsonRequest) ([]byte, error) {
	const tries = 10
	var httpResponse *http.Response
	for i := 0; i < tries; i++ {
		body := bytes.NewReader(jReq.marshalledJSON)
		httpReq, err := http.NewRequestWithContext(c.ctx, "POST", c.postURL, body)
		if err != nil {
			return nil, err
		}
		if jReq.noReplay {
			// Also prevent net/http from re-posting the body on 307/308.
			httpReq.GetBody = nil
		}
		httpReq.Close = true
		httpReq.Header.Set("Content-Type", "application/json")
		for key, value := range c.config.ExtraHeaders {
			httpReq.Header.Set(key, value)
		}

		user, pass, err := c.config.getAuth()
		if err != nil {
			return nil, err
		}
		httpReq.SetBasicAuth(user, pass)

		httpResponse, err = c.httpClient.Do(httpReq)
		if err == nil {
			break
		}
		if jReq.noReplay || i == tries-1 {
			return nil, err
		}

		backoff := requestRetryInterval * time.Duration(i+1)
		log.Debugf("Failed command [%s] with id %d attempt %d. "+
			"Retrying in %v...", jReq.method, jReq.id, i+1, backoff)
		select {
		case <-time.After(backoff):
		case <-c.ctx.Done():
			return nil, ErrClientShutdown
		}
	}

	defer httpResponse.Body.Close()
	respBytes, err := io.ReadAll(httpResponse.Body)
	if err != nil {
		return nil, fmt.Errorf("error reading json reply: %w", err)
	}

	var resp rpcReply
	ok := httpResponse.StatusCode >= 200 && httpResponse.StatusCode < 300
	if jReq.isBatch {
		body := bytes.TrimSpace(respBytes)
		if len(body) > 0 && body[0] == '[' {
			// A failed transport status cannot certify successful results.
			// Preserve per-request RPC errors from error-only batches.
			if ok || batchErrorsOnly(body) {
				return body, nil
			}
		} else if json.Unmarshal(body, &resp) == nil && resp.ID == nil && resp.Error != nil {
			// A single unattributed RPC error rejects the entire batch.
			return nil, resp.Error
		}
	} else if err := json.Unmarshal(respBytes, &resp); err == nil {
		if resp.ID != nil && *resp.ID != jReq.id {
			return nil, fmt.Errorf("unexpected RPC response id %d, want %d", *resp.ID, jReq.id)
		}
		// Some servers report a parse error without an ID or use HTTP
		// 500 for an RPC error. Preserve the structured error in both cases.
		if resp.Error != nil {
			return nil, resp.Error
		}
		if resp.Result != nil && ok {
			if resp.ID == nil {
				return nil, errors.New("missing RPC response id")
			}
			return resp.Result, nil
		}
	}
	return nil, fmt.Errorf("status code: %d, response: %q",
		httpResponse.StatusCode, string(respBytes))
}

func batchErrorsOnly(body []byte) bool {
	var replies []rawResponse
	if err := json.Unmarshal(body, &replies); err != nil || len(replies) == 0 {
		return false
	}
	for _, reply := range replies {
		if reply.Error == nil {
			return false
		}
	}
	return true
}

// sendPostHandler owns every request accepted by the queue. Closing the
// queue lets it finish pending futures without starting any more HTTP calls.
func (c *Client) sendPostHandler() {
	defer c.wg.Done()
	for req := range c.sendPostChan {
		if c.ctx.Err() != nil {
			req.responseChan <- &Response{err: ErrClientShutdown}
			continue
		}
		result, err := c.sendPost(req)
		if err != nil && c.ctx.Err() != nil {
			err = ErrClientShutdown
		}
		req.deliver(&Response{result: result, err: err})
	}
	log.Tracef("RPC client send handler done for %s", c.config.Host)
}

// sendPostRequest either transfers ownership to the handler or completes
// the request itself if shutdown prevents it from being queued.
func (c *Client) sendPostRequest(jReq *jsonRequest) {
	c.postMu.Lock()
	defer c.postMu.Unlock()

	if c.ctx.Err() == nil {
		select {
		case c.sendPostChan <- jReq:
			log.Tracef("Sent command [%s] with id %d", jReq.method, jReq.id)
			return
		case <-c.ctx.Done():
		}
	}
	jReq.responseChan <- &Response{err: ErrClientShutdown}
}

// newFutureError returns a new future result channel that already has the
// passed error waitin on the channel with the reply set to nil.  This is useful
// to easily return errors from the various Async functions.
func newFutureError(err error) chan *Response {
	responseChan := make(chan *Response, 1)
	responseChan <- &Response{err: err}
	return responseChan
}

// Expose newFutureError for developer usage when creating custom commands.
func NewFutureError(err error) chan *Response {
	return newFutureError(err)
}

// ReceiveFuture receives from the passed futureResult channel to extract a
// reply or any errors.  The examined errors include an error in the
// futureResult and the error in the reply from the server.  This will block
// until the result is available on the passed channel.
func ReceiveFuture(f chan *Response) ([]byte, error) {
	r, err := receiveResponse(f)
	if err != nil {
		return nil, err
	}
	return r.result, nil
}

// Channel-backed futures are public types and can also be constructed by
// callers. Neither a nil channel nor a closed one can deliver a response.
func receiveResponse(f chan *Response) (*Response, error) {
	if f == nil {
		return nil, fmt.Errorf("%w: nil RPC future", ErrInvalidParam)
	}
	r := <-f
	if r == nil {
		return nil, errors.New("RPC future has no response")
	}
	if r.err != nil {
		return nil, r.err
	}
	return r, nil
}

// sendRequest sends the passed json request to the associated server using the
// provided response channel for the reply.  It handles both websocket and HTTP
// POST mode depending on the configuration of the client.
func (c *Client) sendRequest(jReq *jsonRequest, batch bool) {
	jReq.noReplay = noAutomaticReplay(jReq.method)
	if c.config.HTTPPostMode && !batch {
		c.sendPostRequest(jReq)
		return
	}

	ws, err := c.addRequest(jReq)
	if err != nil {
		jReq.responseChan <- &Response{err: err}
		return
	}
	if ws != nil {
		ws.send(jReq)
	}
}

func rpcVersion(batch bool) btcjson.RPCVersion {
	if batch {
		return btcjson.RpcVersion2
	}
	return btcjson.RpcVersion1
}

// SendCmd sends the passed command to the associated server and returns a
// response channel on which the reply will be delivered at some point in the
// future.  It handles both websocket and HTTP POST mode depending on the
// configuration of the client.
func (c *Client) SendCmd(cmd interface{}) chan *Response {
	return c.sendCmd(cmd, c.batch)
}

// Internal version probes must run immediately, even for a batch client.
// Otherwise constructing or receiving a command can wait for its own Send.
func (c *Client) sendCmd(cmd interface{}, batch bool) chan *Response {
	req, err := c.newRequest(cmd, batch)
	if err != nil {
		return newFutureError(err)
	}
	if !c.config.HTTPPostMode && !c.config.DisableAutoReconnect {
		req.onAck = subscriptionChange(cmd)
	}
	c.sendRequest(req, batch)
	return req.responseChan
}

func (c *Client) newRequest(cmd interface{}, batch bool) (*jsonRequest, error) {
	// Get the method associated with the command.
	method, err := btcjson.CmdMethod(cmd)
	if err != nil {
		return nil, err
	}

	// Marshal the command.
	id := c.NextID()
	marshalledJSON, err := btcjson.MarshalCmd(rpcVersion(batch), id, cmd)
	if err != nil {
		return nil, err
	}

	req := &jsonRequest{
		id:             id,
		method:         method,
		marshalledJSON: marshalledJSON,
		responseChan:   make(chan *Response, 1),
	}
	switch query := cmd.(type) {
	case *btcjson.ListExpiringCmd:
		req.expiry = btcjson.NewListExpiringCmd(
			snapshotParam(query.StartHeight), snapshotParam(query.EndHeight),
			snapshotParam(query.MaxResults), snapshotParam(query.StartAfter),
			snapshotParam(query.MinAmountSat),
		)
	case *btcjson.GenerateCmd:
		n := int64(query.NumBlocks)
		req.requestedCount = &n
	case *btcjson.GenerateToAddressCmd:
		n := query.NumBlocks
		req.requestedCount = &n
	case *btcjson.RescanBlocksCmd:
		// A non-nil empty slice denotes an explicitly empty scan.
		req.selection = append([]string{}, query.BlockHashes...)
	case *btcjson.GetBlockStatsCmd:
		// Read just the first parameter from the encoded request. This
		// normalizes integer widths and snapshots pointer-valued heights.
		var target struct {
			Params [1]btcjson.HashOrHeight `json:"params"`
		}
		if err := json.Unmarshal(marshalledJSON, &target); err != nil {
			return nil, fmt.Errorf("%w: invalid block hash or height: %v", ErrInvalidParam, err)
		}
		switch value := target.Params[0].Value.(type) {
		case string:
			req.requestedHash = value
		case int:
			height := int64(value)
			req.requestedHeight = &height
		}
		if query.Stats == nil {
			req.selection = []string{"blockhash", "height"}
		} else {
			req.selection = append([]string{}, (*query.Stats)...)
		}
	case *btcjson.GetChainTxStatsCmd:
		if query.NBlocks != nil {
			count := int64(*query.NBlocks)
			req.requestedCount = &count
		}
		if query.BlockHash != nil {
			req.requestedHash = *query.BlockHash
		}
	case *btcjson.GetHeadersCmd:
		req.singleHeader = len(query.BlockLocators) == 0
		req.requestedHash = query.HashStop
	case *btcjson.GetBlockHeaderCmd:
		req.requestedHash = query.Hash
	case *btcjson.GetRawTransactionCmd:
		req.requestedHash = query.Txid
	case *btcjson.GetBlockTemplateCmd:
		req.proposal = query.Request != nil && query.Request.Mode == "proposal"
	}
	return req, nil
}

// sendCmdAndWait sends the passed command to the associated server, waits
// for the reply, and returns the result from it.  It will return the error
// field in the reply if there is one.
func (c *Client) sendCmdAndWait(cmd interface{}) (interface{}, error) {
	// Marshal the command to JSON-RPC, send it to the connected server, and
	// wait for a response on the returned channel.
	return ReceiveFuture(c.SendCmd(cmd))
}

// Disconnected returns whether or not the server is disconnected.  If a
// websocket client was created but never connected, this also returns false.
func (c *Client) Disconnected() bool {
	c.requestLock.Lock()
	defer c.requestLock.Unlock()
	return c.connectedOnce && c.ws == nil
}

// doShutdown cancels outstanding I/O once. The caller must hold requestLock.
func (c *Client) doShutdown() bool {
	// Ignore the shutdown request if the client is already in the process
	// of shutting down or already shutdown.
	if c.ctx.Err() != nil {
		return false
	}

	log.Tracef("Shutting down RPC client %s", c.config.Host)
	c.cancel()
	if c.config.HTTPPostMode {
		c.postMu.Lock()
		close(c.sendPostChan)
		c.postMu.Unlock()
	}
	return true
}

// Disconnect disconnects the current websocket associated with the client.  The
// connection will automatically be re-established unless the client was
// created with the DisableAutoReconnect flag.
//
// This function has no effect when the client is running in HTTP POST mode.
func (c *Client) Disconnect() {
	c.requestLock.Lock()
	defer c.requestLock.Unlock()
	c.disconnectLocked(c.ws)
}

// Shutdown shuts down the client by disconnecting any connections associated
// with the client and, when automatic reconnect is enabled, preventing future
// attempts to reconnect.  It also stops all goroutines.
func (c *Client) Shutdown() {
	// Do the shutdown under the request lock to prevent clients from
	// adding new requests while the client shutdown process is initiated.
	c.requestLock.Lock()
	defer c.requestLock.Unlock()

	// Ignore the shutdown request if the client is already in the process
	// of shutting down or already shutdown.
	if !c.doShutdown() {
		return
	}

	// Send the ErrClientShutdown error to any pending requests.
	for e := c.requestList.Front(); e != nil; e = e.Next() {
		req := e.Value.(*jsonRequest)
		req.responseChan <- &Response{
			result: nil,
			err:    ErrClientShutdown,
		}
	}
	c.removeAllRequests()

	c.disconnectLocked(c.ws)
}

// WaitForShutdown blocks until the client goroutines are stopped and the
// connection is closed.
func (c *Client) WaitForShutdown() {
	c.wg.Wait()
}

// ConnConfig describes the connection configuration parameters for the client.
// New and NewBatch snapshot the configuration, including ExtraHeaders and
// Certificates. Subsequent edits to the caller's copy affect future clients.
type ConnConfig struct {
	// Host is the IP address and port of the RPC server you want to connect
	// to.
	Host string

	// Endpoint is the websocket endpoint on the RPC server.  This is
	// typically "ws".
	Endpoint string

	// User is the username to use to authenticate to the RPC server.
	User string

	// Pass is the passphrase to use to authenticate to the RPC server.
	Pass string

	// CookiePath is the path to a cookie file containing the username and
	// passphrase to use to authenticate to the RPC server.  It is used
	// instead of User and Pass if non-empty.
	CookiePath string

	cookieLastCheckTime time.Time
	cookieLastModTime   time.Time
	cookieLastUser      string
	cookieLastPass      string
	cookieLastErr       error

	// Params is the string representing the network that the server
	// is running. If there is no parameter set in the config, then
	// mainnet will be used by default.
	Params string

	// DisableTLS specifies whether transport layer security should be
	// disabled.  It is recommended to always use TLS if the RPC server
	// supports it as otherwise your username and password is sent across
	// the wire in cleartext.
	DisableTLS bool

	// Certificates are the bytes for a PEM-encoded certificate chain used
	// for the TLS connection.  It has no effect if the DisableTLS parameter
	// is true.
	Certificates []byte

	// Proxy specifies to connect through a SOCKS 5 proxy server.  It may
	// be an empty string if a proxy is not required.
	Proxy string

	// ProxyUser is an optional username to use for the proxy server if it
	// requires authentication.  It has no effect if the Proxy parameter
	// is not set.
	ProxyUser string

	// ProxyPass is an optional password to use for the proxy server if it
	// requires authentication.  It has no effect if the Proxy parameter
	// is not set.
	ProxyPass string

	// DisableAutoReconnect specifies the client should not automatically
	// try to reconnect to the server when it has been disconnected.
	DisableAutoReconnect bool

	// DisableConnectOnNew specifies that a websocket client connection
	// should not be tried when creating the client with New.  Instead, the
	// client is created and returned unconnected, and Connect must be
	// called manually.
	DisableConnectOnNew bool

	// HTTPPostMode instructs the client to run using multiple independent
	// connections issuing HTTP POST requests instead of using the default
	// of websockets.  Websockets are generally preferred as some of the
	// features of the client such notifications only work with websockets,
	// however, not all servers support the websocket extensions, so this
	// flag can be set to true to use basic HTTP POST requests instead.
	HTTPPostMode bool

	// ExtraHeaders specifies the extra headers when perform request. It's
	// useful when RPC provider need customized headers.
	ExtraHeaders map[string]string

	// EnableBCInfoHacks is an option provided to enable compatibility hacks
	// when connecting to blockchain.info RPC server
	EnableBCInfoHacks bool
}

// getAuth returns the username and passphrase that will actually be used for
// this connection.  This will be the result of checking the cookie if a cookie
// path is configured; if not, it will be the user-configured username and
// passphrase.
func (config *ConnConfig) getAuth() (username, passphrase string, err error) {
	// Try username+passphrase auth first.
	if config.Pass != "" {
		return config.User, config.Pass, nil
	}

	// If no username or passphrase is set, try cookie auth.
	return config.retrieveCookie()
}

// retrieveCookie returns the cookie username and passphrase.
func (config *ConnConfig) retrieveCookie() (username, passphrase string, err error) {
	if !config.cookieLastCheckTime.IsZero() && time.Now().Before(config.cookieLastCheckTime.Add(30*time.Second)) {
		return config.cookieLastUser, config.cookieLastPass, config.cookieLastErr
	}

	config.cookieLastCheckTime = time.Now()

	st, err := os.Stat(config.CookiePath)
	if err != nil {
		config.cookieLastErr = err
		return config.cookieLastUser, config.cookieLastPass, config.cookieLastErr
	}

	modTime := st.ModTime()
	if !modTime.Equal(config.cookieLastModTime) {
		config.cookieLastModTime = modTime
		config.cookieLastUser, config.cookieLastPass, config.cookieLastErr = readCookieFile(config.CookiePath)
	}

	return config.cookieLastUser, config.cookieLastPass, config.cookieLastErr
}

// newHTTPClient returns a new http client that is configured according to the
// proxy and TLS settings in the associated connection configuration.
func newHTTPClient(config *ConnConfig) (*http.Client, error) {
	// Set proxy function if there is a proxy configured.
	var proxyFunc func(*http.Request) (*url.URL, error)
	if config.Proxy != "" {
		proxyURL, err := url.Parse(config.Proxy)
		if err != nil {
			return nil, err
		}
		proxyFunc = http.ProxyURL(proxyURL)
	}

	// Configure TLS if needed.
	var tlsConfig *tls.Config
	if !config.DisableTLS {
		if len(config.Certificates) > 0 {
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(config.Certificates)
			tlsConfig = &tls.Config{
				RootCAs: pool,
			}
		}
	}

	transport := &http.Transport{Proxy: proxyFunc, TLSClientConfig: tlsConfig}
	// TCP requests must use the destination selected by net/http. Resolving
	// the host here would pin the first address, lose default ports and
	// ignore the transport's choice of a proxy or alternate address.
	if config.unixSocket() {
		addr, err := ParseAddressString(config.Host)
		if err != nil {
			return nil, err
		}
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, addr.Network(), addr.String())
		}
	}
	return &http.Client{Transport: transport, Timeout: defaultHTTPTimeout}, nil
}

func (config *ConnConfig) unixSocket() bool {
	return strings.HasPrefix(config.Host, "unix://") || strings.HasPrefix(config.Host, "unixpacket://")
}

// httpURL builds a POST target without resolving DNS. Keep escaped wallet
// paths intact and support the same numeric port shortcut as ParseAddressString.
func (config *ConnConfig) httpURL() (string, error) {
	scheme := "https://"
	if config.DisableTLS {
		scheme = "http://"
	}
	if config.unixSocket() {
		_, path, _ := strings.Cut(config.Host, "://")
		if path == "" {
			return "", errors.New("empty RPC socket path")
		}
		return scheme + "unix", nil
	}
	if strings.Contains(config.Host, "://") {
		return "", errors.New("unsupported protocol in RPC address")
	}
	host, rest := config.Host, ""
	if i := strings.IndexAny(host, "/?#"); i >= 0 {
		host, rest = host[:i], host[i:]
	}
	switch {
	case net.ParseIP(host) != nil && strings.Contains(host, ":"):
		host = "[" + host + "]"
	case strings.HasPrefix(host, ":"):
		host = "localhost" + host
	default:
		if _, err := strconv.Atoi(host); err == nil {
			host = net.JoinHostPort("localhost", host)
		}
	}
	endpoint, err := url.Parse(scheme + host + rest)
	if err != nil {
		return "", err
	}
	if endpoint.Hostname() == "" || endpoint.User != nil {
		return "", errors.New("invalid RPC host")
	}
	if port := endpoint.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return "", fmt.Errorf("invalid RPC port: %w", err)
		}
	}
	return endpoint.String(), nil
}

// dial opens a websocket connection using the passed connection configuration
// details.
func dial(config *ConnConfig) (*websocket.Conn, error) {
	return dialContext(context.Background(), config)
}

func dialContext(ctx context.Context, config *ConnConfig) (*websocket.Conn, error) {
	// Setup TLS if not disabled.
	var tlsConfig *tls.Config
	var scheme = "ws"
	if !config.DisableTLS {
		tlsConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
		}
		if len(config.Certificates) > 0 {
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(config.Certificates)
			tlsConfig.RootCAs = pool
		}
		scheme = "wss"
	}

	// This WebSocket library has no DialContext. Cancel the TCP dial
	// directly and close its connection if shutdown interrupts the TLS
	// or HTTP upgrade handshake.
	const handshakeTimeout = time.Minute
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	var transport proxy.ContextDialer = &net.Dialer{}
	if config.Proxy != "" {
		var auth *proxy.Auth
		if config.ProxyUser != "" {
			auth = &proxy.Auth{User: config.ProxyUser, Password: config.ProxyPass}
		}
		d, err := proxy.SOCKS5("tcp", config.Proxy, auth, nil)
		if err != nil {
			return nil, err
		}
		var ok bool
		transport, ok = d.(proxy.ContextDialer)
		if !ok {
			return nil, errors.New("SOCKS5 dialer does not support cancellation")
		}
	}
	dialer := websocket.Dialer{
		TLSClientConfig:  tlsConfig,
		HandshakeTimeout: handshakeTimeout,
	}
	var stopCancel func() bool
	dialer.NetDial = func(network, addr string) (net.Conn, error) {
		conn, err := transport.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		stopCancel = context.AfterFunc(ctx, func() { closeSocket(conn) })
		return conn, nil
	}

	// The RPC server requires basic authorization, so create a custom
	// request header with the Authorization header set.
	user, pass, err := config.getAuth()
	if err != nil {
		return nil, err
	}
	login := user + ":" + pass
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(login))
	requestHeader := make(http.Header)
	requestHeader.Add("Authorization", auth)
	for key, value := range config.ExtraHeaders {
		requestHeader.Add(key, value)
	}

	// Dial the connection.
	url := fmt.Sprintf("%s://%s/%s", scheme, config.Host, config.Endpoint)
	wsConn, resp, err := dialer.Dial(url, requestHeader)
	if stopCancel != nil && !stopCancel() {
		return nil, ctx.Err()
	}
	if err != nil {
		if err != websocket.ErrBadHandshake || resp == nil {
			return nil, err
		}

		// Detect HTTP authentication error status codes.
		if resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusForbidden {
			return nil, ErrInvalidAuth
		}

		// The connection was authenticated and the status response was
		// ok, but the websocket handshake still failed, so the endpoint
		// is invalid in some way.
		if resp.StatusCode == http.StatusOK {
			return nil, ErrInvalidEndpoint
		}

		// Return the status text from the server if none of the special
		// cases above apply.
		return nil, errors.New(resp.Status)
	}
	return wsConn, nil
}

// networkParams selects the network used to decode wallet replies. Validate
// it before opening a WebSocket so a configuration error cannot leak a connection.
func (config *ConnConfig) networkParams() (*chaincfg.Params, error) {
	if config.Params == "" {
		return &chaincfg.MainNetParams, nil
	}
	for _, params := range []*chaincfg.Params{
		&chaincfg.MainNetParams, &chaincfg.TestNet3Params, &chaincfg.TestNet4Params,
		&chaincfg.RegressionNetParams, &chaincfg.SigNetParams, &chaincfg.SimNetParams,
		&chaincfg.ObtcMainNetParams, &chaincfg.ObtcMainNet72hParams,
		&chaincfg.ObtcTestNetParams, &chaincfg.ObtcRegTestParams,
	} {
		if config.Params == params.Name {
			return params, nil
		}
	}
	return nil, fmt.Errorf("rpcclient.New: Unknown chain %s", config.Params)
}

// New creates a new RPC client based on the provided connection configuration
// details.  The notification handlers parameter may be nil if you are not
// interested in receiving notifications and will be ignored if the
// configuration is set to run in HTTP POST mode. New copies the handler
// functions at construction, including when DisableConnectOnNew is set.
// Callers still own synchronization of state captured by their functions.
func New(config *ConnConfig, ntfnHandlers *NotificationHandlers) (*Client, error) {
	if config == nil {
		return nil, errors.New("missing connection configuration")
	}
	// Each client also owns its mutable connection state when a caller
	// uses the same configuration to open several clients.
	cfg := *config
	cfg.ExtraHeaders = maps.Clone(config.ExtraHeaders)
	cfg.Certificates = bytes.Clone(config.Certificates)
	config = &cfg
	params, err := config.networkParams()
	if err != nil {
		return nil, err
	}

	// Either open a websocket connection or create an HTTP client depending
	// on the HTTP POST mode.  Also, set the notification handlers to nil
	// when running in HTTP POST mode.
	var wsConn *websocket.Conn
	var httpClient *http.Client
	var postURL string
	var start bool
	if config.HTTPPostMode {
		ntfnHandlers = nil
		start = true

		postURL, err = config.httpURL()
		if err != nil {
			return nil, fmt.Errorf("invalid RPC endpoint: %w", err)
		}
		httpClient, err = newHTTPClient(config)
		if err != nil {
			return nil, err
		}
	} else {
		if ntfnHandlers != nil {
			handlers := *ntfnHandlers
			ntfnHandlers = &handlers
		}
		if !config.DisableConnectOnNew {
			wsConn, err = dial(config)
			if err != nil {
				return nil, err
			}
			start = true
		}
	}

	client := &Client{
		config:      config,
		httpClient:  httpClient,
		postURL:     postURL,
		requestMap:  make(map[uint64]*list.Element),
		requestList: list.New(),
		batch:       false,

		ntfnHandlers: ntfnHandlers,
		ntfnState:    newNotificationState(),
		sendPostChan: make(chan *jsonRequest, sendPostBufferSize),
	}
	client.chainParams = params

	client.ctx, client.cancel = context.WithCancel(context.Background())

	if start {
		log.Infof("Established connection to RPC server %s",
			config.Host)
		if config.HTTPPostMode {
			client.wg.Add(1)
			go client.sendPostHandler()
		} else {
			client.startSocket(wsConn, true)
		}
	}

	return client, nil
}

// NewBatch creates an HTTP POST client for JSON-RPC 2.0 batches. Queue
// asynchronous calls, call Send, then receive each result. Internal backend
// version probes are issued separately when a method needs them.
func NewBatch(config *ConnConfig) (*Client, error) {
	if config == nil || !config.HTTPPostMode {
		return nil, errors.New("http post mode is required to use batch client")
	}
	// notification parameter is nil since notifications are not supported in POST mode.
	client, err := New(config, nil)
	if err != nil {
		return nil, err
	}
	client.batch = true
	return client, nil
}

// Connect establishes the initial websocket connection.  This is necessary when
// a client was created after setting the DisableConnectOnNew field of the
// Config struct.
//
// Up to tries number of connections (each after an increasing backoff) will
// be tried if the connection can not be established.  The special value of 0
// indicates an unlimited number of connection attempts.
//
// This method will error if the client is not configured for websockets, if the
// connection has already been established, or if none of the connection
// attempts were successful.
func (c *Client) Connect(tries int) error {
	if c.config.HTTPPostMode {
		return ErrNotWebsocketClient
	}
	if tries < 0 {
		return errors.New("negative connection attempt count")
	}

	c.requestLock.Lock()
	if c.ctx.Err() != nil {
		c.requestLock.Unlock()
		return ErrClientShutdown
	}
	if c.connectedOnce || c.connecting {
		c.requestLock.Unlock()
		return ErrClientAlreadyConnected
	}
	c.connecting = true
	c.wg.Add(1)
	c.requestLock.Unlock()
	defer c.wg.Done()

	conn, err := c.connectSocket(tries)
	c.requestLock.Lock()
	defer c.requestLock.Unlock()
	c.connecting = false
	if err != nil {
		return err
	}
	if c.ctx.Err() != nil {
		closeSocket(conn)
		return ErrClientShutdown
	}
	c.startSocket(conn, true)
	return nil
}

// BackendVersion retrieves the version of the backend the client is currently
// connected to.
func (c *Client) BackendVersion() (BackendVersion, error) {
	c.backendVersionMu.Lock()
	defer c.backendVersionMu.Unlock()

	// A pending version query may itself need replay. Reconnection
	// advances the epoch without waiting for the query mutex.
	c.requestLock.Lock()
	epoch := c.wsEpoch
	c.requestLock.Unlock()
	if epoch != c.backendVersionEpoch {
		c.backendVersionEpoch = epoch
		c.backendVersion = nil
	}
	if c.backendVersion != nil {
		return c.backendVersion, nil
	}

	// We'll start by calling GetInfo. This method doesn't exist for
	// bitcoind nodes as of v0.16.0, so we'll assume the client is connected
	// to a btcd backend if it does exist.
	info, err := FutureGetInfoResult(c.sendCmd(
		btcjson.NewGetInfoCmd(), false,
	)).Receive()

	switch err := err.(type) {
	// Parse the btcd version and cache it.
	case nil:
		if info.Version <= 0 {
			return nil, errors.New("invalid getinfo version")
		}
		log.Debugf("Detected btcd version: %v", info.Version)
		version := parseBtcdVersion(info.Version)
		c.backendVersion = version
		return c.backendVersion, nil

	// Inspect the RPC error to ensure the method was not found, otherwise
	// we actually ran into an error.
	case *btcjson.RPCError:
		if err.Code != btcjson.ErrRPCMethodNotFound.Code {
			return nil, fmt.Errorf("unable to detect btcd version: %w", err)
		}

	default:
		return nil, fmt.Errorf("unable to detect btcd version: %w", err)
	}

	// Since the GetInfo method was not found, we assume the client is
	// connected to a bitcoind backend, which exposes its version through
	// GetNetworkInfo.
	networkInfo, err := FutureGetNetworkInfoResult(c.sendCmd(
		btcjson.NewGetNetworkInfoCmd(), false,
	)).Receive()
	if err != nil {
		return nil, fmt.Errorf("unable to detect bitcoind version: %w", err)
	}

	// A partial reply must not select a feature set until reconnect.
	if strings.TrimSpace(networkInfo.SubVersion) == "" {
		return nil, errors.New("missing subversion in getnetworkinfo reply")
	}
	// Parse the bitcoind version and cache it.
	log.Debugf("Detected bitcoind version: %v", networkInfo.SubVersion)
	version := parseBitcoindVersion(networkInfo.SubVersion)
	c.backendVersion = &version

	return c.backendVersion, nil
}

// Send submits the currently queued commands as one batch. Transport and
// framing errors are returned here and delivered to affected futures. RPC
// errors for individual commands are returned by their futures only.
func (c *Client) Send() error {
	c.requestLock.Lock()
	if !c.batch || c.requestList.Len() == 0 {
		c.requestLock.Unlock()
		return ErrEmptyBatch
	}
	requests := c.requestList
	c.requestList = list.New()
	c.wg.Add(1)
	c.requestLock.Unlock()
	defer c.wg.Done()

	// Reserve an entry for each submitted ID before the POST. Replies
	// may arrive in any order.
	var noReplay bool
	results := make(map[uint64]*Response, requests.Len())
	body := []byte{'['}
	for e := requests.Front(); e != nil; e = e.Next() {
		req := e.Value.(*jsonRequest)
		results[req.id] = nil
		noReplay = noReplay || req.noReplay
		body = append(body, req.marshalledJSON...)
		body = append(body, ',')
	}
	body[len(body)-1] = ']'

	batch := &jsonRequest{
		id:             c.NextID(),
		marshalledJSON: body,
		responseChan:   make(chan *Response, 1),
		isBatch:        true,
		noReplay:       noReplay,
	}
	c.sendPostRequest(batch)
	raw, err := ReceiveFuture(batch.responseChan)
	if err == nil {
		err = decodeBatch(raw, results)
	}
	for e := requests.Front(); e != nil; e = e.Next() {
		req := e.Value.(*jsonRequest)
		reply := results[req.id]
		if reply == nil {
			reply = &Response{err: err}
		}
		req.deliver(reply)
	}
	return err
}

// A type error may leave the ID pointer allocated with a spurious zero.
// Recover only an independently decodable ID from a malformed reply.
func decodeReplyID(raw []byte) *uint64 {
	var identity struct {
		ID *uint64 `json:"id"`
	}
	if err := json.Unmarshal(raw, &identity); err != nil {
		return nil
	}
	return identity.ID
}

// Keep a member's type error separate from errors in the whole envelope.
// Otherwise a bad ID or error object discards every correctly paired reply.
type batchItem struct {
	rpcReply
	decodeErr error
}

func (item *batchItem) UnmarshalJSON(raw []byte) error {
	item.decodeErr = json.Unmarshal(raw, &item.rpcReply)
	if item.decodeErr != nil {
		item.ID = decodeReplyID(raw)
	}
	return nil
}

// decodeBatch preserves unambiguous results when other IDs are missing,
// duplicated or unexpected. Keep the original JSON for typed futures, since
// decoding via interface{} would round integers outside float64 precision.
func decodeBatch(raw []byte, results map[uint64]*Response) error {
	var replies []batchItem
	if err := json.Unmarshal(raw, &replies); err != nil {
		return err
	}

	var batchErr error
	for i, reply := range replies {
		if reply.ID == nil {
			if reply.decodeErr != nil {
				batchErr = fmt.Errorf("invalid batch response at index %d: %w", i, reply.decodeErr)
			} else {
				batchErr = fmt.Errorf("missing batch response id at index %d", i)
			}
			continue
		}
		id := *reply.ID
		previous, known := results[id]
		switch {
		case !known:
			batchErr = fmt.Errorf("unexpected batch response id %d", id)
		case previous != nil:
			batchErr = fmt.Errorf("duplicate batch response id %d", id)
			results[id] = &Response{err: batchErr}
		case reply.decodeErr != nil:
			batchErr = fmt.Errorf("invalid batch response for id %d: %w", id, reply.decodeErr)
			results[id] = &Response{err: batchErr}
		case reply.Result == nil && reply.Error == nil:
			batchErr = fmt.Errorf("empty batch response for id %d", id)
			results[id] = &Response{err: batchErr}
		default:
			result, err := reply.result()
			results[id] = &Response{result: result, err: err}
		}
	}
	for id, result := range results {
		if result == nil {
			err := fmt.Errorf("missing batch response for id %d", id)
			results[id] = &Response{err: err}
			if batchErr == nil {
				batchErr = err
			}
		}
	}
	return batchErr
}

// cutPrefix returns s without the provided leading prefix string
// and reports whether it found the prefix.
// If s doesn't start with prefix, cutPrefix returns s, false.
// If prefix is the empty string, cutPrefix returns s, true.
// Copied from go1.20 version.
func cutPrefix(s, prefix string) (after string, found bool) {
	if !strings.HasPrefix(s, prefix) {
		return s, false
	}
	return s[len(prefix):], true
}

// ParseAddressString converts an address in string format to a net.Addr that is
// compatible with btcd. UDP is not supported because btcd needs reliable
// connections.
func ParseAddressString(strAddress string) (net.Addr, error) {
	// Addresses can either be in unix://address, unixpacket://address URL
	// format, or just address:port host format for tcp.
	if after, ok := cutPrefix(strAddress, "unix://"); ok {
		return net.ResolveUnixAddr("unix", after)
	}
	if after, ok := cutPrefix(strAddress, "unixpacket://"); ok {
		return net.ResolveUnixAddr("unixpacket", after)
	}

	if strings.Contains(strAddress, "://") {
		// Not supporting :// anywhere in the host or path.
		return nil, fmt.Errorf("unsupported protocol in address: %s",
			strAddress)
	}

	// Parse it as a dummy URL to get the host and port.
	u, err := url.Parse("dummy://" + strAddress)
	if err != nil {
		return nil, err
	}
	return net.ResolveTCPAddr("tcp", verifyPort(u.Host))
}

// verifyPort makes sure that an address string has both a host and a port.
// If the address is just a port, then we'll assume that the user is using the
// shortcut to specify a localhost:port address.
func verifyPort(address string) string {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		// If the address itself is just an integer, then we'll assume
		// that we're mapping this directly to a localhost:port pair.
		// This ensures we maintain the legacy behavior.
		if _, err := strconv.Atoi(address); err == nil {
			return net.JoinHostPort("localhost", address)
		}

		// Otherwise, we'll assume that the address just failed to
		// attach its own port, so we'll leave it as is. In the
		// case of IPv6 addresses, if the host is already surrounded by
		// brackets, then we'll avoid using the JoinHostPort function,
		// since it will always add a pair of brackets.
		if strings.HasPrefix(address, "[") {
			return address
		}
		return net.JoinHostPort(address, "")
	}

	// In the case that both the host and port are empty, we'll use an empty
	// port.
	if host == "" && port == "" {
		return ":"
	}

	return address
}
