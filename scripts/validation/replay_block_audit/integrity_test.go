// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"hash/crc32"
	"testing"
)

func TestCheckpointLiveDataIntegrity(t *testing.T) {
	cfg, valid, _ := checkpointAtOne(t)
	b, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	// Values, scripts and coinbase flags are used by the replay model
	// but are not part of the expiry-key set.
	for k, v := range map[string]any{"value": 49, "pk_script": "52", "is_coinbase": false} {
		t.Run(k, func(t *testing.T) {
			doc, row := firstLiveRow(t, b)
			row[k] = v
			putState(t, cfg, doc)
			rejectState(t, cfg)
		})
	}
}

func TestLegacyCheckpointStillResumes(t *testing.T) {
	cfg, valid, _ := checkpointAtOne(t)
	b, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := firstLiveRow(t, b)
	if _, ok := doc["live_utxos_crc32c"]; !ok {
		t.Error("new checkpoint lacks the row checksum")
	}
	delete(doc, "live_utxos_crc32c")
	putState(t, cfg, doc)
	if r, err := executeAudit(cfg); err != nil || r.Summary.AuditedBlocks != 2 || r.Summary.IssueCount != 0 {
		t.Fatalf("legacy checkpoint failed: %+v %v", r, err)
	}
}

func TestCheckpointChecksumEncoding(t *testing.T) {
	// Pin the on-disk contract separately from the struct's field order.
	const line = `{"hash":"0000000000000000000000000000000000000000000000000000000000000001","index":1,"value":42,"pk_script":"51","block_height":7,"is_coinbase":false}` + "\n"
	var row checkpointUTXO
	if err := json.Unmarshal([]byte(line), &row); err != nil {
		t.Fatal(err)
	}
	for i, rows := range [][]checkpointUTXO{nil, {row}, {row, row}} {
		data := []string{"", line, line + line}[i]
		want := crc32.Checksum([]byte(data), crc32.MakeTable(crc32.Castagnoli))
		got, err := liveChecksum(rows)
		if got != want || err != nil {
			t.Errorf("%d rows: got %d,%v want %d", i, got, err, want)
		}
	}
}
