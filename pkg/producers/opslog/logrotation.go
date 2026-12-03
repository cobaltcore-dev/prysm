// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/rs/zerolog/log"
)

// cutWholeFile asks rotateLogFile to archive the entire file and leave it empty,
// regardless of how much has been consumed. Only truncate-on-start may use it:
// the operator has explicitly asked to begin from a clean slate.
const cutWholeFile int64 = -1

// cleanupInterval bounds how often old archives are swept. The sweep globs and
// stats the whole log directory, so it must not run per rotation.
const cleanupInterval = time.Hour

// Compaction bounds. Both are variables only so tests can shrink them.
var (
	// maxCompactTailBytes is the largest unconsumed tail compaction will move.
	//
	// Compaction has to relocate the tail before the file can be shortened, and
	// every byte RGW appends while that runs is lost. A reader that has fallen
	// behind can leave a tail approaching the whole file — on a 1 GB log that is
	// a multi-second loss window and a lot of pointless I/O. Above this bound the
	// rotation is declined and retried once the reader has caught up; the log
	// grows in the meantime, which radosgw_opslog_rotations_skipped_total makes
	// visible.
	//
	// The bound is exact only with archiving off. With --archive-rotated-logs the
	// archive copy runs between this check and the move, and RGW keeps appending
	// throughout it, so the tail actually moved can be several times this — one
	// more reason that flag defaults to off. Memory is unaffected either way; the
	// move is chunked through compactBufferBytes.
	maxCompactTailBytes int64 = 32 << 20 // 32 MiB

	// compactBufferBytes is the fixed working buffer for the in-place move, so
	// memory use does not scale with the tail.
	compactBufferBytes int64 = 1 << 20 // 1 MiB

	// compactCatchUpRounds bounds the catch-up loop in compactTail. Each round
	// only has to move what RGW appended during the previous one, so the
	// remainder shrinks by roughly the ratio of write throughput to ingest rate
	// per round; four rounds is far more than enough to get under one entry.
	compactCatchUpRounds = 4
)

// compactRoundHook runs after each catch-up round and is nil in production. It
// exists because the rounds after the first only ever move bytes that arrived
// while the previous one was running, which no test can produce on purpose
// without a seam here — and mutation-testing the loop without one showed every
// test still passing with the catch-up disabled, or reading from the wrong
// offset in later rounds.
var compactRoundHook func(round int)

// lastCleanupUnix is the Unix time of the last archive sweep.
var lastCleanupUnix atomic.Int64

// declineWarnInterval rate-limits the "rotation deferred" warnings. While the
// reader is behind, the rotation stays due and is re-evaluated on every write
// event, so an unthrottled warning there is a log storm at production request
// rates — the same shape as the parse-error storm. The
// radosgw_opslog_rotations_skipped_total counters carry the signal; the log line
// only has to say it out loud occasionally.
const declineWarnInterval = time.Minute

// lastDeclineWarn is read and written only from rotateLogFile, which holds
// rotationMu for its whole body, so it needs no synchronisation of its own.
var lastDeclineWarn time.Time

func shouldWarnDecline() bool {
	now := time.Now()
	if !lastDeclineWarn.IsZero() && now.Sub(lastDeclineWarn) < declineWarnInterval {
		return false
	}
	lastDeclineWarn = now
	return true
}

// rotationMu serializes rotations. Both the watch loop and the truncate-on-start
// path reach rotateLogFile, and two compactions interleaving their in-place
// moves over the same file would corrupt it.
var rotationMu sync.Mutex

