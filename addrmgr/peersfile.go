// Copyright (c) 2013-2016 The btcsuite developers
// Copyright (c) 2015-2018 The Decred developers
// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package addrmgr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/btcsuite/btcd/internal/pathutil"
	"github.com/btcsuite/btcd/wire"
)

type serializedKnownAddress struct {
	Addr        string
	Src         string
	Attempts    int
	TimeStamp   int64
	LastAttempt int64
	LastSuccess int64
	Services    wire.ServiceFlag
	SrcServices wire.ServiceFlag
	// no refcount or tried, that is available from context.
}

type serializedAddrManager struct {
	Version int
	// Use slices to detect excess entries rather than silently dropping
	// them on decode. []int keeps the key as a numeric JSON array.
	Key          []int
	Addresses    []*serializedKnownAddress
	NewBuckets   [][]string // string is NetAddressKey
	TriedBuckets [][]string
}

// snapshotPeers copies the data needed by the encoder. No address lock
// is held during file writes.
func (a *AddrManager) snapshotPeers() *serializedAddrManager {
	a.mtx.RLock()
	defer a.mtx.RUnlock()
	sam := &serializedAddrManager{
		Version:      a.version,
		Key:          make([]int, len(a.key)),
		Addresses:    make([]*serializedKnownAddress, 0, len(a.addrIndex)),
		NewBuckets:   make([][]string, len(a.addrNew)),
		TriedBuckets: make([][]string, len(a.addrTried)),
	}
	for i, b := range a.key {
		sam.Key[i] = int(b)
	}
	for k, v := range a.addrIndex {
		addr := &serializedKnownAddress{
			Addr:        k,
			TimeStamp:   v.na.Timestamp.Unix(),
			Src:         NetAddressKey(v.srcAddr),
			Attempts:    v.attempts,
			LastAttempt: v.lastattempt.Unix(),
			LastSuccess: v.lastsuccess.Unix(),
		}
		if a.version > 1 {
			addr.Services = v.na.Services
			addr.SrcServices = v.srcAddr.Services
		}
		sam.Addresses = append(sam.Addresses, addr)
	}
	for i, bucket := range a.addrNew {
		keys := make([]string, 0, len(bucket))
		for k := range bucket {
			keys = append(keys, k)
		}
		sam.NewBuckets[i] = keys
	}
	for i, bucket := range a.addrTried {
		keys := make([]string, 0, bucket.Len())
		for e := bucket.Front(); e != nil; e = e.Next() {
			ka := e.Value.(*KnownAddress)
			keys = append(keys, NetAddressKey(ka.na))
		}
		sam.TriedBuckets[i] = keys
	}
	return sam
}

func (a *AddrManager) savePeers() error {
	a.fileMu.Lock()
	defer a.fileMu.Unlock()
	if a.loadErr != nil {
		return fmt.Errorf("preserving unreadable peer file: %w", a.loadErr)
	}
	sam := a.snapshotPeers()
	return writePeerFile(a.peersFile, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(sam)
	})
}

// writePeerFile publishes a complete snapshot in one rename. A failed
// write, sync or close leaves the previous snapshot in place.
func writePeerFile(path string, encode func(io.Writer) error) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".peers-*.tmp")
	if err != nil {
		return err
	}
	temp := f.Name()
	err = encode(f)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = pathutil.ReplaceFile(temp, path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(temp))
	}
	return nil
}

// loadPeers replaces the live buckets only after validating the entire
// snapshot. If it cannot be loaded, keep the file for recovery and avoid
// replacing it with a partial cache on the next save.
func (a *AddrManager) loadPeers() error {
	a.fileMu.Lock()
	defer a.fileMu.Unlock()
	a.mtx.Lock()
	defer a.mtx.Unlock()

	a.loadErr = a.deserializePeers(a.peersFile)
	if a.loadErr != nil {
		return a.loadErr
	}
	log.Infof("Loaded %d addresses from file '%s'", a.numAddresses(), a.peersFile)
	return nil
}

// readPeerSnapshot owns the reader. Complete and close it before
// allowing the caller to publish a replacement address index.
func readPeerSnapshot(r io.ReadCloser) (*serializedAddrManager, error) {
	var sam serializedAddrManager
	dec := json.NewDecoder(r)
	err := dec.Decode(&sam)
	if err != nil {
		err = fmt.Errorf("read peer snapshot: %w", err)
	} else {
		switch trailing := dec.Decode(new(json.RawMessage)); trailing {
		case io.EOF:
		case nil:
			err = errors.New("unexpected data after peer snapshot")
		default:
			err = fmt.Errorf("read end of peer snapshot: %w", trailing)
		}
	}
	if closeErr := r.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close peer snapshot: %w", closeErr))
	}
	if err != nil {
		return nil, err
	}
	return &sam, nil
}

