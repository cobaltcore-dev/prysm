// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/sapcc/go-bits/audittools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// enabledSink is a sink pointed at a port with nothing listening. audittools
// builds its auditor without dialling — the connection is the delivery
// goroutine's problem — so this exercises the real wiring without a broker.
func enabledSink() AuditSinkConfig {
	return AuditSinkConfig{
		Enabled:     true,
		RabbitMQURL: "amqp://127.0.0.1:1/",
		QueueName:   "prysm-test",
	}
}

func TestInitAuditor_WrapsTheSinkSoIngestionCannotBlockOnIt(t *testing.T) {
	auditor := InitAuditor(context.Background(), enabledSink(), prometheus.NewRegistry())

	async, ok := auditor.(*asyncAuditor)
	require.True(t, ok, "a configured sink must be wrapped; otherwise Record blocks the read loop")
	t.Cleanup(async.Close)
}

func TestInitAuditor_AppliesTheConfiguredQueueSize(t *testing.T) {
	cfg := enabledSink()
	cfg.InternalQueueSize = 7

	auditor := InitAuditor(context.Background(), cfg, prometheus.NewRegistry())
	async := auditor.(*asyncAuditor)
	t.Cleanup(async.Close)

	// The regression this closes: the value was computed, logged, and then
	// dropped on the floor because audittools has no queue-size option.
	assert.Equal(t, 7, cap(async.events))
}

func TestInitAuditor_KeepsAudittoolsCountersOnTheGivenRegistry(t *testing.T) {
	registry := prometheus.NewRegistry()
	auditor := InitAuditor(context.Background(), enabledSink(), registry)
	t.Cleanup(auditor.(*asyncAuditor).Close)

	families, err := registry.Gather()
	require.NoError(t, err)

	names := make([]string, 0, len(families))
	for _, f := range families {
		names = append(names, f.GetName())
	}
	// Routing audittools' registrations through the breaker's private registry
	// must not take them off /metrics.
	assert.Contains(t, names, auditSuccessMetric)
	assert.Contains(t, names, auditFailureMetric)
}

func TestInitAuditor_WiresTheBreakerToAudittoolsCounters(t *testing.T) {
	cfg := enabledSink()
	cfg.BreakerEnabled = true

	auditor := InitAuditor(context.Background(), cfg, prometheus.NewRegistry())
	async := auditor.(*asyncAuditor)
	t.Cleanup(async.Close)

	require.NotNil(t, async.health)
	require.NotNil(t, async.health.counts, "the breaker needs a live probe, not a fixed state")

	success, failure := async.health.counts()
	assert.Zero(t, success)
	assert.Zero(t, failure)
}

func TestInitAuditor_BreakerCanBeDisabled(t *testing.T) {
	cfg := enabledSink()
	cfg.BreakerEnabled = false

	auditor := InitAuditor(context.Background(), cfg, prometheus.NewRegistry())
	async := auditor.(*asyncAuditor)
	t.Cleanup(async.Close)

	assert.Nil(t, async.health, "a disabled breaker must never drop anything")
}

func TestInitAuditor_BreakerTimingsFallBackToDefaults(t *testing.T) {
	cfg := enabledSink()
	cfg.BreakerEnabled = true

	async := InitAuditor(context.Background(), cfg, prometheus.NewRegistry()).(*asyncAuditor)
	t.Cleanup(async.Close)

	assert.Equal(t, defaultBreakerWindow, async.health.window)
	assert.Equal(t, defaultBreakerCooldown, async.health.cooldown)
}

func TestInitAuditor_HonoursConfiguredBreakerTimings(t *testing.T) {
	cfg := enabledSink()
	cfg.BreakerEnabled = true
	cfg.BreakerWindow = 5 * time.Second
	cfg.BreakerCooldown = 90 * time.Second

	async := InitAuditor(context.Background(), cfg, prometheus.NewRegistry()).(*asyncAuditor)
	t.Cleanup(async.Close)

	assert.Equal(t, 5*time.Second, async.health.window)
	assert.Equal(t, 90*time.Second, async.health.cooldown)
}

func TestInitAuditor_DisabledSinkStaysANullAuditor(t *testing.T) {
	// A NullAuditor already never blocks, so wrapping it would add a goroutine
	// and a buffer for nothing.
	auditor := InitAuditor(context.Background(), AuditSinkConfig{Enabled: false}, prometheus.NewRegistry())
	require.NotNil(t, auditor)
	_, wrapped := auditor.(*asyncAuditor)
	assert.False(t, wrapped)

	// Must still satisfy the interface the read loop calls.
	var _ audittools.Auditor = auditor
	auditor.Record(audittools.Event{ReasonCode: 200})
}

func TestInitAuditor_UnconfiguredBrokerStaysANullAuditor(t *testing.T) {
	cfg := enabledSink()
	cfg.RabbitMQURL = ""
	auditor := InitAuditor(context.Background(), cfg, prometheus.NewRegistry())
	_, wrapped := auditor.(*asyncAuditor)
	assert.False(t, wrapped)
}
