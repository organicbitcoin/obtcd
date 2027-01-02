// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"slices"
)

const (
	intentMagic    = "OBTCEDT1"
	maxIntentEdits = 1 << 20
	editSize       = 1 + rowSize
)

type intentHeader struct {
	Magic    [8]byte
	Previous Revision
	Result   Revision
	Count    uint32
}

// ApplyRecorded works like Apply but writes a checked redo intent to a new
// independent file before allowing the database transaction to commit.
// An intent may survive a failed commit. It describes the requested result,
// never proof of a commit or authorization to switch branches. Retain the
// validated block and protect the record independently of the shadow DB.
func (s *Shadow) ApplyRecorded(ctx context.Context, previous Revision, next Tip, edits []Edit,
	wantRoot [32]byte, path string) (Revision, error) {

	if path == "" || len(edits) > maxIntentEdits {
		return Revision{}, errors.New("missing compact intent path or too many edits")
	}
	return s.apply(ctx, previous, next, edits, wantRoot, applyOptions{intent: path})
}

// writeIntent publishes one exact, independently readable transition before
// the database commit.
func writeIntent(ctx context.Context, path string, previous Revision, step Step) error {
	header := intentHeader{
		Magic: [8]byte([]byte(intentMagic)), Previous: previous,
		Result: step.Result, Count: uint32(len(step.Edits)),
	}
	return writeNew(ctx, path, func(f *os.File) error {
		var data bytes.Buffer
		data.Grow(binary.Size(header) + len(step.Edits)*editSize)
		if err := binary.Write(&data, binary.BigEndian, header); err != nil {
			return err
		}
		for _, edit := range step.Edits {
			if edit.Remove {
				data.WriteByte(1)
			} else {
				data.WriteByte(0)
			}
			b := canonical(edit.Row)
			data.Write(b[:])
		}
		sum := sha256.Sum256(data.Bytes())
		if _, err := f.Write(data.Bytes()); err != nil {
			return err
		}
		_, err := f.Write(sum[:])
		return err
	}, func(tmp string) error {
		read, err := ReadIntent(tmp, previous)
		if err != nil {
			return err
		}
		if read.Result != step.Result || !slices.Equal(read.Edits, step.Edits) {
			return errors.New("compact intent did not round-trip")
		}
		return nil
	})
}

// ReadIntent checks framing, the checksum and the exact preceding revision.
// A checksum detects accidental damage. The caller must separately establish
// the provenance and desired end of a history before passing it to recovery.
func ReadIntent(path string, previous Revision) (step Step, err error) {
	f, err := os.Open(path)
	if err != nil {
		return Step{}, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	st, err := f.Stat()
	if err != nil {
		return Step{}, err
	}
	var header intentHeader
	overhead := int64(binary.Size(header) + sha256.Size)
	n := st.Size() - overhead
	if !st.Mode().IsRegular() || n < 0 || n%editSize != 0 || n > maxIntentEdits*editSize {
		return Step{}, errors.New("invalid compact intent length")
	}
	data, err := io.ReadAll(io.LimitReader(f, st.Size()+1))
	if err != nil {
		return Step{}, err
	}
	if int64(len(data)) != st.Size() {
		return Step{}, errors.New("compact intent size changed")
	}
	body := data[:len(data)-sha256.Size]
	if sha256.Sum256(body) != [32]byte(data[len(body):]) {
		return Step{}, errors.New("compact intent checksum mismatch")
	}
	k, err := binary.Decode(body, binary.BigEndian, &header)
	if err != nil || string(header.Magic[:]) != intentMagic || header.Previous != previous ||
		header.Count != uint32(n/editSize) {
		return Step{}, errors.New("invalid or out-of-order compact intent")
	}
	step = Step{Result: header.Result, Edits: make([]Edit, header.Count)}
	for i := range step.Edits {
		if body[k] > 1 {
			return Step{}, errors.New("invalid compact intent operation")
		}
		step.Edits[i] = Edit{Remove: body[k] == 1, Row: unpackRow(body[k+1 : k+editSize])}
		k += editSize
	}
	return step, nil
}