// deserializePeers is called with both fileMu and mtx held.
func (a *AddrManager) deserializePeers(filePath string) error {
	info, err := os.Lstat(filePath)
	if os.IsNotExist(err) {
		// Windows can report a missing file even when an ancestor
		// is a regular file. Only accept an absent snapshot below a
		// directory, allowing as-yet uncreated subdirectories.
		dir := filepath.Dir(filePath)
		for {
			parent, err := os.Lstat(dir)
			if os.IsNotExist(err) && filepath.Dir(dir) != dir {
				dir = filepath.Dir(dir)
				continue
			}
			if err == nil && parent.Mode()&os.ModeSymlink != 0 {
				parent, err = os.Stat(dir)
			}
			if err != nil {
				return err
			}
			if !parent.IsDir() {
				return fmt.Errorf("expected a peer directory at %q", dir)
			}
			return nil
		}
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular peer file at %q", filePath)
	}
	r, err := os.Open(filePath)
	if err != nil {
		return err
	}
	sam, err := readPeerSnapshot(r)
	if err != nil {
		return err
	}
	if sam.Version < 1 || sam.Version > serialisationVersion {
		return fmt.Errorf("unknown address manager version %d", sam.Version)
	}
	if len(sam.Key) != len(a.key) || len(sam.NewBuckets) > newBucketCount ||
		len(sam.TriedBuckets) > triedBucketCount {
		return fmt.Errorf("invalid peer snapshot dimensions")
	}

	// Only literal addresses are written to disk. Do not resolve host
	// names while reloading, even when the running node has a resolver.
	var next AddrManager
	next.initBuckets()
	if err := next.restorePeers(sam); err != nil {
		return err
	}
	a.key = next.key
	a.addrIndex = next.addrIndex
	a.addrNew, a.addrTried = next.addrNew, next.addrTried
	a.nNew, a.nTried = next.nNew, next.nTried
	return nil
}

// restorePeers builds a private address index from an on-disk snapshot.
func (a *AddrManager) restorePeers(sam *serializedAddrManager) error {
	for i, b := range sam.Key {
		if b < 0 || b > 255 {
			return fmt.Errorf("invalid peer bucket key")
		}
		a.key[i] = byte(b)
	}
	for i, v := range sam.Addresses {
		if v == nil || v.Attempts < 0 {
			return fmt.Errorf("invalid address record %d", i)
		}
		services, srcServices := v.Services, v.SrcServices
		if sam.Version == 1 {
			// The first version did not store service flags.
			services, srcServices = wire.SFNodeNetwork, wire.SFNodeNetwork
		}
		na, err := a.DeserializeNetAddress(v.Addr, services)
		if err != nil {
			return fmt.Errorf("read address %d: %w", i, err)
		}
		src, err := a.DeserializeNetAddress(v.Src, srcServices)
		if err != nil {
			return fmt.Errorf("read address source %d: %w", i, err)
		}
		key := NetAddressKey(na)
		if _, ok := a.addrIndex[key]; ok {
			return fmt.Errorf("duplicate address record %d", i)
		}
		na.Timestamp = time.Unix(v.TimeStamp, 0)
		a.addrIndex[key] = &KnownAddress{
			na:          na,
			srcAddr:     src,
			attempts:    v.Attempts,
			lastattempt: time.Unix(v.LastAttempt, 0),
			lastsuccess: time.Unix(v.LastSuccess, 0),
		}
	}

	for i, bucket := range sam.NewBuckets {
		// Older versions allowed one more entry than the stated limit.
		if len(bucket) > newBucketSize+1 {
			return fmt.Errorf("oversized new bucket %d", i)
		}
		for _, key := range bucket {
			ka := a.addrIndex[key]
			if ka == nil || ka.refs >= newBucketsPerAddress || a.addrNew[i][key] != nil {
				return fmt.Errorf("invalid reference in new bucket %d", i)
			}
			if ka.refs == 0 {
				a.nNew++
			}
			ka.refs++
			a.addrNew[i][key] = ka
		}
	}
	for i, bucket := range sam.TriedBuckets {
		if len(bucket) > triedBucketSize {
			return fmt.Errorf("oversized tried bucket %d", i)
		}
		for _, key := range bucket {
			ka := a.addrIndex[key]
			if ka == nil || ka.tried || ka.refs != 0 {
				return fmt.Errorf("invalid reference in tried bucket %d", i)
			}
			ka.tried = true
			a.nTried++
			a.addrTried[i].PushBack(ka)
		}
	}
	if a.numAddresses() != len(a.addrIndex) {
		return fmt.Errorf("peer snapshot has unreferenced addresses")
	}
	// Normalize legacy buckets only after all reference counts are known.
	for i, bucket := range a.addrNew {
		if len(bucket) > newBucketSize {
			a.expireNew(i)
		}
	}
	return nil
}
