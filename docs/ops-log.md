# Ops Log producer

Parses RadosGW operation logs and exposes Prometheus metrics. A Kubernetes mutating webhook injects it as a sidecar into RGW pods.

Can also publish CADF audit events to RabbitMQ for compliance and security monitoring.

## Prerequisites

- Rook-Ceph operator with a CephObjectStore deployed
- cert-manager installed
- RabbitMQ reachable from the cluster (only if you want the audit trail)

## Deployment

### Step 1: Create the webhook namespace

```bash
kubectl create namespace webhook
```

### Step 2: cert-manager resources

The webhook needs TLS. cert-manager handles certificate generation.

```bash
kubectl apply -f - <<'EOF'
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: selfsigned-issuer
  namespace: webhook
spec:
  selfSigned: {}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: prysm-webhook-cert
  namespace: webhook
spec:
  secretName: prysm-webhook-cert
  dnsNames:
    - prysm-webhook-service.webhook.svc
  issuerRef:
    name: selfsigned-issuer
    kind: Issuer
EOF
```

### Step 3: Webhook server

```bash
kubectl apply -f - <<'EOF'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: prysm-webhook-service
  namespace: webhook
spec:
  replicas: 1
  selector:
    matchLabels:
      app: prysm-webhook-service
  template:
    metadata:
      labels:
        app: prysm-webhook-service
    spec:
      containers:
        - name: prysmwebhook
          image: ghcr.io/cobaltcore-dev/prysm-webhook:0.0.36
          ports:
            - containerPort: 8443
          volumeMounts:
            - name: certs
              mountPath: /certs
              readOnly: true
          env:
            - name: SIDECAR_IMAGE
              value: "ghcr.io/cobaltcore-dev/prysm:0.0.36"
          imagePullPolicy: Always
      volumes:
        - name: certs
          secret:
            secretName: prysm-webhook-cert
EOF
```

Pin `SIDECAR_IMAGE` to a specific version tag. This is the prysm image that gets injected into RGW pods.

### Step 4: Webhook service

```bash
kubectl apply -f - <<'EOF'
apiVersion: v1
kind: Service
metadata:
  name: prysm-webhook-service
  namespace: webhook
spec:
  selector:
    app: prysm-webhook-service
  ports:
    - port: 443
      targetPort: 8443
EOF
```

### Step 5: Register the mutating webhook

```bash
kubectl apply -f - <<'EOF'
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: prysm-webhook
  annotations:
    cert-manager.io/inject-ca-from: "webhook/prysm-webhook-cert"
webhooks:
  - name: prysm-webhook.injector.webhook
    clientConfig:
      service:
        name: prysm-webhook-service
        namespace: webhook
        path: "/mutate"
    admissionReviewVersions: ["v1"]
    sideEffects: None
    rules:
      - operations: ["CREATE", "UPDATE"]
        apiGroups: ["apps"]
        apiVersions: ["v1"]
        resources: ["deployments"]
EOF
```

### Step 6: Enable sidecar injection

Add `prysm-sidecar: "yes"` to your CephObjectStore gateway labels:

```yaml
apiVersion: ceph.rook.io/v1
kind: CephObjectStore
metadata:
  name: my-store
  namespace: rook-ceph
spec:
  gateway:
    labels:
      prysm-sidecar: "yes"
```

The webhook injects the sidecar only when all five labels are present:

| Label | Value |
|-------|-------|
| `app` | `rook-ceph-rgw` |
| `app.kubernetes.io/component` | `cephobjectstores.ceph.rook.io` |
| `app.kubernetes.io/created-by` | `rook-ceph-operator` |
| `app.kubernetes.io/managed-by` | `rook-ceph-operator` |
| `prysm-sidecar` | `yes` |

Rook sets the first four automatically. You only add `prysm-sidecar: "yes"`.

### Step 7: Configure the sidecar

The injected sidecar starts with these defaults:

```
local-producer ops-log --log-file=/var/log/ceph/ops-log.log --max-log-file-size=1024 --prometheus=true --prometheus-port=9090 -v=info
```

