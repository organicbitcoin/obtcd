// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package treap

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOneSidedEmptyRange(t *testing.T) {
	m, im := NewMutable(), NewImmutable()
	for _, key := range []byte{2, 4, 6} {
		m.Put([]byte{key}, nil)
		im = im.Put([]byte{key}, nil)
	}
	for name, newIter := range map[string]func([]byte, []byte) *Iterator{"mutable": m.Iterator, "immutable": im.Iterator} {
		t.Run(name, func(t *testing.T) {
			for _, it := range []*Iterator{newIter(nil, []byte{2}), newIter([]byte{7}, nil)} {
				require.False(t, it.First())
				require.False(t, it.Last())
				require.False(t, it.Valid())
				require.Nil(t, it.Key())
				require.Nil(t, it.Value())
			}
		})
	}
}

func TestExplicitPositionAfterUpdate(t *testing.T) {
	for _, op := range []string{"first", "last", "seek", "delete all"} {
		t.Run(op, func(t *testing.T) {
			m := NewMutable()
			for i := byte(1); i <= 5; i++ {
				m.Put([]byte{i}, nil)
			}
			it := m.Iterator(nil, nil)
			require.True(t, it.Seek([]byte{3}))
			m.Delete([]byte{3})
			it.ForceReseek()
			switch op {
			case "first":
				require.True(t, it.First())
				require.True(t, it.Next())
				require.Equal(t, []byte{2}, it.Key())
			case "last":
				require.True(t, it.Last())
				require.True(t, it.Prev())
				require.Equal(t, []byte{4}, it.Key())
			case "seek":
				require.True(t, it.Seek([]byte{4}))
				require.True(t, it.Next())
				require.Equal(t, []byte{5}, it.Key())
			case "delete all":
				for i := byte(1); i <= 5; i++ {
					m.Delete([]byte{i})
				}
				it.ForceReseek()
				require.False(t, it.First())
				require.False(t, it.Valid())
				require.False(t, it.Last())
				require.Nil(t, it.Key())
			}
		})
	}
}
