// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"
	"github.com/sapcc/go-bits/audittools"
)

// defaultAuditQueueSize is prysm's own buffer in front of the sink. It is much
// larger than audittools' hardcoded 20 on purpose: that buffer could afford to
// be tiny because filling it blocked the producer, whereas this one drops. At
// roughly 1-2 KB per CADF event 1024 slots cost a couple of MB and absorb a
// multi-second sink stall at a realistic request rate.
const defaultAuditQueueSize = 1024

// Breaker defaults. The window is short because its only job is to bound how
// much traffic reaches go-bits' unbounded retry slice before the breaker
// notices; the cooldown is long enough that re-probing does not itself become
// the thing feeding that slice.
const (
	defaultBreakerWindow   = 2 * time.Second
	defaultBreakerCooldown = 15 * time.Second
)

// Opening the breaker is not free: it drops every audit event until a counter
// moves again, and the only thing that moves one after an outage is go-bits'
// one-minute backlog retry. So a trip costs up to a minute of audit trail, and
// the evidence has to be worth that. A window needs at least
// defaultBreakerMinFailures new failures to count as failing, and
// defaultBreakerFailingWindows consecutive such windows to open — which keeps a
// single transient publish error on a quiet cluster from buying a minute of
// holes, while still catching a refusing sink within a few seconds.
const (
	defaultBreakerMinFailures    = 3
	defaultBreakerFailingWindows = 2
)

// AuditSinkDefaults carries the buffer and breaker defaults so the flag layer,
// the documentation and the runtime fallbacks cannot drift apart. It mirrors
// DefaultNatsResilienceConfig; the fields below are the single source of truth
// and the unexported constants exist only as the zero-value fallbacks applied
// when a config is built in code.
type AuditSinkDefaults struct {
	QueueSize      int
	BreakerWindow  time.Duration
	Cooldown       time.Duration
	MinFailures    int
	FailingWindows int
}

// DefaultAuditSinkConfig returns the defaults used for --audit-queue-size and
// the --audit-sink-breaker-* flags.
func DefaultAuditSinkConfig() AuditSinkDefaults {
	return AuditSinkDefaults{
		QueueSize:      defaultAuditQueueSize,
		BreakerWindow:  defaultBreakerWindow,
		Cooldown:       defaultBreakerCooldown,
		MinFailures:    defaultBreakerMinFailures,
		FailingWindows: defaultBreakerFailingWindows,
	}
}

// Names of the two counters audittools registers for itself. They are the only
// signal prysm has about the state of the RabbitMQ side: the library logs
// publish failures but exposes no error, no callback and no connection state.
const (
	auditSuccessMetric = "audittools_successful_submissions"
	auditFailureMetric = "audittools_failed_submissions"
)

// auditSinkDropLogger rate-limits drop reporting. Drops arrive once per
// audited S3 request during an outage, which is exactly the shape of log storm
// this package already had to fix once; prysm_audit_events_dropped_total
// carries the real volume.
var auditSinkDropLogger = &rateLimitedLogger{interval: 10 * time.Second}

// asyncAuditor decouples the ops-log read loop from the audit sink.
//
// audittools.standardAuditor.Record is a plain blocking send onto a channel
// with 20 slots and no option to resize it. Calling it from the read loop — as
// prysm did — means a wedged RabbitMQ stops ops-log ingestion, Prometheus
// updates, NATS publishing and log rotation along with it, and the ops log then
// grows until the volume is full. The fix is structural: the read loop only
// ever touches a bounded buffer it can abandon, and a single forwarder
// goroutine is the one thing allowed to block on delivery.
//
// Dropping is deliberate. The alternative to a counted drop is unbounded
// memory in a sidecar that shares a limit with RadosGW, or a stalled reader
// that loses far more by not draining the ops log at all.
type asyncAuditor struct {
	inner  audittools.Auditor
	events chan audittools.Event
	health *auditSinkHealth

	closeOnce sync.Once
	stop      chan struct{}
	done      chan struct{}
}

