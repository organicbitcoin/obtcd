// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	flags "github.com/jessevdk/go-flags"
	"github.com/stretchr/testify/require"
)

// Exercise the actual flags and INI parsers in a private home. No listeners
// are started and the node never attempts discovery.
func startupConfig(t *testing.T, ini string, args ...string) (*config, *params, error) {
	t.Helper()
	home := t.TempDir()
	file := filepath.Join(home, "test.conf")
	require.NoError(t, os.WriteFile(file, []byte(ini), 0600))
	previousArgs, previousHome := os.Args, defaultHomeDir
	previousNet, previousLog := activeNetParams, logRotator
	defaultHomeDir = home
	logRotator = nil
	for _, logger := range subsystemLoggers {
		defer logger.SetLevel(logger.Level())
	}
	defer func() {
		os.Args, defaultHomeDir = previousArgs, previousHome
		activeNetParams = previousNet
		rotator := logRotator
		logRotator = previousLog
		if rotator != nil {
			require.NoError(t, rotator.Close())
		}
	}()
	os.Args = append([]string{"obtcd", "--configfile=" + file,
		"--datadir=" + filepath.Join(home, "data"),
		"--logdir=" + filepath.Join(home, "logs"), "--nodnsseed", "--norpc"}, args...)
	c, _, err := loadConfig()
	return c, activeNetParams, err
}

func TestNodeConfigLimits(t *testing.T) {
	for _, arg := range []string{
		"--maxpeers=-1", fmt.Sprintf("--maxpeers=%d", math.MaxInt),
		"--rpcmaxclients=-1", "--rpcmaxwebsockets=-1", "--rpcmaxconcurrentreqs=-1",
		"--maxorphantx=-1", "--minrelaytxfee=-0.1", "--minrelaytxfee=1e24", "--minrelaytxfee=NaN",
		"--limitfreerelay=-1", "--limitfreerelay=NaN", "--limitfreerelay=+Inf", "--limitfreerelay=1e307",
		fmt.Sprintf("--utxocachemaxsize=%d", uint64(math.MaxInt>>20)+1),
		fmt.Sprintf("--prune=%d", uint64(math.MaxUint64>>20)+1), "--prune=1535",
		"--addcheckpoint=0:01", "--addcheckpoint=-1:01", "--addcheckpoint=2147483648:01",
		"--blockmaxsize=999", "--blockmaxweight=3999",
	} {
		t.Run(arg, func(t *testing.T) {
			c, _, err := startupConfig(t, "", "--obtcregtest", arg)
			require.Error(t, err)
			require.Nil(t, c)
			name, _, _ := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
			if name == "addcheckpoint" {
				name = "checkpoint"
			}
			require.Contains(t, strings.ToLower(err.Error()), name)
		})
	}
	t.Run("ini", func(t *testing.T) {
		_, _, err := startupConfig(t, "maxpeers=-2\n", "--obtcregtest")
		require.ErrorContains(t, err, "maxpeers")
		c, _, err := startupConfig(t, "maxpeers=-2\n", "--obtcregtest", "--maxpeers=3")
		require.NoError(t, err)
		require.Equal(t, 3, c.MaxPeers)
	})
	t.Run("zero", func(t *testing.T) {
		c, _, err := startupConfig(t, "", "--obtcregtest", "--maxpeers=0", "--rpcmaxclients=0", "--rpcmaxwebsockets=0",
			"--rpcmaxconcurrentreqs=0", "--maxorphantx=0", "--minrelaytxfee=0", "--limitfreerelay=0",
			"--prune=0", "--utxocachemaxsize=0")
		require.NoError(t, err)
		require.Zero(t, c.MaxPeers)
		require.Zero(t, c.minRelayTxFee)
		require.Zero(t, c.FreeTxRelayLimit)
	})
	t.Run("representable", func(t *testing.T) {
		c, _, err := startupConfig(t, "", "--obtcregtest", "--maxpeers=1", "--minrelaytxfee=0.00000001", "--limitfreerelay=0.25",
			fmt.Sprintf("--utxocachemaxsize=%d", math.MaxInt>>20), fmt.Sprintf("--prune=%d", uint64(math.MaxUint64>>20)))
		require.NoError(t, err)
		require.Equal(t, int64(1), int64(c.minRelayTxFee))
		require.Equal(t, uint(math.MaxInt>>20), c.UtxoCacheMaxSizeMiB)
		require.Equal(t, uint64(math.MaxUint64>>20), c.Prune)
	})
}

