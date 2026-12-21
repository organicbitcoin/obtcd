package rpcclient

import (
	"strconv"
	"strings"
)

// BackendVersion defines an interface to handle the version of the backend
// used by the client.
type BackendVersion interface {
	// String returns a human-readable backend version.
	String() string

	// SupportUnifiedSoftForks returns true if the backend supports the
	// unified softforks format.
	SupportUnifiedSoftForks() bool

	// SupportTestMempoolAccept returns true if the backend supports the
	// testmempoolaccept RPC.
	SupportTestMempoolAccept() bool

	// SupportGetTxSpendingPrevOut returns true if the backend supports the
	// gettxspendingprevout RPC.
	SupportGetTxSpendingPrevOut() bool
}

// BitcoindVersion represents the version of the bitcoind the client is
// currently connected to.
type BitcoindVersion uint8

const (
	// BitcoindPre19 represents a bitcoind version before 0.19.0.
	BitcoindPre19 BitcoindVersion = iota

	// BitcoindPre22 represents a bitcoind version equal to or greater than
	// 0.19.0 and smaller than 22.0.0.
	BitcoindPre22

	// BitcoindPre24 represents a bitcoind version equal to or greater than
	// 22.0.0 and smaller than 24.0.0.
	BitcoindPre24

	// BitcoindPre25 represents a bitcoind version equal to or greater than
	// 24.0.0 and smaller than 25.0.0.
	BitcoindPre25

	// BitcoindPre25 represents a bitcoind version equal to or greater than
	// 25.0.0.
	BitcoindPost25
)

// String returns a human-readable backend version.
func (b BitcoindVersion) String() string {
	switch b {
	case BitcoindPre19:
		return "bitcoind 0.19 and below"

	case BitcoindPre22:
		return "bitcoind v0.19.0-v22.0.0"

	case BitcoindPre24:
		return "bitcoind v22.0.0-v24.0.0"

	case BitcoindPre25:
		return "bitcoind v24.0.0-v25.0.0"

	case BitcoindPost25:
		return "bitcoind v25.0.0 and above"

	default:
		return "unknown"
	}
}

// SupportUnifiedSoftForks returns true if the backend supports the unified
// softforks format.
func (b BitcoindVersion) SupportUnifiedSoftForks() bool {
	// Versions of bitcoind on or after v0.19.0 use the unified format.
	return b > BitcoindPre19
}

// SupportTestMempoolAccept returns true if bitcoind version is 22.0.0 or
// above.
func (b BitcoindVersion) SupportTestMempoolAccept() bool {
	return b > BitcoindPre22
}

// SupportGetTxSpendingPrevOut returns true if bitcoind version is 24.0.0 or
// above.
func (b BitcoindVersion) SupportGetTxSpendingPrevOut() bool {
	return b > BitcoindPre24
}

// Compile-time checks to ensure that BitcoindVersion satisfy the
// BackendVersion interface.
var _ BackendVersion = BitcoindVersion(0)

// parseBitcoindVersion compares numeric release components. A lexical
// comparison would advertise modern RPCs for 0.9 and miss them for 100.0.
// Unrecognized versions use the oldest feature set.
func parseBitcoindVersion(version string) BitcoindVersion {
	version = strings.TrimPrefix(strings.TrimSuffix(version, "/"), "/Satoshi:")
	version, _, _ = strings.Cut(version, "(")
	majorText, rest, _ := strings.Cut(version, ".")
	minorText, _, _ := strings.Cut(rest, ".")
	major, err := strconv.ParseUint(majorText, 10, 32)
	if err != nil {
		return BitcoindPre19
	}
	minor, err := strconv.ParseUint(minorText, 10, 32)
	if err != nil {
		return BitcoindPre19
	}
	switch {
	case major == 0 && minor < 19:
		return BitcoindPre19
	case major < 22:
		return BitcoindPre22
	case major < 24:
		return BitcoindPre24
	case major < 25:
		return BitcoindPre25
	default:
		return BitcoindPost25
	}
}

// BtcdVersion represents the version of the btcd the client is currently
// connected to.
type BtcdVersion int32

const (
	// BtcdPre2401 describes a btcd version before 0.24.1, which doesn't
	// include the `testmempoolaccept` and `gettxspendingprevout` RPCs.
	BtcdPre2401 BtcdVersion = iota

	// BtcdPost2401 describes a btcd version equal to or greater than
	// 0.24.1.
	BtcdPost2401
)

// String returns a human-readable backend version.
func (b BtcdVersion) String() string {
	switch b {
	case BtcdPre2401:
		return "btcd 24.0.0 and below"

	case BtcdPost2401:
		return "btcd 24.1.0 and above"

	default:
		return "unknown"
	}
}

// SupportUnifiedSoftForks returns true if the backend supports the unified
// softforks format.
//
// NOTE: always true for btcd as we didn't track it before.
func (b BtcdVersion) SupportUnifiedSoftForks() bool {
	return true
}

// SupportTestMempoolAccept returns true if btcd version is 24.1.0 or above.
func (b BtcdVersion) SupportTestMempoolAccept() bool {
	return b > BtcdPre2401
}

// SupportGetTxSpendingPrevOut returns true if btcd version is 24.1.0 or above.
func (b BtcdVersion) SupportGetTxSpendingPrevOut() bool {
	return b > BtcdPre2401
}

// Compile-time checks to ensure that BtcdVersion satisfy the BackendVersion
// interface.
var _ BackendVersion = BtcdVersion(0)

const (
	// btcd2401Val is the int representation of btcd v0.24.1.
	btcd2401Val = 240100
)

// parseBtcdVersion parses the btcd version from its string representation.
func parseBtcdVersion(version int32) BtcdVersion {
	switch {
	case version < btcd2401Val:
		return BtcdPre2401

	default:
		return BtcdPost2401
	}
}
