// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import (
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/sapcc/go-bits/audittools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingAuditor stands in for audittools' standardAuditor. block, when
// non-nil, is awaited inside Record so a test can reproduce a sink whose
// delivery goroutine is wedged — the RabbitMQ flow-control case, where
// PublishWithContext never returns because the context has no deadline.
type recordingAuditor struct {
	mu    sync.Mutex
	seen  []int
	block chan struct{}
}

func (r *recordingAuditor) Record(e audittools.Event) {
	if r.block != nil {
		<-r.block
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, e.ReasonCode)
}

func (r *recordingAuditor) recorded() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.seen...)
}

func event(code int) audittools.Event { return audittools.Event{ReasonCode: code} }

// eventually keeps the assertions off wall-clock sleeps.
func eventually(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	require.Eventually(t, cond, 2*time.Second, time.Millisecond, msg)
}

func TestAsyncAuditor_ForwardsEventsToTheInnerAuditorInOrder(t *testing.T) {
	inner := &recordingAuditor{}
	a := newAsyncAuditor(inner, 16, nil)
	t.Cleanup(a.Close)

	for i := 1; i <= 5; i++ {
		a.Record(event(i))
	}

	eventually(t, func() bool { return len(inner.recorded()) == 5 }, "events should reach the sink")
	assert.Equal(t, []int{1, 2, 3, 4, 5}, inner.recorded())
}

// This is the P1 from the issue: Record used to be a blocking channel send
// straight onto audittools' 20-slot buffer, executed by the ops-log read
// goroutine. Once the sink wedged, ingestion, Prometheus updates, NATS
// publishing and log rotation all stopped with it and the ops log grew without
// limit. Record must now always return.
func TestAsyncAuditor_RecordNeverBlocksWhenTheSinkIsWedged(t *testing.T) {
	inner := &recordingAuditor{block: make(chan struct{})}
	a := newAsyncAuditor(inner, 4, nil)
	t.Cleanup(func() { close(inner.block); a.Close() })

	before := counterValue(t, auditEventsDropped.WithLabelValues("sink_full"))

	done := make(chan struct{})
	go func() {
		defer close(done)
		// Far more than the buffer holds: every one of these must return.
		for i := 0; i < 500; i++ {
			a.Record(event(i))
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Record blocked: a wedged audit sink is still stalling the caller")
	}

	assert.Greater(t, counterValue(t, auditEventsDropped.WithLabelValues("sink_full")), before,
		"events dropped because the buffer was full must be counted, not silent")
}

// The whole point of --audit-queue-size / AUDIT_QUEUE_SIZE. audittools hardcodes
// its channel at 20 and exposes no option for it, so before this wrapper the
// flag was computed, logged and then discarded.
func TestAsyncAuditor_BufferSizeFollowsTheConfiguredQueueSize(t *testing.T) {
	a := newAsyncAuditor(&recordingAuditor{}, 64, nil)
	t.Cleanup(a.Close)
	assert.Equal(t, 64, cap(a.events))
}

func TestAsyncAuditor_BufferSizeFallsBackToTheDefaultWhenUnset(t *testing.T) {
	a := newAsyncAuditor(&recordingAuditor{}, 0, nil)
	t.Cleanup(a.Close)
	assert.Equal(t, defaultAuditQueueSize, cap(a.events))
}

func TestAsyncAuditor_DropsAndCountsWhileTheBreakerIsOpen(t *testing.T) {
	inner := &recordingAuditor{}
	health := &auditSinkHealth{open: true}
	a := newAsyncAuditor(inner, 16, health)
	t.Cleanup(a.Close)

	before := counterValue(t, auditEventsDropped.WithLabelValues("sink_unavailable"))
	for i := 0; i < 10; i++ {
		a.Record(event(i))
	}

	eventually(t, func() bool {
		return counterValue(t, auditEventsDropped.WithLabelValues("sink_unavailable")) >= before+10
	}, "drops while the sink is known-bad must be counted")
	assert.Empty(t, inner.recorded(), "nothing may be handed to a sink that is refusing everything")
}

// ---- breaker logic -------------------------------------------------------

// fakeClock drives the breaker's sampling window without sleeping.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time      { return c.t }
func (c *fakeClock) add(d time.Duration) { c.t = c.t.Add(d) }

func newTestBreaker(counts func() (float64, float64)) (*auditSinkHealth, *fakeClock) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	return &auditSinkHealth{
		counts:   counts,
		window:   2 * time.Second,
		cooldown: 10 * time.Second,
		now:      clock.now,
	}, clock
}

func TestAuditSinkHealth_StartsHealthy(t *testing.T) {
	h, _ := newTestBreaker(func() (float64, float64) { return 0, 0 })
	assert.True(t, h.healthy(), "a sink that has not failed yet must be used")
}