// rotateLogIfNeeded rotates the ops log when it has outgrown the size limit or
// aged out.
//
// consumed is the offset up to which the caller has decoded entries. Bytes at or
// after it have NOT been processed yet and must survive rotation: RGW appends
// continuously, so there is always such a tail.
//
// It returns the offset the reader must continue from, and whether a rotation
// happened. After a rotation the unconsumed tail has been moved to the front of
// the file, so the reader restarts at 0 — returning the pre-rotation offset
// instead makes the reader seek past fresh entries once the file has grown back
// past it, which silently loses everything in between.
func rotateLogIfNeeded(cfg OpsLogConfig, watcher *fsnotify.Watcher, consumed int64) (int64, bool) {
	fileInfo, err := os.Stat(cfg.LogFilePath)
	if err != nil {
		log.Error().Err(err).Str("file", cfg.LogFilePath).Msg("Error getting log file info")
		return consumed, false
	}

	fileSizeMB := float64(fileInfo.Size()) / (1024 * 1024) // Convert bytes to MB
	maxSizeMB := float64(cfg.MaxLogFileSize)

	trigger := ""

	// Check if the log file should be rotated due to size
	if maxSizeMB > 0 && fileSizeMB >= maxSizeMB {
		log.Warn().
			Str("file", cfg.LogFilePath).
			Float64("size_mb", fileSizeMB).
			Float64("max_size_mb", maxSizeMB).
			Msg("Rotating log due to size limit")
		trigger = "size"
	}

	// Check if the log file should be rotated due to age
	logFileAgeHours := time.Since(fileInfo.ModTime()).Hours()
	if trigger == "" && cfg.LogRetentionDays > 0 && logFileAgeHours >= float64(cfg.LogRetentionDays*24) {
		log.Warn().
			Str("file", cfg.LogFilePath).
			Float64("age_hours", logFileAgeHours).
			Msg("Rotating log due to age limit")
		trigger = "age"
	}

	if trigger == "" {
		return consumed, false
	}

	// `rotated` is authoritative for the offset even when an error came back:
	// once the file has been compacted, the only position the reader can trust
	// is the front of it.
	rotated, err := rotateLogFile(cfg, watcher, consumed)
	if err != nil {
		log.Error().Err(err).Bool("compacted", rotated).Str("file", cfg.LogFilePath).Msg("Error rotating log file")
	}
	if !rotated {
		// Nothing moved, so the caller's offset still stands. Either the reader
		// is behind and rotation was deferred, or it failed before touching the
		// file — in both cases the log keeps growing until the next attempt.
		return consumed, false
	}

	opsLogRotations.WithLabelValues(trigger).Inc()
	log.Info().Str("file", cfg.LogFilePath).Msg("Log file rotated successfully")
	return 0, true
}