func TestNodeConfigBlockPolicy(t *testing.T) {
	for _, tc := range []struct {
		name                                             string
		args                                             []string
		maxSize, minSize, priority, maxWeight, minWeight uint32
	}{
		{"size shrinks", []string{
			"--blockmaxsize=2000", "--blockminsize=3000",
			"--blockprioritysize=8000", "--blockminweight=20000",
		}, 2000, 2000, 2000, 8000, 8000},
		{"weight expands", []string{
			"--blockmaxweight=3500000", "--blockminsize=810000",
			"--blockprioritysize=820000", "--blockminweight=3450000",
		}, blockMaxSizeMax, 810000, 820000, 3500000, 3450000},
		{"size expands", []string{
			"--blockmaxsize=900000", "--blockminweight=3400000",
			"--blockprioritysize=0",
		}, 900000, 0, 0, 3600000, 3400000},
		{"both", []string{
			"--blockmaxsize=1000", "--blockmaxweight=8000", "--blockminsize=1001", "--blockminweight=8001",
			"--blockprioritysize=999",
		}, 1000, 1000, 999, 8000, 8000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, err := startupConfig(t, "", tc.args...)
			require.NoError(t, err)
			require.Equal(t, tc.maxSize, c.BlockMaxSize)
			require.Equal(t, tc.minSize, c.BlockMinSize)
			require.Equal(t, tc.priority, c.BlockPrioritySize)
			require.Equal(t, tc.maxWeight, c.BlockMaxWeight)
			require.Equal(t, tc.minWeight, c.BlockMinWeight)
		})
	}
}

func TestNodeConfigListeners(t *testing.T) {
	input := []string{"127.0.0.1", "127.0.0.1:1000", "::1", "[::1]", "[::1]:1000",
		"[fe80::a%lo0]", "[fe80::a%lo0]:1000", "[::1]:1001"}
	expected := []string{"127.0.0.1:1000", "[::1]:1000", "[fe80::a%lo0]:1000", "[::1]:1001"}
	copyOfInput := append([]string(nil), input...)
	got := normalizeAddresses(input, "1000")
	require.Equal(t, expected, got)
	require.Equal(t, copyOfInput, input)
	listeners, err := parseListeners(append(got, ":1000"))
	require.NoError(t, err)
	require.Len(t, listeners, 6)
	for i, network := range []string{"tcp4", "tcp6", "tcp6", "tcp6", "tcp4", "tcp6"} {
		require.Equal(t, network, listeners[i].Network())
		_, _, err := net.SplitHostPort(listeners[i].String())
		require.NoError(t, err)
	}
	for _, invalid := range []string{"127.0.0.1", "[::1", "example.invalid:1000"} {
		_, err := parseListeners([]string{expected[0], invalid})
		require.Error(t, err)
	}
}

func TestNodeConfigDebugLevels(t *testing.T) {
	for _, logger := range subsystemLoggers {
		defer logger.SetLevel(logger.Level())
	}
	for _, level := range []string{"BTCD=trace=extra", "BTCD=trace,SRVR=bad",
		"BTCD=trace,UNKNOWN=debug", "BTCD=trace,bad", "BTCD=trace,"} {
		require.NoError(t, parseAndSetDebugLevels("warn"))
		old := btcdLog.Level()
		if err := parseAndSetDebugLevels(level); err == nil {
			t.Errorf("%q accepted", level)
		}
		require.Equal(t, old, btcdLog.Level(), level)
	}
	require.NoError(t, parseAndSetDebugLevels("SRVR=trace,BTCD=info,BTCD=trace"))
	require.Equal(t, btcdLog.Level(), srvrLog.Level())
	require.NotEqual(t, btcdLog.Level(), peerLog.Level())
}

