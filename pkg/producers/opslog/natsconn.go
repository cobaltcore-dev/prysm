// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import (
	"errors"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog/log"
)

// NatsResilienceConfig tunes how the NATS client behaves while the server is
// unreachable or stalled. Every field is env-driven (NATS_* in
// mergeOpsLogConfigWithEnv) because the right values depend on the cluster:
// what is a healthy ping interval next to a co-located server is far too
// aggressive across a region boundary.
//
// The nats.go defaults are wrong for a sidecar that must outlive its broker:
// MaxReconnect is 60 (so an outage past ~2 minutes kills publishing until the
// pod restarts), PingInterval is 2 minutes with 2 outstanding pings (so a
// half-open socket is only noticed after ~4 minutes of silently writing into
// it), and FlusherTimeout is a full minute (so a stalled server blocks each
// flush for that long).
type NatsResilienceConfig struct {
	// MaxReconnects caps reconnect attempts. Negative means unlimited, and
	// zero is treated as unlimited too: zero is the unset value, and "give up
	// immediately" is the exact failure this configuration exists to remove.
	MaxReconnects       int           `mapstructure:"max_reconnects"`
	ReconnectWait       time.Duration `mapstructure:"reconnect_wait"`
	ConnectTimeout      time.Duration `mapstructure:"connect_timeout"`
	PingInterval        time.Duration `mapstructure:"ping_interval"`
	MaxPingsOutstanding int           `mapstructure:"max_pings_outstanding"`
	FlusherTimeout      time.Duration `mapstructure:"flusher_timeout"`
	// ReconnectBufSize bounds what the client buffers while disconnected.
	// Publishes past it fail fast with ErrReconnectBufExceeded, which is the
	// behaviour we want: a counted loss beats unbounded memory growth in a
	// sidecar that shares its limit with RadosGW.
	ReconnectBufSize int `mapstructure:"reconnect_buf_size"`
}

// DefaultNatsResilienceConfig is the baseline for a sidecar co-located with
// RadosGW: never stop reconnecting, and notice a dead peer in tens of seconds
// rather than minutes.
func DefaultNatsResilienceConfig() NatsResilienceConfig {
	return NatsResilienceConfig{
		MaxReconnects:       -1,
		ReconnectWait:       2 * time.Second,
		ConnectTimeout:      5 * time.Second,
		PingInterval:        20 * time.Second,
		MaxPingsOutstanding: 2,
		FlusherTimeout:      10 * time.Second,
		ReconnectBufSize:    8 << 20, // 8 MiB, the library default
	}
}

// resolve fills unset fields from the defaults. Env parsing leaves zeroes
// behind for anything absent, and handing nats.go a 0s PingInterval or a
// 0-byte reconnect buffer would be worse than the defaults it replaced.
func (c NatsResilienceConfig) resolve() NatsResilienceConfig {
	d := DefaultNatsResilienceConfig()
	if c.MaxReconnects == 0 {
		c.MaxReconnects = d.MaxReconnects
	}
	if c.ReconnectWait <= 0 {
		c.ReconnectWait = d.ReconnectWait
	}
	if c.ConnectTimeout <= 0 {
		c.ConnectTimeout = d.ConnectTimeout
	}
	if c.PingInterval <= 0 {
		c.PingInterval = d.PingInterval
	}
	if c.MaxPingsOutstanding <= 0 {
		c.MaxPingsOutstanding = d.MaxPingsOutstanding
	}
	if c.FlusherTimeout <= 0 {
		c.FlusherTimeout = d.FlusherTimeout
	}
	if c.ReconnectBufSize <= 0 {
		c.ReconnectBufSize = d.ReconnectBufSize
	}
	return c
}

