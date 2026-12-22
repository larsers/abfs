# ABFS / System Admin / GCP server

The GCP server is a CAS server that keeps its data in Google Cloud instead of a local directory, so several servers can serve the same data. Clients and git-pushers use it the same way as the file-based server in the [System Admin doc](README.md).

## Where the data goes

| Data | Service |
| --- | --- |
| Projects and refs | Spanner database (default name `cas`) |
| Object headers and objects up to 32 KiB | Bigtable table `objects` |
| Map results | Bigtable table `maps` |
| The first 1 MiB of larger objects, except files of about 2 MB or more from Remote Execution API clients, which go to Cloud Storage as a whole | Bigtable table `chunks` |
| With `--reapi-enabled`: the Git hash and size of blobs that clients uploaded by SHA-256 | Bigtable table `sha256` |
| With `--reapi-enabled`: the list of chunks of large files | Bigtable table `chunkmappings` |
| The rest of larger objects | Cloud Storage bucket, in objects of 10 MiB and then 1000 MiB |
| With garbage collection: its tables and records | see [Where the data goes](GCP_GC.md#where-the-data-goes) in the garbage collection doc |

## Limits

* The server deletes nothing. Only the garbage collector in delete mode deletes objects, map rows, chunks and refs (see [Garbage collection](#garbage-collection)); without it, plan storage for growth. Rows of the tables `sha256` and `chunkmappings` are never deleted. They are small and keep no object alive.
* Some content is stored but never referenced. When an upload fails after the server tried to write the object row, the server cannot tell whether the row was written, so it keeps the content. Concurrent uploads of the same object keep the content of every upload, though only one is referenced. The same happens to some chunks when two servers cut the same large file at the same time for [remote execution](REAPI.md#remote-execution-with-buildbarn). This content is left for a later orphan sweep, which ABFS does not have yet.
* Bigtable must be read and written through single-cluster routing: an instance with one cluster, or an app profile with single-cluster routing (`--bt-app-profile`). With multi-cluster routing a server can report objects another server has just written as missing: uploads that link them fail until the client retries, objects can be stored again, and map results can be missed. Refs are in Spanner and are not affected.
* Map results come back oldest first by the time each server added them, so with several servers the order of results added close together follows the servers' clock skew.
* `SHA256` and the `/mark` endpoint are not implemented.

## Resources

Create these with your usual tooling, in one region:

* A Spanner instance. The schema needs little capacity; the smallest instance size is enough to start.
* A Bigtable instance with one cluster (see Limits).
* A Cloud Storage bucket.

### IAM roles

| Who | Role | On |
| --- | --- | --- |
| Server service account | `roles/spanner.databaseUser` | the database |
| Server service account | `roles/bigtable.user` | the Bigtable instance |
| Server service account | `roles/storage.objectUser` | the bucket |
| Server service account, with `--links-content` | `roles/iam.serviceAccountTokenCreator` | the server service account itself, to sign URLs |
| Server service account, with `--gcp-client-metrics` | `roles/monitoring.metricWriter` | the project |
| Whoever runs `abfs server gcp init` | `roles/spanner.databaseAdmin`, `roles/bigtable.admin`, `roles/storage.objectViewer` | the instances and the bucket |
| Garbage collector service account | see [Collector permissions](GCP_GC.md#collector-permissions) | |

`abfs server gcp init` exports no client library metrics and needs no monitoring role.

`--links-content` also needs the IAM Service Account Credentials API (`iamcredentials.googleapis.com`) enabled in the project and, on a Compute Engine VM, the `cloud-platform` access scope, because the server signs URLs through that API with its own service account.

### Create the database and tables

`abfs server gcp init` creates the Spanner database and its schema and the Bigtable tables and column families when they are missing, and checks that the bucket exists. Each column family keeps only the newest cell of a column; init sets this garbage collection policy on a family that has none, so Bigtable deletes the older cells there, and leaves any other policy alone. It keeps the data the server reads, so run it again after each upgrade:

```sh
abfs server gcp init --project <project> --instance <spanner-instance> --bucket <bucket> [--db cas] [--bt-instance objects] [--gc]
```

With `--gc`, init also creates the garbage collector resources (see [Create the resources](GCP_GC.md#create-the-resources)). Without it, init creates only the server's own resources.

The server checks the same resources at startup and stops with an error that names the missing one. It checks the tables `sha256` and `chunkmappings` only with `--reapi-enabled`; with `--gc` it also checks the garbage collector resources and that its app profile allows single-row transactions (see [Create the resources](GCP_GC.md#create-the-resources)).

## Run the server

Both commands take the same flags. `abfs server gcp` is a subcommand of the `abfs` binary; flags of `abfs server` go before `gcp`:

```sh
abfs server --port 50051 gcp --project <project> --instance <spanner-instance> --bucket <bucket>
```

`abfs-server` is a separate binary (`make abfs-server`) with one flat list of flags, as in earlier `abfs-server` releases:

```sh
abfs-server --port 50051 --project <project> --instance <spanner-instance> --bucket <bucket>
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--project` | | Project of the Spanner and Bigtable instances (required) |
| `--instance` | | Spanner instance (required) |
| `--db` | `cas` | Spanner database |
| `--bt-instance` | `objects` | Bigtable instance |
| `--bt-app-profile` | instance default | Bigtable app profile; it must use single-cluster routing |
| `--bt-conn-pool` | `50` | Bigtable gRPC connections |
| `--bucket` | | Cloud Storage bucket (required) |
| `--headers-cache` | `100000000` | Object headers cached per server; about 180 bytes each |
| `--contents-cache` | `1000000` | Object content entries cached per server; entries of objects up to 32 KiB hold the object, so they can take up to about 49 KB each |
| `--links-content` | off | Return signed Cloud Storage URLs, valid for 10 minutes, for objects larger than `--links-content-threshold`, so that clients download them from Cloud Storage directly. Clients then need access to `storage.googleapis.com`, and the server signs one URL per Cloud Storage object on every read. Whoever has such a URL can download with it until it expires, without a token or a role. Without the flag, the server streams every object. |
| `--links-content-threshold` | `1048576` | Size in bytes above which `--links-content` returns URLs |
| `--gcp-client-metrics` | off | Export the built-in metrics of the Spanner, Bigtable and Cloud Storage client libraries to Cloud Monitoring |
| `--gc` | off | Run the server side of the garbage collector. It needs the resources of `abfs server gcp init --gc`. With it, the server writes a heartbeat every 5 minutes; see [Server flags](GCP_GC.md#server-flags) |
| `--no-link-validation`, `--no-hash-validation` | off | As for the file-based server. `--no-hash-validation` can't be combined with `--roles-file` |
| `--http-host` | `localhost` | Address of the HTTP server (`--http-port`). Its endpoints, such as `/debug` and `/server/status`, have no authentication, and [roles](#limit-who-can-use-the-server) do not cover them. |

`--reapi-enabled` makes the server a remote cache for Bazel and Buildbarn, see [REAPI.md](REAPI.md). The other flags (`--port`, TLS, `--auth-enabled`, `--auth-audience`, `--auth-agent-trust-domain`, `--auth-oidc`, `--roles-file`, `--acl-enabled`, logging) are the same as for the file-based server.

In builds that export metrics with OpenTelemetry, `OTEL_METRICS_EXPORTER` chooses where the server's metrics go, as described in [OBSERVABILITY.md](OBSERVABILITY.md). Builds without that doc serve Prometheus metrics on `/metrics` of the HTTP server.

`abfs server gcp` turns metrics on with the `metrics-provider` and `record-client-metrics` config keys, as the other servers do. `abfs-server` reads no instance config, so those keys do not apply to it. It records metrics when `OTEL_METRICS_EXPORTER` names an exporter other than `none`, and traces when `OTEL_TRACES_EXPORTER` does. With neither variable set it exports nothing. (`abfs server` with metrics turned on and no `OTEL_METRICS_EXPORTER` exports with `otlp`.)

When the server records metrics, the Spanner, Bigtable and Cloud Storage client libraries record into the same pipeline: `rpc.client.call.duration` (`rpc_client_call_duration_seconds` in a Prometheus scrape) for each gRPC method of the libraries and each status code. When the server traces, the library calls made while it handles a traced request get client spans. This is separate from `--gcp-client-metrics`, which sends the libraries' built-in metrics to Cloud Monitoring.

In builds that have `--health-probe-interval` (Health checks while serving in the [System Admin doc](README.md)), the server probes its three backends in each round: one query each on the Spanner tables `Projects` and `Refs`, one read of an absent row in each of the Bigtable tables `objects`, `maps` and `chunks`, and one listing of the bucket with a prefix that matches nothing (a Class A operation). A failure of any of the three counts, and `abfs_server_backend_up` names the backend (`spanner`, `bigtable` or `storage`). A fourth probe, `gc-heartbeat`, does no I/O: it always passes without `--gc`, and with `--gc` it fails while the server refuses calls because its last GC heartbeat is stale. The probe only reads: a lost write permission, an exhausted write quota or failing Spanner commits fail every upload while the probe passes. Servers that share a backend fail their probes together when it is down, so all of them report `NOT_SERVING` and a load balancer in front of them fails every request. A Google Cloud regional internal Application Load Balancer, for example, answers HTTP 503 to every call. A Cloud Storage outage alone does this too, although refs and objects up to 1 MiB would still work.

Several servers can share the same database, tables and bucket. Put them behind one address, for example a load balancer, and give clients that address in `--remote-servers`.

## Limit who can use the server

By default, everyone who reaches the server can read and write everything. Two steps limit that. They work as for the file-based server:

1. `--auth-enabled` with `--auth-audience` refuses calls without a valid Google ID token, see [Require authentication](README.md#require-authentication). `--auth-agent-trust-domain` also accepts [Google Cloud agents](README.md#accept-google-cloud-agents), and `--auth-oidc` the users of a [company login service](README.md#accept-a-company-login-service).
2. `--roles-file` refuses users without a role and limits what the others can do, see [Give roles to users](README.md#give-roles-to-users). Follow its steps to try the roles first, because developers, CI jobs and git-pushers need different ones.

```sh
abfs server --port 50051 --tls-cert-file <path> --tls-key-file <path> \
  --auth-enabled --auth-audience https://abfs.example.com --roles-file /etc/abfs/roles.yaml \
  gcp --project <project> --instance <spanner-instance> --bucket <bucket>
```

`abfs-server` takes the same flags. Both check them and the roles file before they connect to Google Cloud.

* Every server reads its own copy of the roles file. Give all servers behind one address the same file. While you roll it out, a server that doesn't have it yet still accepts every user with a valid token.
* On Kubernetes, the roles file can come from a [ConfigMap](https://kubernetes.io/docs/concepts/configuration/configmap/#mounted-configmaps-are-updated-automatically). Mount it as a directory, because a mount with `subPath` never gets a change. After a change, it can take two minutes until the kubelet has written the new file, and one more until the server reads it. Wait for four minutes before anyone mounts again after you turn roles on or off, because a mount keeps the user name that it started with.
* Upgrade all servers before you add an `agent:` entry to the roles file. An older server does not start with it, and one that is running keeps its previous roles.
* The servers fetch the keys that verify tokens from `www.googleapis.com`, from `sts.googleapis.com` for agents, and from the company login service. Private Google Access covers the first two. For a login service on the internet, servers without a public address need Cloud NAT, or a proxy in `HTTPS_PROXY`. With `HTTPS_PROXY`, set `NO_PROXY=.googleapis.com` too, so that Google Cloud calls don't go through the proxy.
* Roles cover the gRPC port only. The endpoints on `--http-port` answer everyone who reaches them, and `/debug` shows internals of the server process. Keep `--http-host` at `localhost`, or use another address only on a trusted network.
* Roles do not cover direct access to Spanner, Bigtable and the bucket. IAM decides who has that, see [IAM roles](#iam-roles). `abfs server gcp init` and the `abfs server gcp gc` commands work there directly and need no role in the file.
* After a build, cacheman uploads its logs and its failed steps with their inputs and outputs, up to 1 GiB. This also happens without roles. `abfs cacheman wait` waits for it, so it can take longer after a failed build.
* With garbage collection, a mount or snapshot whose record the server refuses is not known to the collector, see [Known limitations](GCP_GC.md#known-limitations).

### Turn it on for a running system

A server without `--auth-enabled` ignores tokens, so set up the clients and git-pushers first:

1. If the clients connect without TLS, move them to TLS first. Without it, anyone on the network path can read their tokens. A server accepts either TLS or plaintext connections, so run two sets of servers during the move:

   1. Start a second set of servers with TLS on another address or port. Give them the same database, tables, bucket and other flags, such as `--gc`, as the first set.
   2. Do step 2 on the clients and git-pushers, and add `--remote-servers <new address>:<port> --disable-tls=false` to the settings, and `--root-ca-file` if you use a private CA.
   3. Stop the servers without TLS.

   With garbage collection, the collector refuses to condemn and delete while the number of server hosts differs from `--expected-replicas`. If the second set runs on other hosts, change `--expected-replicas` to the number of all hosts when you start them, and to the number of remaining hosts when you have stopped the first set. If you use `--max-replicas`, raise it for that time. See [Condemn mode](GCP_GC.md#condemn-mode).
2. On each client, let cacheman finish its uploads, set `auth-type`, and `auth-audience` for `gcpsa`, and restart cacheman. Then check that the client still reaches the server. Run no builds on the client meanwhile, because cacheman uses the new settings at once and drops the uploads that are still in its queue:

   ```sh
   abfs cacheman wait -t 600 &&
     abfs --auth-type gcpsa --auth-audience https://abfs.example.com config -w &&
     abfs cacheman restart &&
     abfs cacheman remote-ok
   ```

   If `abfs cacheman wait` times out, nothing has changed yet. Run the commands again.

   For the login service of your company, use the commands in [Accept a company login service](README.md#accept-a-company-login-service) instead.

   Git-pushers have no cacheman. Restart them with the same settings.
3. Start all servers with `--auth-enabled` and `--auth-audience`. On a client that you missed, `abfs cacheman remote-ok` now fails with `missing authorization header`. Until you do step 2 on it, the client can only read what is in its cache, and the server refuses its uploads, so `abfs cacheman wait` fails too. To keep these uploads, start the servers without `--auth-enabled` until you have done step 2 on the client. Otherwise do step 2 without `abfs cacheman wait`. The server then never gets the cache entries and records that the client queued since step 3. The files stay in the local cache.
4. Run `abfs test-client who-am-i` on a few clients. It prints the user that the server sees, and the issuer of the token.
5. Add `--roles-file` with `audit: true`, and go on with the [trial of the roles](README.md#give-roles-to-users).

## Garbage collection

Garbage collection removes objects that no ref, live mount, workspace, snapshot ref or map row needs any more, and that were not written or used within a grace period. It is off by default. It needs the resources of `abfs server gcp init --gc`, `--gc` on every server, and the client option `gc-keepalive` on the clients; the collector is a separate job, `abfs server gcp gc run`. Everything else is in [GCP_GC.md](GCP_GC.md).

## Try it locally with emulators

This runs the server against the Spanner and Bigtable emulators and the Cloud Storage testbench in Docker, with no Google Cloud project.

Start the emulators:

```sh
docker run -d --rm --name abfs-spanner -p 127.0.0.1:9010:9010 -p 127.0.0.1:9020:9020 \
  gcr.io/google.com/cloudsdktool/google-cloud-cli:emulators \
  gcloud emulators spanner start --host-port=0.0.0.0:9010 --rest-port=9020
docker run -d --rm --name abfs-bigtable -p 127.0.0.1:8086:8086 \
  gcr.io/google.com/cloudsdktool/google-cloud-cli:emulators \
  gcloud beta emulators bigtable start --host-port=0.0.0.0:8086
docker run -d --rm --name abfs-gcs -p 127.0.0.1:9000:9000 -p 127.0.0.1:8888:8888 \
  gcr.io/cloud-devrel-public-resources/storage-testbench:latest
```

When they are up, create the Spanner instance and the bucket, start the testbench's gRPC port and point ABFS at the emulators:

```sh
curl -s -X POST localhost:9020/v1/projects/local-proj/instances \
  -d '{"instanceId": "abfs", "instance": {"config": "emulator-config", "displayName": "abfs", "nodeCount": 1}}'
curl -s -X POST -H "Content-Type: application/json" "localhost:9000/storage/v1/b?project=local-proj" -d '{"name": "abfs-chunks"}'
curl -s "localhost:9000/start_grpc?port=8888"
export SPANNER_EMULATOR_HOST=localhost:9010
export BIGTABLE_EMULATOR_HOST=localhost:8086
export STORAGE_EMULATOR_HOST_GRPC=localhost:8888
```

Create the database and tables and start the server:

```sh
abfs server gcp init --project local-proj --instance abfs --bucket abfs-chunks
abfs server --port 50051 gcp --project local-proj --instance abfs --bucket abfs-chunks
```

In another shell, check it:

```sh
abfs --remote-servers localhost:50051 --disable-tls --auth-type none test-client health-check
abfs --remote-servers localhost:50051 --disable-tls --auth-type none test-client headers 4b825dc642cb6eb9a060e54bf8d69288fbee4904
```

The second command prints `4b825dc642cb6eb9a060e54bf8d69288fbee4904 tree 0`. From here, follow the [System Admin doc](README.md) from "Configuration" on. Stop the emulators with `docker stop abfs-spanner abfs-bigtable abfs-gcs`; they keep no data.