func TestNodeConfigNetwork(t *testing.T) {
	for _, tc := range []struct {
		flag string
		want *params
	}{
		{"--obtcregtest", &obtcRegTestParams},
		{"--obtctestnet", &obtcTestNetParams},
		{"--obtcmainnet", &obtcMainNetParams},
		{"--obtcmainnet72h", &obtcMainNet72hParams},
		{"--regtest", &regressionNetParams},
		{"--testnet", &testNet3Params},
		{"--testnet4", &testNet4Params},
		{"--simnet", &simNetParams},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			args := []string{tc.flag, "--listen=127.0.0.1", "--rpclisten=127.0.0.1"}
			if chaincfg.IsOBTC(tc.want.Params) {
				args = append(args, "--expiryindex")
			}
			c, network, err := startupConfig(t, "", args...)
			require.NoError(t, err)
			require.Equal(t, tc.want.Net, network.Net)
			require.Equal(t, netName(tc.want), filepath.Base(c.DataDir))
			require.Equal(t, netName(tc.want), filepath.Base(c.LogDir))
			require.Equal(t, []string{"127.0.0.1:" + tc.want.DefaultPort}, c.Listeners)
			require.Equal(t, []string{"127.0.0.1:" + tc.want.rpcPort}, c.RPCListeners)
			require.Equal(t, chaincfg.IsOBTC(tc.want.Params), c.ExpiryIndex)
		})
	}
	c, p, err := startupConfig(t, "", "--obtcmainnet72h", "--obtcmainnet72hreusemainnetdb")
	require.NoError(t, err)
	require.True(t, c.ReuseMainNetDB72h)
	require.Equal(t, wire.ObtcMainNet72h, p.Net)
	for _, args := range [][]string{
		{"--obtcregtest", "--regtest"}, {"--obtcmainnet72hreusemainnetdb"},
		{"--regtest", "--expiryindex"}, {"--regtest", "--reindex-expiry"},
		{"--obtcregtest", "--reindex-expiry", "--dropcfindex"},
		{"--prune=1536", "--addrindex"}, {"--prune=1536", "--txindex"},
		{"--txindex", "--droptxindex"}, {"--addrindex", "--droptxindex"}, {"--addrindex", "--dropaddrindex"},
		{"--addpeer=127.0.0.1", "--connect=127.0.0.1"},
		{"--relaynonstd", "--rejectnonstd"}, {"--generate"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			c, _, err := startupConfig(t, "", args...)
			require.Error(t, err)
			require.Nil(t, c)
		})
	}
}

func TestNodeConfigCheckpoints(t *testing.T) {
	for _, input := range []string{"1", "1:", "1:zz", "1:aa:bb", "-2:01", "0:01"} {
		_, err := newCheckpointFromStr(input)
		require.Error(t, err, input)
	}
	params, err := parseCheckpoints([]string{"4:01", "2:02", "4:03", "2147483647:04"})
	require.NoError(t, err)
	defaults, err := parseCheckpoints([]string{"1:05", "2:06"})
	require.NoError(t, err)
	result := mergeCheckpoints(defaults, params)
	require.Equal(t, []chaincfg.Checkpoint{defaults[0], params[1], params[2], params[3]}, result)
	require.Equal(t, int32(math.MaxInt32), result[3].Height)
}

func TestNodeConfigLogPath(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "file")
	require.NoError(t, os.WriteFile(file, []byte("existing"), 0600))
	_, _, err := startupConfig(t, "", "--logdir="+file)
	require.ErrorContains(t, err, "log directory")
	b, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "existing", string(b))
	logPath := filepath.Join(base, netName(&mainNetParams), defaultLogFilename)
	require.NoError(t, os.MkdirAll(logPath, 0700))
	_, _, err = startupConfig(t, "", "--logdir="+base)
	require.ErrorContains(t, err, "log file")
}

