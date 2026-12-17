// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// applyNatsOptions resolves the option set the way nats.Connect would, so the
// assertions below describe the connection prysm actually asks for rather than
// the shape of our own config struct.
func applyNatsOptions(t *testing.T, cfg OpsLogConfig) nats.Options {
	t.Helper()
	opts := nats.GetDefaultOptions()
	for _, apply := range natsOptions(cfg) {
		require.NoError(t, apply(&opts))
	}
	return opts
}

func TestNatsOptions_ReconnectsForeverAndStartsWithoutAServer(t *testing.T) {
	opts := applyNatsOptions(t, OpsLogConfig{})

	// The library default of 60 reconnects means a NATS outage longer than
	// ~2 minutes permanently kills publishing until the pod is restarted.
	require.Equal(t, -1, opts.MaxReconnect, "reconnects must be unlimited")

	// Without this, an unreachable NATS at startup makes nats.Connect fail,
	// which previously aborted the whole producer before the Prometheus
	// endpoint or the log watcher ever came up.
	require.True(t, opts.RetryOnFailedConnect, "startup must not depend on NATS being up")
}

func TestNatsOptions_ShortensTheLibraryStallTimeouts(t *testing.T) {
	opts := applyNatsOptions(t, OpsLogConfig{})

	// A stalled server with the socket still open blocks Publish for a whole
	// FlusherTimeout, and the default is a full minute per flush.
	require.Less(t, opts.FlusherTimeout, nats.DefaultFlusherTimeout)

	// Heartbeat detection at the defaults takes PingInterval*MaxPingsOut =
	// 4 minutes, during which publishes are silently written to a dead socket.
	require.Less(t, opts.PingInterval, nats.DefaultPingInterval)
	require.Positive(t, opts.MaxPingsOut)
	require.Positive(t, opts.Timeout)
	require.Positive(t, opts.ReconnectWait)
}

func TestNatsOptions_HonoursConfiguredValues(t *testing.T) {
	cfg := OpsLogConfig{NatsResilience: NatsResilienceConfig{
		MaxReconnects:       7,
		ReconnectWait:       3 * time.Second,
		ConnectTimeout:      4 * time.Second,
		PingInterval:        11 * time.Second,
		MaxPingsOutstanding: 5,
		FlusherTimeout:      6 * time.Second,
		ReconnectBufSize:    1234,
	}}

	opts := applyNatsOptions(t, cfg)

	require.Equal(t, 7, opts.MaxReconnect)
	require.Equal(t, 3*time.Second, opts.ReconnectWait)
	require.Equal(t, 4*time.Second, opts.Timeout)
	require.Equal(t, 11*time.Second, opts.PingInterval)
	require.Equal(t, 5, opts.MaxPingsOut)
	require.Equal(t, 6*time.Second, opts.FlusherTimeout)
	require.Equal(t, 1234, opts.ReconnectBufSize)
}

func TestNatsOptions_ZeroValuedConfigFallsBackToDefaults(t *testing.T) {
	// An unset env var leaves zeroes in the struct. Passing those through would
	// hand nats.go a 0s PingInterval and a 0-byte reconnect buffer, which is
	// worse than the library defaults it replaced.
	defaults := DefaultNatsResilienceConfig()
	opts := applyNatsOptions(t, OpsLogConfig{NatsResilience: NatsResilienceConfig{}})

	require.Equal(t, defaults.ReconnectWait, opts.ReconnectWait)
	require.Equal(t, defaults.ConnectTimeout, opts.Timeout)
	require.Equal(t, defaults.PingInterval, opts.PingInterval)
	require.Equal(t, defaults.MaxPingsOutstanding, opts.MaxPingsOut)
	require.Equal(t, defaults.FlusherTimeout, opts.FlusherTimeout)
	require.Equal(t, defaults.ReconnectBufSize, opts.ReconnectBufSize)
}

func TestNatsOptions_MaxReconnectsZeroMeansUnlimited(t *testing.T) {
	// Zero is the unset value, and "never reconnect" is exactly the failure
	// this change exists to remove, so it must not be reachable by accident.
	opts := applyNatsOptions(t, OpsLogConfig{NatsResilience: NatsResilienceConfig{MaxReconnects: 0}})
	require.Equal(t, -1, opts.MaxReconnect)
}

func TestConnectToNATS_ReturnsAUsableConnectionWhileTheServerIsDown(t *testing.T) {
	// Port 1 has nothing listening. Before this change nats.Connect returned an
	// error here and the caller gave up; now the producer must come up anyway
	// and let the connection heal in the background.
	nc := connectToNATS(OpsLogConfig{NatsURL: "nats://127.0.0.1:1"})
	require.NotNil(t, nc, "an unreachable NATS must not stop the producer from starting")
	t.Cleanup(nc.Close)

	require.NotEqual(t, nats.CONNECTED, nc.Status())
}

func TestConnectToNATS_ReturnsNilOnlyForUnrecoverableConfig(t *testing.T) {
	// A malformed URL cannot be retried into working, so it must surface as nil
	// rather than a connection that silently never publishes.
	require.Nil(t, connectToNATS(OpsLogConfig{NatsURL: "://not a url"}))
}

// The reason label is what operators filter prysm_nats_publish_failures_total
// by, so the error-to-label mapping is behaviour, not decoration. It was
// previously untested, which is how "encode" ended up documented as a reason
// this function cannot produce — encoding happens before the publish, so it is
// counted at the call site instead.
func TestClassifyNatsError_MapsErrorsToBoundedLabels(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"no error", nil, ""},
		{"invalid connection", nats.ErrInvalidConnection, "not_connected"},
		{"connection closed", nats.ErrConnectionClosed, "not_connected"},
		{"no servers", nats.ErrNoServers, "not_connected"},
		{"draining", nats.ErrConnectionDraining, "not_connected"},
		{"reconnect buffer exceeded", nats.ErrReconnectBufExceeded, "reconnect_buffer_full"},
		{"timeout", nats.ErrTimeout, "timeout"},
		{"wrapped timeout", fmt.Errorf("publish failed: %w", nats.ErrTimeout), "timeout"},
		{"unknown", errors.New("something else"), "other"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, classifyNatsError(tc.err))
		})
	}
}

func TestRecordNatsPublishFailure_CountsUnderKindAndReason(t *testing.T) {
	before := counterValue(t, natsPublishFailures.WithLabelValues("ops_entry", "not_connected"))
	recordNatsPublishFailure("ops_entry", nats.ErrConnectionClosed)
	assert.Equal(t, before+1, counterValue(t, natsPublishFailures.WithLabelValues("ops_entry", "not_connected")))
}