// newAsyncAuditor wraps inner. A queueSize of zero means the default; health
// may be nil to disable the circuit breaker.
func newAsyncAuditor(inner audittools.Auditor, queueSize int, health *auditSinkHealth) *asyncAuditor {
	if queueSize <= 0 {
		queueSize = defaultAuditQueueSize
	}
	a := &asyncAuditor{
		inner:  inner,
		events: make(chan audittools.Event, queueSize),
		health: health,
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go a.forward()
	return a
}

// Record implements audittools.Auditor. It never blocks.
func (a *asyncAuditor) Record(event audittools.Event) {
	select {
	case a.events <- event:
	default:
		auditEventsDropped.WithLabelValues("sink_full").Inc()
		auditSinkDropLogger.warnf(nil, "Audit buffer full; dropping audit event", map[string]string{
			"reason": "sink_full",
			"hint":   "raise --audit-queue-size or check the RabbitMQ sink",
		})
	}
}

// forward is the only goroutine permitted to block on the sink.
func (a *asyncAuditor) forward() {
	defer close(a.done)
	for {
		// Stop is checked on its own first. In a single select with both cases
		// ready Go picks at random, so a buffered event could still be handed
		// to the sink after shutdown had begun — which is not what the drain
		// below promises.
		select {
		case <-a.stop:
			a.abandonBuffered()
			return
		default:
		}

		select {
		case event := <-a.events:
			a.deliver(event)
		case <-a.stop:
			a.abandonBuffered()
			return
		}
	}
}

// abandonBuffered counts everything still queued as lost instead of delivering
// it. The sink may be the very thing that is wedged, and a shutdown that hangs
// on it is worse than a counted loss.
func (a *asyncAuditor) abandonBuffered() {
	for {
		select {
		case <-a.events:
			auditEventsDropped.WithLabelValues("shutdown").Inc()
		default:
			return
		}
	}
}

func (a *asyncAuditor) deliver(event audittools.Event) {
	if !a.health.healthy() {
		auditEventsDropped.WithLabelValues("sink_unavailable").Inc()
		auditSinkDropLogger.warnf(nil, "Audit sink is failing; dropping audit event", map[string]string{
			"reason": "sink_unavailable",
		})
		return
	}
	a.inner.Record(event)
}

// auditCloseTimeout bounds how long Close waits for the forwarder. It is a
// variable so tests do not pay it.
var auditCloseTimeout = 2 * time.Second

// Close stops the forwarder. It is idempotent and safe to call once no further
// Record calls will be made; a Record racing Close is dropped or abandoned, not
// lost silently, because both paths count what they discard.
//
// The wait is bounded. If the forwarder is blocked inside the sink's Record —
// the wedged sink this wrapper exists to survive — it cannot acknowledge the
// stop at all, and waiting for it would hang the caller on exactly the failure
// being guarded against.
func (a *asyncAuditor) Close() {
	a.closeOnce.Do(func() { close(a.stop) })
	select {
	case <-a.done:
	case <-time.After(auditCloseTimeout):
		log.Warn().
			Dur("waited", auditCloseTimeout).
			Msg("Audit forwarder is still blocked on the sink; abandoning it")
	}
}

// auditSinkHealth is a circuit breaker in front of audittools.
//
// It exists because of a failure prysm cannot fix from the outside: on every
// publish error go-bits appends the event to an unbounded pendingEvents slice
// (audittools/trail.go) and retries the head of it once a minute. When
// RabbitMQ refuses connections the publish fails immediately, so that slice
// grows at the full S3 request rate until the sidecar is OOM-killed. Making
// Record non-blocking does not help: the forwarder is not blocked in that
// case, it is feeding the leak as fast as it can.
//
// So prysm watches audittools' own submission counters. Failures climbing
// while successes stay flat means every event handed over is being refused;
// the breaker then stops handing any over, which bounds the backlog to roughly
// one sampling window of traffic. Successes moving again closes it.
//
// A nil *auditSinkHealth is always healthy, so the breaker can be switched off
// entirely.
type auditSinkHealth struct {
	// counts returns cumulative successful and failed submissions. When nil,
	// the breaker holds whatever state it was given and never probes.
	counts func() (success, failure float64)
	// window bounds how often counts is read: the forwarder asks per event.
	window time.Duration
	// cooldown is the minimum time the breaker stays open before re-probing.
	cooldown time.Duration
	// minFailures is how many new failures a window needs before it counts as
	// failing at all. Zero or negative means defaultBreakerMinFailures.
	minFailures float64
	// failingWindows is how many consecutive failing windows open the breaker.
	// Zero or negative means defaultBreakerFailingWindows.
	failingWindows int
	// now is a test seam; nil means time.Now.
	now func() time.Time

	mu                       sync.Mutex
	open                     bool
	openedAt                 time.Time
	sampledAt                time.Time
	lastSuccess, lastFailure float64
	failingStreak            int
}

func (h *auditSinkHealth) minFailureDelta() float64 {
	if h.minFailures <= 0 {
		return defaultBreakerMinFailures
	}
	return h.minFailures
}

func (h *auditSinkHealth) windowsToOpen() int {
	if h.failingWindows <= 0 {
		return defaultBreakerFailingWindows
	}
	return h.failingWindows
}

func (h *auditSinkHealth) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// healthy reports whether events may be handed to the sink.
func (h *auditSinkHealth) healthy() bool {
	if h == nil {
		return true
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.counts == nil {
		return !h.open
	}

	now := h.clock()
	if h.open && now.Sub(h.openedAt) < h.cooldown {
		return false
	}
	if !h.sampledAt.IsZero() && now.Sub(h.sampledAt) < h.window {
		return !h.open
	}

	success, failure := h.counts()
	if !h.sampledAt.IsZero() {
		switch {
		case success > h.lastSuccess:
			// Anything landing at all means the sink is working. This is checked
			// first so a retry that logs a failure and then a success reads as
			// recovery rather than as evidence against the sink.
			if h.open {
				log.Info().Msg("Audit sink is accepting events again; resuming audit publishing")
			}
			h.open = false
			h.failingStreak = 0
		case failure-h.lastFailure >= h.minFailureDelta():
			// Events handed over are being refused and queued for a retry that
			// is not landing either. Wait for this to hold over consecutive
			// windows before cutting the sink off, so one blip does not.
			h.failingStreak++
			if h.failingStreak >= h.windowsToOpen() && !h.open {
				log.Error().
					Float64("failed_submissions", failure).
					Int("failing_windows", h.failingStreak).
					Msg("Audit sink is refusing events; dropping audit events until it recovers")
				h.open = true
				h.openedAt = now
			}
		default:
			// Nothing conclusive: too few failures to judge, or a quiet window.
			// The streak has to be consecutive, so it restarts.
			h.failingStreak = 0
		}
	}

	h.sampledAt, h.lastSuccess, h.lastFailure = now, success, failure
	return !h.open
}

// auditSubmissionCounts reads audittools' submission counters out of a
// registry. Gather is by name rather than by held collector reference because
// audittools builds the counters itself and never hands them back.
func auditSubmissionCounts(g prometheus.Gatherer) (success, failure float64) {
	families, err := g.Gather()
	if err != nil {
		// Gather returns whatever it managed to collect alongside the error,
		// so carry on with the partial result; a stale reading only delays the
		// breaker by one window.
		log.Debug().Err(err).Msg("Partial gather while probing audit sink health")
	}

	for _, family := range families {
		var dst *float64
		switch family.GetName() {
		case auditSuccessMetric:
			dst = &success
		case auditFailureMetric:
			dst = &failure
		default:
			continue
		}
		for _, metric := range family.GetMetric() {
			*dst += metric.GetCounter().GetValue()
		}
	}
	return success, failure
}

// teeRegisterer registers each collector with two registries. audittools takes
// a single Registerer, but prysm needs its counters in two places: the default
// registry, so /metrics keeps exposing audittools_*_submissions as before, and
// a private registry the breaker can Gather by name without walking everything
// else prysm exports.
type teeRegisterer struct {
	exposed, private prometheus.Registerer
}

func (t teeRegisterer) Register(c prometheus.Collector) error {
	if err := t.exposed.Register(c); err != nil {
		return err
	}
	return t.private.Register(c)
}

func (t teeRegisterer) MustRegister(cs ...prometheus.Collector) {
	t.exposed.MustRegister(cs...)
	t.private.MustRegister(cs...)
}

func (t teeRegisterer) Unregister(c prometheus.Collector) bool {
	exposed := t.exposed.Unregister(c)
	private := t.private.Unregister(c)
	return exposed && private
}
