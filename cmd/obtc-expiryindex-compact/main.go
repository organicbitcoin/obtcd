// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

// Command obtc-expiryindex-compact builds or verifies independent expiry
// snapshots. It does not open a node database or connect to a network.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/expiryindex/compact"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
)

// The transport is a private research input, not a UTXO database. Each
// record is a raw txid, LE vout, LE (height << 1 | coinbase), LE satoshis.
const inputSize = 48

// main stops a running build on interrupt and returns a failing exit code for
// command errors.
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := command(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "obtc-expiryindex-compact:", err)
		os.Exit(1)
	}
}

// parseDigest accepts exactly 32 bytes of hexadecimal input.
func parseDigest(value string) ([32]byte, error) {
	var d [32]byte
	if len(value) != hex.EncodedLen(len(d)) {
		return d, errors.New("expected a 64-digit hexadecimal digest")
	}
	_, err := hex.Decode(d[:], []byte(value))
	return d, err
}

// records streams a regular input file and verifies its expected length and
// SHA-256 through EOF.
func records(path string, n int64, want [32]byte) compact.Source {
	return func(visit func(expiryindex.ShadowUTXO) error) (err error) {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, f.Close()) }()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || st.Size()%inputSize != 0 || st.Size()/inputSize != n {
			return errors.New("expected a complete regular input file of the specified row count")
		}
		h := sha256.New()
		reader := bufio.NewReaderSize(io.TeeReader(f, h), 1<<20)
		var raw [inputSize]byte
		for i := int64(0); i < n; i++ {
			if _, err := io.ReadFull(reader, raw[:]); err != nil {
				return err
			}
			var u expiryindex.ShadowUTXO
			copy(u.OutPoint.Hash[:], raw[:32])
			u.OutPoint.Index = binary.LittleEndian.Uint32(raw[32:])
			code := binary.LittleEndian.Uint32(raw[36:])
			u.CreateHeight = int32(code >> 1)
			u.IsCoinBase = code&1 != 0
			u.Amount = int64(binary.LittleEndian.Uint64(raw[40:]))
			if err := visit(u); err != nil {
				return fmt.Errorf("input row %d: %w", i+1, err)
			}
		}
		if _, err := reader.ReadByte(); err != io.EOF {
			return errors.New("expected EOF after final input row")
		}
		if [32]byte(h.Sum(nil)) != want {
			return errors.New("input SHA-256 mismatch")
		}
		return nil
	}
}

