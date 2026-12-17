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

	// opsLogRotationsSkipped counts rotations that were due but declined,
	// by reason:
	//
	//   nothing_consumed — the whole file is still unread; rotating would
	//                      discard entries outright.
	//   tail_too_large   — the reader is far enough behind that compacting would
	//                      open a long window in which appended entries are lost.
	//   offset_past_eof  — the file shrank under the reader (something else
	//                      rotated it); rotating now would archive a file nothing
	//                      has read. The reader resets to 0 on its next pass.
	//
	// Either way the log keeps growing until the reader catches up, so a rising
	// value is the signal that prysm is not draining the ops log fast enough.
	opsLogRotationsSkipped = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "radosgw_opslog_rotations_skipped_total",
			Help: "Due rotations declined because the reader was behind, by reason",
		},
		[]string{"reason"},
	)

	// opsLogBytesDiscarded is the volume rotation threw away unread, by reason:
	//
	//   rotation_window    — appended between the last catch-up round and the
	//                        truncate. Copytruncate cannot close this: nothing
	//                        stops RGW appending in that window. The catch-up
	//                        rounds shrink it, and this counter is what proves
	//                        they did; without it the claim is unverifiable in
	//                        production, which is the blindness that made the
	//                        original shortfall so hard to attribute.
	//   aborted_compaction — an I/O error stopped the move partway, so the tail
	//                        beyond the write head could not be relocated.
	//
	// Both are measured from a stat taken just before the truncate, so they are
	// lower bounds: anything RGW appends in the microseconds after it is also
	// gone and uncounted. Divide by the mean entry size to read it as entries.
	opsLogBytesDiscarded = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "radosgw_opslog_bytes_discarded_total",
			Help: "Unread ops-log bytes discarded by rotation, by reason",
		},
		[]string{"reason"},
	)

	// opsLogWaitingForFile is 1 while the producer is waiting for the ops-log
	// file to be created, 0 once it is being watched.
	//
	// Without it a wrong LOG_FILE_PATH, or rgw_enable_ops_log left at false,
	// looks exactly like a healthy idle pod: the container is up, Prometheus
	// answers, no entries ever arrive, and the only evidence is a rate-limited
	// log line nobody is grepping for.
	opsLogWaitingForFile = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "radosgw_opslog_waiting_for_file",
			Help: "1 while waiting for the ops-log file to be created, 0 once it is watched",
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
		opsLogBytesDiscarded,
		opsLogBytesArchived,
		opsLogWaitingForFile,
	)
}
