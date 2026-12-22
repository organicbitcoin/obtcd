// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package peer

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestAnnouncedBlockOwnership(t *testing.T) {
	for _, path := range []string{"input", "output", "clear", "zero"} {
		t.Run(path, func(t *testing.T) {
			p := &Peer{}
			require.Nil(t, p.LastAnnouncedBlock())
			if path == "zero" {
				p.UpdateLastAnnouncedBlock(&chainhash.Hash{})
				require.Equal(t, &chainhash.Hash{}, p.LastAnnouncedBlock())
				return
			}
			batch := make([]wire.InvVect, wire.MaxInvPerMsg)
			last := &batch[len(batch)-1].Hash
			last[0] = 9
			want := *last
			p.UpdateLastAnnouncedBlock(last)
			switch path {
			case "input":
				last[0] = 1
			case "output":
				p.LastAnnouncedBlock()[0] = 2
			case "clear":
				saved := p.LastAnnouncedBlock()
				p.UpdateLastAnnouncedBlock(nil)
				require.Nil(t, p.LastAnnouncedBlock())
				require.Equal(t, &want, saved)
				return
			}
			require.Equal(t, &want, p.LastAnnouncedBlock())
		})
	}
}
