// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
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

// lastCleanupUnix is the Unix time of the last archive sweep.
var lastCleanupUnix atomic.Int64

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

	// Nothing decoded yet: the whole file is unread, so rotating it away would
	// destroy entries. Let it grow and retry once the reader has caught up —
	// counted, because an ever-growing log needs to be visible.
	if consumed <= 0 {
		opsLogRotationsSkipped.Inc()
		log.Warn().
			Str("file", cfg.LogFilePath).
			Float64("size_mb", fileSizeMB).
			Msg("Rotation due but no entries consumed yet; deferring to avoid discarding unread entries")
		return consumed, false
	}

	if err := rotateLogFile(cfg, watcher, consumed); err != nil {
		log.Error().Err(err).Str("file", cfg.LogFilePath).Msg("Error rotating log file")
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
// RGW holds the ops log open in append mode and keeps writing throughout, so the
// archive copy is done BEFORE the tail is sampled. That ordering is the point of
// this function: the copy is the expensive step, and any byte RGW appends
// between sampling the tail and shortening the file cannot be recovered. Keeping
// the copy out of that window shrinks it from "as long as it takes to duplicate
// the whole file" to a single stat plus a tail read.
//
// A copytruncate scheme cannot be made completely lossless — nothing stops RGW
// appending between those two syscalls. Rotating rarely is therefore part of the
// fix, which is why the size limit defaults high.
func rotateLogFile(cfg OpsLogConfig, watcher *fsnotify.Watcher, cut int64) error {
	file, err := os.OpenFile(cfg.LogFilePath, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("opening log file for rotation: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat'ing log file for rotation: %w", err)
	}
	size := info.Size()

	if cut == cutWholeFile || cut > size {
		cut = size
	}
	if cut <= 0 {
		log.Debug().Str("file", cfg.LogFilePath).Msg("Nothing consumed; skipping rotation")
		return nil
	}

	// Step 1: archive the consumed prefix.
	if err := archivePrefix(cfg, file, cut); err != nil {
		return err
	}

	// Step 2: compact. Everything written after `cut` is still unread, so it has
	// to be preserved; it is moved to offset 0 and the file shortened to match.
	if err := compactTail(file, cut); err != nil {
		return err
	}

	// Step 3: keep the watcher attached across the size change.
	_ = watcher.Remove(cfg.LogFilePath)
	_ = watcher.Add(cfg.LogFilePath)

	sweepOldLogs(cfg)
	return nil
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
	defer dst.Close()

	n, err := io.Copy(dst, io.NewSectionReader(file, 0, cut))
	if err != nil {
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
// that tail, so the reader can resume from offset 0.
func compactTail(file *os.File, cut int64) error {
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat'ing log file before compaction: %w", err)
	}

	tail := make([]byte, info.Size()-cut)
	if len(tail) > 0 {
		if _, err := file.ReadAt(tail, cut); err != nil && err != io.EOF {
			return fmt.Errorf("reading unconsumed tail: %w", err)
		}
	}

	if err := file.Truncate(0); err != nil {
		return fmt.Errorf("truncating log file: %w", err)
	}
	if len(tail) > 0 {
		if _, err := file.WriteAt(tail, 0); err != nil {
			return fmt.Errorf("restoring unconsumed tail: %w", err)
		}
	}
	return nil
}

// sweepOldLogs removes expired archives, at most once per cleanupInterval. The
// sweep walks the whole log directory, so running it on every rotation — as it
// used to — means scanning a directory that rotation itself is filling up.
func sweepOldLogs(cfg OpsLogConfig) {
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
