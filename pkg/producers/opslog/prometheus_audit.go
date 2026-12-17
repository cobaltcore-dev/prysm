// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import "github.com/prometheus/client_golang/prometheus"

// auditEventsDropped counts audit events that were not published, by reason.
// The metric is always defined so the drop path can record regardless of
// whether the Prometheus endpoint is enabled; registration only affects
// exposure.
//
// Deliberate filtering — expected to be non-zero in a healthy deployment:
//
//	skip_bucket      — excluded by --audit-skip-buckets (Hermes loop prevention)
//	domain_filtered  — outside --audit-allow-domains / inside --audit-deny-domains
//	no_tenant        — no project_id and no domain_id, which the consumer rejects
//	read             — a read operation with --audit-include-reads=false
//
// Losses — any non-zero rate here is an incident, and the audit trail has a
// hole in it for that period:
//
//	sink_full        — prysm's own buffer was full because the RabbitMQ sink was
//	                   not draining. Bounded on purpose: audittools' Record is a
//	                   blocking send, and blocking the caller stops ops-log
//	                   ingestion, metrics, NATS and rotation all at once. Raise
//	                   --audit-queue-size to ride out longer stalls.
//	sink_unavailable — the sink-health breaker is open: RabbitMQ is refusing
//	                   everything, and go-bits would retry each refusal from an
//	                   unbounded slice until the pod is OOM-killed. See
//	                   --audit-sink-breaker.
//	shutdown         — buffered but not delivered before the producer stopped.
//
// Attributing a shortfall means splitting the two groups: sum by reason and
// compare the loss group against audittools_failed_submissions.
var auditEventsDropped = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "prysm_audit_events_dropped_total",
		Help: "Audit events dropped before publishing to RabbitMQ, by reason",
	},
	[]string{"reason"},
)

func registerAuditMetrics() {
	prometheus.MustRegister(auditEventsDropped)
}
