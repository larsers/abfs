# ABFS / Observability

ABFS exports metrics and traces with OpenTelemetry. Both are off by default.

## How it works

### Metrics

Commands of the `abfs` binary, such as the server, git-pusher and cacheman, export the metrics they record. So does the standalone `cacheman` binary that `make cacheman` and `make cacheman-static` build. Two config keys turn export on:

* `metrics-provider: otel` selects the OpenTelemetry backend.
* `record-client-metrics: true` turns recording on for every command, the server and git-pusher included. Without it nothing is exported.

Set them for one command with the global flag `--kv`, before the subcommand, or in the instance config file with `abfs config -w`:

```sh
abfs --kv metrics-provider=otel --kv record-client-metrics=true cacheman run
abfs --kv metrics-provider=otel --kv record-client-metrics=true config -w
```

The standalone `abfs-server` binary reads no config; `OTEL_METRICS_EXPORTER` alone turns its metrics on (see [GCP_SERVER.md](GCP_SERVER.md)).

`OTEL_METRICS_EXPORTER` chooses the exporter:

* `otlp` (the default) sends OTLP to a collector. `OTEL_EXPORTER_OTLP_METRICS_PROTOCOL` or `OTEL_EXPORTER_OTLP_PROTOCOL` sets the protocol, `http/protobuf` (the default) or `grpc`.
* `prometheus` serves `/metrics` for scraping on `OTEL_EXPORTER_PROMETHEUS_HOST` (default `localhost`) and `OTEL_EXPORTER_PROMETHEUS_PORT` (default `9464`). It serves values only while the process runs, and only the daemons serve it: `abfs server`, `abfs-server`, `abfs git-pusher` and cacheman. Other commands skip it. Use one port per process on a host; a daemon whose port is taken logs a warning and runs without the Prometheus exporter, and its other exporters keep working.
* `console` writes JSON to standard output, to check the setup.
* `none` exports nothing.

A comma-separated list combines them, for example `OTEL_METRICS_EXPORTER=otlp,prometheus` to push to a collector and serve `/metrics`. `OTEL_METRICS_PRODUCERS` does not apply. A name listed twice, a name other than these four or an unknown OTLP protocol turns metrics off with a warning; `OTEL_SDK_DISABLED=true` turns them off as well.

The other standard `OTEL_*` variables apply as well, for example `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_METRIC_EXPORT_INTERVAL` (in milliseconds, 60000 by default), `OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES`:

```sh
OTEL_METRICS_EXPORTER=console OTEL_METRIC_EXPORT_INTERVAL=5000 \
  abfs --kv metrics-provider=otel --kv record-client-metrics=true cacheman run
```

Things to know:

* A command that is not a daemon, such as `abfs mount`, starts an exporter only when it creates its first metric instrument.
* Each command waits up to 15 seconds at exit for its final export. With `otlp`, that export comes at least 5 seconds after the previous one, since some backends reject two points of one series less than 5 seconds apart. A command can take up to 5 seconds longer to exit. If an export still in flight leaves too little time, the final export is skipped with a warning.
* Each process sets the global OpenTelemetry providers of the signals that are on, so libraries it uses that record through them export the same way.
* Each metric keeps at most 2000 attribute sets for the life of the process. Measurements with a new attribute set past that go to one series with the attribute `otel.metric.overflow=true`. Over `otlp` and `console`, histograms keep at most 500.
* A Prometheus endpoint turns dots into underscores and adds the unit, so `rpc.server.call.duration` becomes `rpc_server_call_duration_seconds` with labels such as `rpc_method` and `rpc_status_code`. The `abfs_*` names do not change.

### Resource attributes

Each process describes itself with these resource attributes:

* `service.name`: `abfs-server` for `abfs server` and `abfs-server`, `abfs-git-pusher`, `abfs-cacheman`, or `abfs` for the other commands.
* `service.instance.id`: for a daemon, the host name and the ABFS instance name, for example `buildhost/default` (`abfs-server` reports the host name only), which stays the same across restarts. For other commands, a random UUID per process, so two commands of one instance that run at once write separate series.
* `service.version`, `host.name`, `abfs.instance` (the ABFS instance name) and `abfs.username` (a hash of the user name).
* The SDK's `telemetry.sdk.name`, `telemetry.sdk.language` and `telemetry.sdk.version`.

`OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES` override any of ours except `telemetry.sdk.*` and add others, such as `cloud.region`. To report under another identity, set `service.instance.id` in `OTEL_RESOURCE_ATTRIBUTES`.

### cacheman under systemd

The cacheman service that `abfs init` or `cacheman init` sets up runs under `systemd` and does not see `OTEL_*` variables set in a shell. Without them it exports with the defaults: OTLP over HTTP with TLS to `https://localhost:4318`. Set them for the service in a drop-in, then restart it (replace `default` with the instance name). The drop-in survives a later `abfs init`, which rewrites only the unit file:

```sh
systemctl --user edit cacheman@default
abfs cacheman restart
```

```ini
[Service]
Environment=OTEL_EXPORTER_OTLP_PROTOCOL=grpc
Environment=OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4317
```

`systemctl --user edit` needs a terminal. A script writes the same lines to `~/.config/systemd/user/cacheman@default.service.d/override.conf`; `abfs cacheman restart` reloads the unit files itself.

## Metrics per component

### Server

| Metric | Type | Labels | What it answers |
|---|---|---|---|
| `abfs_server_requests_total` | counter | `method`, `result` | Requests by method and result |
| `abfs_server_requests_in_flight` | gauge | `method` | Requests in progress |
| `abfs_server_headers_keys_total` | counter | `result` (`found`, `not_found`) | Keys looked up by `Headers` |
| `abfs_server_headers_batch_keys` | histogram | | Keys per `Headers` call |
| `abfs_server_object_bytes_total` | counter | `direction` (`in` for `PutObject`, `out` for `GetObject`) | Encoded object bytes moved |
| `rpc.server.call.duration` | histogram | `rpc.method` (`abfs.ABFS/<method>`), `rpc.status_code` | Latency per gRPC method and status |
| `abfs_server_serving` | gauge | | 1 while the server reports `SERVING` |
| `abfs_server_backend_up` | gauge | `backend` | 1 when the backend check passed in the last probe round |

