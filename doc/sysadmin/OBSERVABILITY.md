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

A comma-separated list combines them, for example `OTEL_METRICS_EXPORTER=otlp,prometheus` to push to a collector and serve `/metrics`. `OTEL_METRICS_PRODUCERS` does not apply. A name listed twice, a name other than these four or an unknown OTLP protocol turns metrics off with a warning. `OTEL_SDK_DISABLED=true` turns off metrics and traces.

The other standard `OTEL_*` variables apply as well, for example `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_METRIC_EXPORT_INTERVAL` (in milliseconds, 60000 by default), `OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES`:

```sh
OTEL_METRICS_EXPORTER=console OTEL_METRIC_EXPORT_INTERVAL=5000 \
  abfs --kv metrics-provider=otel --kv record-client-metrics=true cacheman run
```

Things to know:

* A command that is not a daemon, such as `abfs mount`, starts an exporter only when its code first asks for a meter, which in practice is when it creates its first metric.
* Each command waits up to 15 seconds at exit for its final export. With `otlp`, that export comes at least 5 seconds after the previous one, since some backends reject two points of one series less than 5 seconds apart. A command can take up to 5 seconds longer to exit. If an export still in flight leaves too little time, the final export is skipped with a warning.
* Each process sets the global OpenTelemetry providers of the signals that are on, so libraries it uses that record through them export the same way.
* Each metric keeps at most 2000 attribute sets for the life of the process. Measurements with a new attribute set past that go to one series with the attribute `otel.metric.overflow=true`. Over `otlp` and `console`, histograms keep at most 500.
* A counter or histogram measurement made inside a sampled span carries an exemplar with the trace and span id: the push metrics of a traced push, and the server's request metrics and `rpc.server.call.duration` of a traced call. The Prometheus endpoint serves exemplars when the scraper asks for the OpenMetrics format. `OTEL_METRICS_EXEMPLAR_FILTER` changes which measurements get one.
* A metric has one name over OTLP and another in a Prometheus scrape; see [Metric names](#metric-names).

### Resource attributes

Each process describes itself with these resource attributes:

* `service.name`: `abfs-server` for `abfs server` and `abfs-server`, `abfs-git-pusher`, `abfs-cacheman`, or `abfs` for the other commands.
* `service.instance.id`: for a daemon, the host name and the ABFS instance name, for example `buildhost/default` (`abfs-server` reports the host name only), which stays the same across restarts. For other commands, a random UUID per process, so two commands of one instance that run at once write separate series.
* `service.version`, `host.name`, `abfs.instance` (the ABFS instance name, absent on `abfs-server` and when no instance is set up) and `abfs.username` (a hash of the user name).
* The SDK's `telemetry.sdk.name`, `telemetry.sdk.language` and `telemetry.sdk.version`.

`OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES` override any of ours except `telemetry.sdk.*` and add others, such as `cloud.region`. To report under another identity, set `service.instance.id` in `OTEL_RESOURCE_ATTRIBUTES`.

### Metric names

Most ABFS metrics are OpenTelemetry instruments with dotted names, such as `abfs.pusher.project.count` and `rpc.server.call.duration`. The metrics of upstream's `shared/metrics` package keep their Prometheus-style names in every exporter: the cacheman gauges `abfs_cacheman_memory_bytes`, `abfs_cacheman_local_cache_size_bytes` and `abfs_cacheman_eviction_total`, five build metrics, `abfs_mount_time_seconds`, the server health gauges and the GC cycle gauges. Their scope (`otel_scope_name`) is `github.com/google/abfs/shared/metrics/otelmetrics`.

Over OTLP, the backend receives the dotted name and the attributes as they are. A Prometheus-compatible backend that ingests OTLP and keeps UTF-8 metric names stores the name without a unit or `_total` suffix; histograms add `_bucket`, `_count` and `_sum`. Select such a name in PromQL with `__name__`, for example `{__name__="abfs.pusher.pushes"}` or `{__name__="rpc.server.call.duration_bucket"}`. A label key with dots needs double quotes too, for example `{__name__="rpc.server.call.duration_bucket", "rpc.method"="abfs.ABFS/Headers"}`; a bare `rpc.method="abfs.ABFS/Headers"` is a syntax error. The backend sets `job` from `service.name` and `instance` from `service.instance.id`, so each role has its own `job`.

The Prometheus endpoint translates the name: dots become underscores, the unit is added unless the name already holds it (`{project}` and `1` add none), and counters get `_total`. Up-down counters become gauges without `_total`. `abfs.pusher.project.count` becomes `abfs_pusher_project_count`, `abfs.pusher.io` becomes `abfs_pusher_io_bytes_total` and `rpc.server.call.duration` becomes `rpc_server_call_duration_seconds`, with labels such as `rpc_method` and `rpc_status_code`. `job` and `instance` come from the scrape config. The resource attributes, `service_name` included, appear only on the `target_info` series.

The tables below give both names. The queries in this guide use the scrape names.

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

Each table gives the OpenTelemetry name, the name in a Prometheus scrape, the kind and unit, and the labels. Gauges and up-down counters of git-pusher and cacheman are read when the metrics are collected.

### Server

| Metric | Scrape name | Kind, unit | Labels | What it answers |
|---|---|---|---|---|
| `abfs.server.requests` | `abfs_server_requests_total` | counter, `{request}` | `method`, `result` | Requests by method and result |
| `abfs.server.active_requests` | `abfs_server_active_requests` | up-down counter, `{request}` | `method` | Requests in progress; a `GetObject` until the server has sent the object |
| `abfs.server.headers.keys` | `abfs_server_headers_keys_total` | counter, `{key}` | `result` (`found`, `not_found`) | Keys that successful `Headers` calls looked up |
| `abfs.server.headers.batch_keys` | `abfs_server_headers_batch_keys` | histogram, `{key}` | | Keys per `Headers` call, buckets 1 to 10000 |
| `abfs.server.object.io` | `abfs_server_object_io_bytes_total` | counter, `By` | `direction` (`in` for `PutObject`, `out` for `GetObject`) | Encoded object bytes moved |
| `rpc.server.call.duration` | `rpc_server_call_duration_seconds` | histogram, `s` | `rpc.method` (`abfs.ABFS/<method>`), `rpc.status_code`, `rpc.system.name` (`grpc`), `error.type` on server errors | Latency per gRPC method and status |
| `abfs_server_serving` | same | gauge | | 1 while the server reports `SERVING` |
| `abfs_server_backend_up` | same | gauge | `backend` | 1 when the backend check passed in the last probe round |

`method` is the gRPC method name, such as `Headers` or `PutObject`, except `Version` for `GetVersion`. The `result` of a request is `ok`, `not_found` (the object does not exist, or the ref's server is unknown), `missing_links` (the server does not have every object the request links to), `permission_denied`, `ref_mismatch` (`XchgRef` or `XchgRefs` found a ref at a value other than the expected one), `canceled` or `error` (any other error). `canceled` means the client canceled the request, went away, or let its deadline pass before the server finished it. A `GetObject` is finished once the server has read the whole object; one the server stops before the end of the object counts as `error`.

`rpc.server.call.duration` is recorded in the gRPC handler that also traces calls. Its buckets run from 50 microseconds to 1 hour. gRPC health checks and reflection are not recorded.

The health gauges need `--health-probe-interval` and a backend with a probe (not `in-memory`); see [Health checks while serving](README.md#health-checks-while-serving).

The GCP server also records the client metrics of its storage libraries, such as `rpc.client.call.duration`; see [GCP_SERVER.md](GCP_SERVER.md). The GC metrics of the GCP server and of `gc run` are listed under Metrics in [GCP_GC.md](GCP_GC.md#metrics). Their names do not change in this release.

### git-pusher

The pusher reports its gauges and up-down counters only after it has loaded its first config. "Own projects" are the projects assigned to this pusher.

| Metric | Scrape name | Kind, unit | Labels | What it answers |
|---|---|---|---|---|
| `abfs.pusher.pushes` | `abfs_pusher_pushes_total` | counter, `{push}` | `result` (`ok`, `canceled`, `error`) | Push rate and failures |
| `abfs.pusher.push.duration` | `abfs_pusher_push_duration_seconds` | histogram, `s` | `result` | Push time, fetch to end of upload, buckets 1 second to 4 hours |
| `abfs.pusher.project.count` | `abfs_pusher_project_count` | up-down counter, `{project}` | `state`, `seeded` | Own projects by push state (`created`, `initialized`, `sleep`, `fetch`, `diff`, `push-blobs`, `push-objects`, `push-packs`; every state is reported, 0 when empty) and by `seeded` (pushed successfully at least once; after a pusher restart, from the start of the project's first push) |
| `abfs.pusher.pool.project.count` | `abfs_pusher_pool_project_count` | gauge, `{project}` | | Projects in the manifests of the whole pool, the same on every pusher |
| `abfs.pusher.failing_project.count` | `abfs_pusher_failing_project_count` | up-down counter, `{project}` | | Own projects whose last push failed |
| `abfs.pusher.oldest_success.age` | `abfs_pusher_oldest_success_age_seconds` | gauge, `s` | | Age of the stalest last successful push among seeded own projects; not reported until a project is seeded |
| `abfs.pusher.mirror.size` | `abfs_pusher_mirror_size_bytes` | up-down counter, `By` | `seeded` | Size of the pack files in the local mirrors, read from disk every 30 s; loose objects are not counted |
| `abfs.pusher.unmirrored_project.count` | `abfs_pusher_unmirrored_project_count` | up-down counter, `{project}` | | Own projects whose local mirror is not initialized yet |
| `abfs.pusher.dagsync.request.count` | `abfs_pusher_dagsync_request_count` | up-down counter, `{request}` | `state`, `type` | dagsync upload requests of the pushes that are uploading; a pair seen once reports 0 while no push uploads |
| `abfs.pusher.io` | `abfs_pusher_io_bytes_total` | counter, `By` | `direction` (`sent`, `received`) | Message bytes to and from the ABFS server; no exemplars on purpose, since it is recorded per gRPC message without the push context, which keeps the exemplar reservoir from being locked on every object chunk |
| `abfs.pusher.repo.count` | `abfs_pusher_repo_count` | up-down counter, `{repo}` | `listed` | Watched manifest repositories, by whether they were ever listed |
| `abfs.pusher.failing_repo.count` | `abfs_pusher_failing_repo_count` | up-down counter, `{repo}` | | Watched manifest repositories whose last listing failed |

### cacheman

| Metric | Scrape name | Kind, unit | Labels | What it answers |
|---|---|---|---|---|
| `abfs_cacheman_memory_bytes` | same | gauge | | Resident memory of cacheman |
| `abfs_cacheman_local_cache_size_bytes` | same | gauge | | Disk space of the local cache |
| `abfs_cacheman_eviction_total` | same | gauge | | Objects evicted from the local cache since start |
| `abfs.cacheman.server_rpc.oldest.age` | `abfs_cacheman_server_rpc_oldest_age_seconds` | gauge, `s` | | Age of the oldest open RPC to the server, 0 when none |
| `abfs.cacheman.fetch.wait_time` | `abfs_cacheman_fetch_wait_time_seconds` | histogram, `s` | `type` | Time a fetch waited in the queue for a worker |
| `abfs.cacheman.fetch.duration` | `abfs_cacheman_fetch_duration_seconds` | histogram, `s` | `type`, `result` (`ok`, `not_found`, `error`) | Time a worker took to fetch an item from the server and store it |

The first three gauges are sampled every 2 minutes and first appear 2 minutes after start. The RPC age counts a `GetObject` until its reader is closed. `type` is `blob`, `tree`, `object`, `ari`, `cas_blob`, `map` or `other`. The fetch histograms are recorded in the fetch workers, outside any trace, so they carry no exemplars.

### Builds

At the end of each build, `abfsbox build-finished` sends the build's figures to cacheman, which records them when its metrics are on. A successful build that did no work sends nothing.

All build metrics carry `build_goal`, `status` (`success`, `failure`) and `android_target` (`TARGET_PRODUCT-TARGET_BUILD_VARIANT`, or `unknown`). `build_goal` is one of `dist`, `otapackage`, `target-files-package`, `checkbuild`, `droid`, `sdk`, `platform`, `general-tests`, `nothing`, `soong` (stopped before the main ninja run), `other` or `unknown`. A `run_type` or `reason` value that cacheman does not know becomes `other`.

| Metric | Scrape name | Kind, unit | Extra labels | What it answers |
|---|---|---|---|---|
| `abfs_build_duration_seconds` | same | histogram | | Wall-clock time of a build |
| `abfs_build_phase_duration_seconds` | same | histogram | `phase` | Time per ninja phase: `parse`, `load_ninja_files`, `load_files`, `build_graph`, `init_states`, `eval_files`, `eval_nodes`, `run` |
| `abfs_build_cache_hit_ratio` | same | histogram | | Share of lookups that hit, per build |
| `abfs_build_cache_hits_total` | same | counter | | Cache hits |
| `abfs_build_cache_misses_total` | same | counter | | Cache misses |
| `abfs.build.cache.time_hit.ratio` | `abfs_build_cache_time_hit_ratio` | histogram, `1` | | Share of step run time from the cache, per build; a build whose looked-up steps took no time records none |
| `abfs.build.steps` | `abfs_build_steps_total` | counter, `{step}` | `run_type` | Completed steps by run type: `local`, `local-no-tap`, `fallback-busy`, `fallback-error`, `remote`, `cached`, `delayed-cached`, `other` |
| `abfs.build.cache.lookup_misses` | `abfs_build_cache_lookup_misses_total` | counter, `{step}` | `reason` | Steps executed after a lookup: `no_result`, `skipped`, `mismatch`, `apply_failed`, `other` |
| `abfs.build.steps.not_looked_up` | `abfs_build_steps_not_looked_up_total` | counter, `{step}` | `reason` | Steps executed without a lookup: `cache_off`, `phony_output`, `other` |
| `abfs.build.cache.rejected_responses` | `abfs_build_cache_rejected_responses_total` | counter, `{response}` | `reason` | Cached responses not used: `skipped`, `mismatch`, `apply_failed`, `other` |
| `abfs.build.step.time` | `abfs_build_step_time_seconds_total` | counter, `s` | `source` | Step run time by `source`: `cache` (as measured by the builds that produced the cached steps), `executed`, `not_looked_up` |
| `abfs.build.cache.saved_cpu_time` | `abfs_build_cache_saved_cpu_time_seconds_total` | counter, `s` | | User and system CPU time of the cached steps |

While a build runs, ninja reports its progress to cacheman every 15 seconds; cacheman drops a run after 3 missed reports. Ninja stops reporting when cacheman runs without `record-client-metrics: true`. Per node:

| Metric | Scrape name | Kind, unit | Labels | What it answers |
|---|---|---|---|---|
| `abfs.build.active_ninja_runs` | `abfs_build_active_ninja_runs` | up-down counter, `{run}` | | Ninja runs that report their progress |
| `abfs.build.progress.stall` | `abfs_build_progress_stall_seconds` | gauge, `s` | `builders` (`idle`, `busy`) | Longest time a run made no progress, by whether any of its builders runs a step; 0 when no run is in that class |
| `abfs.build.cache.active_checks` | `abfs_build_cache_active_checks` | up-down counter, `{check}` | `phase` (`prepare`, `lookup`, `clean`) | Open cache checks: request building in ninja, lookup through cacheman, up-to-date check |

With `setup.psi-cpu`, `setup.psi-io` or `setup.psi-mem` set, ninja holds its builders under node pressure, which also reads as an idle stall.

`abfs mount` records `abfs_mount_time_seconds` (histogram), the time to start a mount.

### Go runtime

The daemons (`abfs-server`, `abfs server`, `abfs git-pusher` and cacheman) also report the Go runtime metrics of the OpenTelemetry semantic conventions; other commands do not. They are read from the runtime at most every 15 seconds. If they fail to start, the daemon logs a warning and its other metrics keep working.

| OTel name | Scrape name | Kind, unit | Labels |
|---|---|---|---|
| `go.memory.used` | `go_memory_used_bytes` | up-down counter, `By` | `go.memory.type` (`stack`, `other`) |
| `go.memory.limit` | `go_memory_limit_bytes` | up-down counter, `By` | only when a limit such as `GOMEMLIMIT` is set |
| `go.memory.allocated` | `go_memory_allocated_bytes_total` | counter, `By` | |
| `go.memory.allocations` | `go_memory_allocations_total` | counter, `{allocation}` | |
| `go.memory.gc.goal` | `go_memory_gc_goal_bytes` | up-down counter, `By` | |
| `go.goroutine.count` | `go_goroutine_count` | up-down counter, `{goroutine}` | |
| `go.processor.limit` | `go_processor_limit` | up-down counter, `{thread}` | |
| `go.config.gogc` | `go_config_gogc_percent` | up-down counter, `%` | |

`OTEL_GO_X_RUNTIME_METRICS_OPTIN`, an experimental variable of the OpenTelemetry runtime instrumentation, can add `go.cpu.time` and `go.memory.gc.cycles` (`go_cpu_time_seconds_total`, `go_memory_gc_cycles_total`), as in `OTEL_GO_X_RUNTIME_METRICS_OPTIN=go.cpu.time,go.memory.gc.cycles`.

## Traces

Commands of the `abfs` binary and `abfs-server` trace when `OTEL_TRACES_EXPORTER` names an exporter other than `none`; unset, they do not trace. It is parsed like `OTEL_METRICS_EXPORTER`, and a name listed twice, an unknown name or an unknown OTLP protocol turns traces off with a warning. Tracing does not depend on `metrics-provider` or `record-client-metrics`. Set the variables for each process that should trace: with the default sampler, a server records spans only for calls of a client that traces too. Calls carry the trace context in the W3C `traceparent` header, and baggage, if any, in `baggage`. For cacheman under systemd, set them in its drop-in (see [cacheman under systemd](#cacheman-under-systemd)).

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

A push trace has a `push` span with the `abfs.project` and `abfs.push.first` attributes. Its children are one span per push state, named like the state: `created` (the first push only), `fetch`, `diff`, `push-blobs`, `push-objects` and `push-packs`, with the child spans `missing-hashes`, `lfs` and `tree-helpers`. The calls `Headers`, `GetRefs` and `PutRefs` have a client span and a server span. The per-object calls `PutObject`, `GetObject`, `AddMapResult` and `MapResults` have no span and send no `traceparent`, so the spans of git-pusher and the ABFS server stay in the tens for a push of millions of objects. A server backend that traces its own storage calls adds its spans under the server spans; on a large first push that can be thousands. The state spans carry the object, blob and ref counts, plus `abfs.process.remote_wait_seconds` (time waited for `max-remote-pushes`) and `abfs.process.remote_bytes_sent`; these two count all pushes that run in the process at the same time.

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

* **Can CI start a build on a branch?** Run `abfs ready -b <branch> --wait -o pinned.xml` and mount the pinned file (see [Mounting from CI](README.md#mounting-from-ci)). Do not use the pusher metrics for this: a project counts as seeded after its first successful push, so they can show a full seed while the branch's latest revision is not pushed yet.
* **Is the seed progressing?** `sum(abfs_pusher_project_count{seeded="true"}) / max(abfs_pusher_pool_project_count)`, see [Seed progress](#seed-progress).
* **Is a pusher behind or failing?** `abfs_pusher_oldest_success_age_seconds`, `abfs_pusher_failing_project_count` and `abfs_pusher_failing_repo_count`; per project, [git-pusher status](README.md#git-pusher-status).
* **Is the server healthy and fast?** `abfs_server_serving`, `abfs_server_backend_up`, the share of `abfs_server_requests_total` with `result="error"`, and `rpc_server_call_duration_seconds` per method.
* **Is cacheman stuck on the server?** `abfs_cacheman_server_rpc_oldest_age_seconds` keeps growing while an RPC hangs.
* **Is cacheman slow to fetch from the server?** `abfs_cacheman_fetch_wait_time_seconds` (queue) against `abfs_cacheman_fetch_duration_seconds` (fetch).
* **Is a build stuck?** `abfs_build_progress_stall_seconds{builders="idle"}` grows; `abfs_build_cache_active_checks` shows whether it waits in ninja (`prepare`) or on cacheman (`lookup`).
* **Why is a build slow, what is its cache hit rate?** The `abfs_build_*` metrics; the reason counters say why steps ran.

### Seed progress

The seed progress is:

```promql
sum(abfs_pusher_project_count{seeded="true"}) / max(abfs_pusher_pool_project_count)
```

On a backend that receives OTLP and keeps dotted names, the same query is:

```promql
sum({__name__="abfs.pusher.project.count", seeded="true"}) / max({__name__="abfs.pusher.pool.project.count"})
```

The denominator is the pool gauge because a stopped pusher stops reporting, so a sum over running pushers alone would look complete. A pusher is missing or has not reported yet when this is above 0:

```promql
max(abfs_pusher_pool_project_count) - sum(abfs_pusher_project_count)
```

The seed is ready when all of these hold. The first line rules out a pool whose manifests are not listed yet.

```promql
max(abfs_pusher_pool_project_count) > 0
sum(abfs_pusher_project_count{seeded="true"}) == max(abfs_pusher_pool_project_count)
sum(abfs_pusher_failing_project_count) == 0
sum(abfs_pusher_repo_count{listed="false"}) == 0
```

## Suggested alerts

Set the thresholds and `for` durations from your own push interval and traffic.

The expressions use the scrape names. Over OTLP, write the dotted names, for example `sum({__name__="abfs.pusher.project.count"}) < max({__name__="abfs.pusher.pool.project.count"})` or `max by (instance) ({__name__="abfs.build.progress.stall", builders="idle"}) > 600`.

| Expression | Catches |
|---|---|
| `abfs_server_serving == 0` | A server that reports `NOT_SERVING` or shuts down |
| `abfs_server_backend_up == 0` | A backend check that fails |
| `sum(rate(abfs_server_requests_total{result="error"}[5m])) / sum(rate(abfs_server_requests_total[5m])) > 0.01` | Errors above 1% of requests |
| `absent(abfs_pusher_pool_project_count)` | No git-pusher reports |
| `count(abfs_pusher_pool_project_count) < 3` | Fewer pushers report than you run (here 3) |
| `sum(abfs_pusher_project_count) < max(abfs_pusher_pool_project_count)` | Projects no running pusher holds |
| `sum(abfs_pusher_failing_project_count) > 0` | Projects whose last push failed |
| `sum(abfs_pusher_failing_repo_count) > 0` | Manifest listing fails |
| `max(abfs_pusher_oldest_success_age_seconds) > 3600` | A project not pushed for an hour |
| `max(abfs_cacheman_server_rpc_oldest_age_seconds) > 600` | A cacheman RPC open for 10 minutes |
| `max by (instance) (abfs_build_progress_stall_seconds{builders="idle"}) > 600` | A build that ran no step and made no progress for 10 minutes |

For the GC cycle gauges, see [GCP_GC.md](GCP_GC.md#metrics).

## Upgrading to the OpenTelemetry metric names

This release changes how ABFS names and identifies its metrics. Move dashboards and alerts in the same release as the binaries: old queries return nothing once the new binaries run, and new queries return nothing before.

* Names: every metric in the table below has a new OpenTelemetry name, and 17 of them also have a new scrape name. Over OTLP, the old name was the scrape name, so every one of them changes there. The other metrics keep their names (see [Metric names](#metric-names)).
* `job` over OTLP: the role's `service.name` (`abfs-server`, `abfs-git-pusher`, `abfs-cacheman`, `abfs`) instead of `abfs` for every process. In a scrape, `job` still comes from the scrape config.
* Scope: the metrics that keep their names now carry `otel_scope_name="github.com/google/abfs/shared/metrics/otelmetrics"` instead of `github.com/google/abfs`.
* Resource: `abfs.runID` is gone, and short commands report a random `service.instance.id` per process.

The new `job` and scope label give every series a new identity once, at the upgrade. A query that does not aggregate over `job` and `otel_scope_name` shows a gap there.

| Old name | OpenTelemetry name | Scrape name |
|---|---|---|
| `abfs_server_requests_total` | `abfs.server.requests` | same as old |
| `abfs_server_requests_in_flight` | `abfs.server.active_requests` | `abfs_server_active_requests` |
| `abfs_server_headers_keys_total` | `abfs.server.headers.keys` | same as old |
| `abfs_server_headers_batch_keys` | `abfs.server.headers.batch_keys` | same as old |
| `abfs_server_object_bytes_total` | `abfs.server.object.io` | `abfs_server_object_io_bytes_total` |
| `abfs_pusher_pushes_total` | `abfs.pusher.pushes` | same as old |
| `abfs_pusher_push_duration_seconds` | `abfs.pusher.push.duration` | same as old |
| `abfs_pusher_projects` | `abfs.pusher.project.count` | `abfs_pusher_project_count` |
| `abfs_pusher_pool_projects` | `abfs.pusher.pool.project.count` | `abfs_pusher_pool_project_count` |
| `abfs_pusher_projects_failing` | `abfs.pusher.failing_project.count` | `abfs_pusher_failing_project_count` |
| `abfs_pusher_oldest_success_age_seconds` | `abfs.pusher.oldest_success.age` | same as old |
| `abfs_pusher_mirror_bytes` | `abfs.pusher.mirror.size` | `abfs_pusher_mirror_size_bytes` |
| `abfs_pusher_projects_without_mirror` | `abfs.pusher.unmirrored_project.count` | `abfs_pusher_unmirrored_project_count` |
| `abfs_pusher_dagsync_requests` | `abfs.pusher.dagsync.request.count` | `abfs_pusher_dagsync_request_count` |
| `abfs_pusher_transferred_bytes_total` | `abfs.pusher.io` | `abfs_pusher_io_bytes_total` |
| `abfs_pusher_repos` | `abfs.pusher.repo.count` | `abfs_pusher_repo_count` |
| `abfs_pusher_repos_failing` | `abfs.pusher.failing_repo.count` | `abfs_pusher_failing_repo_count` |
| `abfs_cacheman_server_rpc_oldest_age_seconds` | `abfs.cacheman.server_rpc.oldest.age` | same as old |
| `abfs_cacheman_fetch_queue_wait_seconds` | `abfs.cacheman.fetch.wait_time` | `abfs_cacheman_fetch_wait_time_seconds` |
| `abfs_cacheman_fetch_duration_seconds` | `abfs.cacheman.fetch.duration` | same as old |
| `abfs_build_steps_total` | `abfs.build.steps` | same as old |
| `abfs_build_cache_miss_reasons_total` | `abfs.build.cache.lookup_misses` | `abfs_build_cache_lookup_misses_total` |
| `abfs_build_steps_not_looked_up_total` | `abfs.build.steps.not_looked_up` | same as old |
| `abfs_build_cache_rejected_responses_total` | `abfs.build.cache.rejected_responses` | same as old |
| `abfs_build_step_run_seconds_total` | `abfs.build.step.time` | `abfs_build_step_time_seconds_total` |
| `abfs_build_cache_saved_cpu_seconds_total` | `abfs.build.cache.saved_cpu_time` | `abfs_build_cache_saved_cpu_time_seconds_total` |
| `abfs_build_cache_time_hit_ratio` | `abfs.build.cache.time_hit.ratio` | same as old |
| `abfs_build_ninja_runs_active` | `abfs.build.active_ninja_runs` | `abfs_build_active_ninja_runs` |
| `abfs_build_progress_stall_seconds` | `abfs.build.progress.stall` | same as old |
| `abfs_build_cache_checks_in_flight` | `abfs.build.cache.active_checks` | `abfs_build_cache_active_checks` |
