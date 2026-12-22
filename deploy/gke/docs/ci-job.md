# ABFS on GKE / CI build pods

The chart sets up the CI nodes: the class `abfs-ci`, the casfs module, one cacheman per node and the ABFS tools in `/var/lib/abfs/bin`. Your CI system creates the build pods.

## Build pod contract

The values assume the chart defaults (`ci.uid` and `ci.gid` 1000, `ci.hostCacheDir` `/var/lib/abfs`). With [Local SSD](#local-ssd), use `/var/lib/kubelet/abfs` in place of `/var/lib/abfs` throughout.

- [ ] **Namespace `abfs-ci`**, with Pod Security level `privileged`.
- [ ] **`nodeSelector: cloud.google.com/compute-class: abfs-ci`.** GKE adds the class toleration. Do not select a node label of your own: the autoscaler cannot scale up from zero for it.
- [ ] **`serviceAccountName: abfs-build`**, only with the [Google login](google-login.md): `abfs ready` asks the server itself, not through cacheman. A build pod that already has an account linked to a Google account keeps it; give that Google account the role `reader`. The build image then also needs CA certificates (`ca-certificates`).
- [ ] **`securityContext.privileged: true`** on the build container.
- [ ] **`runAsUser: 1000` and `runAsGroup: 1000`**, the same pair as cacheman. With another uid the mount preflight fails with "permission denied". Without `runAsGroup` the group comes from the image's passwd entry, or 0.
- [ ] **`HOME` set**, to a directory the build user can write.
- [ ] **A passwd entry for uid 1000, or `USER=1000`.** Without either, every `abfs` command stops with "could not determine current user".
- [ ] **`PATH` starting with `/var/lib/abfs/bin`.** It holds the static ABFS tools, the seven `-no-cgo` build hooks, static `ps` and `fuser`, and `git-lfs` for mounts with LFS enabled. The build image needs no minimum glibc.
- [ ] **hostPath `/var/lib/abfs` mounted at `/var/lib/abfs`**, the same path as in cacheman.
- [ ] **`ABFS_BASE_DIR=/var/lib/abfs/base`**, and the ABFS instance `ci` (`abfs -i ci ...`).
- [ ] **A mount point owned by uid 1000 with owner `rwx`.** Otherwise `casfs-mounter` fails with "owned by a different user". `mkdir -p "$WORK/src"` in an `emptyDir` meets it.
- [ ] **An init container that waits for `/sys/module/casfs`** up to a timeout (15 minutes in the chart), then fails, so the CI system retries the pod on another node.
- [ ] **A wait for `/var/lib/abfs/bin/abfs`** and a responding cacheman (`timeout -k 2 8 /var/lib/abfs/bin/abfs -i ci cacheman ping -t 5s`, not only a socket file).
- [ ] **`resources.requests.ephemeral-storage: 400Gi`** (`ci.buildDisk`), and **no ephemeral-storage limit and no `sizeLimit`** on the `emptyDir` ([Node disk](#node-disk)).
- [ ] **A priority below 1000000000**, the value of the chart's PriorityClass `<release>-ci-node` (`abfs-ci-node` for the release `abfs`). A pod without a `priorityClassName` has priority 0 unless the cluster has a global default class. cacheman and the casfs loader run at that class and preempt build pods; a build pod at the same priority can keep cacheman Pending.
- [ ] **A PID 1 that reaps orphaned processes**, such as a shell that runs the build steps (`/bin/bash -c ...`) or `tini`. With `sleep` as PID 1, `abfs unmount` waits 30 s and prints "process did not die in 30s".
- [ ] **The annotation `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"`**.
- [ ] **`terminationGracePeriodSeconds: 90`** and an unmount with `--kill` on every exit path ([Unmount on every exit](#unmount-on-every-exit)).
- [ ] **Retries in the CI system** for a build whose node went away. Auto-repair can replace a node during a build, and a drain waits at most one hour ([prerequisites](prerequisites.md#node-upgrades)).
- [ ] **No copy of the ABFS tools into the image.** The preflight fails a mount when the CLI and cacheman interface versions differ.

## Build steps

```sh
abfs -i ci ready -b "$BRANCH" --wait --timeout 2h -o "$WORK/pinned.xml"
abfs -i ci mount -b "$BRANCH" -f "$WORK/pinned.xml" -r "ci/$JOB_ID" --tmp-ws "$WORK/src"
cd "$WORK/src"
# the build
cd /
abfs -i ci unmount --kill "$WORK/src"
```

`ready` waits until the branch's projects are in the store and writes the pinned manifest. `-r` gives each job its own meta ref prefix; use a unique job id. Unmount on every exit path ([Unmount on every exit](#unmount-on-every-exit)).

Every mount, remount and unmount pings cacheman over its socket, so the build pod needs no host PID namespace. When cacheman does not answer, the command fails with "could not detect a running cacheman" ([troubleshooting](troubleshooting.md#could-not-detect-a-running-cacheman)).

### Unmount on every exit

`abfs unmount` writes the unmount ref that ends the mount for the garbage collector. Without it the mount counts as live for 14 days after its last mount ref write: its pinned commits stay, and while a mount without `gc-keepalive` counts as live, delete cycles refuse to delete blobs, trees and eval objects.

The example Job unmounts in an `EXIT` trap with `--kill`, which stops the build processes that keep the mount busy; without `--kill`, `unmount` exits 1 on a busy mount and writes no ref. bash as PID 1 ignores SIGTERM and SIGQUIT without a trap, and runs a trap only after its foreground command ends, so the Job sets its traps on the first lines, runs `ready` and the build in the background and waits for them. A second signal during the `EXIT` trap does not stop it. The unmount waits up to 30 s for the mount daemon and 30 s for the unmount; a build that keeps the mount busy that long gets a second unmount, all within `terminationGracePeriodSeconds: 90`. The trap unmounts only when `stat -f` reports the casfs type `ca5f5000` for `$WORK/src`, which also holds when `WORK` is a symlink, so a failed `ready` or `mount` exits with its own error. The pod exits with the status of the build, or 143 on SIGTERM and 131 on SIGQUIT; a failed unmount prints `unmount failed` and does not change it.

The unmount needs cacheman, which writes the unmount ref and later pushes it to the server. cacheman's preStop hook keeps it serving while a casfs mount on the node remains (`/sys/module/casfs/refcnt` above 0), then waits until its uploads are done (`abfs -i ci cacheman wait`), 90 s at most within its `terminationGracePeriodSeconds: 105`. A delete of an idle cacheman pod on a node without mounts ends at once; with uploads pending or failed, or a server that does not answer, it takes up to 90 s.

| The pod ends by | Unmount |
| --- | --- |
| The Job deadline, a delete of the pod or Job | yes |
| Preemption by the scheduler | yes, unless the preemptor is the node's own cacheman pod: then no cacheman runs |
| A node drain or upgrade | yes; the drain leaves cacheman running |
| Spot preemption, `computeClasses.ci.spot` | yes: the Spot rules of the class set the node shutdown grace to 120 s, so pods get 105 s, not the GKE default of 15 s, and cacheman's preStop hook keeps it serving the unmounts. Pools of `computeClasses.ci.nodepools` keep their own setting. |
| Node-pressure eviction, an OOM kill, node loss | no: no grace period, or no trap runs |

A mount that ends without `unmount` stays live for 14 days after its last mount ref write.

### Build cache hits

The mount path is part of many cache keys. Every build pod must mount at the same path, `$WORK/src` with `WORK=/work` (`/work/src`) as in the example Job. Outputs built at another path do not serve it, so the first builds of a new deployment run cold, even on a store that other clients use. After that, a build of the same commit and lunch target takes nearly all steps from the cache. Keep `BUILD_NUMBER` and `BUILD_USERNAME` the same across builds that share results; a per-job value misses the version and image steps. A direct `ninjago` call, or `ALLOW_NINJA_ENV=true`, hashes the whole environment, so run it without per-job variables.

## Example Job

The chart renders a Job with the full contract when `ci.exampleJob.enabled` is true. Render it, adapt it, or start it as the canary build of the runbook:

```sh
helm template abfs chart/abfs -n abfs -f <values.yaml> \
  --set ci.exampleJob.enabled=true --set ci.exampleJob.image=<build image> \
  --show-only templates/ci-example-job.yaml
```

The rendered Job, with the chart labels left out:

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: abfs-example-build
  namespace: abfs-ci
spec:
  backoffLimit: 2
  activeDeadlineSeconds: 43200
  podFailurePolicy:
    rules:
      - action: Ignore
        onPodConditions:
          - type: DisruptionTarget
  template:
    metadata:
      annotations:
        cluster-autoscaler.kubernetes.io/safe-to-evict: "false"
    spec:
      restartPolicy: Never
      automountServiceAccountToken: false
      terminationGracePeriodSeconds: 90
      nodeSelector:
        cloud.google.com/compute-class: abfs-ci
      initContainers:
        - name: wait-for-casfs
          image: <abfs-client image>
          command:
            - /bin/sh
            - -c
            - |
              end=$(( $(date +%s) + 900 ))
              until [ -d /sys/module/casfs ]; do
                if [ "$(date +%s)" -ge "$end" ]; then
                  echo "casfs is not loaded on this node after 15m; see the abfs-casfs-loader logs on the node" >&2
                  exit 1
                fi
                sleep 5
              done
          securityContext:
            runAsNonRoot: true
            runAsUser: 1000
            runAsGroup: 1000
            allowPrivilegeEscalation: false
            capabilities: {drop: ["ALL"]}
        - name: wait-for-cacheman
          image: <abfs-client image>
          command:
            - /bin/sh
            - -c
            - |
              end=$(( $(date +%s) + 900 ))
              until [ -x /var/lib/abfs/bin/abfs ] && timeout -k 2 8 /var/lib/abfs/bin/abfs -i ci cacheman ping -t 5s; do
                if [ "$(date +%s)" -ge "$end" ]; then
                  echo "no ABFS tools or responding cacheman on this node; see the abfs-cacheman pod" >&2
                  exit 1
                fi
                sleep 5
              done
          env:
            - {name: USER, value: "1000"}
            - {name: ABFS_BASE_DIR, value: /var/lib/abfs/base}
          securityContext:
            runAsNonRoot: true
            runAsUser: 1000
            runAsGroup: 1000
            allowPrivilegeEscalation: false
            capabilities: {drop: ["ALL"]}
          resources:
            requests: {cpu: 10m, memory: 32Mi}
            limits: {memory: 128Mi}
          volumeMounts:
            - name: abfs
              mountPath: /var/lib/abfs
              readOnly: true
      containers:
        - name: build
          image: <build image>
          command:
            - /bin/bash
            - -c
            - |
              trap '[ -n "${in_exit:-}" ] || exit 143' TERM
              trap '[ -n "${in_exit:-}" ] || exit 131' QUIT
              trap 'rc=$? in_exit=1; cd /; if [ "$(stat -f -c %t "$WORK/src" 2>/dev/null)" = ca5f5000 ]; then abfs -i ci unmount --kill "$WORK/src" || abfs -i ci unmount --kill "$WORK/src" || echo "unmount failed" >&2; fi; exit $rc' EXIT
              set -euo pipefail
              mkdir -p "$HOME" "$WORK/src"
              abfs -i ci ready -b "$BRANCH" --wait --timeout 2h -o "$WORK/pinned.xml" &
              wait $!
              abfs -i ci mount -b "$BRANCH" -f "$WORK/pinned.xml" -r "ci/$JOB_ID" --tmp-ws "$WORK/src"
              cd "$WORK/src"
              set +u
              {
                source build/envsetup.sh && lunch "$TARGET" && m
              } &
              wait $!
          env:
            - {name: BRANCH, value: "main"}
            - {name: TARGET, value: "aosp_cf_x86_64_phone-trunk_staging-userdebug"}
            - name: JOB_ID
              valueFrom: {fieldRef: {fieldPath: metadata.name}}
            - {name: WORK, value: /work}
            - {name: HOME, value: /work/home}
            - {name: USER, value: "1000"}
            - {name: ABFS_BASE_DIR, value: /var/lib/abfs/base}
            - name: PATH
              value: /var/lib/abfs/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
            - {name: OTEL_EXPORTER_OTLP_PROTOCOL, value: "grpc"}
            - name: OTEL_EXPORTER_OTLP_ENDPOINT
              value: "http://opentelemetry-collector.gke-managed-otel.svc.cluster.local:4317"
          securityContext:
            privileged: true
            runAsUser: 1000
            runAsGroup: 1000
          resources:
            requests: {cpu: "28", ephemeral-storage: 400Gi, memory: 80Gi}
            limits: {memory: 80Gi}
          volumeMounts:
            - {name: abfs, mountPath: /var/lib/abfs}
            - {name: work, mountPath: /work}
      volumes:
        - name: abfs
          hostPath: {path: /var/lib/abfs, type: DirectoryOrCreate}
        - name: work
          emptyDir: {}
```

The build image needs `bash`, `stat` (coreutils) and the Android build host tools. The Job's pod name is the job id. The ABFS steps run under `set -euo pipefail`, so a failed `ready` or `mount` ends the pod. The build command (`ci.exampleJob.command`) runs after `set +u`, because `build/envsetup.sh`, `lunch` and `m` read unset variables (`TOP: unbound variable`). A build script of your own needs the same `set +u` before it sources `build/envsetup.sh`. `-e` and `pipefail` stay on: join `source build/envsetup.sh`, `lunch` and the build with `&&`, as the default command does.

`backoffLimit: 2` counts build failures. A pod that was preempted, lost its node, or was evicted by kubelet gets the condition `DisruptionTarget` and the `podFailurePolicy` rule retries it without counting. `activeDeadlineSeconds` (`ci.exampleJob.deadlineSeconds`, 12 hours) ends the Job, retries included. A CI system of your own needs the same distinction in its retries, and a limit on the retries it does not count.

## Airflow as the CI system

Airflow starts each build as a pod in the ABFS cluster with `GKEStartPodOperator`. Do not use `KubernetesPodOperator`: it runs pods only in the Airflow environment's own cluster.

**Requirements:**

- Airflow 2.11.1 or later, or Airflow 3, with `apache-airflow-providers-google` 22.0.0 or later.
- `GKEStartPodOperator` with `use_dns_endpoint=True`. The cluster has only its DNS-based endpoint ([Control plane access](prerequisites.md#control-plane-access)).
- The Airflow environment in a project other than the ABFS cluster's project. Its service account has `roles/composer.worker`, which carries every `container.*` permission; in a shared project the Role below would limit nothing. Anyone who can change the DAGs, the environment or its images can act as this account, so keep its rights to build pods in `abfs-ci`.
- `roles/container.clusterViewer` for the environment's service account on the ABFS cluster's project, and the Role and RoleBinding below in `abfs-ci`. The role holds `container.clusters.get` and `container.clusters.connect` and grants nothing inside the cluster. Do not grant `roles/container.viewer`, `roles/container.developer` or `roles/container.admin`: they open every namespace.

```sh
gcloud projects add-iam-policy-binding example-project --condition=None \
  --member serviceAccount:<environment service account email> \
  --role roles/container.clusterViewer
```

Then give the account a Role in `abfs-ci` that allows only build pods:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: airflow-builds, namespace: abfs-ci}
rules:
  - apiGroups: [""]
    resources: [pods]
    verbs: [create, get, list, watch, delete, patch]
  - apiGroups: [""]
    resources: [pods/log]
    verbs: [get]
  - apiGroups: [""]
    resources: [events]
    verbs: [list]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: airflow-builds, namespace: abfs-ci}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: airflow-builds}
subjects:
  - {kind: User, name: <environment service account email>}
```

[Check CI access to the control plane](install.md#check-ci-access-to-the-control-plane) tests both grants with the account's own credentials, without Airflow.

**Network.** The workers and the triggerer call the endpoint under `gke.goog`. A Private IP environment needs Private Google Access on the `private.googleapis.com` range; with a Private Service Connect endpoint, add a `gke.goog` zone ([Private Service Connect endpoint for Google APIs](prerequisites.md#private-service-connect-endpoint-for-google-apis)). A VPC Service Controls perimeter on `container.googleapis.com` must include or allow the environment's project.

**Pod template.** Pass the pod spec of the [example Job](#example-job) as `pod_template_file`, with the build container renamed from `build` to `base`. Set `BRANCH` and `TARGET` with `env_vars`, and `JOB_ID` from the task's run id.

**Operator settings:**

| Setting | Value | Why |
| --- | --- | --- |
| `project_id`, `location`, `cluster_name` | the ABFS cluster: `example-project`, `europe-west4`, `abfs` | without `project_id` the operator takes the default project of its Airflow connection |
| `use_dns_endpoint` | `True` | the cluster has no IP-based endpoint |
| `namespace` | `abfs-ci` | Pod Security level `privileged` |
| `startup_timeout_seconds` | 1800 or more | a new node, casfs and cacheman |
| `retries` | 1 or more | lost nodes, nodes without casfs |
| `deferrable` | `True` | frees the worker slot; needs a triggerer with the workers' network path |
| `get_logs` | `True` | the build log in the task log |

The task fails when the build fails.

## Sizing

casfs keeps per-workspace state in kernel slab memory, which kubelet does not reserve. Per node:

1. **Build pods per node.** From the node's allocatable CPU and memory, subtract the DaemonSets: cacheman 2 CPU and 12Gi, the loader 100m and 256Mi, GKE system about 1 CPU. Divide the rest by the build pod request. One build pod per node: CPU request <= vCPUs - 3.3 (28 on 32 vCPU). GKE reserves about 2.6 GiB of memory on a 128 GB COS node in pools created on GKE 1.37.2-gke.1325000 or later, and about 9.8 GiB (128 GB) or 12.5 GiB (256 GB) in pools created earlier (possible with `ci.casfs.provider: daemonset`); `kubectl describe node` shows `Capacity` and `Allocatable`. The disk sets a further bound ([Node disk](#node-disk)).
2. **`ci.casfs.maxMounts`** = build pods per node + 2. The default is 4. It is fixed when the module loads, so a change applies to new nodes only.
3. **Slab budget** = `maxMounts` x `ci.casfs.mountGbPerWorkspace` (6 GB by default). To measure casfs slab, boot with `slab_nomerge` or read the aliases under `/sys/kernel/slab`.
4. **Rule:** build pod memory requests + slab budget + DaemonSet memory + GKE's memory reservation must fit the node's memory. The loader caps the slab budget at `ci.casfs.maxRamShare` (0.4) of `MemTotal`.

**Build pod memory.** Size for a cold build. A cold full-platform `m droid` needs more than 40Gi; a pod that runs out of memory is OOMKilled and loses its `emptyDir` with the logs. Start from the example Job's 80Gi. Two 40Gi pods fit a 128 GB node, but each can run out of memory on a cold build.

| Build pods per node | Request each | Node shape | Memory sum |
| --- | --- | --- | --- |
| 1 | 28 CPU, 80Gi | 32 vCPU, 128 GiB (for example n4-standard-32; the class floor, `computeClasses.ci.minCores`, `computeClasses.ci.minMemoryGb`) | 80 + 22 slab + 13 DaemonSets + 3 reserved = 118 GiB (125 GiB with the earlier reservation) |
| 2 | 28 CPU, 80Gi | 64 vCPU, 256 GiB (for example n4-standard-64) | 160 + 22 + 13 + 3 = 198 GiB (208 GiB earlier); 56 CPU + 3.1 fit 63.75 allocatable; also needs a larger boot disk ([Node disk](#node-disk)) |

The sums use GiB, as Compute Engine does for machine memory, although it writes GB. With your own `computeClasses.ci.machineTypes` or a larger build pod, check the rule yourself: the class floor does not apply to exact types. A request of 30 CPU no longer fits a 32-vCPU node, and GKE creates a 48-vCPU node for each pod. With `optimize-utilization`, builds pack onto busy nodes and share one boot disk. For more disk speed, use the [IOPS fallback pool](prerequisites.md#iops-fallback-node-pool-for-ci).

## Node disk

Each CI node has one Hyperdisk Balanced boot disk of `computeClasses.ci.bootDiskGb` (1,100 GiB).

Build outputs land in the node cache, `/var/lib/abfs/base/ci/cache` in the hostPath, which kubelet does not count against any pod. So the chart reserves the disk with requests, not limits:

| Value | Default | Request of |
| --- | --- | --- |
| `ci.cacheman.cacheDisk` | 400Gi | cacheman |
| `ci.buildDisk` | 400Gi | each build pod |
| `computeClasses.ci.bootDiskGb` | 1100 | fits the cache and one build; two builds per node need 1,600 |

cacheman's `--evict-threshold` is 90 % of `ci.cacheman.cacheDisk` (360 GiB); it starts to evict uploaded content, least recently used first, at 90 % of that threshold (324 GiB, 81 % of `cacheDisk`) and stops at 80 % of it (288 GiB, 72 % of `cacheDisk`). It runs at the next index write or maintenance pass, so the cache can pass the threshold for a while. Outputs not uploaded are never evicted; an idle sweep removes local-only blobs older than 1 h once no mount is connected and no new connection arrived for 15 s, with a healthy server and no upload pending, which a busy node may never run.

At 85 % disk use kubelet starts image garbage collection and GKE reports `StoragePressureRootFileSystem`. At 90 % kubelet evicts pods, which does not shrink the hostPath.

With `alerts.enabled`, the rule `AbfsNodeDiskHigh` fires when a node of the cluster `alerts.clusterName` stays above 85 % for 5 minutes. It covers every node of the cluster, not only CI nodes. Without it, query the node disk use in Cloud Monitoring (PromQL):

```
kubernetes_io:node_ephemeral_storage_used_bytes{monitored_resource="k8s_node", cluster_name="abfs"}
  / kubernetes_io:node_ephemeral_storage_total_bytes{monitored_resource="k8s_node", cluster_name="abfs"}
```

**To change the values.** 400 GiB per build is a planning figure; output size depends on the lunch target and on `dist`. Measure the disk growth of a full build of your largest target with the query above, and set `ci.buildDisk` to that plus a margin. The render fails when `ci.cacheman.cacheDisk` plus one `ci.buildDisk` do not fit the boot disk. That check covers one build: for more builds per node, check `cacheDisk` plus that many times `buildDisk` yourself. Node pool auto-creation never enlarges the boot disk, so a build pod whose request does not fit stays Pending. For more builds per node, raise `computeClasses.ci.bootDiskGb`; it applies to new CI node pools only ([runbook](runbook.md#upgrades)). A pool in `computeClasses.ci.nodepools` needs the same boot disk size, or cacheman does not fit and its build pods wait; the render check does not see it.

## Local SSD

Optional, off by default. Local SSD shortens builds on nodes with an empty cache, where the boot disk's write latency per cached object sets the pace; `-lssd` types cost more per hour than the same shape without Local SSD. With `ci.localSsd.enabled`, C4D `-lssd` types in `computeClasses.ci.machineTypes` give CI nodes whose kubelet filesystem is a RAID 0 ext4 over the shape's Local SSDs (GKE 1.32.1-gke.1357000 or later). GKE mounts `/var/lib/kubelet`, `/var/lib/containerd` and `/var/log/pods` on it, so the cache moves there:

```yaml
ci:
  hostCacheDir: /var/lib/kubelet/abfs
  localSsd:
    enabled: true
    bootDiskGb: 200        # boot disk of the -lssd rules
computeClasses:
  ci:
    machineTypes: [c4d-standard-64-lssd, n4-standard-32]   # boot-disk types stay as fallback
```

The disk is fixed by the shape. `ci.cacheman.cacheDisk` and `ci.buildDisk` stay ephemeral-storage requests. The render fails when `cacheDisk` plus one `buildDisk` exceed the type's allocatable; for more builds per node, check the sum yourself:

| Type (standard or highmem) | Local SSDs | Allocatable GiB | Cache + 1 build (400Gi each) | Cache + 2 builds |
| --- | --- | --- | --- | --- |
| `c4d-*-32-lssd` | 2 | 588 | no | no |
| `c4d-*-48-lssd` | 4 | 1,227 | yes | yes |
| `c4d-*-64-lssd` | 6 | 1,891 | yes | yes |
| `c4d-*-96-lssd` | 8 | 2,522 | yes | yes |
| `c4d-*-192-lssd`, `-384-lssd` | 16, 32 | 5,044, 10,088 | yes | yes |

The render also fails for a Local SSD type without `ci.localSsd.enabled`, any Local SSD type outside this table, `enabled` without a C4D `-lssd` type, `ci.hostCacheDir` outside `/var/lib/kubelet/`, and `ci.capacityBuffer.enabled`.

A guest reboot keeps the cache. A new, upgraded, repaired or deleted node and a Spot preemption lose it; the node starts with an empty cache. GKE adds the node label `cloud.google.com/gke-ephemeral-storage-local-ssd=true`; `AbfsNodeDiskHigh` and the query above then read the Local SSD. ext4 there reserves 5 % of the blocks for root, which kubelet does not see, so it evicts at about 85 % of the total; with `ci.localSsd.enabled` the alert fires at 80 %. To turn it on in a running install, follow the [runbook](runbook.md#upgrades).

Check a new node:

```
kubectl get nodes -l cloud.google.com/compute-class=abfs-ci -L cloud.google.com/gke-ephemeral-storage-local-ssd,node.kubernetes.io/instance-type
kubectl describe node <node> | grep ephemeral-storage
```
