// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import "github.com/prometheus/client_golang/prometheus"

// NATS sink-health metrics. A NATS outage used to be visible only as one log
// line per dropped entry — which the rate limiter then suppressed — so from
// Prometheus the sink simply went quiet and nothing distinguished "no S3
// traffic" from "publishing has been dead since the pod started".
//
// Defined unconditionally so the publish paths can record even when the
// Prometheus endpoint is disabled; registration only controls exposure.
var (
	// natsConnected is 1 while the client reports a live connection. It starts
	// at 0 and is only raised by the connect/reconnect handlers, so a producer
	// that never reached NATS reports 0 rather than no series at all.
	natsConnected = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "prysm_nats_connected",
			Help: "1 while the NATS connection is established, 0 otherwise",
		},
	)

	// natsConnectionEvents counts connection lifecycle transitions by event:
	//
	//   connected    — the initial connect succeeded.
	//   disconnected — the link dropped; the client is now retrying.
	//   reconnected  — the link came back. A steadily rising value with
	//                  natsConnected at 1 is a flapping server or network.
	//   closed       — the client gave up permanently. With unlimited
	//                  reconnects this should never appear; if it does, the
	//                  producer is publishing into a void until it restarts.
	//   disabled     — the NATS URL itself is unusable, so publishing was
	//                  switched off for this run. Retrying cannot fix a typo,
	//                  and the rest of the producer must still come up.
	natsConnectionEvents = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "prysm_nats_connection_events_total",
			Help: "NATS connection lifecycle transitions, by event",
		},
		[]string{"event"},
	)

	// natsPublishFailures counts messages that were not handed to NATS, by
	// what was being published and why:
	//
	//   kind: "ops_entry" (one ops-log record) or "metrics" (an aggregate
	//         snapshot). Losing the former loses data; losing the latter only
	//         delays it until the next interval.
	//   reason: "not_connected", "reconnect_buffer_full", "timeout",
	//           "encode" or "other".
	//
	// These are losses, not retries: prysm does not re-queue ops entries that
	// NATS refused, because the ops log is already being consumed and
	// compacted behind the reader.
	natsPublishFailures = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "prysm_nats_publish_failures_total",
			Help: "Messages prysm failed to publish to NATS, by kind and reason",
		},
		[]string{"kind", "reason"},
	)
)

func registerNatsMetrics() {
	prometheus.MustRegister(
		natsConnected,
		natsConnectionEvents,
		natsPublishFailures,
	)
}