// natsOptions builds the client options, including the lifecycle handlers that
// drive the prysm_nats_* metrics.
func natsOptions(cfg OpsLogConfig) []nats.Option {
	rc := cfg.NatsResilience.resolve()

	return []nats.Option{
		nats.Name("prysm-opslog"),
		nats.MaxReconnects(rc.MaxReconnects),
		nats.ReconnectWait(rc.ReconnectWait),
		nats.Timeout(rc.ConnectTimeout),
		nats.PingInterval(rc.PingInterval),
		nats.MaxPingsOutstanding(rc.MaxPingsOutstanding),
		nats.FlusherTimeout(rc.FlusherTimeout),
		nats.ReconnectBufSize(rc.ReconnectBufSize),

		// Come up even when NATS is down and heal in the background. Without
		// this the initial connect returns an error, and the producer used to
		// abort on it — taking ingestion, rotation and the Prometheus endpoint
		// with it, so nothing was left to report why.
		nats.RetryOnFailedConnect(true),

		// This fires for the first successful connection even when the server was
		// unreachable at startup and RetryOnFailedConnect handed back a pending
		// connection: nats.go's doReconnect picks ConnectedCB over ReconnectedCB
		// while its initc flag is still set, precisely so the first connect is
		// reported as a connect. So "connected" is never missing in front of a
		// "reconnected", and treating the first reconnect as a connect here
		// would double-count it.
		nats.ConnectHandler(func(nc *nats.Conn) {
			natsConnected.Set(1)
			natsConnectionEvents.WithLabelValues("connected").Inc()
			log.Info().Str("nats_url", nc.ConnectedUrl()).Msg("Connected to NATS server")
		}),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			natsConnected.Set(0)
			natsConnectionEvents.WithLabelValues("disconnected").Inc()
			log.Warn().Err(err).Msg("Disconnected from NATS server; retrying in the background")
		}),
		nats.ReconnectHandler(func(nc *nats.Conn) {
			natsConnected.Set(1)
			natsConnectionEvents.WithLabelValues("reconnected").Inc()
			log.Info().Str("nats_url", nc.ConnectedUrl()).Msg("Reconnected to NATS server")
		}),
		nats.ClosedHandler(func(_ *nats.Conn) {
			natsConnected.Set(0)
			natsConnectionEvents.WithLabelValues("closed").Inc()
			// Unreachable with unlimited reconnects. If it is ever reached the
			// producer keeps ingesting but publishes nothing, so say so loudly.
			log.Error().Msg("NATS connection closed permanently; entries will no longer be published")
		}),
		nats.ErrorHandler(func(_ *nats.Conn, sub *nats.Subscription, err error) {
			subject := ""
			if sub != nil {
				subject = sub.Subject
			}
			natsPublishErrLogger.warnf(err, "NATS asynchronous error", map[string]string{"subject": subject})
		}),
	}
}

// connectToNATS returns a connection that keeps healing itself. It returns nil
// only for configuration no amount of retrying can fix (an unparseable URL),
// because a nil connection means the caller degrades to "NATS disabled" —
// which is the right answer for a typo but the wrong one for a broker that is
// merely down.
func connectToNATS(cfg OpsLogConfig) *nats.Conn {
	nc, err := nats.Connect(cfg.NatsURL, natsOptions(cfg)...)
	if err != nil {
		log.Error().Err(err).Str("nats_url", cfg.NatsURL).
			Msg("NATS connection is unrecoverable; continuing without NATS publishing")
		return nil
	}
	if nc.Status() == nats.CONNECTED {
		// ConnectHandler already logged and set the gauge.
		return nc
	}
	log.Warn().Str("nats_url", cfg.NatsURL).
		Msg("NATS not reachable yet; starting anyway and retrying in the background")
	return nc
}

// natsPublishErrLogger rate-limits publish failures. The ops-log read loop
// calls Publish once per entry, so an outage used to emit one error line per
// S3 request — the stdout storm this package already learned to avoid once.
// The prysm_nats_publish_failures_total counter carries the real volume.
var natsPublishErrLogger = &rateLimitedLogger{interval: 10 * time.Second}

// classifyNatsError maps a publish error onto a bounded metric label. It must
// stay bounded: the label feeds a counter, and reflecting raw error strings
// would let a flapping server mint new series.
func classifyNatsError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, nats.ErrInvalidConnection),
		errors.Is(err, nats.ErrConnectionClosed),
		errors.Is(err, nats.ErrNoServers),
		errors.Is(err, nats.ErrConnectionDraining):
		return "not_connected"
	case errors.Is(err, nats.ErrReconnectBufExceeded):
		return "reconnect_buffer_full"
	case errors.Is(err, nats.ErrTimeout):
		return "timeout"
	default:
		return "other"
	}
}

// recordNatsPublishFailure counts the loss and logs it at most once per
// interval. kind is "ops_entry" or "metrics".
func recordNatsPublishFailure(kind string, err error) {
	reason := classifyNatsError(err)
	natsPublishFailures.WithLabelValues(kind, reason).Inc()
	natsPublishErrLogger.warnf(err, "Failed to publish to NATS", map[string]string{
		"kind":   kind,
		"reason": reason,
	})
}
