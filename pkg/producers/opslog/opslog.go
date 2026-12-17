// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and prysm contributors
//
// SPDX-License-Identifier: Apache-2.0

package opslog

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	json "github.com/goccy/go-json"

	"github.com/fsnotify/fsnotify"
	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog/log"
	"github.com/sapcc/go-bits/audittools"
)

// KeystoneDomain represents a Keystone domain.
type KeystoneDomain struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// KeystoneProject represents a Keystone project.
type KeystoneProject struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Domain KeystoneDomain `json:"domain"`
}

// KeystoneUser represents a Keystone user.
type KeystoneUser struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Domain KeystoneDomain `json:"domain"`
}

// KeystoneApplicationCredential represents an application credential.
type KeystoneApplicationCredential struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Restricted bool   `json:"restricted"`
}

// KeystoneScope represents the full Keystone authentication scope.
type KeystoneScope struct {
	Project               KeystoneProject                `json:"project"`
	User                  KeystoneUser                   `json:"user"`
	Roles                 []string                       `json:"roles"`
	ApplicationCredential *KeystoneApplicationCredential `json:"application_credential,omitempty"`
}

type S3OperationLog struct {
	Bucket             string         `json:"bucket"`
	Object             string         `json:"object,omitempty"`
	Time               string         `json:"time"`
	TimeLocal          string         `json:"time_local"`
	RemoteAddr         string         `json:"remote_addr"`
	User               string         `json:"user"`
	Operation          string         `json:"operation"`
	URI                string         `json:"uri"`
	HTTPStatus         string         `json:"http_status"`
	ErrorCode          string         `json:"error_code"`
	BytesSent          int            `json:"bytes_sent"`
	BytesReceived      int            `json:"bytes_received"`
	ObjectSize         int            `json:"object_size"`
	TotalTime          int            `json:"total_time"`
	UserAgent          string         `json:"user_agent"`
	Referrer           string         `json:"referrer"`
	TransID            string         `json:"trans_id"`
	AuthenticationType string         `json:"authentication_type"`
	AccessKeyID        string         `json:"access_key_id"`
	TempURL            bool           `json:"temp_url"`
	KeystoneScope      *KeystoneScope `json:"keystone_scope,omitempty"`
}

// CleanupBucketName extracts the actual bucket name, removing any tenant/user prefixes.
func (log *S3OperationLog) CleanupBucketName() {
	if log.Bucket == "" {
		return
	}
	parts := strings.Split(log.Bucket, "/")
	log.Bucket = parts[len(parts)-1] // Keep only the last part
}

func extractUserAndTenant(user string) (string, string) {
	parts := strings.SplitN(user, "$", 2)
	if len(parts) == 2 {
		return parts[0], parts[1] // user, tenant
	}
	return user, "none" // user without tenant
}