To override behavior, create a Secret or ConfigMap and reference it via annotations.

#### Option A: Secret (for credentials)

```bash
kubectl -n rook-ceph create secret generic prysm-sidecar-env \
  --from-literal=AUDIT_ENABLED="true" \
  --from-literal=AUDIT_RABBITMQ_URL="amqp://user:password@rabbitmq.rook-ceph.svc:5672" \
  --from-literal=AUDIT_QUEUE_NAME="keystone.notifications.info"
```

Add the annotation to your CephObjectStore:

```yaml
spec:
  gateway:
    labels:
      prysm-sidecar: "yes"
    annotations:
      prysm-sidecar/sidecar-env-secret: "prysm-sidecar-env"
```

#### Option B: ConfigMap (for non-sensitive config)

```bash
kubectl apply -f - <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata:
  name: prysm-sidecar-config
  namespace: rook-ceph
data:
  LOG_FILE_PATH: "/var/log/ceph/ops-log.log"
  MAX_LOG_FILE_SIZE: "1024"
  PROMETHEUS_PORT: "9090"
  IGNORE_ANONYMOUS_REQUESTS: "true"
  TRACK_REQUESTS_PER_TENANT: "true"
  TRACK_LATENCY_PER_METHOD: "true"
  TRACK_ERRORS_PER_USER: "true"
  TRACK_BYTES_SENT_PER_BUCKET: "true"
  TRACK_BYTES_RECEIVED_PER_BUCKET: "true"
EOF
```

Add the annotation:

```yaml
annotations:
  prysm-sidecar/sidecar-env-configmap: "prysm-sidecar-config"
```

You can use both annotations together. The Secret loads first, then the ConfigMap.

The Secret or ConfigMap must exist before the RGW deployment is created or updated. Otherwise, pod startup fails.

### Step 8: PodMonitor for Prometheus

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PodMonitor
metadata:
  name: prysm-ops-log
  namespace: rook-ceph
  labels:
    prometheus: kube-prometheus
spec:
  selector:
    matchLabels:
      app: rook-ceph-rgw
  podMetricsEndpoints:
    - port: prysm-metrics
      interval: 60s
      path: /metrics
```

### Step 9: Verify

```bash
# Check webhook pods
kubectl -n webhook get pods

# Confirm RGW pods have the sidecar
kubectl -n rook-ceph get pods -l app=rook-ceph-rgw -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{range .spec.containers[*]}{.name}{" "}{end}{"\n"}{end}'

# Check sidecar logs
kubectl -n rook-ceph logs <rgw-pod-name> -c prysm-sidecar --tail=20

# Test metrics
kubectl -n rook-ceph port-forward <rgw-pod-name> 9090:9090 &
curl -s http://localhost:9090/metrics | grep radosgw_
```

## RabbitMQ audit trail (optional)

The ops-log producer can publish CADF (Cloud Auditing Data Federation) events to RabbitMQ. Downstream consumers like Hermes process these for audit and compliance.

### Step A: Deploy RabbitMQ

Skip this if you already have RabbitMQ running.

```bash
# Deploy RabbitMQ using your organization's standard method
# (operator, Helm chart, standalone -- whatever you use)
```

### Step B: Create the audit queue

Make sure the target queue exists. Default name: `keystone.notifications.info`.

### Step C: Configure the sidecar

Create or update the Secret with RabbitMQ credentials:

```bash
kubectl -n rook-ceph create secret generic prysm-sidecar-env \
  --from-literal=AUDIT_ENABLED="true" \
  --from-literal=AUDIT_RABBITMQ_URL="amqp://user:password@rabbitmq.rook-ceph.svc:5672" \
  --from-literal=AUDIT_QUEUE_NAME="keystone.notifications.info" \
  --from-literal=AUDIT_QUEUE_SIZE="1024" \
  --from-literal=AUDIT_DEBUG="false" \
  --dry-run=client -o yaml | kubectl apply -f -