// The OOM from the issue: with connection-refused every publish fails fast, so
// go-bits appends to its unbounded pendingEvents slice at the full S3 request
// rate. Bounding that means refusing to hand it anything more.
func TestAuditSinkHealth_OpensWhenFailuresClimbWithoutSuccesses(t *testing.T) {
	var success, failure float64
	h, clock := newTestBreaker(func() (float64, float64) { return success, failure })

	require.True(t, h.healthy()) // first call only samples

	failure = 50
	clock.add(3 * time.Second)
	assert.False(t, h.healthy(), "failures climbing with no successes means the sink is refusing everything")
}

func TestAuditSinkHealth_StaysClosedWhenSuccessesAlsoClimb(t *testing.T) {
	var success, failure float64
	h, clock := newTestBreaker(func() (float64, float64) { return success, failure })
	require.True(t, h.healthy())

	// A retried event logs a failure and then a success. That is the sink
	// working, not failing, and must not trip the breaker.
	success, failure = 40, 3
	clock.add(3 * time.Second)
	assert.True(t, h.healthy())
}

func TestAuditSinkHealth_ReopensWhileTheSinkIsStillBroken(t *testing.T) {
	var success, failure float64
	h, clock := newTestBreaker(func() (float64, float64) { return success, failure })
	require.True(t, h.healthy())

	failure = 50
	clock.add(3 * time.Second)
	require.False(t, h.healthy())

	// Cooldown elapses but the sink is no better: stay open.
	failure = 90
	clock.add(11 * time.Second)
	assert.False(t, h.healthy())
}

func TestAuditSinkHealth_ClosesOnceTheSinkRecovers(t *testing.T) {
	var success, failure float64
	h, clock := newTestBreaker(func() (float64, float64) { return success, failure })
	require.True(t, h.healthy())

	failure = 50
	clock.add(3 * time.Second)
	require.False(t, h.healthy())

	// RabbitMQ is back and go-bits drains its backlog: successes move again.
	success = 7
	clock.add(11 * time.Second)
	assert.True(t, h.healthy(), "the breaker must close again or audit stays dark after recovery")
}

func TestAuditSinkHealth_SamplesAtMostOncePerWindow(t *testing.T) {
	var calls int
	h, clock := newTestBreaker(func() (float64, float64) { calls++; return 0, 0 })

	// The forwarder asks per event; sampling per event would make the breaker
	// a hot path on a counter read.
	for i := 0; i < 100; i++ {
		h.healthy()
	}
	assert.Equal(t, 1, calls)

	clock.add(3 * time.Second)
	h.healthy()
	assert.Equal(t, 2, calls)
}

func TestAuditSinkHealth_NilBreakerIsAlwaysHealthy(t *testing.T) {
	var h *auditSinkHealth
	assert.True(t, h.healthy(), "a disabled breaker must never drop anything")
}

// ---- reading audittools' own counters ------------------------------------

func TestAuditSubmissionCounts_ReadsAudittoolsCounters(t *testing.T) {
	reg := prometheus.NewRegistry()
	success := prometheus.NewCounter(prometheus.CounterOpts{Name: auditSuccessMetric})
	failure := prometheus.NewCounter(prometheus.CounterOpts{Name: auditFailureMetric})
	reg.MustRegister(success, failure)
	success.Add(3)
	failure.Add(11)

	s, f := auditSubmissionCounts(reg)
	assert.Equal(t, float64(3), s)
	assert.Equal(t, float64(11), f)
}

func TestAuditSubmissionCounts_ToleratesMissingCounters(t *testing.T) {
	// A NullAuditor registers nothing. The breaker must read zeroes rather
	// than panic or report a failure that never happened.
	s, f := auditSubmissionCounts(prometheus.NewRegistry())
	assert.Zero(t, s)
	assert.Zero(t, f)
}

func TestTeeRegisterer_RegistersWithBothRegistries(t *testing.T) {
	// audittools gets one Registerer, but prysm needs its counters in two
	// places: the default registry so /metrics still exposes them, and a
	// private registry the breaker can Gather by name.
	exposed, private := prometheus.NewRegistry(), prometheus.NewRegistry()
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: auditFailureMetric})

	teeRegisterer{exposed, private}.MustRegister(c)
	c.Add(5)

	for name, reg := range map[string]*prometheus.Registry{"exposed": exposed, "private": private} {
		families, err := reg.Gather()
		require.NoError(t, err)
		require.Len(t, families, 1, name)
		assert.Equal(t, float64(5), families[0].GetMetric()[0].GetCounter().GetValue(), name)
	}
}
