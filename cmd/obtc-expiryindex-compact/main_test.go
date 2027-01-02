// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBuildAndVerify covers reproducible CLI builds, fresh destinations and
// invalid mode combinations.
func TestBuildAndVerify(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "rows")
	path := filepath.Join(dir, "compact")
	data := make([]byte, inputSize*3)
	for i := range 3 {
		row := data[i*inputSize:]
		row[0] = byte(i)
		binary.LittleEndian.PutUint32(row[32:], uint32(i)+256)
		binary.LittleEndian.PutUint32(row[36:], uint32(i<<1|1))
		binary.LittleEndian.PutUint64(row[40:], 100)
	}
	require.NoError(t, os.WriteFile(input, data, 0600))
	base := []string{"--index", path, "--input", input, "--sha256", fmt.Sprintf("%x", sha256.Sum256(data)),
		"--network", "obtctestnet", "--tip-hash", strings.Repeat("12", 32), "--height", "3", "--rows", "3"}
	ctx := context.Background()
	var out bytes.Buffer
	run := func(args ...string) error {
		out.Reset()
		return command(ctx, args, &out, io.Discard)
	}
	for flag, value := range map[string]string{
		"--network": "mainnet", "--height": "-1", "--rows": "4", "--index": "",
		"--tip-hash": strings.Repeat("z", 64), "--sha256": "no", "--input": dir,
	} {
		args := slices.Clone(base)
		args[slices.Index(base, flag)+1] = value
		require.Error(t, run(args...))
		require.NoFileExists(t, path)
		require.Empty(t, out.Bytes())
	}
	for _, args := range [][]string{
		{"--root", "invalid"}, {"--root", strings.Repeat("ff", 32)}, {"--point-digest", "1"},
		{"--point-digest", strings.Repeat("ff", 32)}, {"--sha256", strings.Repeat("00", 32)}, {"spare"},
	} {
		require.Error(t, run(append(slices.Clone(base), args...)...))
		require.NoFileExists(t, path)
	}
	require.NoError(t, run(base...))
	var got struct {
		Seal, Root  string
		PointDigest string `json:"point_digest"`
		Rows        int
	}
	original := out.String()
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	require.Equal(t, 2, got.Rows)
	require.Len(t, got.Seal, 64)
	require.ErrorIs(t, run(base...), os.ErrExist)
	require.NoError(t, run("--index", path, "--verify-seal", got.Seal))
	require.Equal(t, original, out.String())
	require.Error(t, run("--index", path, "--verify-seal", strings.Repeat("ff", 32)))
	require.Error(t, run("--index", path, "--verify-seal", "0"))
	require.Error(t, run("--index", path, "--verify-seal", got.Seal, "--input", input))
	shadow := filepath.Join(dir, "shadow")
	require.Error(t, run(append(slices.Clone(base), "--create-shadow", shadow)...))
	require.NoDirExists(t, shadow)
	args := []string{"--index", path, "--verify-seal", got.Seal, "--create-shadow", shadow}
	require.NoError(t, run(args...))
	var response struct{ Shadow shadowResult }
	require.NoError(t, json.Unmarshal(out.Bytes(), &response))
	require.Equal(t, "standalone", response.Shadow.Mode)
	require.Positive(t, response.Shadow.Bytes)
	require.Len(t, response.Shadow.Seal, 64)
	require.ErrorIs(t, run(args...), os.ErrExist)
	standalone := response.Shadow.Seal
	overlay := filepath.Join(dir, "overlay")
	require.Error(t, run(append(slices.Clone(base), "--create-overlay", overlay)...))
	require.Error(t, run(append(args, "--create-overlay", overlay)...))
	require.Error(t, run("--index", path, "--verify-seal", strings.Repeat("ff", 32),
		"--create-overlay", overlay))
	require.NoDirExists(t, overlay)
	args = []string{"--index", path, "--verify-seal", got.Seal, "--create-overlay", overlay}
	require.NoError(t, run(args...))
	require.NoError(t, json.Unmarshal(out.Bytes(), &response))
	require.Equal(t, "overlay", response.Shadow.Mode)
	require.Positive(t, response.Shadow.Bytes)
	require.Len(t, response.Shadow.Seal, 64)
	require.NotEqual(t, standalone, response.Shadow.Seal)
	require.ErrorIs(t, run(args...), os.ErrExist)
	locator := filepath.Join(dir, "locator")
	args = []string{"--index", path, "--verify-seal", got.Seal, "--create-locator", locator}
	require.NoError(t, run(args...))
	var routed struct{ Format, Seal string }
	require.NoError(t, json.Unmarshal(out.Bytes(), &routed))
	require.Equal(t, "locator", routed.Format)
	require.NotEqual(t, got.Seal, routed.Seal)
	stored := out.String()
	require.ErrorIs(t, run(args...), os.ErrExist)
	require.NoError(t, run("--index", locator, "--verify-locator-seal", routed.Seal))
	require.Equal(t, stored, out.String())
	require.Error(t, run("--index", locator, "--verify-locator-seal", got.Seal))
	require.Error(t, run("--index", locator, "--verify-locator-seal", "invalid"))
	require.Error(t, run("--index", locator, "--verify-seal", routed.Seal))
	require.Error(t, run("--index", locator, "--verify-locator-seal", routed.Seal, "--create-overlay", overlay))
	routedDB := filepath.Join(dir, "routed")
	require.Error(t, run("--index", locator, "--verify-locator-seal", routed.Seal, "--create-shadow", routedDB))
	require.NoDirExists(t, routedDB)
	require.NoError(t, run("--index", locator, "--verify-locator-seal", routed.Seal, "--create-overlay", routedDB))
	require.NoError(t, json.Unmarshal(out.Bytes(), &response))
	require.Equal(t, "locator-overlay", response.Shadow.Mode)
	require.Positive(t, response.Shadow.Bytes)
	require.Len(t, response.Shadow.Seal, 64)
	direct := append(slices.Clone(base), "--build-locator")
	direct[1] = locator + "-direct"
	require.NoError(t, run(direct...))
	require.Equal(t, stored, out.String())
	base[1] = path + "-repeat"
	require.NoError(t, run(append(base, "--point-digest", got.PointDigest, "--root", got.Root)...))
	require.Equal(t, original, out.String())
	actual, err := os.ReadFile(input)
	require.NoError(t, err)
	require.Equal(t, data, actual)
	require.NoError(t, os.Truncate(path, 37))
	require.Error(t, run("--index", path, "--verify-seal", got.Seal))
	require.Empty(t, out.Bytes())
}