func StartFileOpsLogger(cfg OpsLogConfig) {
	ctx := context.Background()

	var nc *nats.Conn

	// Configure and connect to NATS if enabled. connectToNATS returns a
	// connection that heals itself in the background, so an unreachable broker
	// no longer stops the producer from starting; nil means the URL itself is
	// unusable. Even then the producer must come up: ingestion, rotation and the
	// Prometheus endpoint do not depend on NATS, and they are what keeps
	// /var/log/ceph from filling. Returning here — as this used to — left a pod
	// that published nothing, rotated nothing and exposed no metrics to say so.
	if cfg.UseNats {
		nc = connectToNATS(cfg)
		if nc == nil {
			natsConnectionEvents.WithLabelValues("disabled").Inc()
			log.Error().Msg("Continuing without NATS publishing; ingestion, metrics and rotation are unaffected")
			cfg.UseNats = false
		} else {
			defer nc.Close()
		}
	}

	if cfg.Prometheus {
		StartPrometheusServer(cfg.PrometheusPort, &cfg)
	}

	// Initialize audit trail
	auditor := InitAuditor(ctx, cfg.AuditSink, nil)

	// Initialize metrics
	metrics := NewMetrics(LatencyObs)
	interval := time.Duration(cfg.PrometheusIntervalSeconds) * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	watcher := createLogWatcher(ctx, cfg)
	if watcher == nil {
		return
	}
	defer watcher.Close()

	// Explicit clean slate, BEFORE the reader starts. Run afterwards — as this
	// used to be — it races the watch goroutine: that goroutine can begin a pass
	// over the backlog (defeating the flag outright) and come out of it holding an
	// offset past the new end of file. Only the legacy `lastOffset > currentSize`
	// heuristic would then catch it, and that is exactly the stale-offset shape
	// this rotation path exists to fix. The flag defaults to true, so the race is
	// the default configuration.
	if cfg.TruncateLogOnStart && cfg.LogFilePath != "" {
		rotated, err := rotateLogFile(cfg, watcher, cutWholeFile)
		switch {
		case err != nil:
			log.Error().Err(err).Str("file", cfg.LogFilePath).Msg("Error rotating log file on start")
		case rotated:
			opsLogRotations.WithLabelValues("startup").Inc()
			log.Info().Str("file", cfg.LogFilePath).Msg("Log file rotated successfully")
		default:
			log.Info().Str("file", cfg.LogFilePath).Msg("Ops log already empty at start; nothing to rotate")
		}
	}

	startLogWatchLoop(cfg, nc, watcher, metrics, auditor)

	for range ticker.C {
		if cfg.Prometheus {
			PublishToPrometheus(metrics, cfg)
		}

		if cfg.UseNats {
			publishMetricsToNATS(cfg, nc, metrics)
		}
	}

	// Keep the program running
	select {}
}

// logFileWaitInterval is how often createLogWatcher re-checks for an ops-log
// file that does not exist yet. It is a variable so tests can poll faster.
var logFileWaitInterval = 2 * time.Second

// logFileWaitLogger keeps the "waiting for the ops-log file" notice to one line
// every 30s. The wait is normal at startup and can legitimately last as long as
// the RGW takes to serve its first request, so it must not flood the log.
var logFileWaitLogger = &rateLimitedLogger{interval: 30 * time.Second}

// waitForLogFile blocks until path exists, ctx is cancelled, or path is empty.
//
// RGW creates the ops-log file lazily, on the first logged operation, so a
// producer that starts alongside its RGW finds nothing there yet.
func waitForLogFile(ctx context.Context, path string, poll time.Duration) error {
	if path == "" {
		// An empty path can never appear; that is misconfiguration, not a wait.
		return fmt.Errorf("no ops-log file path configured")
	}

	for {
		if _, err := os.Stat(path); err == nil {
			opsLogWaitingForFile.Set(0)
			return nil
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("cannot stat ops-log file %s: %w", path, err)
		}

		// Alertable, unlike the log line: a pod stuck here is otherwise
		// indistinguishable from an idle one.
		opsLogWaitingForFile.Set(1)
		logFileWaitLogger.warnf(nil, "Waiting for the ops-log file to be created", map[string]string{
			"file": path,
			"hint": "RGW creates it on its first logged operation; check rgw_enable_ops_log",
		})

		select {
		case <-ctx.Done():
			return fmt.Errorf("gave up waiting for ops-log file %s: %w", path, ctx.Err())
		case <-time.After(poll):
		}
	}
}

// createLogWatcher attaches an fsnotify watch to the ops-log file, waiting for
// the file to appear first.
//
// Giving up here — as this used to — ended the process: the container exited 0
// and was restarted until RGW happened to log something, which is a crash loop
// for the whole sidecar whenever the producer wins the startup race against its
// RGW. Waiting costs nothing, because there is nothing to ingest before the file
// exists, while the Prometheus endpoint and the audit sink are already up.
func createLogWatcher(ctx context.Context, cfg OpsLogConfig) *fsnotify.Watcher {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		log.Error().Err(err).Msg("Error creating file watcher")
		return nil
	}

	if err = waitForLogFile(ctx, cfg.LogFilePath, logFileWaitInterval); err != nil {
		log.Error().Err(err).Str("file", cfg.LogFilePath).Msg("Error adding file to watcher")
		watcher.Close()
		return nil
	}

	err = watcher.Add(cfg.LogFilePath)
	if err != nil {
		log.Error().Err(err).Str("file", cfg.LogFilePath).Msg("Error adding file to watcher")
		watcher.Close()
		return nil
	}

	log.Info().Str("file", cfg.LogFilePath).Msg("Started watching file for changes")
	return watcher
}

