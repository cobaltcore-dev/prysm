// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newRotationFixture creates a log file with the given content plus a watcher on
// it, and returns a config wired to that path.
func newRotationFixture(t *testing.T, content string, maxSizeMB int64) (OpsLogConfig, *fsnotify.Watcher) {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "radosgw.log")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	watcher, err := fsnotify.NewWatcher()
	require.NoError(t, err)
	t.Cleanup(func() { _ = watcher.Close() })
	require.NoError(t, watcher.Add(path))

	return OpsLogConfig{
		LogFilePath:      path,
		MaxLogFileSize:   maxSizeMB,
		LogRetentionDays: 1,
	}, watcher
}

// archives returns the rotated files in the log directory, sorted.
func archives(t *testing.T, cfg OpsLogConfig) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(cfg.LogFilePath), "radosgw.log.*"))
	require.NoError(t, err)
	return matches
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

// TestRotateLogFile_PreservesUnconsumedTail is the core rotation contract: only
// the bytes the reader has already consumed may be archived and removed. RGW
// appends continuously, so at the moment of rotation there is always a tail that
// prysm has not decoded yet — truncating the whole file discards it unread.
func TestRotateLogFile_PreservesUnconsumedTail(t *testing.T) {
	consumed := entryJSON("t1") + "\n" + entryJSON("t2") + "\n"
	tail := entryJSON("t3") + "\n" + entryJSON("t4")
	cfg, watcher := newRotationFixture(t, consumed+tail, 1)

	require.NoError(t, rotateLogFile(cfg, watcher, int64(len(consumed))))

	assert.Equal(t, tail, readFile(t, cfg.LogFilePath),
		"unconsumed tail must survive rotation and be moved to the front")

	found := archives(t, cfg)
	require.Len(t, found, 1)
	assert.Equal(t, consumed, readFile(t, found[0]),
		"archive must hold exactly the consumed prefix")
}

// TestRotateLogFile_WholeFile covers truncate-on-start, where nothing has been
// consumed but the operator asked for a clean slate.
func TestRotateLogFile_WholeFile(t *testing.T) {
	content := entryJSON("t1") + "\n" + entryJSON("t2") + "\n"
	cfg, watcher := newRotationFixture(t, content, 1)

	require.NoError(t, rotateLogFile(cfg, watcher, cutWholeFile))

	assert.Empty(t, readFile(t, cfg.LogFilePath))
	found := archives(t, cfg)
	require.Len(t, found, 1)
	assert.Equal(t, content, readFile(t, found[0]))
}

// TestRotateLogFile_SkipsWhenNothingConsumed guards the degenerate case: if the
// reader has made no progress, rotating would destroy unread entries, so it must
// not happen at all.
func TestRotateLogFile_SkipsWhenNothingConsumed(t *testing.T) {
	content := entryJSON("t1") + "\n"
	cfg, watcher := newRotationFixture(t, content, 1)

	require.NoError(t, rotateLogFile(cfg, watcher, 0))

	assert.Equal(t, content, readFile(t, cfg.LogFilePath),
		"unread entries must not be discarded")
	assert.Empty(t, archives(t, cfg))
}

// TestRotateLogFile_ArchiveNamesUniqueWithinSameSecond: production rotates
// multiple times per second, and a second-granularity name silently overwrites
// the previous archive.
func TestRotateLogFile_ArchiveNamesUniqueWithinSameSecond(t *testing.T) {
	first := entryJSON("t1") + "\n"
	cfg, watcher := newRotationFixture(t, first, 1)

	require.NoError(t, rotateLogFile(cfg, watcher, cutWholeFile))

	second := entryJSON("t2") + "\n"
	require.NoError(t, os.WriteFile(cfg.LogFilePath, []byte(second), 0o644))
	require.NoError(t, rotateLogFile(cfg, watcher, cutWholeFile))

	found := archives(t, cfg)
	require.Len(t, found, 2, "two rotations in the same second must not overwrite each other")

	var contents []string
	for _, p := range found {
		contents = append(contents, readFile(t, p))
	}
	assert.ElementsMatch(t, []string{first, second}, contents)
}

// TestRotateLogIfNeeded_ReportsNewOffset: after a compaction the unconsumed tail
// sits at the front of the file, so the reader must continue from 0. Returning
// the pre-rotation offset is what makes prysm seek past fresh entries.
func TestRotateLogIfNeeded_ReportsNewOffset(t *testing.T) {
	// 2 MB of entries against a 1 MB limit, so rotation definitely triggers.
	var sb strings.Builder
	for i := 0; sb.Len() < 2<<20; i++ {
		sb.WriteString(entryJSON("t") + "\n")
	}
	cfg, watcher := newRotationFixture(t, sb.String(), 1)
	consumed := int64(sb.Len())

	offset, rotated := rotateLogIfNeeded(cfg, watcher, consumed)

	assert.True(t, rotated)
	assert.Zero(t, offset, "reader must restart at the front of the compacted file")
}

// TestRotateLogIfNeeded_NoRotationKeepsOffset: below the limit nothing moves, so
// the caller's offset must be handed back untouched.
func TestRotateLogIfNeeded_NoRotationKeepsOffset(t *testing.T) {
	content := entryJSON("t1") + "\n"
	cfg, watcher := newRotationFixture(t, content, 1)

	offset, rotated := rotateLogIfNeeded(cfg, watcher, int64(len(content)))

	assert.False(t, rotated)
	assert.Equal(t, int64(len(content)), offset)
	assert.Equal(t, content, readFile(t, cfg.LogFilePath))
	assert.Empty(t, archives(t, cfg))
}

// appendEntries appends uniquely-tagged entries until at least minBytes have
// been written, and returns how many it wrote.
func appendEntries(t *testing.T, path, prefix string, minBytes int) int {
	t.Helper()

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	require.NoError(t, err)
	defer f.Close()

	written, count := 0, 0
	for written < minBytes {
		line := entryJSON(fmt.Sprintf("%s-%d", prefix, count)) + "\n"
		n, err := f.WriteString(line)
		require.NoError(t, err)
		written += n
		count++
	}
	return count
}

// TestProcessLogEntries_NoLossWhenFileRegrowsPastOldOffset reproduces the
// production data loss. processLogEntries rotates at the end of a pass but used
// to return the pre-truncation offset; truncation was then only noticed on the
// next pass via `lastOffset > currentSize`. Under load the file has already
// grown back past that offset, the check does not fire, and the reader seeks
// into the middle of fresh data — skipping every entry before it.
func TestProcessLogEntries_NoLossWhenFileRegrowsPastOldOffset(t *testing.T) {
	const oneMB = 1 << 20

	cfg, watcher := newRotationFixture(t, "", 1) // rotate above 1 MB
	metrics := NewMetrics()

	// Pass 1: more than the rotation limit, so the pass ends by rotating.
	first := appendEntries(t, cfg.LogFilePath, "a", 2*oneMB)
	offset, err := processLogEntries(cfg, nil, watcher, metrics, nil, 0)
	require.NoError(t, err)

	// Refill past the old offset BEFORE the next pass — this is what defeats the
	// size-based truncation check.
	second := appendEntries(t, cfg.LogFilePath, "b", 3*oneMB)
	_, err = processLogEntries(cfg, nil, watcher, metrics, nil, offset)
	require.NoError(t, err)

	assert.Equal(t, uint64(first+second), metrics.TotalRequests.Load(),
		"every entry must be counted exactly once across a rotation")
}
