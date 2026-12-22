// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package wire

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMessageEncodingBeforeWrite(t *testing.T) {
	for name, msg := range map[string]Message{
		"compact command": &fakeMessage{command: CmdPing, forceEncodeErr: true},
		"text command":    &fakeMessage{command: CmdVerAck, forceEncodeErr: true},
		"command size":    &fakeMessage{command: strings.Repeat("x", CommandSize+1)},
		"payload size":    &fakeMessage{command: CmdPing, payload: []byte{1, 2}, forceLenErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			var dst bytes.Buffer
			n, err := WriteMessageN(&dst, msg, ProtocolVersion, MainNet)
			require.ErrorAs(t, err, new(*MessageError))
			require.Zero(t, n)
			require.Zero(t, dst.Len())
			n, err = WriteV2MessageN(&dst, msg, ProtocolVersion, BaseEncoding)
			require.ErrorAs(t, err, new(*MessageError))
			require.Zero(t, n)
			require.Zero(t, dst.Len())
		})
	}
}

// interruptedMessageWriter returns a short write on one selected call.
// Some writers return the last bytes alongside an error. Verify that
// callers account for those bytes and never continue after an error.
type interruptedMessageWriter struct {
	calls, stopOn, keep int
	failure             error
	data                bytes.Buffer
}

func (w *interruptedMessageWriter) Write(data []byte) (int, error) {
	w.calls++
	if w.calls == w.stopOn {
		n, err := w.data.Write(data[:min(len(data), w.keep)])
		if err != nil {
			return n, err
		}
		return n, w.failure
	}
	return w.data.Write(data)
}

func TestMessageWriteProgress(t *testing.T) {
	fail := errors.New("output closed")
	for _, tc := range []struct {
		name    string
		v2      bool
		header  int
		command string
	}{
		{"v1", false, MessageHeaderSize, CmdPing},
		{"v2 compact", true, 1, CmdPing},
		{"v2 text", true, 1 + CommandSize, strings.Repeat("x", CommandSize)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := &fakeMessage{command: tc.command, payload: []byte{1, 2, 3, 4}}
			write := func(w io.Writer) (int, error) {
				if tc.v2 {
					return WriteV2MessageN(w, msg, ProtocolVersion, BaseEncoding)
				}
				return WriteMessageN(w, msg, ProtocolVersion, MainNet)
			}
			var full bytes.Buffer
			n, err := write(&full)
			require.NoError(t, err)
			require.Equal(t, tc.header+len(msg.payload), n)
			require.Equal(t, n, full.Len())
			if tc.v2 && tc.header > 1 {
				require.Equal(t, "\x00"+tc.command, full.String()[:tc.header])
			}
			for _, step := range []struct {
				name               string
				call, limit, want  int
				failure, errorWant error
			}{
				{"header error", 1, 1, 1, fail, fail},
				{"short header", 1, tc.header - 1, tc.header - 1, nil, io.ErrShortWrite},
				{"payload error", 2, 2, tc.header + 2, fail, fail},
				{"short payload", 2, 2, tc.header + 2, nil, io.ErrShortWrite},
				{"final bytes and error", 2, 4, tc.header + 4, fail, fail},
			} {
				t.Run(step.name, func(t *testing.T) {
					w := &interruptedMessageWriter{stopOn: step.call, keep: step.limit, failure: step.failure}
					got, err := write(w)
					require.ErrorIs(t, err, step.errorWant)
					require.Equal(t, step.call, w.calls)
					require.Equal(t, step.want, got)
					require.Equal(t, full.String()[:got], w.data.String())
				})
			}
		})
	}
}

func TestV2MessageForms(t *testing.T) {
	for _, tc := range []struct {
		msg     Message
		want    []byte
		payload int
	}{
		{NewMsgPing(7), []byte{18, 7, 0, 0, 0, 0, 0, 0, 0}, 8},
		{NewMsgVerAck(), []byte("\x00verack\x00\x00\x00\x00\x00\x00"), 0},
		{NewMsgMemPool(), []byte{15}, 0},
	} {
		t.Run(tc.msg.Command(), func(t *testing.T) {
			var buf bytes.Buffer
			n, err := WriteV2MessageN(&buf, tc.msg, ProtocolVersion, BaseEncoding)
			require.NoError(t, err)
			require.Equal(t, len(tc.want), n)
			require.Equal(t, tc.want, buf.Bytes())
			msg, data, err := ReadV2MessageN(buf.Bytes(), ProtocolVersion, BaseEncoding)
			require.NoError(t, err)
			require.Equal(t, tc.msg, msg)
			require.Equal(t, tc.want[len(tc.want)-tc.payload:], data)
		})
	}
}

func TestSplitMessageStream(t *testing.T) {
	// The transport already consumed the network and command. A split
	// read must have the same accounting as one uninterrupted read.
	const prefix = 4 + CommandSize
	for _, msg := range []Message{NewMsgVerAck(), NewMsgPing(7), NewMsgVersion(&NetAddress{}, &NetAddress{}, 1, 12)} {
		t.Run(msg.Command(), func(t *testing.T) {
			var buf bytes.Buffer
			require.NoError(t, WriteMessage(&buf, msg, ProtocolVersion, MainNet))
			data := buf.Bytes()
			for end := prefix; end <= len(data); end++ {
				n, want, raw, wantErr := ReadMessageN(bytes.NewReader(data[:end]), ProtocolVersion, MainNet)
				require.Equal(t, end, n)
				got, decoded, payload, err := ReadPartialMessageWithEncodingN(
					bytes.NewReader(data[prefix:end]), ProtocolVersion, MainNet, BaseEncoding, data[:prefix],
				)
				require.Equal(t, n, got, "position %d", end)
				require.ErrorIs(t, err, wantErr, "position %d", end)
				require.Equal(t, want, decoded)
				require.Equal(t, raw, payload)
			}

			// Reading a complete message leaves the next header available.
			require.NoError(t, WriteMessage(&buf, NewMsgPong(9), ProtocolVersion, MainNet))
			stream := bytes.NewReader(buf.Bytes()[prefix:])
			n, decoded, _, err := ReadPartialMessageWithEncodingN(stream, ProtocolVersion, MainNet, BaseEncoding, data[:prefix])
			require.NoError(t, err)
			require.Equal(t, len(data), n)
			require.Equal(t, msg.Command(), decoded.Command())
			next, _, err := ReadMessage(stream, ProtocolVersion, MainNet)
			require.NoError(t, err)
			require.Equal(t, NewMsgPong(9), next)
			require.Zero(t, stream.Len())
		})
	}
}

func TestSplitMessagePrefix(t *testing.T) {
	const prefix = 4 + CommandSize
	for _, size := range []int{0, prefix - 1, prefix + 1, MessageHeaderSize} {
		// A caller handing off the wrong prefix cannot establish where to
		// resume. Leave the remaining stream untouched.
		rest := bytes.NewReader(make([]byte, MessageHeaderSize-prefix))
		n, decoded, payload, err := ReadPartialMessageWithEncodingN(rest, ProtocolVersion, MainNet, BaseEncoding, make([]byte, size))
		require.Error(t, err, "size %d", size)
		require.Zero(t, n)
		require.Nil(t, decoded)
		require.Nil(t, payload)
		require.Equal(t, MessageHeaderSize-prefix, rest.Len())
	}
}