```

### Step D: Restart RGW pods

```bash
kubectl -n rook-ceph rollout restart deployment -l app=rook-ceph-rgw
```

### Step E: Verify audit events

```bash
# Check sidecar logs for audit activity
kubectl -n rook-ceph logs <rgw-pod-name> -c prysm-sidecar --tail=30 | grep -i audit

# Check audit metrics
curl -s http://localhost:9090/metrics | grep audittools
# audittools_successful_submissions - successful publishes
# audittools_failed_submissions - failed publishes (retried)
```

### How the audit trail works

- **Non-blocking.** Audit publishing never stalls log processing.
- **Buffered.** 1024-event internal queue (configurable via `AUDIT_QUEUE_SIZE`).
- **Auto-retry.** Failed events retry every minute.
- **Graceful startup.** If RabbitMQ is unreachable at boot, the producer starts with a no-op auditor and logs a warning.
- **Connection recovery.** If RabbitMQ drops mid-operation, events buffer in memory and flush when it comes back. Recovery is not instant: see [Sink resilience](#sink-resilience).

**Watch out:** retries are unbounded and buffered events are not capped. During long RabbitMQ outages, memory grows with the backlog. Monitor `audittools_failed_submissions` and RabbitMQ availability.

### CADF event format

Each S3 operation produces a CADF event with:

| Field | Content |
|-------|---------|
| Initiator | Keystone user, project, domain, roles, application credentials |
| Target | Object, bucket, or account (depends on the operation) |
| Action | Mapped from the RadosGW operation (see table below) |
| Outcome | `success` or `failure` based on HTTP status |
| Observer | `prysm-ops-log` service ID |

#### RadosGW operation to CADF action

| RadosGW operation | CADF action |
|-------------------|-------------|
| `list_buckets`, `list_bucket` | `read/list` |
| `get_obj`, `get_bucket_info`, `stat_bucket`, `stat_account` | `read` |
| `put_obj`, `create_bucket`, `bulk_upload` | `create` |
| `post_obj` | `create` |
| `delete_obj`, `delete_bucket`, `multi_object_delete`, `bulk_delete` | `delete` |
| `restore_obj` | `restore` |
| `copy_obj` | `update/copy` |
| any other `get_*` / `head_*` / `stat_*` operation | `read` |
| any other `list_*` operation | `read/list` |

Unmapped read-prefixed operations fall back to a read action (RGW subresource
reads such as `get_acls`, `get_cors`, `get_lifecycle`, `get_bucket_policy`,
`get_obj_tags`, object-lock/retention reads, and the multipart listings),
consistent with the read classification used by `AUDIT_INCLUDE_READS`; all
other unmapped operations are published with the `unknown` action.

## Environment variables

### Core

| Variable | Description | Default |
|----------|-------------|---------|
| `LOG_FILE_PATH` | RGW ops-log file path | |
| `SOCKET_PATH` | Unix socket for live ops logs | |
| `MAX_LOG_FILE_SIZE` | Max log file size (MB) before rotation | `1024` |
| `ARCHIVE_ROTATED_LOGS` | Keep a copy of the consumed log on rotation (costs I/O) | `false` |
| `LOG_RETENTION_DAYS` | Days to keep rotated logs; `0` disables retention entirely | `1` |
| `TRUNCATE_LOG_ON_START` | Rotate log at startup | `true` |
| `PROMETHEUS_ENABLED` | Enable metrics endpoint | `false` |
| `PROMETHEUS_PORT` | HTTP port for metrics | `8080` |
| `PROMETHEUS_INTERVAL` | Metrics update interval (seconds) | |
| `IGNORE_ANONYMOUS_REQUESTS` | Skip anonymous requests in metrics | `false` |
| `LOG_TO_STDOUT` | Print parsed entries to stdout | `false` |

### Audit trail

| Variable | Description | Default |
|----------|-------------|---------|
| `AUDIT_ENABLED` | Publish to RabbitMQ | `false` |
| `AUDIT_RABBITMQ_URL` | Connection URL (`amqp://host:port`) | |
| `AUDIT_RABBITMQ_USERNAME` | Username; overrides URL userinfo (e.g. from Vault) | |
| `AUDIT_RABBITMQ_PASSWORD` | Password; overrides URL userinfo | |
| `AUDIT_QUEUE_NAME` | Queue name (`dataplane.audit` → durable queue) | `keystone.notifications.info` |
| `AUDIT_QUEUE_SIZE` | Audit events buffered in prysm before the sink; overflow is dropped and counted as `sink_full` | `1024` |
| `AUDIT_DEBUG` | Log published events | `false` |
| `AUDIT_REQUIRE_TENANT` | Drop events lacking `project_id`/`domain_id` (counted in `prysm_audit_events_dropped_total`) | `true` |
| `AUDIT_OBSERVER_NAME` | CADF observer name (storage service) | `radosgw` |
| `AUDIT_REGION` | Static region stamped on events (empty = off) | |
| `AUDIT_INCLUDE_READS` | Audit reads (get_/head_/stat_/list_ prefixed) too; false = mutations-only | `true` |
| `AUDIT_SKIP_BUCKETS` | Buckets excluded from audit (comma-list, loop prevention) | `hermes` |
| `AUDIT_ALLOW_DOMAINS` | Keystone domains (ID or name, comma-list) to audit; if set, only these are published (counted as `domain_filtered`) | |
| `AUDIT_DENY_DOMAINS` | Keystone domains (ID or name, comma-list) excluded from audit; takes precedence over `AUDIT_ALLOW_DOMAINS` | |
| `AUDIT_SINK_BREAKER_ENABLED` | Stop feeding a RabbitMQ sink that is refusing everything (see below) | `true` |
| `AUDIT_SINK_BREAKER_WINDOW_SECONDS` | Seconds between sink-health samples | `2` |
| `AUDIT_SINK_BREAKER_COOLDOWN_SECONDS` | Minimum seconds the breaker stays open before re-probing (not a recovery time; see below) | `15` |
| `AUDIT_SINK_BREAKER_MIN_FAILURES` | New failed submissions a window needs before it counts as failing | `3` |
| `AUDIT_SINK_BREAKER_FAILING_WINDOWS` | Consecutive failing windows required to open the breaker | `2` |