func startLogWatchLoop(cfg OpsLogConfig, nc *nats.Conn, watcher *fsnotify.Watcher, metrics *Metrics, auditor audittools.Auditor) {
	// var lastModTime time.Time
	var lastOffset int64 = 0

	go func() {
		for {
			select {
			case event, ok := <-watcher.Events:
				if !ok {
					log.Warn().Msg("Watcher events channel closed")
					return
				}

				if event.Op&fsnotify.Write == fsnotify.Write {
					time.Sleep(100 * time.Millisecond)

					offset, err := processLogEntries(cfg, nc, watcher, metrics, auditor, lastOffset)
					if err != nil {
						log.Error().Err(err).Msg("Failed to process log entries")
						continue
					}
					lastOffset = offset
				}
			case err, ok := <-watcher.Errors:
				if !ok {
					log.Warn().Msg("Watcher errors channel closed")
					return
				}
				log.Error().Err(err).Msg("File watcher encountered an error")
			}
		}
	}()
}

func publishMetricsToNATS(cfg OpsLogConfig, nc *nats.Conn, metrics *Metrics) {
	jsonData, err := metrics.ToJSON(&cfg.MetricsConfig)
	if err != nil {
		natsPublishFailures.WithLabelValues("metrics", "encode").Inc()
		log.Error().Err(err).Msg("Skipping NATS publish: JSON encoding failed")
		return
	}
	if len(jsonData) == 0 {
		// Valid output, just nothing in it — counting this as an encode failure
		// mislabels a quiet interval as a broken encoder.
		natsPublishFailures.WithLabelValues("metrics", "empty").Inc()
		log.Debug().Msg("Skipping NATS publish: no metrics to send")
		return
	}
	if err := PublishToNATS(nc, jsonData, fmt.Sprintf("%s.metrics", cfg.NatsMetricsSubject)); err != nil {
		recordNatsPublishFailure("metrics", err)
		return
	}
	// Debug, not info: this fires once per Prometheus interval for the whole
	// lifetime of the pod and says nothing an operator needs.
	log.Debug().Msg("Metrics sent to NATS successfully")
}

