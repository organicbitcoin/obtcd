// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package connmgr

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConfigDefaultsStayLocal(t *testing.T) {
	for _, duration := range []time.Duration{-time.Second, 0, time.Minute} {
		t.Run(duration.String(), func(t *testing.T) {
			cfg := Config{Dial: mockDialer, RetryDuration: duration}
			cm, err := New(&cfg)
			require.NoError(t, err)
			defer cm.Stop()
			require.Equal(t, duration, cfg.RetryDuration)
			require.Zero(t, cfg.TargetOutbound)

			expected := duration
			if expected <= 0 {
				expected = defaultRetryDuration
			}
			require.Equal(t, expected, cm.cfg.RetryDuration)
			require.Equal(t, defaultTargetOutbound, cm.cfg.TargetOutbound)
		})
	}
}

func TestRejectUnavailableDialConfiguration(t *testing.T) {
	cm, err := New(nil)
	require.ErrorIs(t, err, ErrDialNil)
	require.Nil(t, cm)
}

func TestRejectMissingOwnedListener(t *testing.T) {
	l := newFinishingListener()
	cfg := Config{
		Dial: mockDialer, OnAccept: func(net.Conn) {},
		Listeners: []net.Listener{l, nil},
	}
	cm, err := New(&cfg)
	require.Error(t, err)
	require.Nil(t, cm)
	require.Zero(t, l.closes.Load(), "failed construction transferred ownership")

	cfg.OnAccept = nil
	cm, err = New(&cfg)
	require.NoError(t, err)
	cm.Stop()
	require.Zero(t, l.closes.Load(), "unused listeners belong to the caller")
}
