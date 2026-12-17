// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// auditingFixture is a rotation fixture with the audit sink switched on and all
// the filters open, so every entry reaches the auditor.
func auditingFixture(t *testing.T, content string, maxSizeMB int64) (OpsLogConfig, *fsnotify.Watcher) {
	t.Helper()
	cfg, watcher := newRotationFixture(t, content, maxSizeMB)
	cfg.AuditSink = AuditSinkConfig{
		Enabled:      true,
		QueueName:    "prysm-test",
		IncludeReads: true,
	}
	return cfg, watcher
}

// This is the regression test for the headline failure in cloud-storage#671.
// audittools.Record is a blocking channel send, and prysm calls it from the one
// goroutine that also reads the ops log, updates Prometheus, publishes to NATS
// and decides when to rotate. A RabbitMQ partition therefore stopped all of
// them, and the ops log then grew until the volume filled. Ingestion must now
// make full progress while the sink is wedged.
func TestProcessLogEntries_KeepsIngestingWhileTheAuditSinkIsWedged(t *testing.T) {
	const entries = 200

	var lines []string
	for i := 0; i < entries; i++ {
		lines = append(lines, entryJSON("tid-"+strconv.Itoa(i)))
	}
	content := strings.Join(lines, "\n") + "\n"

	cfg, watcher := auditingFixture(t, content, 1)

	// A sink whose delivery goroutine never returns: the RabbitMQ flow-control
	// case, where PublishWithContext is handed context.Background().
	wedged := &recordingAuditor{block: make(chan struct{})}
	auditor := newAsyncAuditor(wedged, 8, nil)
	t.Cleanup(func() { close(wedged.block); auditor.Close() })

	metrics := NewMetrics(func(string, string, string, string, float64) {})

	done := make(chan int64, 1)
	go func() {
		offset, err := processLogEntries(cfg, nil, watcher, metrics, auditor, 0)
		require.NoError(t, err)
		done <- offset
	}()

	var offset int64
	select {
	case offset = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ingestion stalled on the audit sink: the read loop is still coupled to it")
	}

	info, err := os.Stat(cfg.LogFilePath)
	require.NoError(t, err)
	// The decoder leaves the byte after the last record it accepted, so the
	// offset lands one newline short of EOF.
	assert.InDelta(t, info.Size(), offset, 1, "the whole log must have been consumed")

	// And the entries really were counted, not skipped on the way past.
	assert.Equal(t, uint64(entries), metrics.TotalRequests.Load(), "all entries must still reach the metrics")
}

// Rotation lives behind the same read loop, so proving it still fires is proving
// that /var/log/ceph stays bounded during a broker outage — the failure that
// actually takes the gateway down.
func TestProcessLogEntries_StillRotatesWhileTheAuditSinkIsWedged(t *testing.T) {
	content := strings.Repeat(entryJSON("rot")+"\n", 64)
	cfg, watcher := auditingFixture(t, content, 1024)
	cfg.ArchiveRotatedLogs = false

	// Trip the age trigger rather than writing a gigabyte: backdate the log
	// past --log-retention-days, which newRotationFixture sets to 1.
	stale := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(cfg.LogFilePath, stale, stale))

	wedged := &recordingAuditor{block: make(chan struct{})}
	auditor := newAsyncAuditor(wedged, 2, nil)
	t.Cleanup(func() { close(wedged.block); auditor.Close() })

	metrics := NewMetrics(func(string, string, string, string, float64) {})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := processLogEntries(cfg, nil, watcher, metrics, auditor, 0)
		require.NoError(t, err)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("rotation stalled on the audit sink")
	}

	info, err := os.Stat(cfg.LogFilePath)
	require.NoError(t, err)
	assert.Less(t, info.Size(), int64(len(content)),
		"rotation must still compact the consumed prefix while the audit sink is wedged")
}
