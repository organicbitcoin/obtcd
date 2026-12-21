// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package validationrpc

import (
	"encoding/json"
	"encoding/pem"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestClientCertificate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rpc.cert")
	if _, err := NewClient("127.0.0.1:1", "fixture", "fixture", path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing certificate: %v", err)
	}
	for _, data := range []string{"", "invalid certificate"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := NewClient("127.0.0.1:1", "fixture", "fixture", path)
		if c != nil {
			c.Shutdown()
			c.WaitForShutdown()
		}
		if err == nil {
			t.Errorf("accepted %q", data)
		}
	}
}

func TestClientChecksRPCValuesOverTLS(t *testing.T) {
	for _, test := range []struct {
		name         string
		count, chain any
		valid        bool
	}{
		{"genesis", 0, map[string]string{"chain": "obtcregtest"}, true},
		{"maximum", math.MaxInt32, map[string]string{"chain": "obtctestnet"}, true},
		{"negative", -1, map[string]string{}, false},
		{"overflow", int64(math.MaxInt32) + 1, true, false},
		{"unavailable", nil, nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Method string
					ID     json.RawMessage
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					http.Error(w, "bad request", 400)
					return
				}
				reply := map[string]any{"id": request.ID, "error": nil}
				switch request.Method {
				case "getblockcount":
					reply["result"] = test.count
				case "getblockchaininfo":
					reply["result"] = test.chain
					if test.chain == nil {
						reply["error"] = map[string]any{"code": -1, "message": "offline"}
					}
				default:
					t.Errorf("unexpected RPC %q", request.Method)
				}
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(reply); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			path := filepath.Join(t.TempDir(), "rpc.cert")
			data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			client, err := NewClient(srv.Listener.Addr().String(), "fixture", t.Name(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { client.Shutdown(); client.WaitForShutdown() }()
			h, hErr := Height(client)
			chain, cErr := Chain(client)
			if (hErr == nil) != test.valid || (cErr == nil) != test.valid {
				t.Fatalf("height %d (%v), chain %q (%v)", h, hErr, chain, cErr)
			}
			if test.valid && (int(h) != test.count || chain != test.chain.(map[string]string)["chain"]) {
				t.Errorf("unexpected height %d chain %q", h, chain)
			}
		})
	}
}
