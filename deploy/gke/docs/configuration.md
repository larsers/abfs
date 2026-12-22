# ABFS on GKE / Configuration

The chart's defaults are in `chart/abfs/values.yaml`; `values.schema.json` checks the types and the backend names. `installs/example/values.yaml` is the starting point of an install with Terraform; it goes before the generated `values-infra.yaml` and `values-images.yaml`. `chart/abfs/values-example.yaml` fits the KCC overlay `kcc/overlays/example`. Values marked **Preview** turn on GKE features in Preview.

## KCC names and chart values

With Terraform, skip this table: `make tf-values` writes these values to `values-infra.yaml` ([Terraform](terraform.md)). The switches that belong to a chart value are `google_login` (`googleLogin.enabled`) and `links_content` (`server.linksContent.enabled`) in `platform.tfvars`.

With Config Connector, set each pair together; the chart cannot read the KCC objects.

| KCC setting or object | Example | Chart value |
| --- | --- | --- |
| `settings.yaml` `project` | `example-project` | `backend.project` |
| `settings.yaml` `spannerInstance` | `abfs` | `backend.spannerInstance` |
| `settings.yaml` `spannerDatabase` | `cas` | `backend.spannerDatabase` |
| `settings.yaml` `bigtableInstance` | `abfs-objects` | `backend.bigtableInstance` |
| `settings.yaml` `bigtableCluster` | `abfs-objects-c1` | none; the chart uses the instance's default app profile, or `backend.bigtableAppProfile` |
| `settings.yaml` `bucket` | `example-project-abfs-blobs` | `backend.bucket` |
| `settings.yaml` `zone` (the Bigtable cluster's) | `europe-west4-b` | `backend.zone`; the CI and server classes use it as the primary zone unless `computeClasses.zones.primary` is set |
| `settings.yaml` `proxySubnetRange`, or the network's existing proxy-only subnet | `172.16.0.0/23` | `networkPolicy.proxyOnlySubnetCidr` |
| `settings.yaml` `bigtableMinNodes`, `bigtableMaxNodes`, `bigtableCpuTarget`, `spannerProcessingUnits` | `1`, `3`, `60`, `100` | none; `make check` refuses maxNodes above 10 x minNodes, cpuTarget outside 10 to 80 and invalid processing units ([sizing](sizing.md#backend)) |
| component `links-content` (`roles/iam.serviceAccountTokenCreator` of `abfs-server` on itself) | | `server.linksContent.enabled` |
| component `backend-new` | | `server.init.enabled: false`: Config Connector owns the tables and the schema (`ddl` list) |
| component `backend-existing` or `backend-instances` | | `server.init.enabled`, on or off: `abfs server gcp init` owns the tables and the schema ([backend modes](runbook.md#backend-modes)) |
| component `init-account` (IAMServiceAccount `abfs-init` and its access) | | `server.init.enabled`; the KSA is always `abfs-init` in the release namespace. Not with `backend-new`. Create the custom role it names first ([runbook](runbook.md#2-create-the-custom-role)). |
| component `gc` with `backend-new`, `gc-app-profile` with `backend-instances` | | `server.gc.enabled` and `gcCollector.enabled` ([runbook](runbook.md#garbage-collection)) |
| component `google-login` (IAMServiceAccounts `abfs-cacheman`, `abfs-build`, `abfs-pusher`, `abfs-bootstrap`) | | `googleLogin.enabled`; the names are fixed, the project is `backend.project`, and the first two are bound to the namespace `abfs-ci` |
| IAMServiceAccount `abfs-server` (base) | `abfs-server@example-project.iam.gserviceaccount.com` | `server.gcpServiceAccount`; empty means this name |
| IAMServiceAccount `abfs-nodes` (base) | `abfs-nodes@example-project.iam.gserviceaccount.com` | `computeClasses.nodeServiceAccount` |
| ComputeAddress `abfs-gateway` (base) | `abfs-gateway` | `gateway.addressName` |
| the IP of ComputeAddress `abfs-gateway` (`.status.observedState.address`) | | `gateway.vip` |
| `settings.yaml` `serverWorkloadIdentityMember` | `serviceAccount:example-project.svc.id.goog[abfs/abfs-server]` | the release namespace `abfs`; the chart's KSA is always `abfs-server` |
| Namespace `abfs` (base) | `abfs` | `helm install -n abfs` |

## image

| Value | Default | Meaning |
| --- | --- | --- |
| `image.registry` | `europe-west4-docker.pkg.dev/example-project/abfs` | Artifact Registry repository of the four images |
| `image.server.name`, `.pusher.name`, `.client.name`, `.casfsLoader.name` | `abfs-server`, `abfs-pusher`, `abfs-client`, `casfs-loader` | image names |
| `image.<name>.digest` | `""` | `sha256:...` from `images.txt`. The render fails on an empty digest. |
| `image.allowTag` | `false` | Development only: an empty digest falls back to `<registry>/<name>:<tag>` |
| `image.tag` | `""` | Tag with `allowTag`; empty means the chart's `appVersion` |
| `image.pullPolicy` | `IfNotPresent` | |

## backend

| Value | Default | Meaning |
| --- | --- | --- |
| `backend.project` | `""` (required) | Project of Spanner, Bigtable and the bucket |
| `backend.spannerInstance` | `""` (required) | Spanner instance |
| `backend.spannerDatabase` | `cas` | Spanner database |
| `backend.bigtableInstance` | `""` (required) | Bigtable instance |
| `backend.bigtableAppProfile` | `""` | Empty uses the instance's default profile, which must use single-cluster routing |
| `backend.bucket` | `""` (required) | Cloud Storage bucket |
| `backend.zone` | `""` (required) | Zone of the Bigtable cluster |

## namespaces

| Value | Default | Meaning |
| --- | --- | --- |
| `namespaces.createCi` | `true` | Create `ci.namespace` with Pod Security level `privileged` (enforce, warn and audit); Helm keeps it on uninstall. With `false` it must exist with that level before the install. |

The chart never creates the release namespace: the KCC base creates `abfs` (level `baseline`), and the release must run there. `helm install` refuses an existing `abfs-ci` that the release did not create; delete it first, or set `createCi=false`.

## server

| Value | Default | Meaning |
| --- | --- | --- |
| `server.enabled` | `true` | |
| `server.gcpServiceAccount` | `""` | Google service account of the KSA `abfs-server`; empty means `abfs-server@<backend.project>.iam.gserviceaccount.com` |
| `server.replicas.min`, `.max` | `3`, `10` | HPA range; without HPA the fixed count is `min`. `max` is a sizing input: peak Gateway requests/s over what one replica serves, plus 30 % ([sizing](sizing.md)). |
| `server.hpa.enabled`, `.cpuTarget` | `true`, `60` | HPA on CPU utilization of the request |
| `server.hpa.scaleDownStabilizationSeconds` | `1800` | The HPA removes replicas only after the load has stayed low this long. Scale-up keeps the HPA default. |
| `server.hpa.scaleDownPeriodSeconds` | `300` | After the window, at most one replica goes per period |
| `server.caches.headers` | `100000000` | Object header entries, about 180 B each (up to 18 GB) |
| `server.caches.contents` | `400000` | Content entries, up to about 49 KB each (up to about 20 GB; the server's own default of 1,000,000 can reach 49 GB) |
| `server.memoryLimit` | `48Gi` | Memory request and limit. `GOMEMLIMIT` is 90 % of it. The render fails when headers x 180 B + contents x 49 KB + 6 GiB exceed it. `server.gc.enabled` adds 1 GiB to that, `server.reapi.enabled` 4 GiB. |
| `server.cpuRequest` | `14` | CPU request; no CPU limit. `GOMAXPROCS` follows the request. 14 fits one replica on a 16-vCPU node; 16 would need a 32-vCPU node. |
| `server.vpa.enabled` | `true` | Create a VerticalPodAutoscaler for the server, CPU only |
| `server.vpa.mode` | `Off` | `Off` (recommendations only) or `Recreate` (applies them by recreating pods); no in-place resizing ([Right-sizing](#right-sizing)). With `server.hpa.enabled`, `Recreate` needs `hpaRightsizing: true`, or the render fails. |
| `server.vpa.hpaRightsizing` | `false` | **Preview**, GKE 1.36.3-gke.1630000 or later: HPA and VPA share the CPU request (annotation `gke.io/autoscaling-hpa-rightsizing-mode`). Use with `mode: Recreate`; with `mode: Off` the VPA changes no pod and the install notes warn. |
| `server.vpa.minCpu`, `.maxCpu` | `12`, `32` | VPA bounds. With `mode: Recreate`, a recommendation above 14 moves a replica to a larger node with empty caches; `maxCpu: 14` keeps the replicas on 16-vCPU nodes. |
| `server.drainDelay` | `15s` | `--drain-delay` after SIGTERM |
| `server.healthProbeInterval` | `10s` | `--health-probe-interval` of the backend probe |
| `server.shutdownTimeout` | `25s` | `--shutdown-timeout` |
| `server.logSampleRate` | `0.01` | `--log-sample-rate` |
| `server.gc.enabled` | `false` | `--gc`; needs the garbage collector resources, which no backend mode creates by default. With `backend-new`: `components/gc`, then `init --gc`. Otherwise `init --gc` creates them, which the Job of `server.init.enabled` runs, except the collector's app profile ([runbook](runbook.md#garbage-collection)). Adds up to about 1 GiB of server memory, which the memory check counts. The collector is [`gcCollector`](#gccollector). Also sets the clients' `gc-keepalive`, `true` or `false`, in `config:clients/configs` and in the local config that cacheman writes on each CI node, which the mounts there read before cacheman has the remote config and which wins over it. cacheman updates `OnDelete`, so a change reaches a node with a new cacheman pod ([runbook](runbook.md#turn-it-on)). A release with `server.enabled: false` writes `gc-keepalive` nowhere: its CI nodes take it from the client config of the server release, which cacheman reads after it starts. A mount that starts on a new node before then runs without keep-alive until it ends, and delete cycles refuse while it counts as live (exit 4). Check a node with `kubectl -n abfs-ci exec <cacheman pod> -- abfs -i ci config \| grep '^gc-keepalive:'`, which prints `gc-keepalive: true` once cacheman has the client config. |
| `server.linksContent.enabled` | `false` | `--links-content`: objects above the threshold go to the clients as signed Cloud Storage URLs, outside the Gateway. Needs `links_content` of Terraform or the KCC component `links-content` ([sizing](sizing.md#gateway)). |
| `server.linksContent.thresholdBytes` | `1048576` | `--links-content-threshold`; the render fails below 1 with links on |
| `server.reapi.enabled` | `false` | `--reapi-enabled`: the server is also a remote cache for clients of the Remote Execution API, at the address of the Gateway (`doc/sysadmin/REAPI.md`). The tables `sha256` and `chunkmappings` must exist, or the server does not start: `init` creates them, and so does the KCC overlay with `backend-new`; on a running install without the init Job, do that first ([runbook](runbook.md#conformance-check)). Without `googleLogin.required`, everyone who reaches the Gateway can store results that other builds use. Adds up to 4 GiB of server memory, which the memory check counts. |
| `server.reapi.uploadDisk.size` | `100Gi` | Disk of each replica for uploads above 1 MiB until they are complete, up to 128 at once. It comes and goes with the pod. When it is full, uploads fail and the server keeps running. |
| `server.reapi.uploadDisk.storageClass` | `""` | Empty uses `pusher.dataDisk.storageClass`, or the class `abfs-hyperdisk-balanced`, which the chart then creates, when `pusher.dataDisk.iops` or `.throughput` is set |
| `server.extraArgs` | `[]` | More server flags. `--gc` and `--reapi-enabled` fail the render; set `server.gc.enabled` or `server.reapi.enabled`, which also set what belongs to them. |
| `server.init.enabled` | `false` | Run `abfs server gcp init` as the Job `abfs-init` before every install and upgrade ([The init Job](#the-init-job)). Leave it off while Config Connector manages the tables (`backend-new`); [Move the tables to init](runbook.md#move-the-tables-to-init) has the way out. |
| `server.init.gcpServiceAccount` | `""` | Google service account of the KSA `abfs-init`; empty means `abfs-init@<backend.project>.iam.gserviceaccount.com` |
| `server.init.deadlineSeconds` | `900` | `activeDeadlineSeconds`, at least 600; keep it below the Helm `--timeout`. The container ends itself 2 minutes earlier, so that its log stays. |
| `server.init.computeClass`, `.nodeSelector`, `.tolerations` | `""`, `{}`, `[]` | Placement, as for `bootstrap.computeClass`. Empty is the system pool, whose node account must be able to pull the image. The chart's own classes work from the first upgrade on; the render of an install fails with one. |
| `server.preStopSleepSeconds` | `120` | Time the pod keeps serving after its endpoint is removed, at least `gateway.drainingTimeoutSec` plus about 60 s |
| `server.terminationGracePeriodSeconds` | `240` | preStop (120 s) + the longest stop after SIGTERM (105 s: `server.drainDelay`, `server.shutdownTimeout`, with `server.gc.enabled` up to 20 s of GC touches and 30 s of heartbeat delete, 15 s of telemetry flush) + 15 s margin. Raise it with any of these. |
| `server.minReadySeconds` | `60` | |
| `server.probes.startup` | period 10, timeout 2, failures 30 | TCP on 50051, open once the backend clients are set up (and, with `server.gc.enabled`, the first heartbeat written). A start may take period x failures, 5 minutes; raise `failureThreshold` when the server log shows slower starts. |
| `server.probes.readiness` | period 5, timeout 2, failures 2 | gRPC health on 50051 |
| `server.probes.liveness` | period 10, timeout 2, failures 6 | TCP on 50051; gRPC health does not drive liveness |

The server listens on 50051 (gRPC, plaintext h2c) and serves HTTP debug endpoints on 127.0.0.1:8051 only. The replicas spread over nodes (`topologySpreadConstraints` on `kubernetes.io/hostname`, `maxSkew: 1`, `whenUnsatisfiable: ScheduleAnyway`). The pod mounts no service account token (`automountServiceAccountToken: false`); Workload Identity does not need one.

### The init Job

The Job `abfs-init` creates the Spanner schema and the Bigtable tables that are missing, with `server.gc.enabled` also those of the garbage collector, and keeps what exists. It is a `pre-install` and `pre-upgrade` hook, and so is its KSA. The Google service account needs `roles/spanner.databaseUser` on the database, a role with `bigtable.tables.list`, `.get`, `.create` and `.update` on the Bigtable instance, and `roles/storage.objectViewer` on the bucket. The instances, the database and the bucket must exist.

On an install with Config Connector, set `server.init.computeClass: abfs-server`. The node account of its system pool cannot pull the ABFS images, so with the default placement the Job's pod stays in `ImagePullBackOff` until the Job fails, and the upgrade stops.

| Case | What happens |
| --- | --- |
| The Job fails | A failed `init` runs again for 3 minutes, because a new pod or a new role is not usable at once. Then Helm stops, before it changes a running server. Read `kubectl -n abfs logs job/abfs-init` (Helm 4 also prints it), fix the cause and run `helm upgrade` with the same files, also after a failed first install. Without a log, the pod did not start. While the Job runs, `kubectl -n abfs describe pod -l app.kubernetes.io/component=init` shows why. At the deadline Kubernetes deletes the pod; its events stay for about an hour: `kubectl -n abfs get events --sort-by=.lastTimestamp \| grep abfs-init`. |
| `helm rollback` | The Job does not run. `init` only adds, so the servers of the earlier release run on the newer schema. |
| `helm uninstall` | Helm keeps the Job and the KSA; delete them with `kubectl -n abfs delete job,serviceaccount abfs-init`. The next install replaces them. |
| `helm template` with `kubectl apply` | The Job starts together with the servers, which restart until the tables exist. Delete the Job before you apply again: its pod template cannot change. |

## gcCollector

| Value | Default | Meaning |
| --- | --- | --- |
| `gcCollector.enabled` | `false` | CronJob `abfs-gc-collector`, `abfs server gcp gc run` as the KSA `abfs-server`. Needs `server.gc.enabled` ([runbook](runbook.md#garbage-collection)). |
| `gcCollector.mode` | `dry-run` | `dry-run`, `condemn` or `delete`. Condemn and delete pass `--min-replicas` = `server.replicas.min` - 1 and need `server.replicas.min` >= 2 and `pdb.enabled`. |
| `gcCollector.schedule` | `"0 2 * * *"` | UTC (`timeZone: Etc/UTC`), at a low-write hour. The alerts assume one cycle a day. |
| `gcCollector.suspend` | `false` | `true` for `gc undo` and `gc backfill`; then wait for or delete the active Job |
| `gcCollector.deleteTypes` | `[]` | `--delete-types`, delete mode only, where it is required. Widen from the top of the graph down, each step after clean cycles, in the three stages that `GCP_GC.md` "Delete type stages" lists by type name: the commit, build and other metadata types, then add the tree, eval and patch types, then `blob`. With `blob`, `tree`, `eval-request` or `eval-response`, a cycle refuses its deletes while a live mount runs without `gc-keepalive` (exit 4). The schema accepts only the type names the collector knows. |
| `gcCollector.memoryLimit` | `24Gi` | Memory request and limit; `GOMEMLIMIT` is 90 % of it. At least 1.4 x (`keys_bytes` + `edges_bytes` + `map_rows_bytes`) of the report; 24Gi covers about 10^8 objects. |
| `gcCollector.cpuRequest` | `4` | No CPU limit; `GOMAXPROCS` follows it |
| `gcCollector.deadlineSeconds` | `14400` | `activeDeadlineSeconds` of each Job, at least 3600. In delete mode also `--deadline`: the chunk and delete steps stop in time for the cycle to write its condemn list, the next cycle continues them, and the cycle exits 7 (`delete_out_of_time`, not clean) |
| `gcCollector.retention` | `""` | `--retention`, a Go duration in `m` or `h`; empty passes no flag, so the binary default of `720h` applies. How long build, build-start and unmount refs, and what they reach, stay after they were written, and eval map rows after they were written or used. A lower value frees Bigtable storage sooner (`AbfsBigtableStorageHigh` under [`alerts.enabled`](#otel-pdb-networkpolicy-alerts-tests)). |
| `gcCollector.computeClass`, `.nodeSelector`, `.tolerations` | `abfs-server`, `{}`, `[]` | Placement, as for `bootstrap.computeClass` |
| alerts | | With `alerts.enabled` (needs `otel.enabled`), a `Rules` object `abfs-gc-collector`: `AbfsGcCycleNotClean` (a cycle that was not clean ended after the last clean one) and `AbfsGcNoCleanCycle` (no clean cycle within a day plus the starting deadline of 2 hours, `deadlineSeconds` rounded up to hours and an hour: 31 hours with the defaults), both on `abfs_gc_cycle_end_timestamp_seconds{mode,result}`. |
| fixed | | `--bt-app-profile=abfs-gc`, the app profile of `components/gc` or `components/gc-app-profile`; `concurrencyPolicy: Forbid`, `startingDeadlineSeconds: 7200`, `backoffLimit: 0`, 7 successful and 7 failed Jobs kept, `terminationGracePeriodSeconds: 90`, `safe-to-evict: "false"` |

## gateway

| Value | Default | Meaning |
| --- | --- | --- |
| `gateway.className` | `gke-l7-rilb` | Regional internal Application Load Balancer |
| `gateway.addressName` | `abfs-gateway` | Name of the KCC ComputeAddress, the one of the KCC base |
| `gateway.vip` | `""` (required) | IP of that address. Pushers, cacheman and build pods use `<vip>:50051`, or `<vip>:443` with [`googleLogin`](#googlelogin). |
| `gateway.connections` | `4` | cacheman and the pushers list `<vip>:50051` this many times in `--remote-servers` (with as many tunnel ports of 0) and spread object keys over the connections; refs and a few calls stay on the first. One Gateway proxy serves each connection, about 1,400 requests/s and 18 MB/s. N = max(ceil(node peak req/s / 1,400), ceil(node peak bytes/s / 18 MB/s)) plus a margin; a cold node needs 2 ([sizing](sizing.md#gateway)). The bootstrap Job and the Helm test use one connection. |
| `gateway.timeoutSec` | `600` | Backend timeout, for the longest single `GetObject` or `PutObject` stream |
| `gateway.drainingTimeoutSec` | `60` | Connection draining |
| `gateway.logging.enabled`, `.sampleRate` | `true`, `1000` | Access log, `sampleRate` out of 1,000,000 |
| `gateway.allowGlobalAccess` | `false` | Clients from other regions |

The health check is gRPC on port 50051 every 5 s, timeout 5 s, 2 checks to change state.

## googleLogin

TLS and a login with Google accounts, off by default. Turn it on in the order of [Google login](google-login.md).

| Value | Default | Meaning |
| --- | --- | --- |
| `googleLogin.enabled` | `false` | The Gateway also listens on 443 with TLS. cacheman, the build pods, the pushers and the bootstrap Job get accounts of their own and send a login; the first three use port 443. The server still accepts everyone, also on 50051. |
| `googleLogin.required` | `false` | The server refuses calls without a login and a role, and the Gateway closes 50051. The render fails without `enabled`. |
| `googleLogin.hostname` | `""` | DNS name in the certificate, without scheme and port; required with `enabled`. `https://<hostname>` is the audience of the pods' logins. |
| `googleLogin.certificate` | `abfs` | Name of the regional certificate in Certificate Manager, in the project and region of the cluster |
| `googleLogin.gcloudClientId` | the client ID of `gcloud` | OAuth client ID of `gcloud auth application-default login`. Change it if people log in with `--client-id-file`; empty accepts service accounts only. |
| `googleLogin.audit` | `false` | With `required`: the roles only log what they would refuse (`Would refuse` in the server log). Any Google account that reaches the address then has full access, so use it only for a short trial. |
| `googleLogin.roles` | `{}` | Lists of `user:`, `domain:` and `agent:` entries under `reader`, `writer`, `ci`, `pusher` and `admin`. The render fails on another role or entry. `agent:` entries also need `--auth-agent-trust-domain=<trust domain>` in `server.extraArgs`. The chart adds its accounts: `abfs-build` (`reader`), `abfs-cacheman` (`ci`), `abfs-pusher` (`pusher`), `abfs-bootstrap` (`admin`). |

## pusher

| Value | Default | Meaning |
| --- | --- | --- |
| `pusher.enabled` | `true` | The pushers and their pool config. With `false` the clients still need the manifest keys, see below. |
| `pusher.count` | `3` | Pushers in the pool and in the StatefulSet. Fixed after the seed; a change is a re-shard. |
| `pusher.namePrefix` | `abfs-pusher` | StatefulSet name; pool entries are `<namePrefix>-<ordinal>` |
| `pusher.port` | `9998` | HTTP `/info` port (`defaults.port` of the pool), also the readiness probe |
| `pusher.dataDisk.size` | `1Ti` | PVC per pusher |
| `pusher.dataDisk.storageClass` | `abfs-hyperdisk-balanced` | |
| `pusher.dataDisk.createStorageClass` | `true` | Create that StorageClass (Hyperdisk Balanced, `WaitForFirstConsumer`, expandable). The upload disks of `server.reapi` use it too, also without pushers, unless `iops` or `throughput` is set: with server and pushers in two releases, set it to `false` in one of them. |
| `pusher.dataDisk.iops`, `.throughput` | `""`, `""` | Provisioned IOPS (3000 to 160000) and MiB/s (140 to 2400) of each disk, as parameters of that StorageClass. New installs only, with another class name ([Pusher disk speed](#pusher-disk-speed)). |
| `pusher.phase` | `seed` | `seed`: class `abfs-pusher-seed`, `seedResources`. `steady`: class `abfs-pusher-steady`, `steadyResources` and the memory VPA. |
| `pusher.seedResources` | 28 CPU, 200Gi request and limit | Sized for the largest repository |
| `pusher.steadyResources` | 7 CPU, 32Gi request and limit | A starting value; the VPA adjusts the memory. 7 CPU fits an 8-vCPU node. |
| `pusher.vpa.mode` | `Initial` | Steady phase only, memory only. `Initial` applies the recommendation only to a new pod, never after an OOM restart ([Right-sizing](#right-sizing)). `Recreate` also evicts a pod outside the recommendation. `InPlaceOrRecreate` (**Preview**, GKE 1.34.0-gke.2201000 or later) resizes in place and raises it after an OOM kill. |
| `pusher.vpa.minMemory`, `.maxMemory` | `16Gi`, `200Gi` | VPA bounds; `maxMemory` is the seed size |
| `pusher.terminationGracePeriodSeconds` | `90` | |
| `pusher.gerrit.secretName` | `gerrit-credentials` | Secret in the release namespace with the key `.netrc` |
| `pusher.gerrit.cookies` | `false` | Also mount `.gitcookies` from the Secret |
| `pusher.pool.manifest.url` | `""` (required with pushers) | Manifest repository, for example `https://gerrit.example.com/a/platform/manifest`; without a scheme, `https`. Read for the client keys also with `pusher.enabled: false`. |
| `pusher.pool.manifest.project` | `""` | Project the pool registers the manifest under; empty means the URL path. Set it when the URL has a path prefix such as `/a/`. |
| `pusher.pool.manifest.server` | `""` | Server the pool registers the manifest under; empty means the URL host, port included |
| `pusher.pool.manifest.checkInterval` | `""` | Optional `check-interval` of the pool's manifest |
| `pusher.pool.branchFiles` | `[{branch: main, file: default.xml}]` | Manifest branches and files to push |
| `pusher.pool.fetchRefSpec` | heads and tags | `project-defaults.fetch-ref-spec` |
| `pusher.pool.projectDefaults` | `{}` | More `project-defaults` keys |
| `pusher.pool.overrides` | `[]` | Per-project overrides. A narrowed `fetch-ref-spec` also narrows the manifest project: give it its own override with all its branches, as the example does. |
| `pusher.pool.defaults` | `{}` | Pool `defaults` keys (`max-remote-pushes`, `max-projects-syncs`, `max-memory-usage`); `port` comes from `pusher.port` |

The pushers run as root in the `baseline` namespace and reach the server through the Gateway VIP. A pusher is ready when `/info` answers 200 (503 until the pool config is applied); the probe runs every 30 s, and the rolling update waits for each pusher. The pushers have no liveness probe, since a restart loses a running push.

Clients find the manifest by server and project. The chart writes `manifest-server` (`pusher.pool.manifest.server`, or the URL host with its port), `manifest-project-name` (`.project`, or the URL path) and `manifest-scheme` (the URL scheme) into `config:clients/configs` and into the instance config that cacheman writes on each CI node. The chart reads the URL as the pool does:

- A URL without `://` gets `https://`, so `gerrit.example.com/platform/manifest` is valid.
- Server and project lose empty and `.` segments and their leading and trailing slashes, so `https://gerrit.example.com//platform//manifest/` gives `platform/manifest`.
- A URL without a host or without a path fails the render, because the pool rejects it. A `..` segment also fails the render.

An override in `bootstrap.clientConfig` must keep `manifest-server` equal to the host part of the pool URL, port included; otherwise `ready` and `mount -b` look under a host no pusher writes to.

With `pusher.enabled: false` (the pushers run in another release), set `pusher.pool.manifest` to the values of their pool, or set `manifest-server` and `manifest-project-name` in `bootstrap.clientConfig`. With neither, the render fails.

### Pusher disk speed

Empty values take Google's defaults for the disk size: 6 IOPS per GiB plus 3,000, and 1.5 MiB/s per GiB plus 140, so 9,144 IOPS and 1,676 MiB/s for `1Ti`. The part above 3,000 IOPS and 140 MiB/s is billed. The throughput must lie between IOPS / 256 and IOPS / 4, and the machine type caps both ([Hyperdisk Balanced](https://docs.cloud.google.com/compute/docs/disks/hd-types/hyperdisk-balanced)).

Set `iops` and `throughput` before the first install. Kubernetes changes neither the parameters of a StorageClass nor the class of a StatefulSet's volumes, so the render fails for the class name `abfs-hyperdisk-balanced`, and an upgrade that changes the values or the class name fails in the cluster. In a running install, change each disk instead, at most once in 4 hours:

```sh
kubectl get pv -o custom-columns=CLAIM:.spec.claimRef.name,DISK:.spec.csi.volumeHandle | grep data-abfs-pusher
gcloud compute disks update <disk> --project <project> --zone <zone> \
  --provisioned-iops 6000 --provisioned-throughput 890
```

## bootstrap

| Value | Default | Meaning |
| --- | --- | --- |
| `bootstrap.enabled` | `true` | Post-install, post-upgrade and post-rollback hook Job that writes `config:git-pusher/default` (with `pusher.enabled`) and `config:clients/configs` (with `server.enabled`) and reads them back. It replaces each file whole, and only the server release knows `server.gc.enabled`, so a release without the server writes no client config. |
| `bootstrap.deadlineSeconds` | `1500` | `activeDeadlineSeconds`; keep it below the Helm `--timeout` |
| `bootstrap.backoffLimit` | `3` | |
| `bootstrap.clientConfig` | `sync.auto-setup: true`, `force-workspaces: true`, `git-prefetching: false`, `ignore-soong-env-avail: true` | Central client config, written by a release with `server.enabled`. Never put `disable-tls`, `root-ca-file` or `partial-clone` here; the render fails with any of them. With `googleLogin.enabled` it also refuses `auth-type`, `auth-audience` and `tls-server-name`, which a client needs before it can read this config. The chart adds `manifest-server`, `manifest-scheme` and `manifest-project-name` from `pusher.pool.manifest`; the same keys set here win. It also adds `gc-keepalive` from [`server.gc.enabled`](#server); the render fails when `gc-keepalive` is set here to a value other than `null`. |
| `bootstrap.repoSetup.enabled` | `true` | Seed the patched `repo` tool (`refs/heads/stable-abfs` of `gerrit.googlesource.com/git-repo`) when the store has none. Needs egress to `gerrit.googlesource.com` ([install](install.md#check-the-patched-repo-tool)). |
| `bootstrap.computeClass` | `abfs-server` | ComputeClass of the Job's node. Needs `server.enabled`. Empty: placement only from the two values below, on a node that can pull the images. |
| `bootstrap.nodeSelector`, `.tolerations` | `{}`, `[]` | Further placement of the Job |

## ci

| Value | Default | Meaning |
| --- | --- | --- |
| `ci.enabled` | `true` | casfs loader, cacheman, the CI class, and the PriorityClass `<release>-ci-node` (value 1000000000) with which they preempt build pods ([build pod contract](ci-job.md#build-pod-contract)) |
| `ci.namespace` | `abfs-ci` | Namespace of the CI workloads and build pods, Pod Security `privileged` |
| `ci.uid`, `ci.gid` | `1000`, `1000` | User and group of cacheman; build pods must run with the same pair |
| `ci.hostCacheDir` | `/var/lib/abfs` | Host directory: `bin/` (tools), `base/` (`ABFS_BASE_DIR`). `/var/lib/kubelet/abfs` with `ci.localSsd` |
| `ci.waitForCasfsTimeout` | `15m` | Build pods fail after this when casfs is not loaded, so the CI system retries them |
| `ci.buildDisk` | `400Gi` | `ephemeral-storage` request of one build pod, no limit; your CI system sets the same ([node disk](ci-job.md#node-disk)). The render fails when `ci.exampleJob.resources` sets its own. |
| `ci.cacheman.cacheDisk` | `400Gi` | Node cache reservation, as cacheman's `ephemeral-storage` request; no limit. Eviction threshold 90 % of it (360 GiB). The render fails when it plus `ci.buildDisk` exceed the allocatable of `computeClasses.ci.bootDiskGb` (with a Local SSD type: [Local SSD](ci-job.md#local-ssd)), below 10Gi, or when `ci.cacheman.resources` sets `ephemeral-storage`. Replaces `ci.cacheman.evictThreshold`, which now fails the render ([runbook](runbook.md#upgrades)). |
| `ci.cacheman.fsyncObjects` | `true` | |
| `ci.cacheman.toolDir` | `/opt/abfs/bin` | Tool set in the `abfs-client` image |
| `ci.cacheman.resources` | 2 CPU; 12Gi memory request and limit | No CPU limit and no `GOMAXPROCS`. Without cacheman every build on its node fails, so keep the memory request equal to the limit: a node that runs out of memory evicts the pods above their request first. The VerticalPodAutoscaler `abfs-cacheman` recommends a memory request ([Right-sizing](#right-sizing)). |
| `ci.casfs.provider` | `image` | `image`: COS CI nodes, secure boot on, casfs from the node image (COS 133 build 44-193 or later). `daemonset`: Ubuntu CI nodes, secure boot off, the loader builds casfs on each node; not possible under `constraints/compute.requireShieldedVm`. |
| `ci.casfs.maxMounts` | `4` | `casfs_max_mounts`: build pods per node plus 2. Read-only after load. |
| `ci.casfs.mountGbPerWorkspace` | `6` | Kernel memory per active workspace, for the slab budget ([sizing](ci-job.md#sizing)) |
| `ci.casfs.maxRamShare` | `0.4` | Upper bound: the loader lowers `maxMounts` until `maxMounts` x `mountGbPerWorkspace` fits this share of `MemTotal` |
| `ci.casfs.interfaceVersion` | `1.5.0` | Interface the client needs |
| `ci.casfs.source.path`, `.commit`, `.version` | `/usr/src/casfs`, `c946f8e`, `0.1.23` | Source in the loader image; with `daemonset`, the module version the loader builds and expects (prefix match; empty skips the check). `image` checks the interface only. |
| `ci.casfs.resources` | 100m CPU, 256Mi request, 2Gi limit | Loader container |
| `ci.localSsd.enabled` | `false` | Local SSD for the node cache on C4D `-lssd` types; needs `ci.hostCacheDir` under `/var/lib/kubelet/` ([Local SSD](ci-job.md#local-ssd)) |
| `ci.localSsd.bootDiskGb` | `200` | Boot disk in GiB of the `-lssd` rules |
| `ci.capacityBuffer.enabled`, `.replicas` | `false`, `0` | Standby `CapacityBuffer` `<release>-ci-standby` in `ci.namespace` with a `PodTemplate` of one build pod (`ci.exampleJob.resources` and `ci.buildDisk`): `replicas` suspended CI nodes that GKE resumes before it creates nodes. GKE 1.37.1-gke.3020000 or later. Needs `computeClasses.ci.machineTypes` and `replicas` >= 1; cacheman and the casfs loader then tolerate `buffer.gke.io/standby-capacity-node-suspended` ([Standby buffer](sizing.md#standby-buffer)). |
| `ci.capacityBuffer.initTime`, `.refresh` | `5m`, `24h` | Annotations `buffer.gke.io/standby-capacity-init-time` and `-refresh-frequency`; `refresh` at most `120h` |
| `ci.exampleJob.enabled` | `false` | Render the example build Job ([ci-job.md](ci-job.md)) |
| `ci.exampleJob.image` | `""` | Build image of the CI system |
| `ci.exampleJob.branch`, `.target`, `.command` | `main`, `aosp_cf_x86_64_phone-trunk_staging-userdebug`, envsetup, lunch and `m` | Runs in bash in the mounted tree after `set +u`, with `-e` and `pipefail` on, in the background so a SIGTERM unmounts at once ([Unmount on every exit](ci-job.md#unmount-on-every-exit)). The render fails when `command` has no line that is neither blank nor a comment. |
| `ci.exampleJob.deadlineSeconds` | `43200` | `activeDeadlineSeconds` of the example Job, retries included: 12 hours ([example Job](ci-job.md#example-job)) |
| `ci.exampleJob.resources` | 28 CPU, 80Gi request and limit | One pod per 32-vCPU, 128 GB node of the class floor ([sizing](ci-job.md#sizing)). The chart adds the `ephemeral-storage` request `ci.buildDisk`. |

## computeClasses

| Value | Default | Meaning |
| --- | --- | --- |
| `computeClasses.enabled` | `true` | |
| `computeClasses.nodeServiceAccount` | `""` (required) | `abfs-nodes@<project>.iam.gserviceaccount.com` |
| `computeClasses.imageStreaming` | `true` | Image streaming on all four classes. Needs the Container File System API and `roles/serviceusage.serviceUsageConsumer` for the node account, both in the KCC base ([prerequisites](prerequisites.md#image-streaming)). New node pools only. |
| `computeClasses.zones.primary` | `""` | Zone tried first by the CI and server classes; empty means `backend.zone`, the Bigtable zone ([Zones](sizing.md#zones)) |
| `computeClasses.zones.fallback` | `[]` | Other zones of the region, tried with `locationPolicy: ANY` when the primary zone lacks capacity. Empty means the primary zone only: a stockout there leaves build pods pending. Set it for every regional cluster ([install step 13](install.md#13-chart-values-and-the-gerrit-secret)). The render fails when it holds the primary zone or a zone of another region. |
| `computeClasses.ci.families` | `[n4, n4d, c4d, c4]` | Machine families in fallback order ([machine series](#machine-series)) |
| `computeClasses.ci.machineTypes` | `[]` | Exact machine types in place of `families` (then `minCores` and `minMemoryGb` do not apply). Required with `ci.capacityBuffer`: types of at most 208 GB. C4D `-lssd` types need `ci.localSsd.enabled`; other Local SSD types and other [machine series](#machine-series) fail the render. |
| `computeClasses.ci.minCores`, `.minMemoryGb` | `32`, `128` | Node floor. It holds one cold full-tree build of 28 CPU and 80Gi ([sizing](ci-job.md#sizing)). `c4-standard-32` (120) and `c4d-standard-32` (124) are below it, so C4 and C4D nodes are larger. |
| `computeClasses.ci.bootDiskGb` | `1100` | Hyperdisk Balanced boot disk in GiB; also sets the disk IOPS and throughput, unless the next two do. 1,100 fits the cache and one build; two builds need 1,600 ([node disk](ci-job.md#node-disk)). New CI node pools only ([runbook](runbook.md#upgrades)). |
| `computeClasses.ci.bootDiskIops`, `.bootDiskThroughput` | `""`, `""` | GKE 1.37.2-gke.1803000 or later: provisioned IOPS (3000 to 160000) and MiB/s (140 to 2400) of that boot disk. Empty takes Google's defaults for the size, 9,600 and 1,790 for 1,100 GiB. The throughput must lie between IOPS / 256 and IOPS / 4, and the machine type caps both. Not for the Local SSD types. New CI node pools only. |
| `computeClasses.ci.spot` | `false` | Spot rules before the on-demand ones. Only if the CI system retries builds whose node was preempted. The Spot rules set `kubeletConfig.shutdownGracePeriodSeconds: 120` (GKE 1.36.0-gke.3204000 or later), so pods get 105 s at preemption: build pods unmount, and cacheman's preStop hook keeps cacheman serving them for up to 90 s ([Unmount on every exit](ci-job.md#unmount-on-every-exit)). New CI node pools only. |
| `computeClasses.ci.consolidationDelayMinutes` | `60` | How long an empty CI node stays. It keeps the object cache; map entries expire 6 to 8 hours after they were written regardless ([Consolidation delay](sizing.md#consolidation-delay)). |
| `computeClasses.ci.consolidationThreshold` | `""` | Empty keeps the GKE default |
| `computeClasses.ci.activeMigration` | `false` | Moving a fallback node to the preferred family costs its warm cache |
| `computeClasses.ci.nodepools` | `[]` | Hand-made pools tried first, for example the [IOPS fallback pool](prerequisites.md#iops-fallback-node-pool-for-ci). Boot disks of at least `bootDiskGb`; the render check does not see them. |
| `computeClasses.ci.minimumCapacity.targetNodeCount` | `0` | CI nodes GKE keeps even when empty, on the first on-demand machine type of the primary zone ([Warm floor](sizing.md#warm-floor)). Needs `machineTypes`; fails with `ci.capacityBuffer`. |
| `computeClasses.ci.capacityQuota.enabled` | `false` | **Preview**, GKE 1.36.2-gke.2064000 or later: a `CapacityQuota` `<release>-ci` (`abfs-ci`) that caps the nodes labelled `cloud.google.com/compute-class: abfs-ci`, hand-made pools included ([CI node cap](#ci-node-cap)) |
| `computeClasses.ci.capacityQuota.nodes` | `0` | Most CI nodes; required with `enabled` |
| `computeClasses.ci.capacityQuota.cpu` | `""` | Most vCPUs over all CI nodes; empty sets no CPU limit |
| `computeClasses.server.families` | `[n4, n4d, c4d, c4]` | |
| `computeClasses.server.activeMigration` | `true` | Moves servers back to the primary zone and the first family when capacity returns |
| `computeClasses.pusherSeed.families`, `.minCores`, `.minMemoryGb` | `[n4, n4d, c4d, c4]`, `32`, `240` | Highmem shapes for the seed |
| `computeClasses.pusherSteady.families` | `[n4, n4d, c4d, c4]` | No size floor |

Every class sets `whenUnsatisfiable: DoNotScaleUp`, Hyperdisk Balanced boot disks, `nodePoolConfig.imageStreaming` from `computeClasses.imageStreaming`, and secure boot and integrity monitoring on (`nodePoolAutoCreation.shieldedInstanceConfig`, GKE 1.36.3-gke.1244000 or later). The CI class sets `maintenanceExclusion: UNTIL_END_OF_SUPPORT` and uses `cos_containerd` (`ci.casfs.provider: image`), or `ubuntu_containerd` with secure boot off (`daemonset`). A change applies to new node pools only ([Secure boot on the CI nodes](prerequisites.md#secure-boot-on-the-ci-nodes)). The other classes use `cos_containerd`. Servers and pushers never run on Spot.

Rule order of the CI class: the `nodepools` rule, then the primary zone (Spot rules first with `ci.spot`, each family or machine type), then the fallback zones in the same order with `locationPolicy: ANY`. The server class: the primary zone, then the fallback zones, each over its families. `locationPolicy` needs GKE 1.34.1-gke.2541000 or later. The pusher classes set no zone; a pusher follows its disk.

### Machine series

Every `families` list and `computeClasses.ci.machineTypes` accept only `n4`, `n4d`, `c4` and `c4d`, custom types such as `n4-custom-32-131072` included. The render fails for any other series and names the entry. `c4a` and `n4a` are Arm, and the images are `linux/amd64` only. The chart does not check the machines of `computeClasses.ci.nodepools`.

## otel, pdb, networkPolicy, alerts, tests

| Value | Default | Meaning |
| --- | --- | --- |
| `otel.enabled` | `true` | OTLP environment on every workload |
| `otel.endpoint` | `http://opentelemetry-collector.gke-managed-otel.svc.cluster.local:4317` | Managed OpenTelemetry collector |
| `otel.protocol` | `grpc` | `grpc` or `http/protobuf` |
| `pdb.enabled` | `true` | `maxUnavailable: 1` for the server and the pushers, with `unhealthyPodEvictionPolicy: AlwaysAllow`, so a drain can evict pods that are not ready during a backend outage |
| `networkPolicy.enabled` | `true` | Server ingress only from the proxy-only subnet, the health check ranges, the bootstrap Job and the test pod. Inert without Dataplane V2. |
| `networkPolicy.proxyOnlySubnetCidr` | `""` (required when enabled) | |
| `networkPolicy.healthCheckCidrs` | `[35.191.0.0/16]` | |
| `alerts.enabled` | `false` | Managed Service for Prometheus rules, each object under its own further gate: a `Rules` object `abfs-pusher` for the pusher pool with `pusher.enabled` and `otel.enabled`; a `Rules` object `abfs-builds` in `ci.namespace` with `ci.enabled` and `otel.enabled`, holding `AbfsBuildStalled` (a build on a node ran no step and made no progress for over 10 minutes); a `Rules` object `abfs-gc-collector` with `gcCollector.enabled` and `otel.enabled` ([gcCollector](#gccollector)); and, with `ci.enabled`, `pusher.enabled` or `server.enabled`, a `GlobalRules` object `<release>-gke-metrics` on system metrics, which need no `otel.enabled`. It holds, with `ci.enabled`, `AbfsNodeDiskHigh` (a boot disk over 85 %, or 80 % with `ci.localSsd`, for 5 minutes, any node of the cluster) and `AbfsCachemanRestarted` (a cacheman container restarted in the last 15 minutes); with `pusher.enabled`, `AbfsPusherRestarted` (a pusher container, `git-pusher` or `git-pusher-seed`, restarted in the last 15 minutes); and, with `server.enabled`, `AbfsBigtableStorageHigh` (the Bigtable instance `backend.bigtableInstance` over 70 % of the storage its clusters hold at their autoscaling maximum for 15 minutes; Bigtable advises at most 70 % and blocks writes at 100 %; only autoscaled clusters report it). The rule evaluator queries the metrics scope of the cluster's project; when `backend.project` is another project, add it to that metrics scope, or `AbfsBigtableStorageHigh` never fires ([GlobalRules](https://docs.cloud.google.com/stackdriver/docs/managed-prometheus/rules-managed#globalrules)). `kubectl get node <node> -L cloud.google.com/compute-class` shows the class of a node that fires. |
| `alerts.for` | `30m` | Duration of the pusher pool rules |
| `alerts.clusterName` | `""` (required with `enabled` and `ci.enabled` or `pusher.enabled`) | Name of this GKE cluster; the GKE rules of the `GlobalRules` object filter on it, since they read every cluster in the metrics scope |
| `tests.enabled` | `true` | `helm test` pods |
| `tests.ciTools` | `true` | Also check the tools on a CI node; can create a CI node |
| `tests.computeClass` | `abfs-server` | ComputeClass of the server health test, as for `bootstrap.computeClass`. The CI tools test always runs on `abfs-ci`. |
| `tests.nodeSelector`, `.tolerations` | `{}`, `[]` | Further placement of the server health test |
| `commonLabels` | `{}` | Extra labels on every object |

## Right-sizing

| Component | Up | Down |
| --- | --- | --- |
| Server replicas | HPA on 60 % CPU, up to 10 | HPA down to 3, one replica per 5 minutes after 30 minutes of low load; consolidation removes the emptied nodes |
| Server CPU request | 14, one replica per 16-vCPU node; VPA `Off` recommends; `server.vpa.hpaRightsizing: true` (**Preview**) applies through `Recreate` | same |
| Server memory | set by the cache flags, not by VPA | smaller cache flags, measured first |
| Pushers | seed phase: class `abfs-pusher-seed`, fixed requests | steady phase: class `abfs-pusher-steady`, `steadyResources`, VPA on memory (`Initial` by default) |
| cacheman memory | VPA `abfs-cacheman` in mode `Off` gives a recommendation; set `ci.cacheman.resources` from it | same |
| CI nodes | node auto-creation for pending build pods (32 vCPU floor), four families; bounded by Compute Engine quota or a `CapacityQuota` | consolidation after 60 minutes under the threshold; build pods carry `safe-to-evict: "false"` |
| Bigtable (`backend-new`, `backend-instances`) | autoscaling on `bigtableCpuTarget` (60 %) up to `bigtableMaxNodes` (3 by default, the cost cap) | down to `bigtableMinNodes` (1) |
| Spanner | fixed `spannerProcessingUnits` (100) | 100 is the smallest regional size |
| Gateway | managed | managed |

None of these moves a pod to a smaller node when its requests shrink. Rules:

- Server VPA: `Off` and `Recreate` only, CPU only. `GOMAXPROCS` is fixed at container start, so in-place CPU resizing is not offered.
- Pushers: `pusher.phase: steady` moves them to the steady class and new nodes. The pusher container is `git-pusher-seed` in the seed phase and `git-pusher` in the steady phase, and the VPA controls only `git-pusher`: GKE's recommendation also uses usage from before the VPA existed, so a shared name would carry the seed peak into the steady size, and a seed pod created while the VPA still exists would be resized. With `mode: Initial`, an OOM-killed pusher restarts at its old limit; delete the pod (`kubectl -n abfs delete pod abfs-pusher-<n>`) to get the raised recommendation. `alerts.enabled` adds `AbfsPusherRestarted`; `kubectl -n abfs describe pod abfs-pusher-<n>` shows `Last State: Terminated, Reason: OOMKilled`. `mode: InPlaceOrRecreate` (**Preview**, GKE 1.34.0-gke.2201000 or later) needs no delete: after an OOM kill it applies the recommendation plus 20 % or 100 MB, whichever is larger. The pusher sets no `GOMEMLIMIT`, so a new limit needs no restart. Every mode stops at `maxMemory`. CPU stays out of the pusher VPA because it sets `GOMAXPROCS`. Switch back to `phase: seed` for a re-shard, a lost PVC or a large new branch.

The cacheman VPA (mode `Off`, memory only) only recommends; cacheman must not restart under running builds. Read it after a period of normal CI load, including a busy day:

```sh
kubectl -n abfs-ci get vpa abfs-cacheman -o jsonpath='{range .status.recommendation.containerRecommendations[*]}{.containerName}{" target "}{.target.memory}{" upper "}{.upperBound.memory}{"\n"}{end}'
```

Set the memory request and the limit of `ci.cacheman.resources` to the same value, at or above `upperBound`. A new value reaches a node when its cacheman pod is recreated, on new or recycled CI nodes ([runbook](runbook.md#upgrades)).

The CI node size follows the build pod request your CI system sets ([ci-job.md](ci-job.md#sizing)). With `optimize-utilization`, builds pack onto busy nodes and share one boot disk.

### CI node cap

The chart sets no cluster-level autoscaling limits (none needed from GKE 1.33.3-gke.1136000). CI nodes are bounded by the project's Compute Engine quota for the class's families, and by the cluster-wide limits of node auto-provisioning when it is on. To cap them lower, set `computeClasses.ci.capacityQuota` (**Preview**, GKE 1.36.2-gke.2064000 or later): a cluster-scoped `CapacityQuota` with a `nodes` limit and, with `cpu`, a vCPU limit. The cluster autoscaler enforces it loosely: it can exceed the limit slightly, does not remove nodes when the limit drops, and does not hold back nodes created by hand. Build pods beyond the cap stay Pending with `exceeded quota: "CapacityQuota/abfs-ci"` in `kubectl describe pod`. Near the limit it can block active migration (`computeClasses.ci.activeMigration`). Check that the quota is valid:

```sh
kubectl describe capacityquota abfs-ci
```

The condition `cluster-autoscaler.kubernetes.io/valid` must be `True`; otherwise the limits are not enforced.