// rotateLogFile archives the part of the ops log the reader has already consumed
// and compacts whatever came after it to the front of the file.
//
// cut is that consumed offset; pass cutWholeFile to archive everything and leave
// an empty file.
//
// RGW holds the ops log open in append mode and keeps writing throughout, so a
// copytruncate scheme can never be completely lossless: whatever is appended
// between sampling the tail and shortening the file is gone. The size of that
// window is the duration of the compaction, which is why the tail is capped and
// why archiving — the one step that makes the tail grow — is optional.
//
// It reports whether the file was compacted. Rotation is declined, with no
// error, whenever doing it would cost more than waiting: when nothing has been
// consumed, or when the unconsumed tail is too large to move cheaply.
func rotateLogFile(cfg OpsLogConfig, watcher *fsnotify.Watcher, cut int64) (bool, error) {
	rotationMu.Lock()
	defer rotationMu.Unlock()

	file, err := os.OpenFile(cfg.LogFilePath, os.O_RDWR, 0)
	if err != nil {
		return false, fmt.Errorf("opening log file for rotation: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return false, fmt.Errorf("stat'ing log file for rotation: %w", err)
	}
	size := info.Size()

	// An empty log is already in the desired state. This is the normal case for
	// truncate-on-start, so it must not look like a deferred rotation.
	if size == 0 {
		return false, nil
	}

	if cut == cutWholeFile {
		cut = size
	}

	// The reader's offset sits past the end of the file, so the file shrank
	// underneath it — an external rotation on the same path, or a stat taken
	// before this call blocked on rotationMu. Clamping to size here would read as
	// "everything consumed" and archive away a file that has in fact not been
	// read at all. Decline instead: the reader detects the shrink on its next
	// pass (lastOffset > currentSize) and restarts from 0.
	if cut > size {
		opsLogRotationsSkipped.WithLabelValues("offset_past_eof").Inc()
		if shouldWarnDecline() {
			log.Warn().
				Str("file", cfg.LogFilePath).
				Int64("consumed_offset", cut).
				Int64("size", size).
				Msg("Rotation due but the reader's offset is past the end of the file; deferring")
		}
		return false, nil
	}

	// Nothing decoded yet: the whole file is unread, so rotating would destroy
	// entries. Let it grow and retry once the reader has caught up.
	if cut <= 0 {
		opsLogRotationsSkipped.WithLabelValues("nothing_consumed").Inc()
		if shouldWarnDecline() {
			log.Warn().
				Str("file", cfg.LogFilePath).
				Int64("size", size).
				Msg("Rotation due but no entries consumed yet; deferring to avoid discarding unread entries")
		}
		return false, nil
	}

	// The reader is behind: moving this much tail would open a long window in
	// which concurrently appended entries are lost. Waiting is cheaper.
	if tailLen := size - cut; tailLen > maxCompactTailBytes {
		opsLogRotationsSkipped.WithLabelValues("tail_too_large").Inc()
		if shouldWarnDecline() {
			log.Warn().
				Str("file", cfg.LogFilePath).
				Int64("unconsumed_bytes", tailLen).
				Int64("limit", maxCompactTailBytes).
				Msg("Rotation due but reader is too far behind; deferring compaction")
		}
		return false, nil
	}

	// Step 1: optionally archive the consumed prefix. This copy runs while RGW
	// keeps appending, so it directly lengthens the tail that step 2 then has to
	// move — which is why it is off by default.
	if cfg.ArchiveRotatedLogs {
		if err := archivePrefix(cfg, file, cut); err != nil {
			// Carry on and compact anyway. These bytes have already been decoded,
			// so the archive is a convenience copy and not the data path — and the
			// usual reason it fails is a full volume, where declining to shorten
			// the log is precisely the thing that makes the situation worse.
			log.Error().Err(err).Str("file", cfg.LogFilePath).
				Msg("Failed to archive the consumed ops-log prefix; compacting anyway")
		}
	}

	// Step 2: compact. Everything written after `cut` is still unread, so it has
	// to be preserved; it is moved to offset 0 and the file shortened to match.
	compacted, err := compactTail(file, cut)
	if compacted {
		// Compaction rewrites the file in place, so the inode — and with it the
		// inotify watch — survives; re-arming is belt and braces, and fsnotify's
		// Add is idempotent for a path already watched. It must NOT be a
		// Remove/Add pair: a Remove that succeeds followed by an Add that fails
		// (inotify watch limits, for one) leaves prysm permanently deaf with no
		// trace, which is strictly worse than the size change it was guarding
		// against.
		if err := watcher.Add(cfg.LogFilePath); err != nil {
			log.Error().Err(err).Str("file", cfg.LogFilePath).
				Msg("Failed to re-arm the ops-log watch after rotation; new entries may go unnoticed")
		}
		sweepOldLogs(cfg)
	}
	return compacted, err
}

// archivePrefix copies file[0:cut) into a timestamped archive next to the log.
//
// The archive name carries nanosecond precision: production rotates several
// times per second, and a second-granularity name silently overwrote the
// previous archive.
func archivePrefix(cfg OpsLogConfig, file *os.File, cut int64) error {
	logDir := filepath.Dir(cfg.LogFilePath)
	timestamp := time.Now().Format("20060102-150405.000000000")
	archivePath := filepath.Join(logDir, "radosgw.log."+timestamp)

	dst, err := os.OpenFile(archivePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("creating rotated log file: %w", err)
	}

	n, err := io.Copy(dst, io.NewSectionReader(file, 0, cut))
	closeErr := dst.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		// Leave no half-written archive behind: the usual cause is a full
		// volume, and accumulating partial copies there makes it worse.
		if rmErr := os.Remove(archivePath); rmErr != nil {
			log.Warn().Err(rmErr).Str("file", archivePath).Msg("Failed to remove incomplete archive")
		}
		return fmt.Errorf("copying log contents to rotated file: %w", err)
	}
	opsLogBytesArchived.Add(float64(n))

	log.Info().
		Str("rotatedLogPath", archivePath).
		Int64("bytes", n).
		Msg("Archived consumed ops-log prefix")
	return nil
}