The `result` of a request is `ok`, `not_found` (the object does not exist, or the ref's server is unknown), `missing_links` (the server does not have every object the request links to), `permission_denied`, `ref_mismatch` (`XchgRef` or `XchgRefs` found a ref at a value other than the expected one), `canceled` (the client canceled the request or its deadline passed) or `error` (any other error).

`rpc.server.call.duration` is recorded in the gRPC handler that also traces calls. Its buckets run from 50 microseconds to 1 hour. gRPC health checks and reflection are not recorded.

The health gauges need `--health-probe-interval` and a backend with a probe (not `in-memory`); see [Health checks while serving](README.md#health-checks-while-serving).

The GC metrics of the GCP server and of `gc run` are listed under Metrics in [GCP_GC.md](GCP_GC.md#metrics).

### git-pusher

The gauges are sampled every 30 seconds.

| Metric | Type | Labels | What it answers |
|---|---|---|---|
| `abfs_pusher_pushes_total` | counter | `result` (`ok`, `canceled`, `error`) | Push rate and failures |
| `abfs_pusher_push_duration_seconds` | histogram | `result` | Push time, fetch to end of upload |
| `abfs_pusher_projects` | gauge | `state`, `seeded` | Projects of this pusher by push state (`created`, `initialized`, `sleep`, `fetch`, `diff`, `push-blobs`, `push-objects`, `push-packs`) and by `seeded` (pushed successfully at least once; after a pusher restart, from the start of the project's first push) |
| `abfs_pusher_pool_projects` | gauge | | Projects in the manifests of the whole pool |
| `abfs_pusher_projects_failing` | gauge | | Projects whose last push failed |
| `abfs_pusher_oldest_success_age_seconds` | gauge | | Age of the stalest last successful push among seeded projects |
| `abfs_pusher_mirror_bytes` | gauge | `seeded` | Git pack size of the local mirrors |
| `abfs_pusher_projects_without_mirror` | gauge | | Projects not fetched yet |
| `abfs_pusher_dagsync_requests` | gauge | `state`, `type` | dagsync upload requests of running pushes |
| `abfs_pusher_transferred_bytes_total` | counter | `direction` (`sent`, `received`) | Bytes to and from the ABFS server |
| `abfs_pusher_repos` | gauge | `listed` | Manifest repositories, by whether they were ever listed |
| `abfs_pusher_repos_failing` | gauge | | Manifest repositories whose last listing failed |

### cacheman

The four gauges are sampled every 2 minutes.

| Metric | Type | Labels | What it answers |
|---|---|---|---|
| `abfs_cacheman_memory_bytes` | gauge | | Resident memory of cacheman |
| `abfs_cacheman_local_cache_size_bytes` | gauge | | Disk space of the local cache |
| `abfs_cacheman_eviction_total` | gauge | | Objects evicted from the local cache since start |
| `abfs_cacheman_server_rpc_oldest_age_seconds` | gauge | | Age of the oldest open RPC to the server, 0 when none |
| `abfs_cacheman_fetch_queue_wait_seconds` | histogram | `type` | Time a fetch waited for a worker |
| `abfs_cacheman_fetch_duration_seconds` | histogram | `type`, `result` (`ok`, `not_found`, `error`) | Time to fetch an item from the server and store it |

`type` is `blob`, `tree`, `object`, `ari`, `cas_blob`, `map` or `other`.

### Builds

At the end of each build, `abfsbox build-finished` sends the build's figures to cacheman, which records them when its metrics are on. A successful build that did no work sends nothing.

All build metrics carry `build_goal`, `status` (`success`, `failure`) and `android_target` (`TARGET_PRODUCT-TARGET_BUILD_VARIANT`, or `unknown`). `build_goal` is one of `dist`, `otapackage`, `target-files-package`, `checkbuild`, `droid`, `sdk`, `platform`, `general-tests`, `nothing`, `soong` (stopped before the main ninja run), `other` or `unknown`.

| Metric | Type | Extra labels | What it answers |
|---|---|---|---|
| `abfs_build_duration_seconds` | histogram | | Wall-clock time of a build |
| `abfs_build_phase_duration_seconds` | histogram | `phase` | Time per ninja phase: `parse`, `load_ninja_files`, `load_files`, `build_graph`, `init_states`, `eval_files`, `eval_nodes`, `run` |
| `abfs_build_cache_hit_ratio` | histogram | | Share of lookups that hit, per build |
| `abfs_build_cache_time_hit_ratio` | histogram | | Share of step run time from the cache, per build |
| `abfs_build_cache_hits_total` | counter | | Cache hits |
| `abfs_build_cache_misses_total` | counter | | Cache misses |
| `abfs_build_steps_total` | counter | `run_type` | Steps by run type: `local`, `local-no-tap`, `fallback-busy`, `fallback-error`, `remote`, `cached`, `delayed-cached`, `other` |
| `abfs_build_cache_miss_reasons_total` | counter | `reason` | Steps executed after a lookup: `no_result`, `skipped`, `mismatch`, `apply_failed`, `other` |
| `abfs_build_steps_not_looked_up_total` | counter | `reason` | Steps executed without a lookup: `cache_off`, `phony_output`, `other` |
| `abfs_build_cache_rejected_responses_total` | counter | `reason` | Cached responses not used: `skipped`, `mismatch`, `apply_failed`, `other` |
| `abfs_build_step_run_seconds_total` | counter | `source` | Step run time by `source`: `cache`, `executed`, `not_looked_up` |
| `abfs_build_cache_saved_cpu_seconds_total` | counter | | CPU time of the cached steps |

While a build runs, ninja reports to cacheman every 15 seconds; cacheman drops a run 45 seconds after its last report. Gauges per node:

| Metric | Type | Labels | What it answers |
|---|---|---|---|
| `abfs_build_ninja_runs_active` | gauge | | Running ninja processes |
| `abfs_build_progress_stall_seconds` | gauge | `builders` (`idle`, `busy`) | Longest time a run made no progress, by whether a step runs |
| `abfs_build_cache_checks_in_flight` | gauge | `phase` (`prepare`, `lookup`, `clean`) | Open cache checks: request building in ninja, lookup through cacheman, up-to-date check |

With `setup.psi-cpu`, `setup.psi-io` or `setup.psi-mem` set, ninja holds its builders under node pressure, which also reads as an idle stall.

`abfs mount` records `abfs_mount_time_seconds` (histogram), the time to start a mount.

## Traces

Commands of the `abfs` binary trace when `OTEL_TRACES_EXPORTER` names an exporter other than `none`. Tracing does not depend on `metrics-provider` or `record-client-metrics`. Set the variables for each process that should trace: a server records spans only for calls of a client that traces too. For cacheman under systemd, set them in its drop-in (see [cacheman under systemd](#cacheman-under-systemd)).

`OTEL_TRACES_EXPORTER` chooses the exporter:

* `otlp` sends OTLP to a collector. `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` or `OTEL_EXPORTER_OTLP_PROTOCOL` sets the protocol, `http/protobuf` (the default) or `grpc`, and `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` or `OTEL_EXPORTER_OTLP_ENDPOINT` the address.
* `console` writes spans as JSON to standard output.

```sh
OTEL_TRACES_EXPORTER=otlp OTEL_EXPORTER_OTLP_PROTOCOL=grpc OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4317 \
  abfs git-pusher
```

### Sampling

Sampling follows the caller. With `OTEL_TRACES_SAMPLER` empty:

* git-pusher starts a trace for the first push of each project after it starts, and for the later pushes at the ratio in `OTEL_TRACES_SAMPLER_ARG` (`0.01` by default). A ratio of `1` traces every push, by default each minute per project.
* All other processes, the server included, start no traces. They record a call only when the caller sent a sampled W3C `traceparent` header.

`OTEL_TRACES_SAMPLER` and `OTEL_TRACES_SAMPLER_ARG` replace this default with a standard sampler. A server with `parentbased_always_on` records every call of every client that does not trace. An `OTEL_TRACES_SAMPLER` value that is not a standard sampler name logs a warning and keeps the default.

Only git-pusher starts traces, so set the variables for git-pusher and the server. On cacheman and the CLI they cost a little on every call and record nothing.

### What a push trace holds

A push trace has a `push` span with the `abfs.project` and `abfs.push.first` attributes. Its children are one span per push state, named like the state: `created` (the first push only), `fetch`, `diff`, `push-blobs`, `push-objects` and `push-packs`, with the child spans `missing-hashes`, `lfs` and `tree-helpers`. The calls `Headers`, `GetRefs` and `PutRefs` have a client span and a server span. The per-object calls `PutObject`, `GetObject`, `AddMapResult` and `MapResults` have no span and send no `traceparent`, so a push of millions of objects stays a trace of tens of spans. The state spans carry the object, blob and ref counts, plus `abfs.process.remote_wait_seconds` (time waited for `max-remote-pushes`) and `abfs.process.remote_bytes_sent`; these two count all pushes that run in the process at the same time.

Things to know:

* gRPC health checks and reflection are not traced.
* At exit, spans flush in parallel with metrics, within the same 15 seconds. A push still running at exit loses its spans.
* Spans are dropped without a log when the export queue is full (`OTEL_BSP_MAX_QUEUE_SIZE`, 2048 by default).
* With a sampler that records cacheman's calls, a successful `GetObject` client span ends with status `CANCELLED` and lasts until the reader is closed.

## Logs

| Component | Where it logs |
|---|---|
| Server, git-pusher | Standard error; git-pusher logs a lot |
| cacheman | `logs/cacheman` in the instance directory (`~/.abfs/<instance>`), plus `logs/cachemand` for its standard output under systemd; read both with `abfs cacheman tail` |
| Mount daemon | `logs/abfs` in the instance directory |

The server logs one line per request with the client address, user, duration and arguments. Failed requests and requests over 10 seconds are always logged. `--log-sample-rate` sets the share of the other requests that are logged, from `0` to `1` (the default, every request). `--no-logging` turns request logging off. Both are flags of `abfs server` and go before the backend:

```sh
abfs server --port 50051 --log-sample-rate .01 file-based --local-dir "$SERVER_DIR"
```

## Which signal answers which question

* **Can CI start a build on a branch?** Run `abfs ready -b <branch> --wait -o pinned.xml` and mount the pinned file (see [Mounting from CI](README.md#mounting-from-ci)). Do not use the pusher gauges for this: a project counts as seeded after its first successful push, so the gauges can show a full seed while the branch's latest revision is not pushed yet.
* **Is the seed progressing?** `sum(abfs_pusher_projects{seeded="true"}) / max(abfs_pusher_pool_projects)`, see [Seed progress](#seed-progress).
* **Is a pusher behind or failing?** `abfs_pusher_oldest_success_age_seconds` and the `_failing` gauges; per project, [git-pusher status](README.md#git-pusher-status).
* **Is the server healthy and fast?** `abfs_server_serving`, `abfs_server_backend_up`, the share of `abfs_server_requests_total` with `result="error"`, and `rpc.server.call.duration` per method.
* **Is cacheman stuck on the server?** `abfs_cacheman_server_rpc_oldest_age_seconds` keeps growing while an RPC hangs.
* **Is cacheman slow to fetch from the server?** `abfs_cacheman_fetch_queue_wait_seconds` (queue) against `abfs_cacheman_fetch_duration_seconds` (fetch).
* **Is a build stuck?** `abfs_build_progress_stall_seconds{builders="idle"}` grows; `abfs_build_cache_checks_in_flight` shows whether it waits in ninja (`prepare`) or on cacheman (`lookup`).
* **Why is a build slow, what is its cache hit rate?** The `abfs_build_*` metrics; the reason counters say why steps ran.

### Seed progress

The seed progress is:

```promql
sum(abfs_pusher_projects{seeded="true"}) / max(abfs_pusher_pool_projects)
```

The denominator is the pool gauge because a stopped pusher stops reporting, so a sum over running pushers alone would look complete. A pusher is missing or has not reported yet when this is above 0:

```promql
max(abfs_pusher_pool_projects) - sum(abfs_pusher_projects)
```

The seed is ready when all of these hold. The first line rules out a pool whose manifests are not listed yet.

```promql
max(abfs_pusher_pool_projects) > 0
sum(abfs_pusher_projects{seeded="true"}) == max(abfs_pusher_pool_projects)
sum(abfs_pusher_projects_failing) == 0
sum(abfs_pusher_repos{listed="false"}) == 0
```

## Suggested alerts

Set the thresholds and `for` durations from your own push interval and traffic.

| Expression | Catches |
|---|---|
| `abfs_server_serving == 0` | A server that reports `NOT_SERVING` or shuts down |
| `abfs_server_backend_up == 0` | A backend check that fails |
| `sum(rate(abfs_server_requests_total{result="error"}[5m])) / sum(rate(abfs_server_requests_total[5m])) > 0.01` | Errors above 1% of requests |
| `absent(abfs_pusher_pool_projects)` | No git-pusher reports |
| `sum(abfs_pusher_projects) < max(abfs_pusher_pool_projects)` | Projects no running pusher holds |
| `sum(abfs_pusher_projects_failing) > 0` | Projects whose last push failed |
| `sum(abfs_pusher_repos_failing) > 0` | Manifest listing fails |
| `max(abfs_pusher_oldest_success_age_seconds) > 3600` | A project not pushed for an hour |
| `max(abfs_cacheman_server_rpc_oldest_age_seconds) > 600` | A cacheman RPC open for 10 minutes |
| `max by (instance) (abfs_build_progress_stall_seconds{builders="idle"}) > 600` | A build that ran no step and made no progress for 10 minutes |

For the GC cycle gauges, see [GCP_GC.md](GCP_GC.md#metrics).
