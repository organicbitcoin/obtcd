package btcjson

import (
	"encoding/json"
	"fmt"
	"net/url"
)

// GetZmqNotificationResult models the data returned from the getzmqnotifications command.
type GetZmqNotificationResult []struct {
	Type          string   // Type of notification
	Address       *url.URL // Address of the publisher
	HighWaterMark int      // Outbound message high water mark
}

type zmqNotification struct {
	Address       string `json:"address"`
	HighWaterMark int    `json:"hwm"`
	Type          string `json:"type"`
}

// MarshalJSON preserves the RPC's address string for both values and
// pointers. An explicit empty list must stay distinct from null.
func (z GetZmqNotificationResult) MarshalJSON() ([]byte, error) {
	if z == nil {
		return []byte("null"), nil
	}
	entries := make([]zmqNotification, len(z))
	for i, n := range z {
		if n.Address == nil || n.Address.Scheme == "" || n.Type == "" || n.HighWaterMark < 0 {
			return nil, fmt.Errorf("invalid ZMQ notification at index %d", i)
		}
		entries[i] = zmqNotification{Address: n.Address.String(), Type: n.Type, HighWaterMark: n.HighWaterMark}
	}
	return json.Marshal(entries)
}

// UnmarshalJSON publishes the complete list only after validating each URL.
func (z *GetZmqNotificationResult) UnmarshalJSON(data []byte) error {
	var entries []zmqNotification
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}
	if entries == nil {
		*z = nil
		return nil
	}
	notifications := make(GetZmqNotificationResult, len(entries))
	for i, entry := range entries {
		address, err := url.Parse(entry.Address)
		if err != nil {
			return fmt.Errorf("ZMQ notification %d: %w", i, err)
		}
		if address.Scheme == "" || entry.Type == "" || entry.HighWaterMark < 0 {
			return fmt.Errorf("invalid ZMQ notification at index %d", i)
		}
		notifications[i].Address = address
		notifications[i].Type = entry.Type
		notifications[i].HighWaterMark = entry.HighWaterMark
	}
	*z = notifications
	return nil
}
