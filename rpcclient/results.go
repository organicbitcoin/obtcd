// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// receiveJSON is for methods whose successful result cannot be null.
// Nullable results (for example gettxout) and commands with no result
// retain their own handling. Never expose a partially decoded value.
func receiveJSON[T any](future chan *Response, required ...string) (T, error) {
	var zero T
	data, err := ReceiveFuture(future)
	if err != nil {
		return zero, err
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return zero, errors.New("unexpected null RPC result")
	}
	// Only inspect field presence for small objects with required fields
	// whose zero values have a meaning, such as a height of zero.
	if len(required) != 0 {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			return zero, err
		}
		for _, name := range required {
			v := fields[name]
			if len(v) == 0 || bytes.Equal(v, []byte("null")) {
				return zero, fmt.Errorf("missing RPC result field %q", name)
			}
		}
	}
	var result T
	if err := json.Unmarshal(data, &result); err != nil {
		return zero, err
	}
	return result, nil
}