func processLogEntries(cfg OpsLogConfig, nc *nats.Conn, watcher *fsnotify.Watcher, metrics *Metrics, auditor audittools.Auditor, lastOffset int64) (int64, error) {
	file, err := os.Open(cfg.LogFilePath)
	if err != nil {
		return lastOffset, fmt.Errorf("error opening log file: %w", err)
	}
	defer file.Close()

	fileInfo, err := os.Stat(cfg.LogFilePath)
	if err != nil {
		return lastOffset, fmt.Errorf("error stat'ing log file: %w", err)
	}
	currentSize := fileInfo.Size()

	if lastOffset > currentSize {
		log.Warn().
			Int64("lastOffset", lastOffset).
			Int64("currentSize", currentSize).
			Msg("Detected log file truncation. Resetting offset to 0.")
		lastOffset = 0
	}

	// Seek to last known position
	_, err = file.Seek(lastOffset, io.SeekStart)
	if err != nil {
		return lastOffset, fmt.Errorf("failed to seek log file: %w", err)
	}

	reader := bufio.NewReaderSize(file, 64*1024)

	// RGW writes the ops log as a stream of JSON objects that are not reliably
	// newline-separated — consecutive entries are often concatenated as
	// `{...}{...}`. decodeOpsLogEntries yields one complete object at a time and
	// reports the byte offset just past the last COMPLETE object, so a partial
	// tail write is neither lost nor double-counted.
	consumed := decodeOpsLogEntries(reader, func(raw json.RawMessage, logEntry *S3OperationLog) {
		// Ignore anonymous requests if configured. Counted, not silent: this
		// filter is on by default and is the main reason prysm's request rate
		// sits below RGW's own counters, so its size has to be observable.
		if cfg.IgnoreAnonymousRequests && logEntry.User == "anonymous" {
			opsLogEntriesSkipped.WithLabelValues("anonymous").Inc()
			log.Trace().Str("user", logEntry.User).Msg("Skipping anonymous request")
			return
		}

		// Normalize bucket name before processing
		logEntry.CleanupBucketName()

		// Update metrics with the log entry
		metrics.Update(*logEntry, &cfg.MetricsConfig)

		// Publish audit event if auditor is configured
		if auditor != nil && cfg.AuditSink.Enabled {
			// Audit gates, most critical first. Each drop is counted (not
			// silent); only the audit publish is skipped — NATS/stdout still
			// receive the entry.
			if isSkippedBucket(logEntry.Bucket, cfg.AuditSink.SkipBuckets) {
				// Loop prevention: Hermes writes audit events into this bucket;
				// auditing those writes would re-trigger events. Counted.
				auditEventsDropped.WithLabelValues("skip_bucket").Inc()
				log.Debug().
					Str("bucket", logEntry.Bucket).
					Str("operation", logEntry.Operation).
					Msg("Skipping audit for excluded bucket (loop prevention)")
			} else if !isDomainAudited(logEntry, cfg.AuditSink) {
				// Domain scoping: only publish audit for selected Keystone
				// domains (allow/deny by domain ID or name). Counted.
				auditEventsDropped.WithLabelValues("domain_filtered").Inc()
				log.Debug().
					Str("operation", logEntry.Operation).
					Str("bucket", logEntry.Bucket).
					Msg("Dropping audit event outside selected domain(s)")
			} else if cfg.AuditSink.RequireTenant && !hasUsableTenant(logEntry) {
				auditEventsDropped.WithLabelValues("no_tenant").Inc()
				log.Debug().
					Str("user", logEntry.User).
					Str("operation", logEntry.Operation).
					Str("bucket", logEntry.Bucket).
					Msg("Dropping audit event without project_id or domain_id")
			} else if !cfg.AuditSink.IncludeReads && isReadOperation(logEntry.Operation) {
				// Mutations-only: the customer audit trail records changes, not
				// reads (like CloudTrail). Counted, not silent.
				auditEventsDropped.WithLabelValues("read").Inc()
				log.Debug().
					Str("operation", logEntry.Operation).
					Msg("Dropping read operation from audit (mutations-only)")
			} else if auditEvent, err := logEntry.ToAuditEvent(cfg.AuditSink.Region); err != nil {
				log.Warn().Err(err).Msg("Failed to convert ops log entry to audit event")
			} else {
				auditor.Record(auditEvent)

				if cfg.AuditSink.Debug {
					log.Debug().
						Str("operation", logEntry.Operation).
						Str("user", logEntry.User).
						Str("bucket", logEntry.Bucket).
						Str("http_status", logEntry.HTTPStatus).
						Msg("Audit event recorded")
				}
			}
		}

		// Print to stdout if enabled
		if cfg.LogToStdout {
			printOpsLogLine(raw, cfg.LogPrettyPrint)
		}

		// Publish raw log entry to NATS. This runs once per S3 request, so the
		// failure path must be counted rather than logged per entry: an outage
		// used to emit one error line per request.
		if cfg.UseNats {
			if err := PublishToNATS(nc, logEntry, cfg.NatsSubject); err != nil {
				recordNatsPublishFailure("ops_entry", err)
			}
		}
	})

	newOffset := lastOffset + consumed

	// Rotate if needed. Rotation compacts the file, so it dictates where the
	// next pass must start: the returned offset is authoritative and must not be
	// second-guessed from the file size later.
	newOffset, _ = rotateLogIfNeeded(cfg, watcher, newOffset)
	return newOffset, nil
}

