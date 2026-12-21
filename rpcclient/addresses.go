// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"reflect"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
)

// checkAddress includes typed nil pointers carried in the Address
// interface. Applications can pass other Address implementations by value.
func checkAddress(addr btcutil.Address) error {
	v := reflect.ValueOf(addr)
	if !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
		return fmt.Errorf("%w: missing address", ErrInvalidParam)
	}
	return nil
}

// Keep each method's existing choice between String (which can carry a
// public key) and EncodeAddress. A collision would otherwise silently
// pick one amount according to Go's map iteration order.
func outputAmounts(amounts map[btcutil.Address]btcutil.Amount,
	format func(btcutil.Address) string) (map[string]float64, error) {

	outputs := make(map[string]float64, len(amounts))
	for addr, amount := range amounts {
		if err := checkAddress(addr); err != nil {
			return nil, err
		}
		dest := format(addr)
		if _, ok := outputs[dest]; ok {
			return nil, fmt.Errorf("%w: duplicate output destination", ErrInvalidParam)
		}
		outputs[dest] = amount.ToBTC()
	}
	return outputs, nil
}

// addressStrings preserves input order and encodes an empty list as [].
func addressStrings(addresses []btcutil.Address, format func(btcutil.Address) string) ([]string, error) {
	out := make([]string, len(addresses))
	for i, addr := range addresses {
		if err := checkAddress(addr); err != nil {
			return nil, fmt.Errorf("address %d: %w", i, err)
		}
		out[i] = format(addr)
	}
	return out, nil
}

// DecodeAddress recognizes Bech32 prefixes of other registered networks
// too. A wallet must return an address usable on the client's own chain.
func decodeWalletAddress(encoded string, network *chaincfg.Params) (btcutil.Address, error) {
	addr, err := btcutil.DecodeAddress(encoded, network)
	if err != nil {
		return nil, err
	}
	if !addr.IsForNet(network) {
		return nil, fmt.Errorf("wallet address is not for %s", network.Name)
	}
	return addr, nil
}

func receiveAddress(future chan *Response, network *chaincfg.Params) (btcutil.Address, error) {
	encoded, err := receiveJSON[string](future)
	if err != nil {
		return nil, err
	}
	return decodeWalletAddress(encoded, network)
}
