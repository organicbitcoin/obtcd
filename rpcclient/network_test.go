// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

func TestClientChainParams(t *testing.T) {
	for _, params := range []*chaincfg.Params{
		&chaincfg.MainNetParams, &chaincfg.TestNet3Params, &chaincfg.TestNet4Params,
		&chaincfg.RegressionNetParams, &chaincfg.SimNetParams, &chaincfg.SigNetParams,
		&chaincfg.ObtcMainNetParams, &chaincfg.ObtcMainNet72hParams,
		&chaincfg.ObtcTestNetParams, &chaincfg.ObtcRegTestParams,
	} {
		t.Run(params.Name, func(t *testing.T) {
			client, err := New(&ConnConfig{
				Params: params.Name, DisableConnectOnNew: true,
			}, nil)
			require.NoError(t, err)
			defer client.Shutdown()
			require.Same(t, params, client.chainParams)
		})
	}
	client, err := New(&ConnConfig{DisableConnectOnNew: true}, nil)
	require.NoError(t, err)
	defer client.Shutdown()
	require.Same(t, &chaincfg.MainNetParams, client.chainParams)
}

func TestUnknownNetworkBeforeDial(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client, err := New(&ConnConfig{
		Host:   strings.TrimPrefix(server.URL, "http://"),
		Params: "unknown-network", DisableTLS: true, User: "test", Pass: "test",
	}, nil)
	require.Nil(t, client)
	require.Zero(t, requests.Load())
	require.ErrorContains(t, err, "Unknown chain unknown-network")
}

// Decode a synthetic P2PKH reply through the public wallet method. Each
// OBTC network has a different address version.
func TestOBTCAddressReplies(t *testing.T) {
	for _, params := range []*chaincfg.Params{
		&chaincfg.ObtcMainNetParams, &chaincfg.ObtcMainNet72hParams,
		&chaincfg.ObtcTestNetParams, &chaincfg.ObtcRegTestParams,
	} {
		t.Run(params.Name, func(t *testing.T) {
			addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), params)
			require.NoError(t, err)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req btcjson.Request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "getnewaddress" {
					t.Errorf("unexpected request %q: %v", req.Method, err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = fmt.Fprintf(w, `{"id":%v,"result":%q,"error":null}`, req.ID, addr.EncodeAddress())
			}))
			defer server.Close()
			cfg := ConnConfig{
				Host:   strings.TrimPrefix(server.URL, "http://"),
				Params: params.Name, HTTPPostMode: true, DisableTLS: true,
				User: "test", Pass: "test",
			}
			client, err := New(&cfg, nil)
			require.NoError(t, err)
			defer func() {
				client.Shutdown()
				client.WaitForShutdown()
			}()
			got, err := client.GetNewAddress("")
			require.NoError(t, err)
			require.True(t, got.IsForNet(params))
			require.Equal(t, addr.EncodeAddress(), got.EncodeAddress())
		})
	}
}