func StartSocketOpsLogger(cfg OpsLogConfig) {
	var nc *nats.Conn
	var err error

	// Configure and connect to NATS if enabled. Same contract as the file
	// producer: unlimited reconnects, start even when the broker is down, and
	// never abort the producer over NATS alone.
	if cfg.UseNats {
		nc = connectToNATS(cfg)
		if nc == nil {
			natsConnectionEvents.WithLabelValues("disabled").Inc()
			log.Error().Msg("Continuing without NATS publishing")
			cfg.UseNats = false
		} else {
			defer nc.Close()
		}
	}

	metrics := NewMetrics(latencyObs)
	ticker := time.NewTicker(1 * time.Minute) // Set up a ticker to trigger every 1 minute
	defer ticker.Stop()

	// Remove any existing socket file to avoid "address already in use" errors
	err = os.Remove(cfg.SocketPath)
	if err != nil && !os.IsNotExist(err) {
		log.Error().Err(err).Str("socket_path", cfg.SocketPath).Msg("Error removing existing Unix domain socket file")
		return
	}

	// Create a new Unix domain socket listener
	listener, err := net.Listen("unix", cfg.SocketPath)
	if err != nil {
		log.Error().Err(err).Str("socket_path", cfg.SocketPath).Msg("Error creating Unix domain socket")
		return
	}
	defer func() {
		err := listener.Close()
		if err != nil {
			log.Error().Err(err).Msg("Error closing Unix domain socket listener")
		}
	}()

	log.Info().Str("socket_path", cfg.SocketPath).Msg("Listening on Unix domain socket")

	// Goroutine to handle incoming connections
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				log.Error().Err(err).Msg("Error accepting connection on Unix domain socket")
				continue
			}
			go handleConnection(cfg, conn, nc, metrics) // Handle each connection in a separate goroutine
		}
	}()

	// Use a range loop over ticker.C to handle periodic metric reporting
	for range ticker.C {
		// Every minute, send the aggregated metrics to NATS and reset
		if cfg.UseNats {
			if err := PublishToNATS(nc, metrics, cfg.NatsMetricsSubject); err != nil {
				recordNatsPublishFailure("metrics", err)
			} else {
				log.Debug().Msg("Metrics sent to NATS successfully")
			}
		}

		// Reset metrics for the next interval
		metrics = NewMetrics(latencyObs)
	}
}

func handleConnection(cfg OpsLogConfig, conn net.Conn, nc *nats.Conn, metrics *Metrics) {
	defer func() {
		err := conn.Close()
		if err != nil {
			log.Error().Err(err).Msg("Error closing connection")
		}
	}()

	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		var logEntry any
		err := json.Unmarshal(scanner.Bytes(), &logEntry)
		if err != nil {
			log.Error().Err(err).Msg("Error unmarshalling log entry")
			continue
		}

		// Send logEntry to NATS if configured. Per request, so neither outcome
		// may be logged unconditionally — the success line alone was one info
		// entry per S3 operation.
		if cfg.UseNats {
			if err := PublishToNATS(nc, logEntry, cfg.NatsSubject); err != nil {
				recordNatsPublishFailure("ops_entry", err)
			}
		}

		// Conditional logging to stdout if enabled
		if cfg.LogToStdout {
			var b []byte
			var err error
			if cfg.LogPrettyPrint {
				b, err = json.MarshalIndent(logEntry, "", "  ")
			} else {
				b, err = json.Marshal(logEntry)
			}
			if err != nil {
				log.Error().Err(err).Msg("Error marshalling log entry for stdout")
				continue
			}
			fmt.Println(string(b)) // Print log entry to stdout
		}

		// Publish the individual log entry to NATS or print locally
		if cfg.UseNats {
			logEntryBytes, err := json.Marshal(logEntry)
			if err != nil {
				log.Error().Err(err).Msg("Error marshalling log entry for NATS")
				continue
			}

			if err := nc.Publish(cfg.NatsSubject, logEntryBytes); err != nil {
				recordNatsPublishFailure("ops_entry", err)
			}
		} else {
			logEntryBytes, err := json.MarshalIndent(logEntry, "", "  ")
			if err != nil {
				log.Error().Err(err).Msg("Error marshalling log entry for local logging")
				continue
			}
			log.Trace().Msg(string(logEntryBytes))
		}
	}

	if err := scanner.Err(); err != nil {
		log.Error().Err(err).Msg("Error reading from connection")
	}
}
