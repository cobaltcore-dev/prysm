// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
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
		LogFilePath:        path,
		MaxLogFileSize:     maxSizeMB,
		LogRetentionDays:   1,
		ArchiveRotatedLogs: true,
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

// counterValue reads a counter without pulling in prometheus/testutil, which
// would promote prometheus/common from an indirect to a direct dependency.
func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, c.Write(&m))
	return m.GetCounter().GetValue()
}

// TestRotateLogFile_PreservesUnconsumedTail is the core rotation contract: only
// the bytes the reader has already consumed may be archived and removed. RGW
// appends continuously, so at the moment of rotation there is always a tail that
// prysm has not decoded yet — truncating the whole file discards it unread.
func TestRotateLogFile_PreservesUnconsumedTail(t *testing.T) {
	consumed := entryJSON("t1") + "\n" + entryJSON("t2") + "\n"
	tail := entryJSON("t3") + "\n" + entryJSON("t4")
	cfg, watcher := newRotationFixture(t, consumed+tail, 1)

	rotated, err := rotateLogFile(cfg, watcher, int64(len(consumed)))
	require.NoError(t, err)
	require.True(t, rotated)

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

	rotated, err := rotateLogFile(cfg, watcher, cutWholeFile)
	require.NoError(t, err)
	require.True(t, rotated)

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

	rotated, err := rotateLogFile(cfg, watcher, 0)
	require.NoError(t, err)
	require.False(t, rotated)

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

	_, err := rotateLogFile(cfg, watcher, cutWholeFile)
	require.NoError(t, err)

	second := entryJSON("t2") + "\n"
	require.NoError(t, os.WriteFile(cfg.LogFilePath, []byte(second), 0o644))
	_, err = rotateLogFile(cfg, watcher, cutWholeFile)
	require.NoError(t, err)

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

// withCompactLimits temporarily shrinks the compaction bounds so the guard and
// the chunked copy can be exercised without writing tens of megabytes.
func withCompactLimits(t *testing.T, maxTail, bufSize int64) {
	t.Helper()
	oldMax, oldBuf := maxCompactTailBytes, compactBufferBytes
	maxCompactTailBytes, compactBufferBytes = maxTail, bufSize
	t.Cleanup(func() { maxCompactTailBytes, compactBufferBytes = oldMax, oldBuf })
}

// TestRotateLogFile_DeclinesWhenTailExceedsCap: compaction has to move the
// unconsumed tail before the file can be shortened, and every byte RGW appends
// while that happens is lost. A reader that has fallen far behind therefore must
// not trigger a rotation — on a 1 GB log that would be both an enormous loss
// window and (before the streaming copy) a 1 GB allocation.
func TestRotateLogFile_DeclinesWhenTailExceedsCap(t *testing.T) {
	withCompactLimits(t, 64, 1<<20)

	consumed := entryJSON("t1") + "\n"
	tail := strings.Repeat("x", 200) // well past the 64-byte cap
	cfg, watcher := newRotationFixture(t, consumed+tail, 1)

	rotated, err := rotateLogFile(cfg, watcher, int64(len(consumed)))
	require.NoError(t, err)

	assert.False(t, rotated, "rotation must be declined while the reader is behind")
	assert.Equal(t, consumed+tail, readFile(t, cfg.LogFilePath), "file must be left untouched")
	assert.Empty(t, archives(t, cfg))
}

// TestRotateLogFile_PreservesTailLargerThanCopyBuffer exercises the chunked
// in-place move: the tail is relocated to the front a buffer at a time, so the
// loop must not corrupt or truncate it.
func TestRotateLogFile_PreservesTailLargerThanCopyBuffer(t *testing.T) {
	withCompactLimits(t, 1<<20, 64) // 64-byte buffer, many chunks

	consumed := strings.Repeat("c", 500)
	var tailBuilder strings.Builder
	for i := 0; i < 40; i++ {
		tailBuilder.WriteString(fmt.Sprintf("%04d-tail-chunk-marker;", i))
	}
	tail := tailBuilder.String()
	require.Greater(t, len(tail), 64*4, "tail must span several buffers")

	cfg, watcher := newRotationFixture(t, consumed+tail, 1)

	rotated, err := rotateLogFile(cfg, watcher, int64(len(consumed)))
	require.NoError(t, err)
	require.True(t, rotated)

	assert.Equal(t, tail, readFile(t, cfg.LogFilePath))
	found := archives(t, cfg)
	require.Len(t, found, 1)
	assert.Equal(t, consumed, readFile(t, found[0]))
}

// TestRotateLogFile_SkipsArchiveWhenDisabled: archiving is off by default
// because the archive copy runs inside the rotation and inflates the unconsumed
// tail, which is the dominant source of loss. With it off, rotation must still
// preserve the tail - it just drops the consumed prefix instead of copying it.
func TestRotateLogFile_SkipsArchiveWhenDisabled(t *testing.T) {
	consumed := entryJSON("t1") + "\n"
	tail := entryJSON("t2")
	cfg, watcher := newRotationFixture(t, consumed+tail, 1)
	cfg.ArchiveRotatedLogs = false

	rotated, err := rotateLogFile(cfg, watcher, int64(len(consumed)))
	require.NoError(t, err)
	require.True(t, rotated)

	assert.Equal(t, tail, readFile(t, cfg.LogFilePath))
	assert.Empty(t, archives(t, cfg), "no archive may be written when archiving is disabled")
}

// TestRotateLogFile_EmptyFileIsNoOp: truncate-on-start against an empty file is
// not a deferral. It must not warn or move the "reader is behind" counter, which
// would otherwise fire spuriously on every clean start.
func TestRotateLogFile_EmptyFileIsNoOp(t *testing.T) {
	cfg, watcher := newRotationFixture(t, "", 1)

	before := counterValue(t, opsLogRotationsSkipped.WithLabelValues("nothing_consumed"))
	rotated, err := rotateLogFile(cfg, watcher, cutWholeFile)
	require.NoError(t, err)

	assert.False(t, rotated)
	assert.Empty(t, archives(t, cfg))
	assert.Equal(t, before,
		counterValue(t, opsLogRotationsSkipped.WithLabelValues("nothing_consumed")),
		"an empty file is not a deferred rotation")
}

// TestRotateLogFile_DeclineIsObservable pins the Prometheus signal an operator
// alerts on when prysm cannot keep up with the ops log.
func TestRotateLogFile_DeclineIsObservable(t *testing.T) {
	withCompactLimits(t, 64, 1<<20)

	consumed := entryJSON("t1") + "\n"
	cfg, watcher := newRotationFixture(t, consumed+strings.Repeat("x", 200), 1)

	before := counterValue(t, opsLogRotationsSkipped.WithLabelValues("tail_too_large"))
	rotated, err := rotateLogFile(cfg, watcher, int64(len(consumed)))
	require.NoError(t, err)
	require.False(t, rotated)

	assert.Equal(t, before+1,
		counterValue(t, opsLogRotationsSkipped.WithLabelValues("tail_too_large")))
}

// TestCompactTail_CorrectWhenTailOverlapsPrefix exercises the overlapping case
// of the in-place move: a tail longer than the consumed prefix means the
// destination range runs past the start of the source range. The copy is only
// safe because the read head stays exactly `cut` bytes ahead of the write head.
func TestCompactTail_CorrectWhenTailOverlapsPrefix(t *testing.T) {
	withCompactLimits(t, 1<<20, 7) // tiny buffer, many overlapping chunks

	consumed := "0123456789" // cut = 10, far shorter than the tail
	var sb strings.Builder
	for i := 0; i < 50; i++ {
		sb.WriteString(fmt.Sprintf("<%03d>", i))
	}
	tail := sb.String()
	require.Greater(t, len(tail), len(consumed), "tail must overlap the prefix region")

	cfg, watcher := newRotationFixture(t, consumed+tail, 1)
	cfg.ArchiveRotatedLogs = false

	rotated, err := rotateLogFile(cfg, watcher, int64(len(consumed)))
	require.NoError(t, err)
	require.True(t, rotated)

	assert.Equal(t, tail, readFile(t, cfg.LogFilePath))
}

// entryJSONBucket gives every entry a unique bucket, so the per-bucket counters
// become a per-entry ledger: a count above 1 is a duplicate, a missing key is a
// lost entry.
func entryJSONBucket(i int) string {
	return fmt.Sprintf(
		`{"trans_id":"tx%06d","operation":"get_obj","bucket":"b%06d","user":"proj$proj","http_status":"200","total_time":1}`,
		i, i,
	)
}

// TestProcessLogEntries_ConcurrentWriterAcrossRotations is the production shape:
// RadosGW appending flush batches (several entries, ONE trailing newline) while
// the reader drains and rotates underneath it.
//
// Duplicates must be impossible - double counting an SLI is worse than missing a
// sample, and an offset that is wrong after compaction produces exactly that.
// Loss is bounded rather than zero: copytruncate cannot be made perfectly
// lossless, because nothing stops RGW appending between the last stat and the
// truncate. The catch-up rounds in compactTail shrink that remainder to at most
// a partial record per rotation.
func TestProcessLogEntries_ConcurrentWriterAcrossRotations(t *testing.T) {
	const (
		totalEntries  = 91000
		burstEntries  = 13000 // ~1.4 MB, comfortably past the 1 MB limit
		wantRotations = 5
	)

	cfg, watcher := newRotationFixture(t, "", 1) // 1 MB limit -> repeated rotations
	cfg.ArchiveRotatedLogs = false
	cfg.MetricsConfig = MetricsConfig{TrackRequestsPerBucket: true}
	metrics := NewMetrics()
	rotationsBefore := counterValue(t, opsLogRotations.WithLabelValues("size"))

	f, err := os.OpenFile(cfg.LogFilePath, os.O_WRONLY|os.O_APPEND, 0o644)
	require.NoError(t, err)
	defer f.Close()

	// tick lets the writer pace itself against the reader, so the number of
	// rotations does not depend on how fast either side happens to run (the
	// race detector slows the decoder down by several times).
	tick := make(chan struct{}, 1)
	done := make(chan struct{})

	go func() {
		defer close(done)

		i, batchNo := 0, 0
		writeBatch := func() bool {
			var sb strings.Builder
			for j := 0; j <= batchNo%8 && i < totalEntries; j++ {
				sb.WriteString(entryJSONBucket(i))
				i++
			}
			batchNo++
			sb.WriteString("\n") // one newline per batch, as RGW does
			_, err := f.WriteString(sb.String())
			return err == nil
		}

		for i < totalEntries {
			// Burst past the rotation threshold so the next reader pass rotates.
			for target := min(i+burstEntries, totalEntries); i < target; {
				if !writeBatch() {
					return
				}
			}
			// Then keep dribbling until the reader finishes a pass, so there is
			// always a live tail for the compaction to preserve.
			for dribbling := true; dribbling && i < totalEntries; {
				select {
				case <-tick:
					dribbling = false
				default:
					if !writeBatch() {
						return
					}
					time.Sleep(time.Millisecond)
				}
			}
		}
	}()

	var offset int64
	writerDone, stable := false, 0
	for stable < 2 {
		select {
		case <-done:
			writerDone = true
		default:
		}
		time.Sleep(10 * time.Millisecond) // let the dribble overlap compaction

		next, err := processLogEntries(cfg, nil, watcher, metrics, nil, offset)
		require.NoError(t, err)

		select { // release the writer's next burst
		case tick <- struct{}{}:
		default:
		}

		if next == offset && writerDone {
			stable++
		} else {
			stable = 0
		}
		offset = next
	}

	received, duplicated := 0, 0
	metrics.RequestsByBucket.Range(func(_, v any) bool {
		received++
		if v.(*atomic.Uint64).Load() > 1 {
			duplicated++
		}
		return true
	})

	rotations := counterValue(t, opsLogRotations.WithLabelValues("size")) - rotationsBefore
	lost := totalEntries - received
	t.Logf("wrote=%d received=%d lost=%d (%.4f%%) duplicated=%d rotations=%.0f",
		totalEntries, received, lost, 100*float64(lost)/totalEntries, duplicated, rotations)

	require.GreaterOrEqual(t, rotations, float64(wantRotations),
		"the test must exercise rotation repeatedly")
	assert.Zero(t, duplicated, "no entry may be counted twice")
	assert.LessOrEqual(t, lost, totalEntries/1000,
		"loss across rotations must stay far below 0.1%%")
}

// shortWriteAt wraps a file and lets only `budget` bytes through in total,
// returning a partial count together with an error on the write that runs out —
// the shape pwrite has on a volume that fills up mid-write.
type shortWriteAt struct {
	f      *os.File
	budget int64
	wrote  int64
}

var errNoSpace = errors.New("no space left on device")

func (w *shortWriteAt) ReadAt(p []byte, off int64) (int, error) { return w.f.ReadAt(p, off) }

func (w *shortWriteAt) WriteAt(p []byte, off int64) (int, error) {
	room := w.budget - w.wrote
	if room <= 0 {
		return 0, errNoSpace
	}
	if int64(len(p)) > room {
		n, _ := w.f.WriteAt(p[:room], off)
		w.wrote += int64(n)
		return n, errNoSpace
	}
	n, err := w.f.WriteAt(p, off)
	w.wrote += int64(n)
	return n, err
}

// TestMoveRange_CountsBytesActuallyWritten pins the contract abortCompaction's
// safety argument rests on. WriteAt can report bytes written alongside its
// error, and those bytes are already in the file; counting only fully-written
// chunks under-reports the write head, which makes abortCompaction conclude the
// source region is still intact when part of it has been overwritten. The caller
// then keeps an offset pointing into shifted data: silent corruption and
// duplicate entries, reported as a clean "nothing happened".
func TestMoveRange_CountsBytesActuallyWritten(t *testing.T) {
	withCompactLimits(t, 1<<20, 7) // 7-byte chunks, so the budget lands mid-chunk

	dir := t.TempDir()
	path := filepath.Join(dir, "radosgw.log")
	require.NoError(t, os.WriteFile(path, []byte("0123456789ABCDEFGHIJKLMNOPQRST"), 0o644))

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close()

	// One full 7-byte chunk, then 5 of the next 7 before running out.
	w := &shortWriteAt{f: f, budget: 12}

	const cut = 10
	moved, err := moveRange(w, cut, 0, 20)
	require.Error(t, err, "the short write must surface")
	assert.Equal(t, w.wrote, moved,
		"moveRange must report bytes written, not bytes fully chunked")
	assert.Greater(t, moved, int64(cut),
		"the write head passed cut, so abortCompaction must not report the source as intact")
}

// TestCompactTail_CatchesUpWithConcurrentAppends covers the catch-up rounds.
// Round 0 moves the tail that existed when rotation started; everything RGW
// appends while it runs is still beyond the write head when it ends, so the
// later rounds pick it up instead of the final truncate discarding it. Those
// rounds only ever see bytes that arrived mid-rotation, so without the hook
// nothing exercises them — mutation testing confirmed the whole suite passed
// with the catch-up disabled, and with later rounds reading from the wrong
// offset.
func TestCompactTail_CatchesUpWithConcurrentAppends(t *testing.T) {
	withCompactLimits(t, 1<<20, 16) // small buffer, several chunks per round

	dir := t.TempDir()
	path := filepath.Join(dir, "radosgw.log")
	prefix := strings.Repeat("P", 30) // the consumed part
	tail0 := "<round0-tail-bytes-aaaaaaaaaaaa>"
	require.NoError(t, os.WriteFile(path, []byte(prefix+tail0), 0o644))

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close()

	// Appended by RGW (O_APPEND, so always at EOF) after each round.
	appends := []string{"<round1-arrival-bbbbbbbb>", "<round2-arrival-cc>", "<r3-d>"}

	appender, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	require.NoError(t, err)
	defer appender.Close()

	var rounds []int
	compactRoundHook = func(round int) {
		rounds = append(rounds, round)
		if round < len(appends) {
			_, werr := appender.WriteString(appends[round])
			require.NoError(t, werr)
		}
	}
	t.Cleanup(func() { compactRoundHook = nil })

	compacted, err := compactTail(f, int64(len(prefix)))
	require.NoError(t, err)
	require.True(t, compacted)

	want := tail0 + strings.Join(appends, "")
	assert.Equal(t, want, readFile(t, path),
		"every round must land its bytes contiguously after the previous round's")
	assert.Equal(t, []int{0, 1, 2, 3}, rounds,
		"all four catch-up rounds must run while appends keep arriving")
}

// TestRotateLogFile_DeclinesWhenOffsetPastEOF: an offset beyond the end of the
// file means the file shrank under the reader, so nothing in what is there now
// has been read. Treating that offset as "everything consumed" archives and
// discards a file nobody has seen.
func TestRotateLogFile_DeclinesWhenOffsetPastEOF(t *testing.T) {
	content := entryJSON("t1") + "\n" + entryJSON("t2") + "\n"
	cfg, watcher := newRotationFixture(t, content, 1)

	before := counterValue(t, opsLogRotationsSkipped.WithLabelValues("offset_past_eof"))
	rotated, err := rotateLogFile(cfg, watcher, int64(len(content))+500)
	require.NoError(t, err)

	assert.False(t, rotated, "a stale offset must not authorise discarding the file")
	assert.Equal(t, content, readFile(t, cfg.LogFilePath))
	assert.Empty(t, archives(t, cfg))
	assert.Equal(t, before+1,
		counterValue(t, opsLogRotationsSkipped.WithLabelValues("offset_past_eof")))
}

// TestSweepOldLogs_KeepsArchivesWhenRetentionDisabled: with retention at 0,
// deleteOldLogs compares every archive against an age of zero and removes all of
// them, including the one the current rotation just wrote. Zero already means
// "disabled" for rotation by age, so it has to mean the same here.
func TestSweepOldLogs_KeepsArchivesWhenRetentionDisabled(t *testing.T) {
	consumed := entryJSON("t1") + "\n"
	cfg, watcher := newRotationFixture(t, consumed+entryJSON("t2"), 1)
	cfg.LogRetentionDays = 0

	rotated, err := rotateLogFile(cfg, watcher, int64(len(consumed)))
	require.NoError(t, err)
	require.True(t, rotated)

	// deleteOldLogs runs in a goroutine; give it room to do the wrong thing.
	time.Sleep(100 * time.Millisecond)
	assert.Len(t, archives(t, cfg), 1, "retention 0 must not delete the fresh archive")
}

// TestCompactTail_CountsBytesLostInTheRotationWindow: whatever RGW appends after
// the last catch-up round is discarded by the truncate, and copytruncate cannot
// avoid that. The size of the window is therefore the honest measure of this
// rotation scheme, so it has to reach Prometheus rather than live in a comment -
// unmeasured intake loss is precisely what made the production shortfall so hard
// to attribute in the first place.
func TestCompactTail_CountsBytesLostInTheRotationWindow(t *testing.T) {
	withCompactLimits(t, 1<<20, 1<<20)

	dir := t.TempDir()
	path := filepath.Join(dir, "radosgw.log")
	prefix := strings.Repeat("P", 20)
	require.NoError(t, os.WriteFile(path, []byte(prefix+"tail-that-gets-moved"), 0o644))

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close()

	appender, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	require.NoError(t, err)
	defer appender.Close()

	// Round 0 moves the whole tail (the buffer is larger than it), so round 1
	// finds nothing pending and breaks. Appending from round 1 onwards therefore
	// writes into the window between the last stat and the truncate - the one
	// place no catch-up round can reach.
	lateArrival := "<arrived-too-late-to-be-rescued>"
	compactRoundHook = func(round int) {
		if round == 1 {
			_, werr := appender.WriteString(lateArrival)
			require.NoError(t, werr)
		}
	}
	t.Cleanup(func() { compactRoundHook = nil })

	before := counterValue(t, opsLogBytesDiscarded.WithLabelValues("rotation_window"))
	compacted, err := compactTail(f, int64(len(prefix)))
	require.NoError(t, err)
	require.True(t, compacted)

	assert.Equal(t, "tail-that-gets-moved", readFile(t, path),
		"the late arrival is lost - that is the window being measured")
	assert.Equal(t, before+float64(len(lateArrival)),
		counterValue(t, opsLogBytesDiscarded.WithLabelValues("rotation_window")),
		"every discarded byte must be counted")
}

// TestCompactTail_NoLossReportedWhenNothingIsDiscarded is the other half of the
// contract: a counter that ticks on every clean rotation is worse than none,
// because it would hide the real signal in noise.
func TestCompactTail_NoLossReportedWhenNothingIsDiscarded(t *testing.T) {
	withCompactLimits(t, 1<<20, 1<<20)

	dir := t.TempDir()
	path := filepath.Join(dir, "radosgw.log")
	prefix := strings.Repeat("P", 20)
	require.NoError(t, os.WriteFile(path, []byte(prefix+"quiet-tail"), 0o644))

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close()

	before := counterValue(t, opsLogBytesDiscarded.WithLabelValues("rotation_window"))
	compacted, err := compactTail(f, int64(len(prefix)))
	require.NoError(t, err)
	require.True(t, compacted)

	assert.Equal(t, "quiet-tail", readFile(t, path))
	assert.Equal(t, before,
		counterValue(t, opsLogBytesDiscarded.WithLabelValues("rotation_window")),
		"an idle writer means a lossless rotation, and the counter must say so")
}
