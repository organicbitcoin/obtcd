// Copyright (c) 2019 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"bytes"
	"fmt"
	"testing"
)

// TestScriptTokenizer ensures a wide variety of behavior provided by the script
// tokenizer performs as expected.
func TestScriptTokenizer(t *testing.T) {
	type expectedResult struct {
		op    byte   // expected parsed opcode
		data  []byte // expected parsed data
		index int32  // expected index into raw script after parsing token
	}

	type tokenizerTest struct {
		name     string           // test description
		script   []byte           // the script to tokenize
		expected []expectedResult // the expected info after parsing each token
		finalIdx int32            // the expected final byte index
		err      error            // expected error
	}

	// Add both positive and negative tests for OP_DATA_1 through OP_DATA_75.
	const numTestsHint = 184
	tests := make([]tokenizerTest, 0, numTestsHint)
	tests = append(tests, tokenizerTest{name: "empty"})
	for op := byte(OP_DATA_1); op <= OP_DATA_75; op++ {
		data := bytes.Repeat([]byte{0x01}, int(op))
		tests = append(tests, tokenizerTest{
			name:     fmt.Sprintf("OP_DATA_%d", op),
			script:   append([]byte{op}, data...),
			expected: []expectedResult{{op, data, 1 + int32(op)}},
			finalIdx: 1 + int32(op),
			err:      nil,
		})

		// Create test that provides one less byte than the data push requires.
		tests = append(tests, tokenizerTest{
			name:     fmt.Sprintf("short OP_DATA_%d", op),
			script:   append([]byte{op}, data[1:]...),
			expected: nil,
			finalIdx: 0,
			err:      scriptError(ErrMalformedPush, ""),
		})
	}

	// Add both positive and negative tests for OP_PUSHDATA{1,2,4}.
	data := bytes.Repeat([]byte{0x01}, 76)
	tests = append(tests, []tokenizerTest{{
		name:     "OP_PUSHDATA1",
		script:   append([]byte{OP_PUSHDATA1, 76}, data...),
		expected: []expectedResult{{OP_PUSHDATA1, data, 2 + int32(len(data))}},
		finalIdx: 2 + int32(len(data)),
		err:      nil,
	}, {
		name:     "OP_PUSHDATA1 no data length",
		script:   []byte{OP_PUSHDATA1},
		expected: nil,
		finalIdx: 0,
		err:      scriptError(ErrMalformedPush, ""),
	}, {
		name:     "OP_PUSHDATA1 short data by 1 byte",
		script:   append([]byte{OP_PUSHDATA1, 76}, data[:75]...),
		expected: nil,
		finalIdx: 0,
		err:      scriptError(ErrMalformedPush, ""),
	}, {
		name:     "OP_PUSHDATA2",
		script:   append([]byte{OP_PUSHDATA2, 76, 0}, data...),
		expected: []expectedResult{{OP_PUSHDATA2, data, 3 + int32(len(data))}},
		finalIdx: 3 + int32(len(data)),
		err:      nil,
	}, {
		name:     "OP_PUSHDATA2 no data length",
		script:   []byte{OP_PUSHDATA2},
		expected: nil,
		finalIdx: 0,
		err:      scriptError(ErrMalformedPush, ""),
	}, {
		name:     "OP_PUSHDATA2 short data by 1 byte",
		script:   append([]byte{OP_PUSHDATA2, 76, 0}, data[:75]...),
		expected: nil,
		finalIdx: 0,
		err:      scriptError(ErrMalformedPush, ""),
	}, {
		name:     "OP_PUSHDATA4",
		script:   append([]byte{OP_PUSHDATA4, 76, 0, 0, 0}, data...),
		expected: []expectedResult{{OP_PUSHDATA4, data, 5 + int32(len(data))}},
		finalIdx: 5 + int32(len(data)),
		err:      nil,
	}, {
		name:     "OP_PUSHDATA4 no data length",
		script:   []byte{OP_PUSHDATA4},
		expected: nil,
		finalIdx: 0,
		err:      scriptError(ErrMalformedPush, ""),
	}, {
		name:     "OP_PUSHDATA4 short data by 1 byte",
		script:   append([]byte{OP_PUSHDATA4, 76, 0, 0, 0}, data[:75]...),
		expected: nil,
		finalIdx: 0,
		err:      scriptError(ErrMalformedPush, ""),
	}}...)

	// Add tests for OP_0, and OP_1 through OP_16 (small integers/true/false).
	opcodes := []byte{OP_0}
	for op := byte(OP_1); op <= OP_16; op++ {
		opcodes = append(opcodes, op)
	}
	for _, op := range opcodes {
		tests = append(tests, tokenizerTest{
			name:     opcodeArray[op].name,
			script:   []byte{op},
			expected: []expectedResult{{op, nil, 1}},
			finalIdx: 1,
			err:      nil,
		})
	}

	// Construct the exact bytes independently of the short-form parser.
	// In the overlap cases, the first opcode after the data is consumed
	// as the final byte of a twenty-byte push.
	hashPush := func(n int, verify bool) []byte {
		script := []byte{OP_HASH160, OP_DATA_20}
		if verify {
			script = []byte{OP_DUP, OP_HASH160, OP_DATA_20}
		}
		script = append(script, data[:n]...)
		if verify {
			return append(script, OP_EQUALVERIFY, OP_CHECKSIG)
		}
		return append(script, OP_EQUAL)
	}
	tests = append(tests, []tokenizerTest{{
		name:   "pay-to-pubkey-hash",
		script: hashPush(20, true),
		expected: []expectedResult{
			{OP_DUP, nil, 1}, {OP_HASH160, nil, 2},
			{OP_DATA_20, data[:20], 23},
			{OP_EQUALVERIFY, nil, 24}, {OP_CHECKSIG, nil, 25},
		},
		finalIdx: 25,
		err:      nil,
	}, {
		name:   "almost pay-to-pubkey-hash (short data)",
		script: hashPush(17, true),
		expected: []expectedResult{
			{OP_DUP, nil, 1}, {OP_HASH160, nil, 2},
		},
		finalIdx: 2,
		err:      scriptError(ErrMalformedPush, ""),
	}, {
		name:   "almost pay-to-pubkey-hash (overlapped data)",
		script: hashPush(19, true),
		expected: []expectedResult{
			{OP_DUP, nil, 1}, {OP_HASH160, nil, 2},
			{OP_DATA_20, append(bytes.Clone(data[:19]), OP_EQUALVERIFY), 23},
			{OP_CHECKSIG, nil, 24},
		},
		finalIdx: 24,
		err:      nil,
	}, {
		name:   "pay-to-script-hash",
		script: hashPush(20, false),
		expected: []expectedResult{
			{OP_HASH160, nil, 1},
			{OP_DATA_20, data[:20], 22},
			{OP_EQUAL, nil, 23},
		},
		finalIdx: 23,
		err:      nil,
	}, {
		name:   "almost pay-to-script-hash (short data)",
		script: hashPush(18, false),
		expected: []expectedResult{
			{OP_HASH160, nil, 1},
		},
		finalIdx: 1,
		err:      scriptError(ErrMalformedPush, ""),
	}, {
		name:   "almost pay-to-script-hash (overlapped data)",
		script: hashPush(19, false),
		expected: []expectedResult{
			{OP_HASH160, nil, 1},
			{OP_DATA_20, append(bytes.Clone(data[:19]), OP_EQUAL), 22},
		},
		finalIdx: 22,
		err:      nil,
	}}...)

	const scriptVersion = 0
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tokenizer := MakeScriptTokenizer(scriptVersion, test.script)
			if tokenizer.OpcodePosition() != -1 || !bytes.Equal(tokenizer.Script(), test.script) {
				t.Fatal("wrong tokenizer starting state")
			}
			var opcodeNum int
			for tokenizer.Next() {
				// Ensure Next never returns true when there is an error set.
				if err := tokenizer.Err(); err != nil {
					t.Fatalf("%q: Next returned true when tokenizer has err: %v",
						test.name, err)
				}

				// Ensure the test data expects a token to be parsed.
				op := tokenizer.Opcode()
				data := tokenizer.Data()
				if opcodeNum >= len(test.expected) {
					t.Fatalf("%q: unexpected token '%d' (data: '%x')", test.name,
						op, data)
				}
				expected := &test.expected[opcodeNum]

				// Ensure the opcode and data are the expected values.
				if op != expected.op {
					t.Fatalf("%q: unexpected opcode -- got %v, want %v", test.name,
						op, expected.op)
				}
				if !bytes.Equal(data, expected.data) {
					t.Fatalf("%q: unexpected data -- got %x, want %x", test.name,
						data, expected.data)
				}

				tokenizerIdx := tokenizer.ByteIndex()
				if tokenizerIdx != expected.index {
					t.Fatalf("%q: unexpected byte index -- got %d, want %d",
						test.name, tokenizerIdx, expected.index)
				}

				if tokenizer.OpcodePosition() != int32(opcodeNum) {
					t.Fatalf("position %d, want %d", tokenizer.OpcodePosition(), opcodeNum)
				}
				opcodeNum++
			}

			if opcodeNum != len(test.expected) {
				t.Fatalf("got %d tokens, want %d", opcodeNum, len(test.expected))
			}
			// Ensure the tokenizer claims it is done.  This should be the case
			// regardless of whether or not there was a parse error.
			if !tokenizer.Done() {
				t.Fatalf("%q: tokenizer claims it is not done", test.name)
			}

			// Ensure the error is as expected.
			if test.err == nil && tokenizer.Err() != nil {
				t.Fatalf("%q: unexpected tokenizer err -- got %v, want nil",
					test.name, tokenizer.Err())
			} else if test.err != nil {
				if !IsErrorCode(tokenizer.Err(), test.err.(Error).ErrorCode) {
					t.Fatalf("%q: unexpected tokenizer err -- got %v, want %v",
						test.name, tokenizer.Err(), test.err.(Error).ErrorCode)
				}
			}

			// Ensure the final index is the expected value.
			tokenizerIdx := tokenizer.ByteIndex()
			if tokenizerIdx != test.finalIdx {
				t.Fatalf("%q: unexpected final byte index -- got %d, want %d",
					test.name, tokenizerIdx, test.finalIdx)
			}
			pos := tokenizer.OpcodePosition()
			if tokenizer.Next() || !tokenizer.Done() || tokenizer.OpcodePosition() != pos || tokenizer.ByteIndex() != test.finalIdx {
				t.Fatal("tokenizer advanced after completion")
			}
		})
	}
}

// TestScriptTokenizerUnsupportedVersion ensures the tokenizer fails immediately
// with an unsupported script version.
func TestScriptTokenizerUnsupportedVersion(t *testing.T) {
	const scriptVersion = 65535
	tokenizer := MakeScriptTokenizer(scriptVersion, nil)
	if !IsErrorCode(tokenizer.Err(), ErrUnsupportedScriptVersion) {
		t.Fatalf("script tokenizer did not error with unsupported version")
	}
}
