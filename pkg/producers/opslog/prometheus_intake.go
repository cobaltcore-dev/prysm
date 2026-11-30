// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import "github.com/prometheus/client_golang/prometheus"

// Intake-health metrics. Everything prysm drops between reading the RGW ops log
// and updating the request/byte counters used to be invisible — the only trace
// was a log line, and the parse warning is rate-limited on top of that. Without
// these counters a shortfall against RGW's own `ceph_rgw_*` counters cannot be
// attributed from Prometheus at all.
//
// All of them are defined unconditionally so the drop paths can record even when
// the Prometheus endpoint is disabled; registration only controls exposure.
var (
	// opsLogEntriesSkipped counts ops-log entries that were read but never
	// reached the metrics, by reason:
	//
	//   anonymous — filtered by --ignore-anonymous-requests (on by default)
	//   unmarshal — well-formed JSON that is not an ops-log entry (one entry)
	//   resync    — a torn record; the decoder skipped to the next newline, and
	//               RGW emits one newline per flush batch rather than per entry,
	//               so a single skip can cover several entries. Use
	//               opsLogBytesResynced to size it.
	opsLogEntriesSkipped = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "radosgw_opslog_entries_skipped_total",
			Help: "Ops-log entries read but not counted, by reason",
		},
		[]string{"reason"},
	)

	// opsLogBytesResynced is the volume the decoder skipped past while
	// recovering from a torn record. Together with the "resync" counter above it
	// bounds how many entries were lost.
	opsLogBytesResynced = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "radosgw_opslog_bytes_resynced_total",
			Help: "Bytes skipped while resynchronising after a malformed ops-log record",
		},
	)

	// opsLogRotations counts completed rotations by trigger ("size", "age",
	// "startup"). A high rate here is itself the problem: each rotation archives
	// the consumed prefix and compacts the file, and anything RGW appends during
	// the compaction window cannot be recovered.
	opsLogRotations = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "radosgw_opslog_rotations_total",
			Help: "Ops-log rotations performed by prysm, by trigger",
		},
		[]string{"trigger"},
	)

	// opsLogRotationsSkipped counts rotations that were due but declined because
	// the reader had not consumed anything yet — rotating then would discard
	// unread entries. A rising value means the log is growing without being
	// drained.
	opsLogRotationsSkipped = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "radosgw_opslog_rotations_skipped_total",
			Help: "Due rotations declined because no entries had been consumed yet",
		},
	)

	// opsLogBytesArchived is the volume written to rotated files.
	opsLogBytesArchived = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "radosgw_opslog_bytes_archived_total",
			Help: "Bytes copied from the ops log into rotated archive files",
		},
	)
)

func registerIntakeMetrics() {
	prometheus.MustRegister(
		opsLogEntriesSkipped,
		opsLogBytesResynced,
		opsLogRotations,
		opsLogRotationsSkipped,
		opsLogBytesArchived,
	)
}