// compactTail moves file[cut:] to the front of the file and shortens the file to
// that tail, so the reader can resume from offset 0. It reports whether the file
// was actually changed, which is what tells the caller whether its old offset is
// still usable.
func compactTail(file *os.File, cut int64) (bool, error) {
	// Catch-up loop. Whatever RGW appends while a round is moving bytes is still
	// beyond the write head when that round ends, so instead of truncating it
	// away the next round picks it up. Each round only has to move what arrived
	// during the previous one, and moving is far faster than RGW can write, so
	// the remainder shrinks geometrically — a few rounds take it below the size
	// of a single entry. The bound keeps this terminating even if that ever
	// stops being true.
	var moved int64
	for round := 0; round < compactCatchUpRounds; round++ {
		info, err := file.Stat()
		if err != nil {
			return abortCompaction(file, moved, cut,
				fmt.Errorf("stat'ing log file during compaction: %w", err))
		}

		pending := info.Size() - cut - moved
		if pending > 0 {
			n, err := moveRange(file, cut+moved, moved, pending)
			moved += n
			if err != nil {
				return abortCompaction(file, moved, cut, err)
			}
		}

		// The seam fires on every round, including the one that finds nothing
		// pending — that round is where the real loss window opens, between its
		// stat and the truncate below, so a test has to be able to write into it.
		if compactRoundHook != nil {
			compactRoundHook(round)
		}

		if pending <= 0 {
			break
		}
	}

	// Shorten to what was moved. Only bytes appended since the last stat are
	// discarded, which after the catch-up rounds is at most a partial record.
	//
	// The clamp covers the file being shortened underneath us — an operator with
	// a stray logrotate on the same path, say. Truncate to a length above the
	// current size does not shorten the file, it extends it with NUL bytes, which
	// would feed the decoder garbage it can only recover from by resyncing.
	if info, err := file.Stat(); err == nil {
		if moved > info.Size() {
			moved = info.Size()
		}
		// Count what this truncate drops unread. This is the one loss copytruncate
		// cannot design away, so it has to be measurable rather than asserted: it
		// is what tells an operator whether the catch-up rounds are in fact
		// keeping the window below an entry, or whether RGW is outrunning them.
		if lost := info.Size() - cut - moved; lost > 0 {
			opsLogBytesDiscarded.WithLabelValues("rotation_window").Add(float64(lost))
		}
	}
	if err := file.Truncate(moved); err != nil {
		// The file could not be shortened, so everything past `moved` is still a
		// stale copy of the tail that was just relocated, and a reader restarting
		// at 0 will decode part of it a second time. That is accepted knowingly:
		// the alternatives are to keep the old offset (which loses the head of the
		// tail AND still duplicates) or to empty the file (which throws away up to
		// maxCompactTailBytes of undelivered audit events). ftruncate on an open
		// read-write fd essentially only fails on I/O errors, so if this is
		// reached the volume is in trouble regardless — hence the loud error.
		log.Error().Err(err).Int64("moved", moved).Int64("cut", cut).
			Msg("Could not shorten the ops log after compacting; some entries may be counted twice")
		return moved > cut, fmt.Errorf("truncating log file: %w", err)
	}
	return true, nil
}

// randomAccessFile is the slice of *os.File that moveRange needs. It exists so
// a test can inject a short write — the one failure mode the abort invariant
// below depends on getting right.
type randomAccessFile interface {
	io.ReaderAt
	io.WriterAt
}

// moveRange relocates length bytes from src to dst inside the same file using a
// fixed buffer.
//
// The copy runs forward without a temporary file because dst is always below
// src: the read head stays exactly (src-dst) bytes ahead of the write head, and
// a chunk is written only after it has been read, so a write can never reach a
// byte that has not been read yet — whatever the chunk size.
//
// The returned count is bytes WRITTEN, not bytes read. That distinction is the
// whole contract: abortCompaction decides whether the source region is still
// intact by comparing this count against cut, so under-reporting it — as
// discarding WriteAt's own count would on a short write — makes it conclude the
// source is untouched when part of it has in fact been overwritten, and the
// caller then resumes from an offset pointing into shifted data.
func moveRange(file randomAccessFile, src, dst, length int64) (int64, error) {
	buf := make([]byte, min(compactBufferBytes, max(length, 1)))

	var done int64
	for done < length {
		chunk := min(int64(len(buf)), length-done)

		// ReadAt may return a short read together with an error, so the write is
		// driven by n rather than by chunk — writing the untouched remainder of
		// the buffer would inject stale bytes into the log.
		n, readErr := file.ReadAt(buf[:chunk], src+done)
		if n > 0 {
			// WriteAt can report bytes written alongside its error (a volume
			// filling up mid-write is the realistic case), and those bytes are
			// already in the file.
			w, writeErr := file.WriteAt(buf[:n], dst+done)
			done += int64(w)
			if writeErr != nil {
				return done, fmt.Errorf("restoring unconsumed tail: %w", writeErr)
			}
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return done, fmt.Errorf("reading unconsumed tail: %w", readErr)
		}
		if n == 0 {
			// No progress and no hard error: the file is shorter than the stat
			// reported. Settle for what was actually moved.
			break
		}
	}
	return done, nil
}

