// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

// Tests in separate processes can use the same package directory and test
// name. A fixture must clean up only its own database.
func TestChainFixtureIsolation(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("testdbs", 0700))
	marker := filepath.Join("testdbs", "unrelated")
	require.NoError(t, os.WriteFile(marker, []byte("preserve"), 0600))
	_, done, err := chainSetup("concurrent", &chaincfg.MainNetParams)
	require.NoError(t, err)
	done()
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "preserve", string(data))

	first, closeFirst, err := chainSetup("identical", &chaincfg.MainNetParams)
	require.NoError(t, err)
	defer closeFirst()
	second, closeSecond, err := chainSetup("identical", &chaincfg.MainNetParams)
	require.NoError(t, err)
	require.Equal(t, first.BestSnapshot().Hash, second.BestSnapshot().Hash)
	closeSecond()
	block, err := first.BlockByHeight(0)
	require.NoError(t, err)
	require.Equal(t, chaincfg.MainNetParams.GenesisHash, block.Hash())
}
