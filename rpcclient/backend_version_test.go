package rpcclient

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

// TestParseBitcoindVersion checks that the correct version from bitcoind's
// `getnetworkinfo` RPC call is parsed.
func TestParseBitcoindVersion(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		rpcVersion    string
		parsedVersion BitcoindVersion
	}{
		{
			name:          "parse version 0.19 and below",
			rpcVersion:    "/Satoshi:0.18.0/",
			parsedVersion: BitcoindPre19,
		},
		{
			name:          "parse version 0.19",
			rpcVersion:    "/Satoshi:0.19.0/",
			parsedVersion: BitcoindPre22,
		},
		{
			name:          "parse version 0.19 - 22.0",
			rpcVersion:    "/Satoshi:0.20.1/",
			parsedVersion: BitcoindPre22,
		},
		{
			name:          "parse version 22.0",
			rpcVersion:    "/Satoshi:22.0.0/",
			parsedVersion: BitcoindPre24,
		},
		{
			name:          "parse version 22.0 - 24.0",
			rpcVersion:    "/Satoshi:23.1.0/",
			parsedVersion: BitcoindPre24,
		},
		{
			name:          "parse version 24.0",
			rpcVersion:    "/Satoshi:24.0.0/",
			parsedVersion: BitcoindPre25,
		},
		{
			name:          "parse version 25.0",
			rpcVersion:    "/Satoshi:25.0.0/",
			parsedVersion: BitcoindPost25,
		},
		{
			name:          "parse version 25.0 and above",
			rpcVersion:    "/Satoshi:26.0.0/",
			parsedVersion: BitcoindPost25,
		},
	}

	for _, tc := range testCases {
		tc := tc

		t.Run(tc.name, func(t *testing.T) {
			version := parseBitcoindVersion(tc.rpcVersion)
			require.Equal(t, tc.parsedVersion, version)
		})
	}
}

// TestParseBtcdVersion checks that the correct version from btcd's `getinfo`
// RPC call is parsed.
func TestParseBtcdVersion(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		rpcVersion    int32
		parsedVersion BtcdVersion
	}{
		{
			name:          "parse version 0.24 and below",
			rpcVersion:    230000,
			parsedVersion: BtcdPre2401,
		},
		{
			name:          "parse version 0.24.1",
			rpcVersion:    240100,
			parsedVersion: BtcdPost2401,
		},
		{
			name:          "parse version 0.24.1 and above",
			rpcVersion:    250000,
			parsedVersion: BtcdPost2401,
		},
	}

	for _, tc := range testCases {
		tc := tc

		t.Run(tc.name, func(t *testing.T) {
			version := parseBtcdVersion(tc.rpcVersion)
			require.Equal(t, tc.parsedVersion, version)
		})
	}
}

// TestVersionSupports checks all the versions of bitcoind and btcd to ensure
// that the RPCs are supported correctly.
func TestVersionSupports(t *testing.T) {
	t.Parallel()

	require := require.New(t)

	// For bitcoind, unified softforks format is supported in 19.0 and
	// above.
	require.False(BitcoindPre19.SupportUnifiedSoftForks())
	require.True(BitcoindPre22.SupportUnifiedSoftForks())
	require.True(BitcoindPre24.SupportUnifiedSoftForks())
	require.True(BitcoindPre25.SupportUnifiedSoftForks())
	require.True(BitcoindPost25.SupportUnifiedSoftForks())

	// For bitcoind, `testmempoolaccept` is supported in 22.0 and above.
	require.False(BitcoindPre19.SupportTestMempoolAccept())
	require.False(BitcoindPre22.SupportTestMempoolAccept())
	require.True(BitcoindPre24.SupportTestMempoolAccept())
	require.True(BitcoindPre25.SupportTestMempoolAccept())
	require.True(BitcoindPost25.SupportTestMempoolAccept())

	// For bitcoind, `gettxspendingprevout` is supported in 24.0 and above.
	require.False(BitcoindPre19.SupportGetTxSpendingPrevOut())
	require.False(BitcoindPre22.SupportGetTxSpendingPrevOut())
	require.False(BitcoindPre24.SupportGetTxSpendingPrevOut())
	require.True(BitcoindPre25.SupportGetTxSpendingPrevOut())
	require.True(BitcoindPost25.SupportGetTxSpendingPrevOut())

	// For btcd, unified softforks format is supported in all versions.
	require.True(BtcdPre2401.SupportUnifiedSoftForks())
	require.True(BtcdPost2401.SupportUnifiedSoftForks())

	// For btcd, `testmempoolaccept` is supported in 24.1 and above.
	require.False(BtcdPre2401.SupportTestMempoolAccept())
	require.True(BtcdPost2401.SupportTestMempoolAccept())

	// For btcd, `gettxspendingprevout` is supported in 24.1 and above.
	require.False(BtcdPre2401.SupportGetTxSpendingPrevOut())
	require.True(BtcdPost2401.SupportGetTxSpendingPrevOut())
}