### Sink resilience

A RabbitMQ or NATS outage must not touch anything but its own sink. Ops-log
ingestion, Prometheus metrics, log rotation and the other sink keep running,
because rotation is the only thing keeping `/var/log/ceph` bounded and losing it
to an unrelated broker outage fills the volume.

Two defaults in the libraries prysm uses are wrong for a sidecar and are
overridden here. `nats.go` gives up after 60 reconnects, so a NATS outage past
roughly two minutes used to kill publishing until the pod restarted; and it
pings every 2 minutes with 2 outstanding, so a half-open socket went unnoticed
for about four minutes while publishes vanished into it.

| Variable | Description | Default |
|----------|-------------|---------|
| `NATS_MAX_RECONNECTS` | Reconnect attempts; `0` or negative = unlimited | `-1` |
| `NATS_RECONNECT_WAIT_SECONDS` | Wait between reconnect attempts | `2` |
| `NATS_CONNECT_TIMEOUT_SECONDS` | Timeout for one connect attempt | `5` |
| `NATS_PING_INTERVAL_SECONDS` | Keepalive ping interval | `20` |
| `NATS_MAX_PINGS_OUTSTANDING` | Unanswered pings tolerated before the link is stale | `2` |
| `NATS_FLUSHER_TIMEOUT_SECONDS` | How long a write flush may block | `10` |
| `NATS_RECONNECT_BUF_SIZE_BYTES` | Bytes buffered while disconnected; overflow fails fast and is counted | `8388608` |

An unreachable NATS at startup no longer stops the producer: it comes up,
publishes nothing, and heals in the background. Only an unparseable `NATS_URL`
disables publishing for the run, since retrying cannot fix a typo.