// abortCompaction leaves a half-moved file in a state the reader can trust.
//
// While the write head has not passed `cut`, the source region [cut, size) is
// still untouched, so reporting "not compacted" is lossless: the caller keeps
// its offset and nothing is discarded. Once the write head has passed `cut` the
// source has been partially overwritten and the compacted layout is the only
// consistent one left, so the file is shortened to the bytes that did move and
// the caller must restart at 0. Those bytes are intact — every increment of
// `moved` followed a successful write — so the log is left valid, just short of
// whatever had not been relocated yet.
func abortCompaction(file *os.File, moved, cut int64, cause error) (bool, error) {
	if moved <= cut {
		return false, cause
	}
	// Unlike the ordinary rotation window, this discards the whole unrelocated
	// remainder of the tail — up to maxCompactTailBytes, not a partial record —
	// so it must never be inferred from the same counter as the normal case.
	if info, err := file.Stat(); err == nil {
		if lost := info.Size() - cut - moved; lost > 0 {
			opsLogBytesDiscarded.WithLabelValues("aborted_compaction").Add(float64(lost))
		}
	}
	if err := file.Truncate(moved); err != nil {
		log.Error().Err(err).Msg("Failed to shorten ops log after a partial compaction")
	}
	return true, cause
}

// sweepOldLogs removes expired archives, at most once per cleanupInterval. The
// sweep walks the whole log directory, so running it on every rotation — as it
// used to — means scanning a directory that rotation itself is filling up.
func sweepOldLogs(cfg OpsLogConfig) {
	// Retention disabled. Without this, deleteOldLogs compares against an age of
	// zero and deletes every archive it finds, including the one this rotation
	// just wrote — the same reading of 0 that already disables rotation by age.
	if cfg.LogRetentionDays <= 0 {
		return
	}

	now := time.Now().Unix()
	last := lastCleanupUnix.Load()
	if last != 0 && now-last < int64(cleanupInterval.Seconds()) {
		return
	}
	if !lastCleanupUnix.CompareAndSwap(last, now) {
		return // another rotation is already sweeping
	}
	go deleteOldLogs(cfg)
}

func deleteOldLogs(cfg OpsLogConfig) {
	// Define the directory and pattern for rotated logs
	logDir := filepath.Dir(cfg.LogFilePath)
	logPattern := filepath.Join(logDir, "radosgw.log.*")

	// Get the current time
	now := time.Now()

	// Get a list of matching log files
	files, err := filepath.Glob(logPattern)
	if err != nil {
		log.Error().Err(err).Msg("Error finding rotated log files")
		return
	}

	// Iterate over matched files
	for _, path := range files {
		info, err := os.Lstat(path) // Use Lstat to handle symbolic links
		if err != nil {
			log.Warn().Err(err).Str("file", path).Msg("Skipping file due to error accessing metadata")
			continue
		}

		// Skip directories
		if info.IsDir() {
			continue
		}

		// Check the file's modification time
		if now.Sub(info.ModTime()).Hours() > float64(cfg.LogRetentionDays*24) {
			// Attempt to delete old log file
			if err := os.Remove(path); err != nil {
				log.Warn().Err(err).Str("file", path).Msg("Failed to delete old log file (might be in use or permissions issue)")
			} else {
				log.Info().Str("file", path).Msg("Successfully deleted old log file")
			}
		}
	}
}
