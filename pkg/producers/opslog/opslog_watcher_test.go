// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// RGW creates the ops-log file lazily, on the first logged operation. A sidecar
// that starts together with its RGW therefore finds no file at all, and the
// producer used to give up and exit, which CrashLoopBackOffs the pod until RGW
// happens to log something.

func TestWaitForLogFile_ReturnsWhenFileAlreadyExists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ops.log")
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	assert.NoError(t, waitForLogFile(ctx, path, time.Millisecond))
}

func TestWaitForLogFile_WaitsForFileToAppear(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ops.log")

	go func() {
		time.Sleep(80 * time.Millisecond)
		_ = os.WriteFile(path, []byte("{}\n"), 0o600)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	assert.NoError(t, waitForLogFile(ctx, path, 5*time.Millisecond))
	assert.FileExists(t, path)
}

func TestWaitForLogFile_StopsOnContextCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "never-created.log")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := waitForLogFile(ctx, path, 5*time.Millisecond)

	assert.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second, "must not block past cancellation")
}

func TestWaitForLogFile_RejectsEmptyPath(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	// An empty path can never appear, so it is a configuration error rather than
	// something to wait for.
	assert.Error(t, waitForLogFile(ctx, "", time.Millisecond))
}

// fastLogFileWait shortens the startup poll so the watcher tests do not pay the
// production interval.
func fastLogFileWait(t *testing.T) {
	t.Helper()
	previous := logFileWaitInterval
	logFileWaitInterval = 5 * time.Millisecond
	t.Cleanup(func() { logFileWaitInterval = previous })
}

func TestCreateLogWatcher_WaitsForLateFileInsteadOfGivingUp(t *testing.T) {
	fastLogFileWait(t)

	dir := t.TempDir()
	path := filepath.Join(dir, "ops.log")

	go func() {
		time.Sleep(80 * time.Millisecond)
		_ = os.WriteFile(path, []byte("{}\n"), 0o600)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	watcher := createLogWatcher(ctx, OpsLogConfig{LogFilePath: path})
	require.NotNil(t, watcher, "producer must wait for the ops-log file, not exit")
	defer watcher.Close()

	assert.Contains(t, watcher.WatchList(), path)
}

func TestCreateLogWatcher_ReturnsNilWhenFileNeverAppears(t *testing.T) {
	fastLogFileWait(t)

	path := filepath.Join(t.TempDir(), "never-created.log")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	assert.Nil(t, createLogWatcher(ctx, OpsLogConfig{LogFilePath: path}))
}