A missing ops-log file does not stop it either. RGW creates
`rgw_ops_log_file_path` lazily, on its first logged operation, so a sidecar that
wins the startup race against its own RGW finds nothing to watch. The producer
now waits for the file, logging one notice every 30 seconds, instead of exiting;
exiting made the container restart until RGW happened to serve a request. The
Prometheus endpoint and the audit sink are already running during that wait, so
the pod is scrapable before the first S3 operation arrives.

For the audit sink, prysm keeps its own bounded buffer in front of
`go-bits/audittools`, whose `Record` is a blocking send onto a 20-slot channel
with no option to resize it. Calling that from the ops-log read loop meant a
wedged broker stopped ingestion, metrics, NATS and rotation along with it.
Overflow is now dropped and counted instead.

The breaker covers a second failure that cannot be fixed from outside the
library: `audittools` retries every failed publish from an unbounded in-memory
slice. When RabbitMQ refuses connections each publish fails immediately, so that
slice grows at the full S3 request rate until the pod is OOM-killed. prysm
watches `audittools_failed_submissions` against
`audittools_successful_submissions`; failures climbing while successes stay flat
means every event is being refused, and prysm stops handing any over until
successes move again. Those drops are counted as `sink_unavailable`.

Both drop reasons mean a real hole in the audit trail. Alert on them:

```promql
sum(rate(prysm_audit_events_dropped_total{reason=~"sink_full|sink_unavailable"}[5m])) > 0
```

A pod waiting for an ops-log file that never arrives is silent otherwise, so
alert on that too — it means a wrong `LOG_FILE_PATH` or `rgw_enable_ops_log`
left at `false`:

```promql
min_over_time(radosgw_opslog_waiting_for_file[10m]) > 0
```

#### Opening is deliberately hard

Because a trip costs up to a minute of audit trail (see below), the breaker does
not act on a single failure. A sampling window counts as failing only once it
sees `AUDIT_SINK_BREAKER_MIN_FAILURES` new failed submissions with no successful
one, and it takes `AUDIT_SINK_BREAKER_FAILING_WINDOWS` consecutive such windows
to open. Any successful submission resets the count. On a quiet cluster a lone
transient publish error therefore changes nothing, while a sink that is refusing
everything still trips within a few seconds, because at the full request rate
every window clears the threshold.

#### Recovery takes up to a minute, and the cooldown does not shorten it

`AUDIT_SINK_BREAKER_COOLDOWN_SECONDS` sets the *minimum* time the breaker stays
open, not how fast publishing resumes. The breaker can only see recovery when
one of the two submission counters moves, and after an outage the first thing to
move is `audittools`' retry of its backlog — which it attempts on a one-minute
ticker. So a broker that comes back healthy is typically detected within 30–60
seconds regardless of the cooldown, and events dropped in that window are
dropped even though the sink was already up. Lowering the cooldown below the
default does not help; raising it above 60s does delay recovery.

Measured on a four-node cluster against live RGW traffic: with the sink down,
`audittools_failed_submissions` stopped at 24 while 296 events were held back,
and container memory stayed between 16 and 19 MiB against a 256 MiB limit with
no restarts. The breaker reopened once, closed once, and audit returned to the
full request rate. Recovery took 57 seconds from the breaker opening.

Starting with the sink already dead costs more than losing it later. The breaker
decides on the movement of two counters, so until it has a first sample it has no
reason to hold anything back, and events go to `audittools` — whose `Record`
blocks once its own 20-slot channel backs up behind a broker that is not there.
prysm's buffer absorbs that, which is what it is for, and one sample window later
the breaker opens and takes over. In the measured cold start the buffer filled
5 seconds in and the breaker opened at 7 seconds, costing 159 `sink_full` drops
and 131 failed submissions against 24 in the warm case. Memory still stayed under
20 MiB and the pod came up `Ready` with no restarts, so the cap holds — it is
just not the same number on a cold start.

#### A successful submission is not a durable one