func TestBitcoindNumericVersionBoundaries(t *testing.T) {
	for version, want := range map[string]BitcoindVersion{
		"/Satoshi:0.9.9/":           BitcoindPre19,
		"/Satoshi:0.18.11/":         BitcoindPre19,
		"0.19.1":                    BitcoindPre22,
		"0.100.0":                   BitcoindPre22,
		"9.1.0":                     BitcoindPre22,
		"/Satoshi:22.0(comment)/":   BitcoindPre24,
		"/Satoshi:24.0.1/":          BitcoindPre25,
		"/Satoshi:100.0.0/":         BitcoindPost25,
		"/Satoshi:25.0.0(example)/": BitcoindPost25,
		"unknown":                   BitcoindPre19,
		"0.invalid":                 BitcoindPre19,
		"25.invalid":                BitcoindPre19,
	} {
		require.Equal(t, want, parseBitcoindVersion(version), version)
	}
}

func TestBackendProbeRecovery(t *testing.T) {
	for _, bad := range []string{"null", "{}", `{"version":null}`, `{"version":-1}`} {
		client := scriptedRPC(t, rpcStep{"getinfo", "[]", bad}, rpcStep{"getinfo", "[]", `{"version":240100}`})
		version, err := client.BackendVersion()
		require.Error(t, err, bad)
		require.Nil(t, version)

		// One successful probe should serve every concurrent reader.
		results := make(chan error, 20)
		for i := 0; i < cap(results); i++ {
			go func() {
				got, err := client.BackendVersion()
				if err == nil && got != BtcdPost2401 {
					err = fmt.Errorf("unexpected version %v", got)
				}
				results <- err
			}()
		}
		for i := 0; i < cap(results); i++ {
			require.NoError(t, awaitRPC(t, results))
		}
	}
}

func TestBackendProbeErrors(t *testing.T) {
	client := newPostClient(t, false, func(*http.Request) (*http.Response, error) {
		return postResponse(`{"id":1,"error":{"code":-28,"message":"starting"}}`), nil
	})
	_, err := client.BackendVersion()
	var rpcErr *btcjson.RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.EqualValues(t, -28, rpcErr.Code)
	client.Shutdown()
	_, err = client.BackendVersion()
	require.ErrorIs(t, err, ErrClientShutdown)
}

func TestBackendIncompleteCoreProbe(t *testing.T) {
	client := newPostClient(t, false, func(req *http.Request) (*http.Response, error) {
		var call btcjson.Request
		if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
			return nil, err
		}
		switch call.Method {
		case "getinfo":
			return postResponse(`{"error":{"code":-32601,"message":"method not found"}}`), nil
		case "getnetworkinfo":
			return postResponse(fmt.Sprintf(`{"id":%v,"result":{}}`, call.ID)), nil
		default:
			return nil, fmt.Errorf("unexpected method %s", call.Method)
		}
	})
	version, err := client.BackendVersion()
	require.Error(t, err)
	require.Nil(t, version)
}