// command enforces mutually exclusive offline build and verification modes.
func command(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("obtc-expiryindex-compact", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("index", "", "compact snapshot file (must be new for a build)")
	verify := fs.String("verify-seal", "", "read and verify an existing index against a separately retained seal")
	shadow := fs.String("create-shadow", "", "after verification, create an independent ffldb in a new directory")
	overlay := fs.String("create-overlay", "", "create a new ffldb for sparse changes, retaining the sealed file")
	locator := fs.String("create-locator", "", "convert the verified snapshot to a new read-only locator file")
	verifyLocator := fs.String("verify-locator-seal", "", "verify a read-only locator against its retained seal")
	direct := fs.Bool("build-locator", false, "build a locator directly from two verified passes over the input")
	input := fs.String("input", "", "complete 48-byte UTXO records, ordered by raw txid")
	digest := fs.String("sha256", "", "trusted SHA-256 of the entire input")
	count := fs.Int64("rows", -1, "expected input row count")
	network := fs.String("network", "", "expiry rules: obtcmainnet, obtctestnet or obtcregtest")
	height := fs.Int64("height", -1, "expected UTXO snapshot height")
	tipHash := fs.String("tip-hash", "", "expected block hash in display order")
	root := fs.String("root", "", "optional independently known v6 expiry root")
	points := fs.String("point-digest", "", "optional independently known amount-inclusive digest")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var empty string
	fs.Visit(func(f *flag.Flag) {
		if f.Value.String() == "" {
			empty = f.Name
		}
	})
	if empty != "" {
		return fmt.Errorf("empty --%s", empty)
	}
	if fs.NArg() != 0 || *file == "" {
		return errors.New("require --index and no positional arguments")
	}
	if *verifyLocator != "" {
		expected := 2
		if *overlay != "" {
			expected++
		}
		if fs.NFlag() != expected {
			return errors.New("verify with --index, --verify-locator-seal and optionally --create-overlay")
		}
		seal, err := parseDigest(*verifyLocator)
		if err != nil {
			return err
		}
		l, err := compact.OpenLocator(*file, seal)
		if err != nil {
			return err
		}
		var result *shadowResult
		if *overlay == "" {
			err = l.Verify(ctx)
		} else {
			result, err = createShadow(ctx, l, *overlay, true)
		}
		if err = errors.Join(err, l.Close()); err != nil {
			return err
		}
		return report(stdout, "locator", l.Info(), result)
	}
	var destination string
	for _, name := range []string{*shadow, *overlay, *locator} {
		if name != "" {
			if destination != "" {
				return errors.New("choose only one output for a verified snapshot")
			}
			destination = name
		}
	}
	if *verify != "" {
		expected := 2
		if destination != "" {
			expected++
		}
		if fs.NFlag() != expected {
			return errors.New("verify with --index, --verify-seal and at most one create option")
		}
		seal, err := parseDigest(*verify)
		if err != nil {
			return err
		}
		idx, err := compact.Open(*file, seal)
		if err != nil {
			return err
		}
		var result *shadowResult
		kind, info := "snapshot", idx.Info()
		switch {
		case destination == "":
			err = idx.Verify(ctx)
		case *locator != "":
			kind = "locator"
			info, err = compact.BuildLocator(ctx, destination, idx)
		default:
			result, err = createShadow(ctx, idx, destination, *overlay != "")
		}
		if err = errors.Join(err, idx.Close()); err != nil {
			return err
		}
		return report(stdout, kind, info, result)
	}
	if destination != "" {
		return errors.New("create options require an independent verification seal")
	}
	cfg := compact.Config{}
	switch *network {
	case "obtcmainnet":
		cfg.Params = &chaincfg.ObtcMainNetParams
	case "obtctestnet":
		cfg.Params = &chaincfg.ObtcTestNetParams
	case "obtcregtest":
		cfg.Params = &chaincfg.ObtcRegTestParams
	default:
		return errors.New("select an explicit OBTC network")
	}
	if *input == "" || *count < 0 || *height < 0 || *height > math.MaxInt32 || len(*tipHash) != 64 {
		return errors.New("missing or invalid --input, --rows, --height or --tip-hash")
	}
	tip, err := chainhash.NewHashFromStr(*tipHash)
	if err != nil {
		return err
	}
	want, err := parseDigest(*digest)
	if err != nil {
		return fmt.Errorf("input digest: %w", err)
	}
	cfg.Tip = compact.Tip{Height: int32(*height), Hash: *tip}
	cfg.InputRows = uint64(*count)
	if *root != "" {
		d, err := parseDigest(*root)
		if err != nil {
			return fmt.Errorf("expiry root: %w", err)
		}
		cfg.ExpectedRoot = &d
	}
	if *points != "" {
		d, err := parseDigest(*points)
		if err != nil {
			return fmt.Errorf("outpoint digest: %w", err)
		}
		cfg.ExpectedPointDigest = &d
	}
	build, kind := compact.Build, "snapshot"
	if *direct {
		build, kind = compact.BuildLocatorFromUTXO, "locator"
	}
	info, err := build(ctx, *file, cfg, records(*input, *count, want))
	if err != nil {
		return err
	}
	return report(stdout, kind, info, nil)
}

// report writes a single JSON result after all verification and close
// operations succeed.
func report(out io.Writer, kind string, info compact.Info, shadow *shadowResult) error {
	obj := map[string]any{
		"format":        kind,
		"network_magic": uint32(info.Network),
		"height":        info.Tip.Height,
		"tip_hash":      info.Tip.Hash.String(),
		"rows":          info.Rows,
		"point_pages":   info.Points,
		"expiry_pages":  info.Heights,
		"bytes":         info.Bytes,
		"root":          hex.EncodeToString(info.Root[:]),
		"seal":          hex.EncodeToString(info.Seal[:]),
		"point_digest":  hex.EncodeToString(info.PointDigest[:]),
		"height_digest": hex.EncodeToString(info.HeightDigest[:]),
	}
	if shadow != nil {
		obj["shadow"] = shadow
	}
	body, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	body = append(body, '\n')
	n, err := out.Write(body)
	if err == nil && n != len(body) {
		return io.ErrShortWrite
	}
	return err
}