func TestNodeConfigHelp(t *testing.T) {
	// go-flags renders /obtcregtest on Windows and --obtcregtest
	// on POSIX builds. Check the full option token in either case.
	option := flags.NewParser(&config{}, flags.None).FindOptionByLongName("obtcregtest")
	require.NotNil(t, option)
	previousArgs, previousLog, previousStdout := os.Args, logRotator, os.Stdout
	defer func() { os.Args, logRotator, os.Stdout = previousArgs, previousLog, previousStdout }()
	logRotator = nil
	for _, flag := range []string{"-h", "--help"} {
		os.Args = []string{"obtcd", flag}
		output, err := os.CreateTemp(t.TempDir(), "help")
		require.NoError(t, err)
		os.Stdout = output
		err = btcdMain(nil)
		require.NoError(t, output.Close())
		require.NoError(t, err)
		require.Nil(t, logRotator)
		data, err := os.ReadFile(output.Name())
		require.NoError(t, err)
		require.Contains(t, strings.Fields(string(data)), option.String())
		help := strings.Join(strings.Fields(string(data)), " ")
		require.Contains(t, help, "1024 and 65535")
		require.Contains(t, help, "Enable REAP selection in block templates")
		require.Contains(t, help, "always maintains expiry commitment state")

		// Closed stdout must not produce a successful help exit.
		require.ErrorIs(t, btcdMain(nil), os.ErrClosed)
		require.Nil(t, logRotator)
	}
}

func TestNodeConfigProfiles(t *testing.T) {
	for _, port := range []string{"-1", "1023", "65536", "1.5", "bad"} {
		_, _, err := startupConfig(t, "", "--obtcregtest", "--profile="+port)
		require.ErrorContains(t, err, "between 1024 and 65535", port)
	}
	for _, tc := range []struct{ port, want string }{
		{"1024", "1024"}, {"65535", "65535"}, {"+01024", "1024"},
	} {
		c, _, err := startupConfig(t, "profile=6512\nmemprofile=heap.prof\n", "--obtcregtest",
			"--profile="+tc.port, "--cpuprofile=cpu.prof", "--traceprofile=trace.out")
		require.NoError(t, err)
		require.Equal(t, tc.want, c.Profile)
		require.Equal(t, "heap.prof", c.MemoryProfile)
		require.Equal(t, "cpu.prof", c.CPUProfile)
		require.Equal(t, "trace.out", c.TraceProfile)
	}
}

