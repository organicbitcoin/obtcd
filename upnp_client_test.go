// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type upnpRoundTrip func(*http.Request) (*http.Response, error)

func (f upnpRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type upnpBody struct {
	io.Reader
	closes int
	err    error
}

func (b *upnpBody) Close() error { b.closes++; return b.err }

// Replace only the gateway client. All requests terminate at an in-memory
// RoundTripper and cannot reach any external network.
func useGatewayTransport(t *testing.T, transport upnpRoundTrip) {
	t.Helper()
	saved := upnpHTTPClient
	t.Cleanup(func() { upnpHTTPClient = saved })
	upnpHTTPClient = &http.Client{Transport: transport, Timeout: saved.Timeout}
}

func TestGatewayRequestLifetime(t *testing.T) {
	for _, op := range []string{"description", "address", "add", "delete"} {
		for _, failure := range []string{"transport", "status", "decode", "close"} {
			t.Run(op+"/"+failure, func(t *testing.T) {
				body := &upnpBody{Reader: strings.NewReader("<incomplete")}
				offline := errors.New("offline")
				var calls int
				var deadline time.Time
				useGatewayTransport(t, func(req *http.Request) (*http.Response, error) {
					calls++
					deadline, _ = req.Context().Deadline()
					if req.Body != nil {
						require.NoError(t, req.Body.Close())
					}
					switch failure {
					case "transport":
						return nil, offline
					case "status":
						return &http.Response{StatusCode: 503, Body: body}, nil
					case "close":
						body.err = errors.New("close failed")
					}
					return &http.Response{StatusCode: 200, Body: body}, nil
				})
				n := &upnpNAT{serviceURL: "http://device.invalid/control"}
				var err error
				switch op {
				case "description":
					_, err = getServiceURL(n.serviceURL)
				case "address":
					_, err = n.GetExternalAddress()
				case "add":
					_, err = n.AddPortMapping("tcp", 18555, 18555, "node", 1200)
				case "delete":
					err = n.DeletePortMapping("tcp", 18555, 18555)
				}
				require.Error(t, err)
				require.Equal(t, 1, calls)
				if failure == "transport" {
					require.ErrorIs(t, err, offline)
					require.Zero(t, body.closes)
				} else {
					require.Equal(t, 1, body.closes)
				}
				require.False(t, deadline.IsZero(), "a stalled gateway could block node startup or shutdown")
				require.LessOrEqual(t, time.Until(deadline), 10*time.Second)
			})
		}
	}
}

type slowGatewayBody struct{ ctx context.Context }

func (b slowGatewayBody) Read([]byte) (int, error) {
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-time.After(2 * time.Second):
		return 0, errors.New("response body was not canceled")
	}
}

func TestGatewaySlowResponse(t *testing.T) {
	for _, op := range []string{"description", "delete"} {
		t.Run(op, func(t *testing.T) {
			body := &upnpBody{}
			useGatewayTransport(t, func(req *http.Request) (*http.Response, error) {
				if req.Body != nil {
					require.NoError(t, req.Body.Close())
				}
				body.Reader = slowGatewayBody{req.Context()}
				return &http.Response{StatusCode: 200, Body: body}, nil
			})
			upnpHTTPClient.Timeout = 10 * time.Millisecond
			n := &upnpNAT{serviceURL: "http://device.invalid/control"}
			var err error
			if op == "description" {
				_, err = getServiceURL(n.serviceURL)
			} else {
				err = n.DeletePortMapping("tcp", 18555, 18555)
			}
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, 1, body.closes)
		})
	}
}

func TestGatewayActionReply(t *testing.T) {
	for _, op := range []string{"AddPortMapping", "DeletePortMapping", "GetExternalIPAddress"} {
		for _, reply := range []string{"success", "empty", "fault", "other", "duplicate"} {
			t.Run(op+"/"+reply, func(t *testing.T) {
				answer := "<u:" + op + "Response xmlns:u=\"urn:schemas-upnp-org:service:WANIPConnection:1\">" +
					"<NewExternalIPAddress>192.0.2.3</NewExternalIPAddress></u:" + op + "Response>"
				switch reply {
				case "empty":
					answer = ""
				case "fault":
					answer = "<s:Fault><faultstring>lease not granted</faultstring></s:Fault>"
				case "other":
					answer = "<OtherResponse/>"
				case "duplicate":
					answer += answer
				}
				xml := "<s:Envelope xmlns:s=\"http://schemas.xmlsoap.org/soap/envelope/\"><s:Body>" +
					answer + "</s:Body></s:Envelope>"
				body := &upnpBody{Reader: strings.NewReader(xml)}
				useGatewayTransport(t, func(req *http.Request) (*http.Response, error) {
					require.Equal(t, http.MethodPost, req.Method)
					require.Contains(t, req.Header.Get("SOAPAction"), "#"+op+"\"")
					payload, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					require.NoError(t, req.Body.Close())
					require.Contains(t, string(payload), "<u:"+op+" ")
					return &http.Response{StatusCode: 200, Body: body}, nil
				})
				n := &upnpNAT{serviceURL: "http://device.invalid/control", ourIP: "127.0.0.1"}
				var err error
				switch op {
				case "AddPortMapping":
					var got int
					got, err = n.AddPortMapping("tcp", 65535, 18555, "node", 1200)
					if reply == "success" {
						require.Equal(t, 65535, got)
					} else {
						require.Zero(t, got)
					}
				case "DeletePortMapping":
					err = n.DeletePortMapping("tcp", 65535, 18555)
				case "GetExternalIPAddress":
					ip, ipErr := n.GetExternalAddress()
					err = ipErr
					if reply == "success" {
						require.Equal(t, "192.0.2.3", ip.String())
					} else {
						require.Nil(t, ip)
					}
				}
				require.Equal(t, 1, body.closes)
				if reply == "success" {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			})
		}
	}
}
