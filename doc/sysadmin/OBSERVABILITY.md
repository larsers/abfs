# ABFS / Observability

ABFS exports metrics and traces with OpenTelemetry. Both are off by default.

## Quick start

Set two keys in the instance config to enable metrics for every command:

```sh
abfs --kv metrics-provider=otel --kv record-client-metrics=true config -w
```

Then choose where the metrics go in the environment of each process. To send OTLP to a collector:

```sh
OTEL_EXPORTER_OTLP_ENDPOINT=http://collector.example.com:4318 abfs git-pusher
```

To serve `/metrics` for a Prometheus scrape (on `localhost` unless you also set `OTEL_EXPORTER_PROMETHEUS_HOST`):

```sh
OTEL_METRICS_EXPORTER=prometheus OTEL_EXPORTER_PROMETHEUS_PORT=9464 abfs git-pusher
```

The standalone `abfs-server` binary reads no instance config: setting `OTEL_METRICS_EXPORTER` alone enables its metrics. cacheman under systemd needs the variables in a drop-in (see [cacheman under systemd](#cacheman-under-systemd)). [Metrics](#metrics) and [Traces](#traces) give the details.

## How it works

### Metrics

The server, git-pusher, cacheman and the other commands of the `abfs` binary export the metrics they record. So does the standalone `cacheman` binary that `make cacheman` and `make cacheman-static` build. Two config keys enable export:

* `metrics-provider: otel` selects the OpenTelemetry backend.
* `record-client-metrics: true` enables recording for every command, the server and git-pusher included. Without it, nothing is exported.

Set them in the instance config file with `abfs config -w`, as in [Quick start](#quick-start), or for one command with the global flag `--kv` before the subcommand:

```sh
abfs --kv metrics-provider=otel --kv record-client-metrics=true cacheman run
```

The standalone `abfs-server` binary reads no config. `OTEL_METRICS_EXPORTER` alone enables its metrics (see [GCP_SERVER.md](GCP_SERVER.md)).

`OTEL_METRICS_EXPORTER` chooses the exporter:

* `otlp` (the default) sends OTLP to a collector. `OTEL_EXPORTER_OTLP_METRICS_PROTOCOL` or `OTEL_EXPORTER_OTLP_PROTOCOL` sets the protocol, `http/protobuf` (the default) or `grpc`.
* `prometheus` serves `/metrics` for scraping on `OTEL_EXPORTER_PROMETHEUS_HOST` (default `localhost`) and `OTEL_EXPORTER_PROMETHEUS_PORT` (default `9464`). It serves values only while the process runs, and only the daemons serve it: `abfs server`, `abfs-server`, `abfs git-pusher` and cacheman. Other commands skip it. Use one port per process on a host. A daemon whose port is taken logs a warning and runs without the Prometheus exporter, and its other exporters keep working.
* `console` prints JSON to standard output, which is useful to check the setup.
* `none` exports nothing.

A comma-separated list combines them, for example `OTEL_METRICS_EXPORTER=otlp,prometheus` to push to a collector and serve `/metrics`. `OTEL_METRICS_PRODUCERS` does not apply. A name listed twice, an unknown exporter or an invalid OTLP protocol logs a warning and disables metrics. `OTEL_SDK_DISABLED=true` disables metrics and traces.

The other standard `OTEL_*` variables apply as well, for example `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_METRIC_EXPORT_INTERVAL` (in milliseconds, 60000 by default), `OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES`:

```sh
OTEL_METRICS_EXPORTER=console OTEL_METRIC_EXPORT_INTERVAL=5000 \
  abfs --kv metrics-provider=otel --kv record-client-metrics=true cacheman run
```

Each process registers its providers as the global OpenTelemetry providers for the enabled signals. Libraries that record through the global providers export the same way.

### Export at exit

A command that is not a daemon, such as `abfs mount`, starts an exporter only when its code first asks for a meter. In practice, that is when it creates its first metric.

Each command waits up to 15 seconds at exit for its final export. With `otlp`, that export comes at least 5 seconds after the previous one, since some backends reject two points of one series less than 5 seconds apart. A command can take up to 5 seconds longer to exit. If an export still in flight leaves too little time, the command skips the final export and logs a warning.

### Attribute limits and exemplars

Each metric keeps at most 2000 attribute sets for the life of the process. Measurements with a new attribute set past that limit go to one series with the attribute `otel.metric.overflow=true`. Over `otlp` and `console`, histograms keep at most 500.

A counter or histogram measurement made inside a sampled span carries an exemplar with the trace and span id. This covers the push metrics of a traced push, and the server's request metrics and `rpc.server.call.duration` for a traced call. The Prometheus endpoint serves exemplars when the scraper asks for the OpenMetrics format. `OTEL_METRICS_EXEMPLAR_FILTER` changes which measurements get one.

### Resource attributes

Each process describes itself with these resource attributes:

* `service.name`: `abfs-server` for `abfs server` and `abfs-server`, `abfs-git-pusher`, `abfs-cacheman`, or `abfs` for the other commands.
* `service.instance.id`: for a daemon, the host name and the ABFS instance name, for example `buildhost/default`, which stays the same across restarts. `abfs-server` reports the host name only. Other commands use a random UUID per process, so two commands that run at the same time on the same instance write separate series.
* `service.version`, `host.name`, `abfs.instance` (the ABFS instance name, absent on `abfs-server` and when no instance is set up) and `abfs.username` (a hash of the user name).
* The SDK's `telemetry.sdk.name`, `telemetry.sdk.language` and `telemetry.sdk.version`.

`OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES` override any of these attributes except `telemetry.sdk.*`, and can add others, such as `cloud.region`. To report under another identity, set `service.instance.id` in `OTEL_RESOURCE_ATTRIBUTES`.

### Metric names

Most ABFS metrics are OpenTelemetry instruments with dotted names, such as `abfs.pusher.project.count` and `rpc.server.call.duration`. A few older metrics keep their Prometheus-style names in every exporter: the cacheman gauges `abfs_cacheman_memory_bytes`, `abfs_cacheman_local_cache_size_bytes` and `abfs_cacheman_eviction_total`, five build metrics, `abfs_mount_time_seconds`, the server health gauges and the GC cycle gauges.

A dotted name reaches the backend in one of two forms:

| OpenTelemetry name | Over OTLP, in PromQL | Prometheus scrape |
|---|---|---|
| `abfs.pusher.io` (counter, `By`) | `{__name__="abfs.pusher.io"}` | `abfs_pusher_io_bytes_total` |
| `abfs.pusher.project.count` (up-down counter, `{project}`) | `{__name__="abfs.pusher.project.count"}` | `abfs_pusher_project_count` |
| `rpc.server.call.duration` (histogram, `s`) | `{__name__="rpc.server.call.duration_bucket", "rpc.method"="abfs.ABFS/Headers"}` | `rpc_server_call_duration_seconds_bucket{rpc_method="abfs.ABFS/Headers"}` |

Over OTLP, the backend receives the dotted name and the attributes as they are. A Prometheus-compatible backend that ingests OTLP and keeps UTF-8 metric names adds no unit or `_total` suffix, only `_bucket`, `_count` and `_sum` for histograms. PromQL needs `__name__` for such a name and double quotes around a label key with dots. A bare `rpc.method="abfs.ABFS/Headers"` is a syntax error. The backend sets `job` from `service.name` and `instance` from `service.instance.id`, so each role has its own `job`.

The Prometheus endpoint turns dots into underscores in names and labels. It adds the unit unless the name already holds it (`{project}` and `1` add none). Counters get `_total`, and up-down counters become gauges without it. `job` and `instance` come from the scrape config. The resource attributes, `service_name` included, appear only on the `target_info` series.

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

`systemctl --user edit` needs a terminal. For a scripted setup, write the same lines to `~/.config/systemd/user/cacheman@default.service.d/override.conf`. `abfs cacheman restart` reloads the unit files itself.

## Metrics per component

Each table gives the OpenTelemetry name and the scrape name. git-pusher and cacheman read their gauges and up-down counters when the metrics are collected.

### Server

| Metric | Scrape name | Kind, unit | Labels | Description |
|---|---|---|---|---|
| `abfs.server.requests` | `abfs_server_requests_total` | counter, `{request}` | `method`, `result` | Requests by method and result |
| `abfs.server.active_requests` | `abfs_server_active_requests` | up-down counter, `{request}` | `method` | Requests in progress. A `GetObject` counts until the server has sent the object. |
| `abfs.server.headers.keys` | `abfs_server_headers_keys_total` | counter, `{key}` | `result` (`found`, `not_found`) | Keys looked up by successful `Headers` calls |
| `abfs.server.headers.batch_keys` | `abfs_server_headers_batch_keys` | histogram, `{key}` | | Keys per `Headers` call, buckets 1 to 10000 |
| `abfs.server.object.io` | `abfs_server_object_io_bytes_total` | counter, `By` | `direction` (`in` for `PutObject`, `out` for `GetObject`) | Encoded object bytes moved |
| `rpc.server.call.duration` | `rpc_server_call_duration_seconds` | histogram, `s` | `rpc.method` (`abfs.ABFS/<method>`), `rpc.status_code`, `rpc.system.name` (`grpc`), `error.type` on server errors | Latency per gRPC method and status |
| `abfs_server_serving` | same | gauge | | 1 while the server reports `SERVING` |
| `abfs_server_backend_up` | same | gauge | `backend` | 1 when the backend check passed in the last probe round |

`method` is the gRPC method name, such as `Headers` or `PutObject`, except `Version` for `GetVersion`. `result` is one of:

* `ok`
* `not_found`: the object does not exist, or the ref's server is unknown.
* `missing_links`: the server does not have every object the request links to.
* `permission_denied`
* `ref_mismatch`: `XchgRef` or `XchgRefs` found a ref at a value other than the expected one.
* `canceled`: the client canceled the request, went away, or let its deadline pass before the server finished it.
* `error`: any other error.

A `GetObject` is finished when the server has read the whole object. A `GetObject` that the server stops before the end of the object counts as `error`.

`rpc.server.call.duration` is recorded in the gRPC handler that also traces calls. Its buckets run from 50 microseconds to 1 hour. gRPC health checks and reflection are not recorded.

The health gauges need `--health-probe-interval` and a backend with a probe (not `in-memory`). See [Health checks while serving](README.md#health-checks-while-serving).

The GCP server also records the client metrics of its storage libraries, such as `rpc.client.call.duration` (see [GCP_SERVER.md](GCP_SERVER.md)). The GC metrics of the GCP server and `gc run` are listed under Metrics in [GCP_GC.md](GCP_GC.md#metrics). They are not part of the renaming in [Upgrading to the OpenTelemetry metric names](#upgrading-to-the-opentelemetry-metric-names).

### git-pusher

The pusher reports its gauges and up-down counters only after it has loaded its first config.

| Metric | Scrape name | Kind, unit | Labels | Description |
|---|---|---|---|---|
| `abfs.pusher.pushes` | `abfs_pusher_pushes_total` | counter, `{push}` | `result` (`ok`, `canceled`, `error`) | Pushes by result |
| `abfs.pusher.push.duration` | `abfs_pusher_push_duration_seconds` | histogram, `s` | `result` | Push time from fetch to end of upload, buckets 1 second to 4 hours |
| `abfs.pusher.project.count` | `abfs_pusher_project_count` | up-down counter, `{project}` | `state`, `seeded` | The pusher's assigned projects by push state and by whether they are seeded (see below) |
| `abfs.pusher.pool.project.count` | `abfs_pusher_pool_project_count` | gauge, `{project}` | | Projects in the manifests of the whole pool, the same on every pusher |
| `abfs.pusher.failing_project.count` | `abfs_pusher_failing_project_count` | up-down counter, `{project}` | | The pusher's assigned projects whose last push failed |
| `abfs.pusher.oldest_success.age` | `abfs_pusher_oldest_success_age_seconds` | gauge, `s` | | Age of the oldest last successful push among the pusher's seeded projects. Not reported until a project is seeded. |
| `abfs.pusher.mirror.size` | `abfs_pusher_mirror_size_bytes` | up-down counter, `By` | `seeded` | Size of the pack files in the local mirrors, read from disk every 30 s. Loose objects are not counted. |
| `abfs.pusher.unmirrored_project.count` | `abfs_pusher_unmirrored_project_count` | up-down counter, `{project}` | | The pusher's assigned projects whose local mirror is not initialized yet |
| `abfs.pusher.dagsync.request.count` | `abfs_pusher_dagsync_request_count` | up-down counter, `{request}` | `state`, `type` | dagsync upload requests of the pushes that are uploading. A `state` and `type` pair seen once reports 0 while no push uploads. |
| `abfs.pusher.io` | `abfs_pusher_io_bytes_total` | counter, `By` | `direction` (`sent`, `received`) | Message bytes to and from the ABFS server. It carries no exemplars. |
| `abfs.pusher.repo.count` | `abfs_pusher_repo_count` | up-down counter, `{repo}` | `listed` | Watched manifest repositories, by whether they were ever listed |
| `abfs.pusher.failing_repo.count` | `abfs_pusher_failing_repo_count` | up-down counter, `{repo}` | | Watched manifest repositories whose last listing failed |

`abfs.pusher.project.count` reports every `state` (`created`, `initialized`, `sleep`, `fetch`, `diff`, `push-blobs`, `push-objects`, `push-packs`), with 0 for a state that holds no project. A project is seeded once it has been pushed successfully. After a pusher restart, a project counts as seeded from the start of its first push.

### cacheman

| Metric | Scrape name | Kind, unit | Labels | Description |
|---|---|---|---|---|
| `abfs_cacheman_memory_bytes` | same | gauge | | Resident memory of cacheman |
| `abfs_cacheman_local_cache_size_bytes` | same | gauge | | Disk space of the local cache |
| `abfs_cacheman_eviction_total` | same | gauge | | Objects evicted from the local cache since start |
| `abfs.cacheman.server_rpc.oldest.age` | `abfs_cacheman_server_rpc_oldest_age_seconds` | gauge, `s` | | Age of the oldest open RPC to the server, 0 when none |
| `abfs.cacheman.fetch.wait_time` | `abfs_cacheman_fetch_wait_time_seconds` | histogram, `s` | `type` | Time a fetch waited in the queue for a worker |
| `abfs.cacheman.fetch.duration` | `abfs_cacheman_fetch_duration_seconds` | histogram, `s` | `type`, `result` (`ok`, `not_found`, `error`) | Time a worker took to fetch an item from the server and store it |

The first three gauges are sampled every 2 minutes and first appear 2 minutes after start. The RPC age counts a `GetObject` until its reader is closed. `type` is `blob`, `tree`, `object`, `ari`, `cas_blob`, `map` or `other`. The fetch histograms are recorded in the fetch workers, outside any trace, so they carry no exemplars.

### Builds

At the end of each build, `abfsbox build-finished` sends the build's figures to cacheman, which records them when its metrics are enabled. A successful build that did no work sends nothing.

Besides the labels in the table, all build metrics carry `build_goal`, `status` (`success`, `failure`) and `android_target` (`TARGET_PRODUCT-TARGET_BUILD_VARIANT`, or `unknown`). `build_goal` is one of `dist`, `otapackage`, `target-files-package`, `checkbuild`, `droid`, `sdk`, `platform`, `general-tests`, `nothing`, `soong` (stopped before the main ninja run), `other` or `unknown`. A `run_type` or `reason` value that cacheman does not know becomes `other`.

| Metric | Scrape name | Kind, unit | Labels | Description |
|---|---|---|---|---|
| `abfs_build_duration_seconds` | same | histogram | | Wall-clock time of a build |
| `abfs_build_phase_duration_seconds` | same | histogram | `phase` (`parse`, `load_ninja_files`, `load_files`, `build_graph`, `init_states`, `eval_files`, `eval_nodes`, `run`) | Time per ninja phase |
| `abfs_build_cache_hit_ratio` | same | histogram | | Share of lookups that hit, per build |
| `abfs_build_cache_hits_total` | same | counter | | Cache hits |
| `abfs_build_cache_misses_total` | same | counter | | Cache misses |
| `abfs.build.cache.time_hit.ratio` | `abfs_build_cache_time_hit_ratio` | histogram, `1` | | Share of step run time from the cache, per build. A build whose looked-up steps took no time records none. |
| `abfs.build.steps` | `abfs_build_steps_total` | counter, `{step}` | `run_type` (`local`, `local-no-tap`, `fallback-busy`, `fallback-error`, `remote`, `cached`, `delayed-cached`, `other`) | Completed steps by run type |
| `abfs.build.cache.lookup_misses` | `abfs_build_cache_lookup_misses_total` | counter, `{step}` | `reason` (`no_result`, `skipped`, `mismatch`, `apply_failed`, `other`) | Steps executed after a lookup |
| `abfs.build.steps.not_looked_up` | `abfs_build_steps_not_looked_up_total` | counter, `{step}` | `reason` (`cache_off`, `phony_output`, `other`) | Steps executed without a lookup |
| `abfs.build.cache.rejected_responses` | `abfs_build_cache_rejected_responses_total` | counter, `{response}` | `reason` (`skipped`, `mismatch`, `apply_failed`, `other`) | Cached responses not used |
| `abfs.build.step.time` | `abfs_build_step_time_seconds_total` | counter, `s` | `source` (`cache`, `executed`, `not_looked_up`) | Step run time by source. For `cache`, the time is as measured by the builds that produced the cached steps. |
| `abfs.build.cache.saved_cpu_time` | `abfs_build_cache_saved_cpu_time_seconds_total` | counter, `s` | | User and system CPU time of the cached steps |

While a build runs, ninja reports its progress to cacheman every 15 seconds. cacheman drops a run after 3 missed reports. Ninja stops reporting when cacheman runs without `record-client-metrics: true`. These metrics are per node:

| Metric | Scrape name | Kind, unit | Labels | Description |
|---|---|---|---|---|
| `abfs.build.active_ninja_runs` | `abfs_build_active_ninja_runs` | up-down counter, `{run}` | | Ninja runs that report their progress |
| `abfs.build.progress.stall` | `abfs_build_progress_stall_seconds` | gauge, `s` | `builders` (`idle`, `busy`) | Longest time a run made no progress, by whether any of its builders runs a step. 0 when no run is in that class. |
| `abfs.build.cache.active_checks` | `abfs_build_cache_active_checks` | up-down counter, `{check}` | `phase` (`prepare`, `lookup`, `clean`) | Open cache checks: request building in ninja, lookup through cacheman, up-to-date check |

With `setup.psi-cpu`, `setup.psi-io` or `setup.psi-mem` set, ninja holds its builders under node pressure, which also shows up as an idle stall.

`abfs mount` records `abfs_mount_time_seconds` (histogram), the time to start a mount.

### Go runtime

The daemons (`abfs-server`, `abfs server`, `abfs git-pusher` and cacheman) also report the Go runtime metrics defined by the OpenTelemetry semantic conventions. Other commands do not. The daemons read them from the runtime at most every 15 seconds. If the runtime metrics fail to start, the daemon logs a warning and its other metrics keep working.

| Metric | Scrape name | Kind, unit | Labels | Description |
|---|---|---|---|---|
| `go.memory.used` | `go_memory_used_bytes` | up-down counter, `By` | `go.memory.type` (`stack`, `other`) | Memory used by the Go runtime |
| `go.memory.limit` | `go_memory_limit_bytes` | up-down counter, `By` | | Go runtime memory limit, reported only when a limit such as `GOMEMLIMIT` is set |
| `go.memory.allocated` | `go_memory_allocated_bytes_total` | counter, `By` | | Memory allocated on the heap |
| `go.memory.allocations` | `go_memory_allocations_total` | counter, `{allocation}` | | Heap allocations |
| `go.memory.gc.goal` | `go_memory_gc_goal_bytes` | up-down counter, `By` | | Heap size target for the end of the GC cycle |
| `go.goroutine.count` | `go_goroutine_count` | up-down counter, `{goroutine}` | | Live goroutines |
| `go.processor.limit` | `go_processor_limit` | up-down counter, `{thread}` | | OS threads that can run Go code at the same time (`GOMAXPROCS`) |
| `go.config.gogc` | `go_config_gogc_percent` | up-down counter, `%` | | Heap size target percentage (`GOGC`, 100 when not set) |

`OTEL_GO_X_RUNTIME_METRICS_OPTIN`, an experimental variable of the OpenTelemetry runtime instrumentation, can add `go.cpu.time` and `go.memory.gc.cycles` (`go_cpu_time_seconds_total`, `go_memory_gc_cycles_total`), as in `OTEL_GO_X_RUNTIME_METRICS_OPTIN=go.cpu.time,go.memory.gc.cycles`.

## Traces

The `abfs` commands and `abfs-server` trace when `OTEL_TRACES_EXPORTER` names an exporter other than `none`. When it is unset, they do not trace. It is parsed by the same rules as `OTEL_METRICS_EXPORTER` (see [Metrics](#metrics)), and a value those rules reject logs a warning and disables traces. Tracing does not depend on `metrics-provider` or `record-client-metrics`.

Set the variables for each process that should trace. With the default sampler, a server records spans only for calls from a client that also traces. Calls carry the trace context in the W3C `traceparent` header, and any baggage in `baggage`. For cacheman under systemd, set them in its drop-in (see [cacheman under systemd](#cacheman-under-systemd)).

`OTEL_TRACES_EXPORTER` chooses the exporter:

* `otlp` sends OTLP to a collector. `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` or `OTEL_EXPORTER_OTLP_PROTOCOL` sets the protocol, `http/protobuf` (the default) or `grpc`. `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` or `OTEL_EXPORTER_OTLP_ENDPOINT` sets the address.
* `console` prints spans as JSON to standard output.

```sh
OTEL_TRACES_EXPORTER=otlp OTEL_EXPORTER_OTLP_PROTOCOL=grpc OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4317 \
  abfs git-pusher
```

### Sampling

Sampling follows the caller. By default (`OTEL_TRACES_SAMPLER` unset):

* git-pusher starts a trace for the first push of each project after it starts, and for later pushes at the ratio in `OTEL_TRACES_SAMPLER_ARG` (`0.01` by default). A ratio of `1` traces every push, by default each minute per project.
* All other processes, the server included, start no traces. They record a call only when the caller sent a sampled W3C `traceparent` header.

`OTEL_TRACES_SAMPLER` and `OTEL_TRACES_SAMPLER_ARG` replace this default with a standard sampler. A server with `parentbased_always_on` records every call from clients that do not trace. An `OTEL_TRACES_SAMPLER` value that is not a standard sampler name logs a warning and keeps the default. With a sampler that records cacheman's calls, a successful `GetObject` client span ends with status `CANCELLED` and lasts until the reader is closed.

Only git-pusher starts traces, so set the variables for git-pusher and the server. On cacheman and the CLI they add overhead to every call and record nothing.

### What a push trace holds

A push trace has a `push` span with the `abfs.project` and `abfs.push.first` attributes, and one child span per push state, named like the state. git-pusher records these spans:

```text
push
  created           first push only
  fetch
  diff
    missing-hashes
  push-blobs
    lfs             only with LFS
  push-objects
    tree-helpers
  push-packs
```

The calls `Headers`, `GetRefs` and `PutRefs` add a client span and a server span. The state spans carry the object, blob and ref counts, plus `abfs.process.remote_wait_seconds` (time waited for `max-remote-pushes`) and `abfs.process.remote_bytes_sent`. These two count all pushes that run in the process at the same time.

To keep spans few, the per-object calls `PutObject`, `GetObject`, `AddMapResult` and `MapResults` have no span and send no `traceparent`. gRPC health checks and reflection are not traced either. A push of millions of objects then has tens of spans from git-pusher and the ABFS server. A server backend that traces its own storage calls adds its spans under the server spans, which can be thousands on a large first push.

### Span export

At exit, spans flush in parallel with metrics, within the same 15 seconds. A push still running at exit loses its spans. When the export queue is full (`OTEL_BSP_MAX_QUEUE_SIZE`, 2048 by default), spans are dropped without a log.

## Logs

| Component | Where it logs |
|---|---|
| Server, git-pusher | Standard error. git-pusher writes a high volume of log lines. |
| cacheman | `logs/cacheman` in the instance directory (`~/.abfs/<instance>`), plus `logs/cachemand` for its standard output under systemd. `abfs cacheman tail` reads both. |
| Mount daemon | `logs/abfs` in the instance directory |

The server logs one line per request with the client address, user, duration and arguments. Failed requests and requests over 10 seconds are always logged. `--log-sample-rate` sets the share of the other requests that are logged, from `0` to `1` (the default, every request). `--no-logging` disables request logging. Both are flags of `abfs server` and go before the backend:

```sh
abfs server --port 50051 --log-sample-rate .01 file-based --local-dir "$SERVER_DIR"
```

## Common questions

| Question | What to check |
|---|---|
| Can CI start a build on a branch? | Run `abfs ready -b <branch> --wait -o pinned.xml` and mount the pinned file (see [Mounting from CI](README.md#mounting-from-ci)). Do not use the pusher metrics for this. A project counts as seeded after its first successful push, so they can show a full seed while the branch's latest revision is not pushed yet. |
| Is the seed progressing? | The seeded share of the pool's projects, see [Seed progress](#seed-progress). |
| Is a pusher behind or failing? | `abfs_pusher_oldest_success_age_seconds`, `abfs_pusher_failing_project_count` and `abfs_pusher_failing_repo_count`. Per project, see [git-pusher status](README.md#git-pusher-status). |
| Is the server healthy and fast? | `abfs_server_serving`, `abfs_server_backend_up`, the share of `abfs_server_requests_total` with `result="error"`, and `rpc_server_call_duration_seconds` per method. |
| Is cacheman stuck on the server? | `abfs_cacheman_server_rpc_oldest_age_seconds` keeps growing while an RPC hangs. |
| Is cacheman slow to fetch from the server? | Compare `abfs_cacheman_fetch_wait_time_seconds` (queue) with `abfs_cacheman_fetch_duration_seconds` (fetch). |
| Is a build stuck? | `abfs_build_progress_stall_seconds{builders="idle"}` grows. `abfs_build_cache_active_checks` shows whether it waits in ninja (`prepare`) or on cacheman (`lookup`). |
| Why is a build slow, and what is its cache hit rate? | The `abfs_build_*` metrics. The reason counters say why steps ran. |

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

Older versions of ABFS named and identified their metrics differently. Move dashboards and alerts together with the binaries. Old queries find no data once the new binaries run, and new queries find no data from before the upgrade.

What changes at the upgrade:

* Names: every metric in the table below has a new OpenTelemetry name, and 17 of them also have a new scrape name. Over OTLP the old name was the scrape name, so all of them change there. The other metrics keep their names. [Metric names](#metric-names) explains the two forms.
* `job` over OTLP: the role's `service.name` (`abfs-server`, `abfs-git-pusher`, `abfs-cacheman`, `abfs`) instead of `abfs` for every process. In a scrape, `job` still comes from the scrape config.
* Scope: the metrics that keep their names carry `otel_scope_name="github.com/google/abfs/shared/metrics/otelmetrics"` instead of `github.com/google/abfs`.
* Resource: `abfs.runID` is gone, and short commands report a random `service.instance.id` per process.

The new `job` and scope label give every series a new identity once, at the upgrade. A query that does not aggregate over `job` and `otel_scope_name` shows a break at the upgrade.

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