// Loading one set of options must not change any network template or
// affect the defaults selected by the next invocation.
func TestNodeConfigNetworkIsolation(t *testing.T) {
	previous, original := activeNetParams, sigNetParams
	defer func() { activeNetParams, sigNetParams = previous, original }()
	activeNetParams = &obtcRegTestParams

	t.Run("default after regtest", func(t *testing.T) {
		c, network, err := startupConfig(t, "")
		require.NoError(t, err)
		require.Same(t, &mainNetParams, network)
		require.Equal(t, netName(&mainNetParams), filepath.Base(c.DataDir))
	})

	t.Run("invalid options", func(t *testing.T) {
		for _, args := range [][]string{
			{"--simnet", "--testnet"},
			{"--testnet", "--profile=1"},
			{"--signet", "--signetchallenge=xx"},
			{"--signet", "--signetseednode=example.invalid", "--profile=1"},
		} {
			_, network, err := startupConfig(t, "", args...)
			require.Error(t, err)
			require.Same(t, &obtcRegTestParams, network)
			require.Same(t, original.Params, sigNetParams.Params)
		}
	})

	t.Run("network specific checks", func(t *testing.T) {
		// The default network still enforces stall detection after a
		// regtest invocation that was allowed to disable it.
		_, network, err := startupConfig(t, "", "--nostalldetect")
		require.ErrorContains(t, err, "stall handler")
		require.Same(t, &obtcRegTestParams, network)

		// A recognized Bech32 prefix can decode successfully while
		// belonging to the previous network instead of the selected one.
		address := func(p *params) string {
			t.Helper()
			a, err := btcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), p.Params)
			require.NoError(t, err)
			return a.EncodeAddress()
		}
		old := address(&obtcRegTestParams)
		c, network, err := startupConfig(t, "", "--obtctestnet", "--miningaddr="+old)
		require.ErrorContains(t, err, "wrong network")
		require.Nil(t, c)
		require.Same(t, &obtcRegTestParams, network)

		current := address(&obtcTestNetParams)
		c, network, err = startupConfig(t, "", "--obtctestnet", "--miningaddr="+current)
		require.NoError(t, err)
		require.Same(t, &obtcTestNetParams, network)
		require.Len(t, c.miningAddrs, 1)
		require.Equal(t, current, c.miningAddrs[0].EncodeAddress())
	})

	t.Run("separate signet seeds", func(t *testing.T) {
		_, first, err := startupConfig(t, "", "--signet", "--signetseednode=first.invalid")
		require.NoError(t, err)
		_, second, err := startupConfig(t, "", "--signet", "--signetseednode=second.invalid")
		require.NoError(t, err)
		require.Len(t, first.DNSSeeds, 1)
		require.Len(t, second.DNSSeeds, 1)
		require.Equal(t, "first.invalid", first.DNSSeeds[0].Host)
		require.Equal(t, "second.invalid", second.DNSSeeds[0].Host)
		require.Same(t, original.Params, sigNetParams.Params)
	})
}

func TestNodeConfigMiningDestinations(t *testing.T) {
	address := func(network *chaincfg.Params, value byte) string {
		t.Helper()
		var output [20]byte
		output[0] = value
		addr, err := btcutil.NewAddressWitnessPubKeyHash(output[:], network)
		require.NoError(t, err)
		return addr.EncodeAddress()
	}
	first := address(&chaincfg.ObtcRegTestParams, 1)
	second := address(&chaincfg.ObtcRegTestParams, 2)
	other := address(&chaincfg.ObtcTestNetParams, 1)
	for _, tc := range []struct {
		name, ini, problem string
		args               []string
	}{
		{"missing destination", "", "no mining addresses", []string{"--generate"}},
		{"missing in file", "generate=1\n", "no mining addresses", nil},
		{"invalid encoding", "", "failed to decode", []string{"--miningaddr=not-an-address"}},
		{"mixed networks", "miningaddr=" + first + "\nminingaddr=" + other + "\n", "wrong network", nil},
		{"invalid second", "generate=1\n", "failed to decode", []string{"--miningaddr=" + first, "--miningaddr=bad"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := activeNetParams
			got, network, err := startupConfig(t, tc.ini, append([]string{"--obtcregtest"}, tc.args...)...)
			require.ErrorContains(t, err, tc.problem)
			require.Same(t, before, network)
			require.Nil(t, got)
		})
	}
	// The command line takes precedence over the complete file list.
	// Within each source, all destinations retain their configured order.
	ini := "generate=1\nminingaddr=" + first + "\nminingaddr=" + second + "\n"
	for _, tc := range []struct {
		name       string
		args, want []string
	}{
		{"file", nil, []string{first, second}},
		{"single override", []string{"--miningaddr=" + strings.ToUpper(second)}, []string{second}},
		{"multiple overrides", []string{"--miningaddr=" + second, "--miningaddr=" + first}, []string{second, first}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, network, err := startupConfig(t, ini, append([]string{"--obtcregtest"}, tc.args...)...)
			require.NoError(t, err)
			require.True(t, got.Generate)
			require.Same(t, &obtcRegTestParams, network)
			require.Len(t, got.miningAddrs, len(tc.want))
			for i, want := range tc.want {
				require.Equal(t, want, got.miningAddrs[i].EncodeAddress())
			}
		})
	}
}