`audittools_successful_submissions` counts events handed to the AMQP client
without error, not events the broker has stored. `audittools` publishes without
publisher confirms and without persistent delivery, to a queue it declares
non-durable, so events already counted as successful are lost if RabbitMQ
restarts. In one measured run 1110 submissions were reported successful while
920 messages survived a broker restart — the 190 published before the outage
were gone, with nothing in prysm's metrics to show it.

Nothing in prysm can close that gap; it needs publisher confirms and persistent
delivery in `go-bits/audittools`. Treat these counters as "sent", and size
alerting around the fact that a broker restart can silently discard recent
events.

### Metrics tracking

Set `TRACK_EVERYTHING=true` to turn on all metrics, or pick what you need:

| Variable | What it tracks |
|----------|---------------|
| `TRACK_EVERYTHING` | All of the below (shortcut) |
| `TRACK_REQUESTS_DETAILED` | Requests with full labels |
| `TRACK_REQUESTS_PER_USER` | Requests per user |
| `TRACK_REQUESTS_PER_BUCKET` | Requests per bucket |
| `TRACK_REQUESTS_PER_TENANT` | Requests per tenant |
| `TRACK_LATENCY_DETAILED` | Latency histograms with full labels |
| `TRACK_LATENCY_PER_METHOD` | Latency per HTTP method |
| `TRACK_LATENCY_PER_BUCKET` | Latency per bucket |
| `TRACK_ERRORS_PER_USER` | Errors per user |
| `TRACK_ERRORS_BY_CATEGORY` | Errors by category (timeout, connection, client, server) |
| `TRACK_TIMEOUT_ERRORS` | Timeout errors (408, 504, 598, 499) |
| `TRACK_BYTES_SENT_PER_BUCKET` | Bytes sent per bucket |
| `TRACK_BYTES_RECEIVED_PER_BUCKET` | Bytes received per bucket |

Full list of 60+ tracking variables: [environment variable reference](../pkg/producers/opslog/README.md).

### Recommended presets

**Minimal production:**
```
TRACK_LATENCY_PER_METHOD=true
TRACK_REQUESTS_PER_TENANT=true
TRACK_ERRORS_PER_USER=true
```

**Full production:**
```
TRACK_LATENCY_DETAILED=true
TRACK_LATENCY_PER_METHOD=true
TRACK_REQUESTS_PER_USER=true
TRACK_REQUESTS_PER_BUCKET=true
TRACK_ERRORS_PER_USER=true
TRACK_BYTES_SENT_PER_BUCKET=true
```

Be careful with `TRACK_EVERYTHING`. It creates many time series, which hits Prometheus storage and query performance.

## Metrics

Full table: [metrics reference](../pkg/producers/opslog/README.md#metrics-collected). Highlights:

| Metric | Type | Description |
|--------|------|-------------|
| `radosgw_total_requests` | Counter | Total requests (full labels) |
| `radosgw_total_requests_per_tenant` | Counter | Requests per tenant |
| `radosgw_bytes_sent` | Counter | Bytes sent |
| `radosgw_bytes_received` | Counter | Bytes received |
| `radosgw_errors_detailed` | Counter | Errors with full labels |
| `radosgw_timeout_errors` | Counter | Timeout errors (useful for OSD detection) |
| `radosgw_errors_by_category` | Counter | Errors by category |
| `radosgw_requests_duration` | Histogram | Request latency distribution |
| `audittools_successful_submissions` | Counter | Successful audit publishes |
| `audittools_failed_submissions` | Counter | Failed audit publishes (retried) |
| `prysm_audit_events_dropped_total` | Counter | Audit events not published, by `reason`; `sink_full` and `sink_unavailable` are losses |
| `prysm_nats_connected` | Gauge | `1` while the NATS connection is up |
| `prysm_nats_connection_events_total` | Counter | Connection transitions, by `event` |
| `prysm_nats_publish_failures_total` | Counter | Messages not published, by `kind` and `reason` |
| `radosgw_opslog_waiting_for_file` | Gauge | `1` while waiting for the ops-log file to be created, `0` once watched |
