# ABFS on GKE / Runbook

Run all commands from `deploy/gke` (or the bundle root) on the admin workstation, with `kubectl` pointing at the cluster. Some need the ABFS source tree ([Bundle and source tree](#bundle-and-source-tree)). The examples use the KCC overlay `kcc/overlays/example` and the project `example-project`. Read the [prerequisites](prerequisites.md) first.

## Install

A new install uses [Terraform](terraform.md). The rest of this section is the install with Config Connector; `--wait`, the namespace and the bootstrap Job are the same in both.

Every install command and check is in [install](install.md). Install Config Connector by hand, at a pinned version, before the KCC apply. Run no cluster operation while the KCC objects and the chart are installed ([Wait for cluster operations](prerequisites.md#wait-for-cluster-operations)). The order:

1. Apply the KCC overlay.
2. Wait until every KCC object is Ready.
3. Install the chart with `helm install --timeout 30m`, without `--wait`.

Never pass `--wait` to `helm install` or `helm upgrade`: the pushers wait for the pool config, which the post-install bootstrap Job writes, so the command blocks until it times out.

The release namespace must be `abfs`: the KCC base binds Workload Identity to `abfs/abfs-server`. The bootstrap Job runs after every install, upgrade and rollback. It writes the pool and client configs, and seeds the patched `repo` tool on a new store ([Check the patched repo tool](install.md#check-the-patched-repo-tool)). Its log is in Cloud Logging after its node is gone ([install step 14](install.md#14-install-the-chart)).

## Backend modes

An install with Terraform has no overlay: Terraform owns the instances and the bucket, `init` the tables and the schema. A new overlay lists one of the first two. The third is for an install that has left `backend-new`:

- `backend-new`: Config Connector creates the Spanner instance and database with the schema, the Bigtable instance with one cluster, the tables `objects`, `maps`, `chunks`, `sha256` and `chunkmappings` with their Bigtable garbage collection policies, the bucket, and the server's roles. Use it only for resources that do not exist yet. It creates no resource of the ABFS garbage collector ([Garbage collection](#garbage-collection)).
- `backend-existing`: Config Connector creates no object for the backend and only grants the server's roles on the named resources. Never put an existing backend into `backend-new`: adopting a live Bigtable instance or table can delete clusters and column families.
- `backend-instances`: `backend-new` without the tables, their policies and the schema, which `abfs server gcp init` then owns. Reach it only through [Move the tables to init](#move-the-tables-to-init).

### What an existing backend must have

What `abfs server gcp init` creates:

| Resource | Content |
| --- | --- |
| Spanner database (`cas` by default) | sequence `ProjectIdSequence`; tables `Projects`, `Refs` (with index `RefsRefIndex`, unique index `ProjectsIndex` on `Projects`) |
| Bigtable table `objects` | families `meta`, `data` |
| Bigtable table `maps` | family `cf` |
| Bigtable table `chunks` | family `data` |
| Bigtable tables `sha256`, `chunkmappings` | families `blob`, `mapping`. `init` always creates them; they stay empty without `server.reapi.enabled` |
| Bigtable instance | one cluster, or an app profile with single-cluster routing (`backend.bigtableAppProfile`) |
| Cloud Storage bucket | in the region |

Every family keeps one version. With garbage collection on, the backend also has what `init --gc` adds ([Garbage collection](#garbage-collection)); run the check with `--gc` then.

### Conformance check

Run `init` from the admin workstation with your Application Default Credentials (`gcloud auth application-default login`), which need `roles/spanner.databaseAdmin`, `roles/bigtable.admin` and `roles/storage.objectViewer` on the resources. It fails in a pod with the Kubernetes service account `abfs-server`, which holds only the runtime roles.

Only the `abfs-server` image has the `server` command (`/usr/local/bin/abfs`). Run it with docker after `gcloud auth configure-docker europe-west4-docker.pkg.dev`. `P` comes from the install; set the four backend names from `settings.yaml`. These lines only define things:

```sh
: "${P:?set P to the project of the backend, as in the install}"
SPANNER=abfs                        # settings.yaml spannerInstance
DB=cas                              # settings.yaml spannerDatabase
BT=abfs-objects                     # settings.yaml bigtableInstance
BUCKET=example-project-abfs-blobs   # settings.yaml bucket
GC=                                 # GC=--gc when garbage collection is on
abfs_admin() {
  docker run --rm --user "$(id -u):$(id -g)" -e USER=admin -e HOME=/tmp --tmpfs /tmp \
    -e GOOGLE_APPLICATION_CREDENTIALS=/adc.json \
    -v "$HOME/.config/gcloud/application_default_credentials.json:/adc.json:ro" \
    --entrypoint /usr/local/bin/abfs "$SERVER_IMG" "$@"
}
backend_state() {
  gcloud spanner databases ddl describe $DB --instance $SPANNER --project $P || return 1
  for t in objects maps chunks ${GC:+abfsgc}; do
    gcloud bigtable instances tables describe $t --instance $BT --project $P \
      --format 'yaml(name, columnFamilies)' || return 1
  done
}
```

The check runs `init` and compares the schema before and after. `SERVER_IMG` is `<registry>/abfs-server@<digest from images.txt or values-images.yaml>`:

```sh
: "${SERVER_IMG:?set SERVER_IMG to the abfs-server image by digest, <registry>/abfs-server@sha256:...}"
backend_state >backend-before.txt
abfs_admin server gcp init $GC --project $P --instance $SPANNER --db $DB \
  --bt-instance $BT --bucket $BUCKET &&
  backend_state >backend-after.txt && diff backend-before.txt backend-after.txt && echo conformant
```

`init` prints `The GCP server resources are ready.` Without `conformant`, the backend did not conform or could not be read; find out why before the servers start. The check does not compare `sha256` and `chunkmappings`, which `init` creates when they are missing.

`abfs_admin` needs rootful Docker without user namespace remapping to read the 0600 ADC file. With rootless Docker, `userns-remap`, or SELinux in enforcing mode, define `abfs_admin` with a readable copy in a directory only you can reach (`z` relabels it for SELinux), and remove it with `rm -r "$adc"` after the check:

```sh
adc=$(mktemp -d)
install -m 0644 "$HOME/.config/gcloud/application_default_credentials.json" "$adc/adc.json"
abfs_admin() {
  docker run --rm --user "$(id -u):$(id -g)" -e USER=admin -e HOME=/tmp --tmpfs /tmp \
    -e GOOGLE_APPLICATION_CREDENTIALS=/adc.json \
    -v "$adc/adc.json:/adc.json:ro,z" \
    --entrypoint /usr/local/bin/abfs "$SERVER_IMG" "$@"
}
```

## Garbage collection

Off by default (`server.gc.enabled`, `gcCollector.enabled`). No backend mode creates its resources:

| Resource | Created by |
| --- | --- |
| Bigtable table `abfsgc` (families `e`, `t`) and the family `abfsgc` of `objects` | `components/gc` with `backend-new`, otherwise `init --gc` |
| Bigtable app profile `abfs-gc`: single-cluster routing, single-row transactions, priority low | `components/gc` with `backend-new`, `components/gc-app-profile` with `backend-instances`, Terraform with a new backend, `gcloud` with `backend-existing` or an existing backend in Terraform (below) |
| Spanner tables `AbfsGcState`, `AbfsGcLists`, `AbfsGcServers` | `init --gc`, in every mode |
| objects under `abfsgc/` in the bucket | the collector |
| `roles/storage.legacyBucketReader` of the server on the bucket | every backend component |

Never add these Spanner tables to the Config Connector `ddl` list.

### Turn it on

Steps of `doc/sysadmin/GCP_GC.md`, "Enable garbage collection":

1. With `backend-new`, list `components/gc` after `backend-new`, apply, and wait until every object is Ready before `init --gc`; otherwise Config Connector deletes the family `abfsgc` that `init` creates. With `backend-instances`, list `components/gc-app-profile` instead and apply. With Terraform there is nothing to do here for a new backend.
2. Run `init --gc` as in [Conformance check](#conformance-check), with `GC=--gc`; the first run finds a difference (with `backend-existing` the first describe of `abfsgc` fails). Rerun it; it must print `conformant`. With `server.init.enabled`, skip this step: the upgrade of step 3 runs `init --gc` first.
3. `helm upgrade` with `server.gc.enabled=true`. A server with `--gc` stops at startup and names a missing resource. The same upgrade turns keep-alive on for the clients (`GCP_GC.md` step 4): the chart writes `gc-keepalive: true` into the client config and into the local config of cacheman. Recycle each CI node's cacheman pod as in [Upgrades](#upgrades), since cacheman updates `OnDelete`. Check a node: `kubectl -n abfs-ci exec <cacheman pod> -- abfs -i ci config | grep '^gc-keepalive:'` prints `gc-keepalive: true`.
4. `abfs_admin server gcp gc backfill` with the backend flags of `init` and `--bt-app-profile abfs-gc` (`GCP_GC.md` step 3).
5. `helm upgrade` with `gcCollector.enabled=true` (mode `dry-run`).
6. When the dry run reports are clean, `gcCollector.mode=condemn`, for at least 7 daily cycles under real use.
7. Check the last condemn reports as `GCP_GC.md` step 8 lists.
8. `gcCollector.mode=delete` with `gcCollector.deleteTypes`, widened from the top of the graph down after clean cycles of each step in the three stages that `GCP_GC.md` "Delete type stages" lists by type name: the commit, build and other metadata types, then add the tree, eval and patch types, then `blob`.

With `backend-existing`, or `create = false` in `backend.tfvars`, create the app profile once; `<cluster>` is the cluster in `backend.zone`:

```sh
gcloud bigtable clusters list --instances <bt-instance> --project <project>
gcloud bigtable app-profiles create abfs-gc --instance <bt-instance> --project <project> \
  --route-to <cluster> --transactional-writes --priority PRIORITY_LOW \
  --description "ABFS GC collector"
```

### The collector

The CronJob `abfs-gc-collector` runs `abfs server gcp gc run --<gcCollector.mode>` daily at 02:00 UTC as the server's service account; condemn and delete pass `--min-replicas` = `server.replicas.min` - 1 ([values](configuration.md#gccollector)). Run a cycle now (never during a scheduled one: it fails and alerts until a clean cycle) and read its exit code:

```sh
kubectl -n abfs create job --from=cronjob/abfs-gc-collector gc-manual-1
kubectl -n abfs get pods -l job-name=gc-manual-1 \
  -o jsonpath='{.items[0].status.containerStatuses[0].state.terminated.exitCode}'
```

| Code | Cause | Check |
| --- | --- | --- |
| 0 | Clean | |
| 1 | Cycle failed: flags, app profile, backend, lease, `condemn.not_completed` | the error line |
| 2 | A flag the binary cannot parse: an unknown flag or a malformed value | the error line; a server image older than the chart |
| 3 | `condemn.refused` | backfill, servers, pins |
| 4 | `delete.refused`; the cycle condemned | server fleet, keep-alive, app profile |
| 5 | `delete.step.error`: a worker error stopped the delete step | `error`; the next cycle retries |
| 6 | `delete.chunks.skipped` with a due record, or `unflagged` | bucket reader grant, versioning, retention, `error_sample` |
| 7 | `delete.budget.out_of_time`: the chunk or delete step ran out of `--deadline`; the cycle condemned, and the next cycle continues | backlog, `gcCollector.deadlineSeconds` |
| 128+n | Signal n | `gcCollector.deadlineSeconds`, eviction |

Several causes give the lowest of 3 to 7. Each report is one log line (over 16 KiB it may split: then `kubectl -n abfs logs job/<job>`):

```sh
gcloud logging read 'resource.type="k8s_container" AND resource.labels.namespace_name="abfs" AND
  resource.labels.container_name="gc-collector" AND jsonPayload.phase:*' --project=<project> \
  --freshness=8d --format=json
```

With `alerts.enabled`, the `Rules` object `abfs-gc-collector` has `AbfsGcCycleNotClean` (the last cycle was not clean; label `result` names the cause) and `AbfsGcNoCleanCycle` (no clean cycle in 31 hours; also after the first enable). Check both in Metrics Explorer once.

Exit 4 with `live mounts run without the GC keep-alive` names up to three mounts as `details <hash> of <user>@<host>`; `<host>` is the build pod. A mount whose pod is gone ended without `abfs unmount` and counts as live until 14 days after it started. End it now with an unmount ref of the same name, from any cacheman pod. Do this only for a pod that is gone: the unmount ref also drops the commits the mount pins.

```sh
kubectl -n abfs-ci get pod <host>   # must be NotFound
TC=(kubectl -n abfs-ci exec -i <cacheman pod> -- abfs -i ci test-client)
"${TC[@]}" search-ref -p abfs-meta -r refs/abfs/mount/ </dev/null | grep <hash>
# prints: abfs-meta <hash> refs/abfs/mount/<name>
echo "<hash> refs/abfs/unmount/<name>" | "${TC[@]}" put-ref -p abfs-meta
```

With the [Google login](google-login.md), this works for a `<name>` such as `ci/<job>/...`. For one that starts with `user/`, someone with the role `admin` runs it on their own client, without `-i ci`.

For `gc undo` and `gc backfill`, `helm upgrade` with `gcCollector.suspend=true`, then wait for or delete the active Job. Undo reads the delete records (7 days), not backups. Run `gc undo` as the collector, under the server's service account: it writes Bigtable rows and the metadata of bucket objects, which the admin credentials of the [conformance check](#conformance-check) cannot. `<n>` and `<m>` are the first and last cycle to undo (`GCP_GC.md`, "Undo"):

```sh
kubectl -n abfs create job gc-undo-1 --from=cronjob/abfs-gc-collector --dry-run=client -o json \
  | jq --arg n <n> --arg m <m> '.spec.template.spec.containers[0].command |= (index("run") as $i
      | .[:$i] + ["undo", "--cycle=\($n)", "--through=\($m)"]
        + map(select(test("^--(project|instance|db|bt-instance|bucket|bt-app-profile)="))))' \
  | kubectl apply -f -
kubectl -n abfs logs -f job/gc-undo-1
```

The undo fails while anything was not restored; run it again as `gc-undo-2`.

### Upgrade and turn off

- On every upgrade, run `init --gc` of the new release before the servers; with `server.init.enabled` the Job `abfs-init` does it. With `backend-new`, apply a Bigtable change in `components/gc` or `backend-new` first; Config Connector deletes a table or family that `init` created alone.
- Turn off: `gcCollector.enabled=false`, then `server.gc.enabled=false`, which also writes `gc-keepalive: false`; then a new cacheman pod on each CI node. With `backend-new`, keep `components/gc` while its resources exist, or Config Connector deletes the family `objects:abfsgc` and the five objects fail on every reconcile.
- Turning it on again needs all garbage collector state removed first: `GCP_GC.md`, "Remove garbage collection".

## Move the tables to init

With `backend-new`, Config Connector owns the Bigtable tables and the Spanner schema, and you append each release's schema change to the `ddl` list by hand. This procedure hands both to `abfs server gcp init`, which the chart then runs as the Job `abfs-init` before every upgrade.

You do not need it. An install with `backend-new` can stay as it is; then leave `server.init.enabled` off. An install with `backend-existing` has no table objects: follow [Turn on init with backend-existing](#turn-on-init-with-backend-existing) instead of the steps.

The servers, the pushers and the builds run throughout. They reach Spanner, Bigtable and the bucket directly, not through Config Connector, and no step restarts them. From step 1 until step 6 is done:

- do not upgrade, do not run `init`, and do not turn on `server.init.enabled`: Config Connector deletes a column family that `init` adds to a table it still owns;
- stop every automation that applies the overlay (GitOps, a CI job), or it creates the deleted objects again.

You can stop after any step. To stop for longer before step 6, go back to the old overlay (the end of step 5) and start the automation again: Config Connector then owns the tables as before, and upgrades are fine. The role, the backups and the deletion protection can stay. Start again at step 1 later, with the `move-*` files deleted.

You need `roles/spanner.admin`, `roles/bigtable.admin` and `roles/storage.admin` on the project, for `gcloud` and for the Application Default Credentials, and the right to create a custom role for step 2. Do all steps in one shell and one directory. The shell must be bash: zsh does not split `$TABLES` into words. First run the first block of the [conformance check](#conformance-check), which defines the names and `abfs_admin`. Then:

```sh
OV=kcc/overlays/<name>
CL=abfs-objects-c1                  # settings.yaml bigtableCluster
# The tables that Config Connector owns. The file keeps the list for the steps
# after their objects are gone.
[ -s move-tables ] || kubectl -n abfs get bigtabletables \
  -o jsonpath='{range .items[*]}{.spec.resourceID}{"\n"}{end}' >move-tables
TABLES=$(sort move-tables); echo $TABLES
for t in chunks maps objects ${GC:+abfsgc}; do
  grep -qx "$t" move-tables || { echo "STOP: $t is not in the list" >&2; TABLES=; }
done
schema() {
  [ -n "$TABLES" ] || { echo "STOP: no list of tables" >&2; return 1; }
  gcloud spanner databases ddl describe $DB --instance $SPANNER --project $P || return 1
  for t in $TABLES; do
    gcloud bigtable instances tables describe $t --instance $BT --project $P \
      --format 'yaml(name, columnFamilies)' || return 1
  done
}
access() (   # the roles of a service account on the backend; fails when it cannot read them
  set -o pipefail
  roles=$({ gcloud spanner databases get-iam-policy $DB --instance $SPANNER --project $P --format json &&
      gcloud bigtable instances get-iam-policy $BT --project $P --format json &&
      gcloud storage buckets get-iam-policy gs://$BUCKET --format json; } |
    jq -r --arg m "serviceAccount:$1@$P.iam.gserviceaccount.com" \
      '.bindings[]? | select(any(.members[]; . == $m)) | .role' | sort) || exit 1
  [ -n "$roles" ] && echo "$roles"
)
same() {
  if schema >move-schema.now && access abfs-server >move-access.now &&
      diff move-schema.before move-schema.now && diff move-access.before move-access.now; then
    echo "schema, tables and access unchanged"
  else
    echo "STOP: changed, or not readable" >&2; return 1
  fi
}
```

The list holds at least `chunks`, `maps` and `objects`, `abfsgc` with garbage collection, and in some releases `chunkmappings` and `sha256`. If this block prints `STOP`, fix the cause, delete `move-tables` and run the block again. From step 6 to step 8, keep that file: the list cannot be read again.

### 1. Check the start

First [upgrade](#upgrades) to this release with the overlay unchanged, and let the upgrade end.

```sh
kubectl -n abfs wait --for=condition=Ready --all gcp --timeout=5m
helm get values abfs -n abfs --all -o json | jq .server.init.enabled
schema >move-schema.before && access abfs-server >move-access.before && cat move-access.before
```

Check: every object is Ready, the value is `false`, and the last command prints the server's four roles: `roles/bigtable.user`, `roles/spanner.databaseUser`, `roles/storage.legacyBucketReader`, `roles/storage.objectUser`. Nothing has changed yet.

### 2. Create the custom role

`init` gets a role of its own on the Bigtable instance. It can create tables and column families, but not delete a table or the instance. Its `bigtable.tables.update` also allows deleting a column family and turning deletion protection off; `init` does neither, but whoever can run pods as `abfs-init` could. Create the role by hand, once per project; Config Connector only grants it. With the right to manage roles, Config Connector would let everyone who can create objects in the namespace `abfs` widen any custom role of the project.

```sh
ROLE=abfsInit
gcloud iam roles create $ROLE --project $P --title "ABFS init" --stage GA --quiet \
  --permissions bigtable.tables.create,bigtable.tables.get,bigtable.tables.list,bigtable.tables.update
gcloud iam roles describe $ROLE --project $P --format 'yaml(name, deleted, includedPermissions)'
```

Check: the second command prints the role with exactly these four permissions, and no `deleted: true`.

- The role exists already: use it if `describe` shows the four permissions. If it shows others, the role belongs to something else; use another ID.
- `describe` shows `deleted: true`: `gcloud iam roles undelete $ROLE --project $P` brings the role back within 7 days of its deletion.
- `create` fails because a role with this ID was deleted earlier: the ID stays taken for up to 44 days; use another ID.

For another ID, set `ROLE` to it, repeat the two commands, and in step 5 also add this to `$OV/kustomization.yaml`, with your project and ID:

```yaml
patches:
  - target: {kind: IAMPolicyMember, name: abfs-init-bigtable-tables}
    patch: |-
      - op: replace
        path: /spec/role
        value: projects/<project>/roles/<id>
```

Go back: nothing to do. A role that nobody holds has no effect, and deleting it blocks its ID.

### 3. Back up and protect the tables

```sh
gcloud spanner backups create abfs-before-move --instance $SPANNER --database $DB \
  --retention-period 4w --project $P
for t in $TABLES; do
  gcloud bigtable backups create abfs-before-move-$t --instance $BT --cluster $CL --table $t \
    --retention-period 4w --project $P
  gcloud bigtable instances tables update $t --instance $BT --project $P --deletion-protection
done
```

Check: there is one Spanner backup and one backup for each table, all `READY`, and each table prints `True`:

```sh
gcloud spanner backups list --instance $SPANNER --project $P --filter 'name~abfs-before-move' \
  --format 'value(name.basename(), state)'
gcloud bigtable backups list --instance $BT --cluster $CL --project $P --filter 'name~abfs-before-move' \
  --format 'value(name.basename(), state)'
for t in $TABLES; do
  gcloud bigtable instances tables describe $t --instance $BT --project $P --format 'value(deletionProtection)'
done
```

With deletion protection, Bigtable itself refuses to delete the tables and their column families until someone turns it off. Keep it on after the move. The bucket needs no backup: no step touches it or its object.

Go back: run the `tables update` with `--no-deletion-protection`, and delete the backups. They also expire after four weeks.

### 4. Check that a delete keeps the data

Step 6 deletes the Kubernetes objects of the tables and the database. Config Connector then deletes the resource too, unless the object has the abandon policy. This prints the number of objects, then only the objects that lack it:

```sh
kept() (
  set -o pipefail
  out=$(kubectl -n abfs get bigtabletables,bigtablegcpolicies,spannerdatabases -o json | jq -r '
    "\(.items | length) objects", (.items[]
      | select(.metadata.annotations["cnrm.cloud.google.com/deletion-policy"] != "abandon"
          or (.kind == "BigtableGCPolicy" and .spec.deletionPolicy != "ABANDON"))
      | "DATA AT RISK: \(.kind)/\(.metadata.name)")') || { echo "STOP: not readable" >&2; exit 1; }
  echo "$out"
  [[ $out == *" objects" && $out != "0 objects" && $out != *RISK* ]]
)
kept
```

Check: it prints the number of objects, at least 8, and no `DATA AT RISK` or `STOP` line. For an object at risk, run `kubectl apply -k $OV` with the unchanged overlay, which sets the policy, then `kept` again. Do not go on while it names one.

### 5. Change the overlay, without applying it

Keep a copy of the overlay to go back to, then edit `components` in `$OV/kustomization.yaml`:

```sh
cp -r $OV $OV-before-move
```

| Remove | Add |
| --- | --- |
| `../../components/backend-new` | `../../components/backend-instances` |
| `../../components/gc`, if listed | `../../components/gc-app-profile`, after `backend-instances` |
| | `../../components/init-account` |

Do not use `backend-existing` instead. Its access objects have the same names and other references, and the spec of an `IAMPolicyMember` cannot change, so the servers would lose their roles on the way.

Check: the new overlay builds, still holds the database, and holds no table, no cleanup policy and no `ddl` list:

```sh
kubectl kustomize $OV >move-new.yaml && grep -x 'kind: SpannerDatabase' move-new.yaml &&
  ! grep -E '^kind: Bigtable(Table|GCPolicy)$|^  ddl:' move-new.yaml && echo "no tables, no schema"
```

It prints `kind: SpannerDatabase` and `no tables, no schema`. Without the first line, the overlay lists `backend-existing`.

If it was applied too early, nothing changes in Google Cloud: `kubectl apply` leaves the objects of the tables and policies in place, and `abfs-cas` loses its `ddl` list but stays Ready, because Config Connector sends nothing for a list that is no longer there. The tables still belong to Config Connector, so go on with step 6.

Go back: put the copy in place of the overlay.

### 6. Hand the tables over

Delete the objects of these three kinds from Kubernetes. The tables, the policies and the database stay. The first command lists what goes; every line must be an object of ABFS:

```sh
kubectl -n abfs get bigtabletables,bigtablegcpolicies,spannerdatabases
kept && kubectl -n abfs delete bigtablegcpolicies,bigtabletables,spannerdatabases --all --timeout=10m
```

Check, before anything else:

```sh
kubectl -n abfs get bigtabletables,bigtablegcpolicies,spannerdatabases
same
```

The first prints `No resources found`, the second `schema, tables and access unchanged`.

Now `abfs-server-spanner-database-user` may report `DependencyNotFound`, because the object it refers to is gone. The server keeps the role: Config Connector changes no access while it cannot resolve the reference. Leave this object alone.

Then apply the new overlay, which creates `abfs-cas` again, without a schema:

```sh
kubectl apply -k $OV
kubectl -n abfs wait --for=condition=Ready --all gcp --timeout=30m
```

Check:

```sh
kubectl -n abfs get bigtabletables,bigtablegcpolicies
kubectl -n abfs get spannerdatabase abfs-cas -o jsonpath='{.spec.ddl}{"\n"}'
same
access abfs-init
```

`No resources found`, an empty line, `schema, tables and access unchanged`, and three roles of `abfs-init`: `projects/<project>/roles/abfsInit`, `roles/spanner.databaseUser`, `roles/storage.objectViewer`.

- If a delete hangs, read the object's events with `kubectl -n abfs describe`. A table whose delete Bigtable refused lacks the abandon policy: set it with `kubectl -n abfs annotate --overwrite bigtabletable/<name> cnrm.cloud.google.com/deletion-policy=abandon`, and the delete ends without touching the table.
- If a table is gone, do not create it again and do not run `init`: `gcloud bigtable instances tables undelete <table> --instance $BT --project $P` brings it back within about 7 days. The backups restore only into a new table or database.
- If `abfs-init-bigtable-tables` is not Ready, the servers are not affected. The role it names is missing or deleted: repeat step 2. To name another role, delete this `IAMPolicyMember` before you apply the patch, because its spec cannot change.

Stop here: after the delete, and after the apply, the install can stay as it is for as long as you like. A release with a schema change then needs step 7 before its servers start. After the apply, point the automation at the changed overlay and start it again.

Go back: `kubectl -n abfs delete spannerdatabase/abfs-cas --ignore-not-found`, then `kubectl apply -k $OV-before-move`. Config Connector takes the tables and the database over as they are and does not send the `ddl` list again. Do this only while `same` finds no difference, never after `init` has added a column family: Config Connector deletes a family that its table object does not list.

### 7. Run init once by hand

Use the image of the running servers. `same` comes first: `init` must not run while a table is missing, because it would create an empty one in its place.

```sh
SERVER_IMG=$(kubectl -n abfs get deployment abfs-server \
  -o jsonpath='{.spec.template.spec.containers[?(@.name=="abfs-server")].image}')
same && abfs_admin server gcp init $GC --project $P --instance $SPANNER --db $DB \
  --bt-instance $BT --bucket $BUCKET
same
```

Check: the second `same` finds no difference either: `init` changed nothing on the tables that Config Connector had created. The lines of `init`:

| Line | Meaning |
| --- | --- |
| `Applied <n> schema statements to ...` | expected on every run; statements for what exists change nothing |
| `Created Bigtable table sha256` or `chunkmappings`, and `Created column family sha256:blob` or `chunkmappings:mapping` | expected when `move-tables` does not list them: `init` always creates both, and they stay empty unless the server uses them |
| `The GCP server resources are ready.` | expected, the last line |
| `Created projects/...` (a database) | stop: the database was not there. Check the names in `settings.yaml` and your variables |
| `Created Bigtable table` with any other name | stop: the table was not there, and the new one is empty. Check the instance name |
| `Created column family` or `Set the missing GC policy of column family` for a table in `move-tables` | stop: that table was not as Config Connector should have left it |

"Stop" means: do not go to step 8, and find the cause. `init` deletes no table and no family, so what was there before is still there. For a family that `init` added, there is no way back to `backend-new`.

### 8. Turn on the init Job

In your values file:

```yaml
server:
  init:
    enabled: true
    computeClass: abfs-server
```

The class matters: by default the Job runs on the system pool, whose node account cannot pull the ABFS images on an install with Config Connector ([node service account](prerequisites.md#node-service-account)). Then upgrade with the same chart and images:

```sh
helm upgrade abfs chart/abfs -n abfs -f <values.yaml> --timeout 30m
kubectl -n abfs get job abfs-init
kubectl -n abfs logs job/abfs-init
same
```

Check: the Job is `Complete`, its log ends with `The GCP server resources are ready.`, `same` finds no difference, and the full log has only the expected lines of step 7. If the Job fails, Helm stops before it changes the release, and the servers run on; the log names the missing role or resource.

Go back: `server.init.enabled: false` and the same `helm upgrade`. Then run step 7 with each new release before its servers start.

### Turn on init with backend-existing

Config Connector owns no tables here, so nothing has to move, and the `same` of the steps does not apply. The [conformance check](#conformance-check) must print `conformant` first. Then:

1. Create the custom role ([step 2](#2-create-the-custom-role)).
2. Add `../../components/init-account` to the overlay after `backend-existing`, and the patch of step 2 if the role has another ID. Apply it:

   ```sh
   kubectl apply -k kcc/overlays/<name>
   kubectl -n abfs wait --for=condition=Ready --all gcp --timeout=30m
   ```

3. Set the values of [step 8](#8-turn-on-the-init-job), `computeClass` included, and upgrade:

   ```sh
   helm upgrade abfs chart/abfs -n abfs -f <values.yaml> --timeout 30m
   kubectl -n abfs get job abfs-init
   kubectl -n abfs logs job/abfs-init
   ```

Check: the Job is `Complete`, its log ends with `The GCP server resources are ready.`, and the conformance check still prints `conformant`.

Go back: `server.init.enabled: false` and the same `helm upgrade`.

### After the move

- Upgrades: apply the KCC overlay, then `helm upgrade`. The Job brings the schema and the tables to the new release before the new servers start. Append nothing to the `ddl` list; it belongs to `backend-new`.
- Garbage collection: `gc-app-profile` takes the place of `gc` ([Turn it on](#turn-it-on)).
- Never list `backend-new` or `gc` in this overlay again.
- Delete `$OV-before-move` and the `move-*` files, and keep the changed overlay with your other configuration.
- Deletion protection blocks `gcloud bigtable instances delete` and the removal of garbage collection until you turn it off ([Teardown](#teardown)).

## Seed and steady phase

The pushers start in `pusher.phase: seed` by default: the class `abfs-pusher-seed` (32 vCPU and 240 GB at least, highmem shapes) and `pusher.seedResources` (200Gi by default). The seed of a full Android tree takes hours. Watch it:

```sh
kubectl -n abfs get pods -l app.kubernetes.io/component=pusher -o wide
kubectl -n abfs logs abfs-pusher-0 --tail 50
```

When every pusher has completed its initial push, set `pusher.phase: steady` in the values file. Not with `--set`: the next upgrade would go back to the seed nodes. Then upgrade with all your values files ([Upgrades](#upgrades)):

```sh
helm upgrade abfs chart/abfs -n abfs -f <values.yaml> --timeout 30m
```

The StatefulSet recreates each pusher, highest ordinal first, on a node of `abfs-pusher-steady` in its PVC's zone, with `pusher.steadyResources`. The chart creates the pusher VerticalPodAutoscaler in this phase only. The pusher container is `git-pusher-seed` in the seed phase and `git-pusher` in the steady phase; the VPA controls only `git-pusher`, so seed usage never sets the steady size ([Right-sizing](configuration.md#right-sizing)). The autoscaler deletes the empty seed nodes.

Go back to `phase: seed` before a re-shard, after a lost PVC, or before adding a large new branch.

### The pusher count is fixed

`pusher.count` is fixed after the seed.

- Never `kubectl scale` the StatefulSet. With fewer pods than the pool, the missing pushers' projects go unpolled without an error. More pods than the pool fail their config lookup.
- A change of `pusher.count` is a re-shard: pushers clone the moved projects again from Gerrit (hours), and the PVCs must hold the new share. Do it in the seed phase, with `helm upgrade`, never by hand.

With `alerts.enabled=true` and `alerts.clusterName` set to the cluster's name, Managed Service for Prometheus rules fire when pool projects have no running pusher, fewer pushers report than `pushers-count`, or a pusher container (`git-pusher` or `git-pusher-seed`) restarts.

### A pusher OOM kill

An OOM-killed pusher restarts with the same limit. `kubectl -n abfs describe pod abfs-pusher-<n>` shows `Last State: Terminated, Reason: OOMKilled`. In the seed phase, raise `pusher.seedResources`. In the steady phase the VPA raises its recommendation. With `pusher.vpa.mode: Initial`, delete the pod so the StatefulSet recreates it with the new limit:

```sh
kubectl -n abfs get pods -l app.kubernetes.io/component=pusher
kubectl -n abfs get vpa abfs-pusher -o jsonpath='{.status.recommendation.containerRecommendations[?(@.containerName=="git-pusher")].target.memory}{"\n"}'
kubectl -n abfs delete pod abfs-pusher-<n>
```

The pusher resumes from its PVC. With `pusher.vpa.mode: InPlaceOrRecreate` (Preview) the VPA applies it itself. A pusher still killed at `pusher.vpa.maxMemory` needs the seed phase.

### Backend replacement

`pushed-refs` on a pusher's PVC is valid only for its backend. When the backend is replaced (a new database, instance or bucket), wipe the pusher PVCs before the pushers run against it:

```sh
helm upgrade abfs chart/abfs -n abfs -f <values.yaml> --set pusher.enabled=false --timeout 30m
kubectl -n abfs delete pvc -l app.kubernetes.io/name=abfs,app.kubernetes.io/component=pusher
helm upgrade abfs chart/abfs -n abfs -f <values.yaml> --set pusher.phase=seed --timeout 30m
```

Recycle the CI nodes too, so every node cache starts empty ([Upgrades](#upgrades)).

## CI nodes

### Canary after every control plane upgrade

The `abfs-ci` class holds back upgrades of existing CI pools with `maintenanceExclusion: UNTIL_END_OF_SUPPORT`. A new CI pool comes up on the control plane's patch version, whose COS image can ship another casfs. The cluster's `no_minor_upgrades` exclusion holds minor versions back ([prerequisites](prerequisites.md#hold-minor-upgrades)). With `ci.casfs.provider: daemonset`, a newer Ubuntu kernel can fail the casfs build (6.14 and 6.19 fail).

After every control plane upgrade, run one build pod before CI resumes, and record the versions it ran on:

```sh
( helm template abfs chart/abfs -n abfs -f <values.yaml> \
    --set ci.exampleJob.enabled=true --set ci.exampleJob.image=<build image> \
    --show-only templates/ci-example-job.yaml | kubectl create -f - &&
  ( end=$(( $(date +%s) + 46800 ))
    until kubectl -n abfs-ci get job abfs-example-build \
        -o jsonpath='{.status.conditions[?(@.status=="True")].type}' |
        grep -q -e Complete -e Failed; do
      [ "$(date +%s)" -ge "$end" ] && { echo "the Job has not ended after 13 hours; it is kept" >&2; exit 1; }
      sleep 60
    done ) && {
    kubectl -n abfs-ci get job abfs-example-build
    kubectl -n abfs-ci logs job/abfs-example-build --all-containers &&
    kubectl -n abfs-ci delete job abfs-example-build
  } )
kubectl get nodes -l cloud.google.com/compute-class=abfs-ci \
  -o custom-columns=NAME:.metadata.name,VERSION:.status.nodeInfo.kubeletVersion,KERNEL:.status.nodeInfo.kernelVersion
```

Any CI build pod also serves as a canary: where the loader cannot load a matching module, it stays in CrashLoopBackOff, and build pods fail after `ci.waitForCasfsTimeout` (15 minutes). Watch the loaders:

```sh
kubectl -n abfs-ci get pods -l app.kubernetes.io/component=casfs-loader -o wide
```

For a freeze, a cluster maintenance exclusion of scope `no_upgrades` stops patch upgrades too, for at most 30 days.

### Cache reset

Each CI node has one cache at `/var/lib/abfs/base/ci/cache` on its boot disk (`/var/lib/kubelet/abfs/base/ci/cache` on Local SSD with `ci.localSsd`; use that path below). Reset it by removing the directory and restarting the node's cacheman pod, never by emptying it. A stopped cacheman makes every mount on the node fail, so stop builds on the node first. A cacheman that starts while builds hold the node's disk preempts them (PriorityClass `<release>-ci-node`).

A cacheman that finds the cache directory skips `abfs init`, so it must never start on a half-deleted cache. The reset pod renames the directory atomically, then deletes it (about a minute per 100 GB). Do not use `kubectl debug node/... -it`, which can return before the delete ends. Wait until the reset pod succeeds, then restart cacheman:

```sh
N=<node>
CLIENT_IMG=<abfs-client image>
kubectl cordon $N
# wait until no build pod runs on the node, then drain pending uploads
CACHEMAN_POD=$(kubectl -n abfs-ci get pod --field-selector spec.nodeName=$N -l app.kubernetes.io/component=cacheman -o jsonpath='{.items[0].metadata.name}')
# if wait fails: fix an unreachable server and repeat, or continue if cacheman is not running (drops pending uploads)
kubectl -n abfs-ci exec "$CACHEMAN_POD" -- abfs -i ci cacheman wait -t 600
kubectl -n abfs-ci create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: abfs-cache-reset
spec:
  nodeName: $N
  restartPolicy: Never
  automountServiceAccountToken: false
  tolerations: [{operator: Exists}]
  containers:
    - name: rm
      image: $CLIENT_IMG
      command: [sh, -c, 'rm -rf /ci/cache.reset && if [ -e /ci/cache ]; then mv -T /ci/cache /ci/cache.reset; fi && rm -rf /ci/cache.reset']
      volumeMounts: [{name: ci, mountPath: /ci}]
  volumes:
    - name: ci
      hostPath: {path: /var/lib/abfs/base/ci, type: Directory}
EOF
kubectl -n abfs-ci wait pod/abfs-cache-reset --for=jsonpath='{.status.phase}'=Succeeded --timeout=30m
kubectl -n abfs-ci delete pod abfs-cache-reset
kubectl -n abfs-ci delete pod --field-selector spec.nodeName=$N -l app.kubernetes.io/component=cacheman
kubectl uncordon $N
```

If the wait fails, uploads are still pending or cacheman is not running; the reset drops them. Fix the server and repeat, or continue with the reset if the pod does not run.

The pod runs as root (`privileged` level of `abfs-ci`). If the wait times out or the pod fails, read `kubectl -n abfs-ci logs abfs-cache-reset`, and do not restart cacheman until `/var/lib/abfs/base/ci/cache` is gone. A second run finishes an earlier delete. The new cacheman log shows `Initialization for instance 'ci' complete`. Deleting the node resets its cache too.

## Upgrades

First see what runs: `helm get values abfs -n abfs`. The full seed has not started when `pusher.enabled` is `false` or `pusher.pool.manifest.url` names `abfs-smoke-manifest`. Then pass `-f docs/examples/values-smoke.yaml` last in every command here, also for a change of one value: without it, an install whose values file has the pushers on starts the full seed.

With Terraform, copy `installs/<name>` into the directory of the new release. The plan must not delete or replace anything; read it before you apply:

```sh
make tf-plan INSTALL=<name>
make tf-apply INSTALL=<name> && make tf-values INSTALL=<name>
helm upgrade abfs chart/abfs -n abfs -f installs/<name>/values.yaml -f installs/<name>/values-infra.yaml \
  -f installs/<name>/values-images.yaml --timeout 30m
```

Write `values-images.yaml` again first, from the images of the new release ([Terraform](terraform.md#5-cluster-access-images-and-the-namespace)).

With Config Connector, apply the KCC overlay of the new release and wait until every object is Ready, so APIs and roles exist before new pods and nodes start. Then upgrade the chart, without `--wait`:

```sh
kubectl apply -k kcc/overlays/<name>
kubectl -n abfs wait --for=condition=Ready --all gcp --timeout=30m
helm upgrade abfs chart/abfs -n abfs -f <values.yaml> --timeout 30m
```

With `server.init.enabled`, the Job `abfs-init` runs `abfs server gcp init` of the new release before Helm changes anything else, and the upgrade stops when it fails. Without it, run `init` by hand first with `backend-existing` and `backend-instances` ([Conformance check](#conformance-check)), and with `backend-new` add the release's [schema changes](#spanner-schema-changes) to the overlay.

Pass your complete values file every time. `--reuse-values` fails when a release adds values, as `googleLogin` did; use `--reset-then-reuse-values` if you must.

The bootstrap Job rewrites the two configs when they changed. `helm rollback abfs <revision> -n abfs --timeout 30m`, without `--wait`, runs it too and writes the configs of that revision again.

- Server: a rolling update with one extra replica. Each pod drains for 120 s before SIGTERM (`server.preStopSleepSeconds`) and gets 240 s in all (`server.terminationGracePeriodSeconds`), which includes up to 105 s for the server's stop with `server.gc.enabled`.
- Pushers: a rolling update, one pod at a time; two releases run in the pool meanwhile. When the new release changes how pushers split the projects or read the pool config, stop the pool first: `helm upgrade` with `--set pusher.enabled=false`, then, if they were on before, the upgrade with the new images and `pusher.enabled` true. The PVCs stay.
- casfs loader: a rolling update. A loaded module stays loaded, and `casfs_max_mounts` is read-only after load, so a new casfs version (node image, or loader image with `daemonset`) or `ci.casfs.maxMounts` takes effect on new nodes only.
- CI node disk: a change of `ci.cacheman.cacheDisk` reaches new CI nodes only. A change of `computeClasses.ci.bootDiskGb` or `computeClasses.imageStreaming` reaches new CI node pools only, not new nodes of existing pools. To move at once, cordon the nodes of the old CI pools, wait until their builds end, and delete the pools.
- Local SSD on, in two steps ([Local SSD](ci-job.md#local-ssd)). A build pod whose path differs from its node's cacheman fails only after `ci.waitForCasfsTimeout`.
  1. Move the cache to `/var/lib/kubelet/abfs` on the boot-disk nodes, where `/var/lib/kubelet` is on the boot disk. Pause CI dispatch, `helm upgrade` with `ci.hostCacheDir: /var/lib/kubelet/abfs`, switch the CI job templates to that path, resume dispatch, and recycle the CI nodes as for cacheman below.
  2. `helm upgrade` with `ci.localSsd.enabled` and the `-lssd` types; the path stays. New CI nodes get Local SSD.

  Turning Local SSD off keeps the path.
- GKE node upgrades: surge upgrades for the server and pusher nodes, version upgrades held on existing CI pools, and node auto-repair at any time ([prerequisites](prerequisites.md#node-upgrades)). The CI system retries a build whose node is replaced.
- cacheman: `updateStrategy: OnDelete`, because a stopped cacheman makes every mount on its node refuse reads and writes. Recycle the CI nodes: cordon a node, wait until its builds end, drain pending uploads (`abfs -i ci cacheman wait -t 600`; if the wait fails because the server is unreachable, fix the server and repeat before deleting the pod, whereas if cacheman is stopped or crash-looping, delete the pod directly, noting that any un-uploaded outputs on the node are lost) and delete its cacheman pod as in [Cache reset](#cache-reset) (without the reset pod), or cordon the old nodes and let the autoscaler remove them. Each new cacheman pod copies its tool set to `<ci.hostCacheDir>/bin`.

The default of `computeClasses.ci.consolidationDelayMinutes` is now 60 minutes, up from 30: an empty CI node stays an hour, so builds that come within the hour find a warm node cache. Each node idles up to 30 minutes longer before it goes away. To keep 30, set it in your values file.

The memory request and limit of cacheman (`ci.cacheman.resources`) are now both 12Gi, up from 4Gi and 8Gi; a CI node gets them with its next cacheman pod (`OnDelete`, as above), so replace that pod only while no build runs on the node. The memory floor of new CI nodes (`computeClasses.ci.minMemoryGb`) is now 128, up from 120.

`computeClasses.*.families` and `computeClasses.ci.machineTypes` accept only the machine series n4, n4d, c4 and c4d. With any other series, `helm upgrade` fails before it changes anything and names the entry; replace it in your values file.

`ci.cacheman.evictThreshold` was removed; the threshold is now 90 % of `ci.cacheman.cacheDisk`, so remove it from your values files. With `alerts.enabled`, `alerts.clusterName` is required.

`computeClasses.server.zone` was removed; set `computeClasses.zones.primary` instead (empty means `backend.zone`). The CI class now creates nodes in the primary zone only, unless `computeClasses.zones.fallback` lists more zones; CI nodes in other zones stay until consolidation removes them.

Scale settings ([sizing](sizing.md)):

- `gateway.connections` reaches a CI node with its next cacheman pod (`OnDelete`, as above) and the pushers with their rolling update.
- `computeClasses.zones`, `.ci.families` and `.ci.machineTypes` change the class rules; GKE uses them for the next nodes it creates. Running nodes stay.
- `bigtableMinNodes`, `bigtableMaxNodes`, `bigtableCpuTarget` and `spannerProcessingUnits` (not with `backend-existing`): run `make check`, then `kubectl apply -k kcc/overlays/<name>`; Config Connector changes the instances in place. Request Bigtable node quota before a larger `bigtableMaxNodes`.

### Spanner schema changes

With `backend-existing` and `backend-instances`, `abfs server gcp init` of the new release makes the schema changes, and nothing in this section applies. With `backend-new`, Config Connector makes them.

The `ddl` list of `kcc/components/backend-new/spanner-database-ddl.yaml` is append-only: Config Connector refuses a changed entry, and the `SpannerDatabase` reports an update error until it is restored. Never edit or remove an entry. Append a schema change by hand at the end, as a new `ALTER` or `CREATE ... IF NOT EXISTS` entry in the same `- |-` form. Check the list before applying:

```sh
make ddl-check
```

The file's `# ddl-base:` line holds the sha256 and count of the first release's entries. The release check compares the list with the GCP server schema of the ABFS commit that first created the database: `make ddl-check DDL_REPO=<abfs repo> DDL_SOURCE=<commit>`.

The check guards only the base; in review, a new migration may only add lines at the end. `scripts/gen-ddl.sh` writes the list once from `casdb/schema.sql`, for the release that first creates the database; never run it over the file again. With garbage collection on, `init --gc` of the new release adds the garbage collector's changes in every mode ([Garbage collection](#garbage-collection)).

## Config Connector upgrade and rollback

Upgrade with the operator file of the newer bundle. Keep each bundle; uninstalling a version needs its files.

```sh
V=<new version>
gcloud storage cp gs://configconnector-operator/$V/release-bundle.tar.gz release-bundle-$V.tar.gz
mkdir kcc-$V && tar -C kcc-$V -zxf release-bundle-$V.tar.gz
kubectl apply -f kcc-$V/operator-system/configconnector-operator.yaml
kubectl get ns cnrm-system -o jsonpath='{.metadata.annotations.cnrm\.cloud\.google\.com/version}{"\n"}'
kubectl wait -n cnrm-system --for=condition=Ready pod --timeout=10m \
  -l cnrm.cloud.google.com/component=cnrm-controller-manager,cnrm.cloud.google.com/scoped-namespace=abfs
kubectl -n abfs wait --for=condition=Ready --all gcp --timeout=30m
```

A full downgrade of the operator and its CRDs means uninstall, install, and apply the objects again. In namespaced mode (from 1.123.1), roll back the controller of a namespace with `spec.version` of its `ConfigConnectorContext`. With the CRD of 1.160.0 this goes back one minor version at most, to the latest patch of that minor:

```sh
kubectl -n abfs patch configconnectorcontext configconnectorcontext.core.cnrm.cloud.google.com \
  --type merge -p '{"spec":{"version":"<previous version>"}}'
```

A later `kubectl apply -k` keeps the patched value. Remove it with `-p '{"spec":{"version":null}}'` to run the operator's version again.

Never delete the `ConfigConnectorContext` while KCC objects exist in the namespace. Delete the objects first, as in [Teardown](#teardown).

## Teardown

With Terraform, do step 1, then follow [Remove a throwaway install](terraform.md#remove-a-throwaway-install); it also removes the data. The other steps here are for Config Connector.

1. Uninstall the release, and wait until the ABFS nodes are gone (about 5 minutes):

   ```sh
   helm uninstall abfs -n abfs --timeout 30m
   ( end=$(( $(date +%s) + 1800 ))
     until nodes=$(kubectl get nodes -l cloud.google.com/compute-class -o name) && [ -z "$nodes" ]; do
       [ "$(date +%s)" -ge "$end" ] && { echo "ABFS nodes are left after 30 minutes: $nodes" >&2; exit 1; }
       sleep 30
     done )
   ```

   This removes the Gateway, its load balancer and the ComputeClasses. The reserved Gateway address, the pusher PVCs and the namespace `abfs-ci` stay.

2. Delete the KCC objects first, then the rest of the overlay (the namespace and its `ConfigConnectorContext`). Config Connector must still run while it deletes its objects, so never delete the `ConfigConnectorContext` first:

   ```sh
   kubectl -n abfs delete gcp --all --wait --timeout 30m
   kubectl delete -k kcc/overlays/<name> --ignore-not-found
   ```

   The namespace `abfs` then stays `Terminating` for about a minute.

   Every data resource and the Gateway address carry `cnrm.cloud.google.com/deletion-policy: abandon`: the Spanner instance and database, the Bigtable instance, tables, policies and the collector's app profile, the bucket, the proxy-only subnet, the Gateway address and the enabled APIs stay, with their data. [Remove the rest of the install](#remove-the-rest-of-the-install) removes the proxy-only subnet. The namespace delete also deletes the pusher PVCs and their disks. The two IAM service accounts (one more with `init-account`, four more with `google-login`) and every IAM grant are deleted; workloads that still run with them lose their roles at once. The custom role `abfsInit`, created by hand for `init-account`, stays.

3. Delete the CI namespace:

   ```sh
   kubectl delete namespace abfs-ci
   ```

4. To remove the data, delete the abandoned resources with gcloud. A Spanner instance cannot be deleted while it has backups (new instances get automated daily backups), so delete them first. After [Move the tables to init](#move-the-tables-to-init), delete that procedure's Bigtable backups and turn off the deletion protection of the tables too, or the instance delete fails:

   ```sh
   for t in $(gcloud bigtable instances tables list --instances abfs-objects --project example-project \
       --format 'value(name.basename())'); do
     gcloud bigtable instances tables update $t --instance abfs-objects --project example-project --no-deletion-protection
   done
   gcloud bigtable backups list --instance abfs-objects --project example-project --format 'value(name.basename())' |
     xargs -r -n 1 gcloud bigtable backups delete --instance abfs-objects --cluster abfs-objects-c1 \
       --project example-project --quiet
   gcloud spanner backups list --instance abfs --project example-project --format 'value(name.basename())' |
     xargs -r -n 1 gcloud spanner backups delete --instance abfs --project example-project --quiet
   gcloud spanner instances delete abfs --project example-project --quiet
   gcloud bigtable instances delete abfs-objects --project example-project --quiet
   gcloud storage rm --recursive gs://example-project-abfs-blobs
   gcloud compute addresses delete abfs-gateway --region europe-west4 --project example-project --quiet
   ```

5. With the [Google login](google-login.md), after step 1, delete the certificate and its DNS authorization, then their DNS records:

   ```sh
   gcloud certificate-manager certificates delete abfs --location europe-west4 --project example-project --quiet
   gcloud certificate-manager dns-authorizations delete abfs --location europe-west4 --project example-project --quiet
   ```

### Remove the rest of the install

To remove everything the install created, continue after steps 1 to 3 above, and step 4 if the data goes too, in this order. Steps 1 to 3 must have ended first: Config Connector removes the service accounts and IAM grants of the overlay only while it runs, and a cluster deleted before `kubectl -n abfs delete gcp --all` ended leaves them in the project. The commands use the example names of [install](install.md#before-you-start); use your own. In a Shared VPC, the proxy-only subnet and the network resources of steps 5 to 7 below are in the host project of the network: run those commands with `--project` set to it. The Gateway address is in the service project.

Delete only what the install created. The private zones, the Private Service Connect endpoint and the Cloud NAT gateway act on the whole network, and other workloads may use them by now. When [install step 4.0](install.md#40-check-what-the-network-has) found a zone, an endpoint, a gateway or a proxy-only subnet and the install reused it, it was there before ABFS: leave it, and ask the network owner before you delete anything in a network that others use.

1. Delete the cluster. It takes about 5 minutes and removes the node pools with their disks, the Config Connector operator and the maintenance exclusions:

   ```sh
   gcloud container clusters delete abfs --project example-project --region europe-west4 --quiet
   ```

   To keep the cluster, uninstall the Config Connector operator instead, with the files of the bundle that [install step 9](install.md#9-install-config-connector) applied:

   ```sh
   kubectl delete ConfigConnector configconnector.core.cnrm.cloud.google.com --wait=true
   kubectl delete -f kcc-<version>/operator-system/configconnector-operator.yaml --wait=true
   ```

2. Delete the Artifact Registry repository with its images:

   ```sh
   gcloud artifacts repositories delete abfs --location europe-west4 --project example-project --quiet
   ```

3. Delete the proxy-only subnet, only if the overlay listed `network/proxy-subnet`, and the Gateway address, if the data removal above left it. The subnet serves every internal Application Load Balancer of the network in the region; delete it only when no other load balancer uses it:

   ```sh
   gcloud compute networks subnets delete abfs-proxy-only --region europe-west4 --project example-project --quiet
   gcloud compute addresses delete abfs-gateway --region europe-west4 --project example-project --quiet
   ```

4. Remove the project roles of the two service accounts that the install created by hand, then delete the accounts. Remove the roles first: the bindings of a deleted account stay in the project policy, with a `deleted:` prefix, for up to 60 days. The Workload Identity binding of `kcc-abfs` and the admin's `roles/iam.serviceAccountUser` on `abfs-system-nodes` are bindings on the accounts and go with them:

   ```sh
   for r in roles/serviceusage.serviceUsageAdmin roles/iam.serviceAccountAdmin \
       roles/resourcemanager.projectIamAdmin roles/compute.networkAdmin \
       roles/spanner.admin roles/bigtable.admin roles/storage.admin \
       roles/monitoring.metricWriter; do
     gcloud projects remove-iam-policy-binding example-project \
       --member serviceAccount:kcc-abfs@example-project.iam.gserviceaccount.com --role $r
   done
   for r in roles/container.defaultNodeServiceAccount roles/serviceusage.serviceUsageConsumer; do
     gcloud projects remove-iam-policy-binding example-project \
       --member serviceAccount:abfs-system-nodes@example-project.iam.gserviceaccount.com --role $r
   done
   gcloud iam service-accounts delete kcc-abfs@example-project.iam.gserviceaccount.com --project example-project --quiet
   gcloud iam service-accounts delete abfs-system-nodes@example-project.iam.gserviceaccount.com --project example-project --quiet
   ```

   With `init-account`, `gcloud iam roles delete abfsInit --project example-project` deletes the custom role that you created for it. Its ID then stays taken for up to 44 days, and only `gcloud iam roles undelete` within 7 days brings it back, so keep the role if you plan to install again in this project.

   In a Shared VPC, first remove the grants of `kcc-abfs` in the host project: `roles/compute.networkUser` on the subnet with `gcloud compute networks subnets remove-iam-policy-binding`, and `roles/compute.networkAdmin` on the host project with `gcloud projects remove-iam-policy-binding`, each with the arguments of the grant in install step 9. A CI test account of [Check CI access to the control plane](install.md#check-ci-access-to-the-control-plane) is yours to remove as well.

5. Delete the private zones of install step 4.2, first their records, since a zone with records other than SOA and NS cannot be deleted; then the endpoint and its address. The endpoint deletes its own `p.googleapis.com` zone. Leave out every zone and the endpoint that 4.0 found and the install reused, and add `gke.goog` to the list if you created that zone:

   ```sh
   for z in googleapis.com pkg.dev gcr.io; do
     n=psc-${z//./-}
     gcloud dns record-sets delete "*.$z." --project example-project --zone $n --type CNAME
     gcloud dns record-sets delete $z. --project example-project --zone $n --type A
     gcloud dns managed-zones delete $n --project example-project --quiet
   done
   gcloud compute forwarding-rules delete abfsapis --project example-project --global --quiet
   gcloud compute addresses delete abfs-apis-psc --project example-project --global --quiet
   ```

   The zones go first: once they are gone, the network resolves the Google API names to their public addresses again, and no VM of the network sends API calls to an endpoint that no longer exists.

6. Delete the Cloud NAT gateway and its router of install step 4.1, unless 4.0 found a gateway and the install reused it:

   ```sh
   gcloud compute routers nats delete abfs-nat --router abfs-nat-router --region europe-west4 \
     --project example-project --quiet
   gcloud compute routers delete abfs-nat-router --region europe-west4 --project example-project --quiet
   ```

   Install step 4.1 also turned on Private Google Access on the subnet. Leave it on if other VMs of the subnet use it; otherwise turn it off with `gcloud compute networks subnets update example-subnet --region europe-west4 --project example-project --no-enable-private-ip-google-access`.

7. The install does not create the network and the subnet. If they were created for this deployment alone and nothing else uses them, delete the firewall rules of the network, then the subnet, then the network:

   ```sh
   gcloud compute firewall-rules list --project example-project \
     --filter 'network~/networks/example-network$' --format 'value(name)'
   gcloud compute networks subnets delete example-subnet --region europe-west4 --project example-project --quiet
   gcloud compute networks delete example-network --project example-project --quiet
   ```

   Delete each rule that the first command lists with `gcloud compute firewall-rules delete <rule> --project example-project`. The Gateway controller removes its own rule with the Gateway when the release is uninstalled.

Check:

```sh
gcloud container clusters list --project example-project
gcloud artifacts repositories list --project example-project --location europe-west4
gcloud iam service-accounts list --project example-project \
  --filter 'email~^(abfs-server|abfs-init|abfs-nodes|abfs-cacheman|abfs-build|abfs-pusher|abfs-bootstrap|abfs-system-nodes|kcc-abfs)@'
gcloud projects get-iam-policy example-project --flatten 'bindings[].members' \
  --filter 'bindings.members~"(abfs-server|abfs-init|abfs-nodes|abfs-cacheman|abfs-build|abfs-pusher|abfs-bootstrap|abfs-system-nodes|kcc-abfs)@"' \
  --format 'value(bindings.role, bindings.members)'
gcloud compute addresses list --project example-project --filter 'name=(abfs-gateway abfs-apis-psc)'
gcloud compute networks subnets list --project example-project --filter 'name=abfs-proxy-only'
gcloud compute forwarding-rules list --project example-project --global --filter 'name=abfsapis'
gcloud dns managed-zones list --project example-project --format 'table(name, dnsName)'
gcloud compute routers list --project example-project --regions europe-west4 --filter 'name=abfs-nat-router'
```

In a Shared VPC, run the lists of addresses, subnets, forwarding rules, zones and routers with the host project as well. None of the commands lists the cluster, the repository, a service account, IAM binding, address, subnet, endpoint or router of this deployment, and the zone list holds none of the `psc-*` zones and no `p.googleapis.com.` of the network. An empty list can come with a `WARNING: The following filter keys were not present in any resource` line, as in install step 4.0. The project roles of `abfs-server` and `abfs-nodes`, which Config Connector removed with the KCC objects, are gone as well.

## Bundle and source tree

The release bundle holds this folder's `AGENTS.md`, `README.md`, `Makefile`, `.gitignore`, `chart/`, `docs/`, `kcc/`, `manifests/`, `scripts/`, `terraform/` and `installs/example/`, the four images as OCI archives, `images.txt`, `source/` and `SHA256SUMS`. `source/` holds the ABFS and abfs-casfs trees of the images. The `abfs-client` image has the source of its static `ps` and `fuser` in `/usr/share/abfs/source`. Check the bundle with `sha256sum -c SHA256SUMS` in its root.

From the bundle root, these run as in `deploy/gke`:

- every `kubectl` and `helm` command of this runbook, and `scripts/load-images.sh`;
- `make check` (lint, template, upgrade, kustomize, examples, agents, and `ddl-check` against the hash in the ddl file) and `scripts/check-ddl.sh` without a schema source.

These need a clone of the ABFS repository at the deployed commit:

- `scripts/build-images.sh` and `make images`: run the copy in `deploy/gke` of the clone (Dockerfiles in `images/`, plus the abfs-casfs repository); `-C` only names another ABFS repository. With a bundle, load the archives of `images/` with `scripts/load-images.sh` instead ([install step 11](install.md#11-upload-the-images)), or build from `source/` as below;
- `scripts/bundle.sh` and `make bundle` (the bundle's copy runs with `-C <clone>`);
- `scripts/gen-ddl.sh`, `make ddl`, and `make ddl-check` with `DDL_SOURCE`.

From a clone, build and push the four images (`<commit>` is the ABFS commit to deploy):

```sh
scripts/build-images.sh --casfs <abfs-casfs repo> --push \
  europe-west4-docker.pkg.dev/example-project/abfs <commit>
```

Set the four `image.<name>.digest` values of the chart to the registry digests in the printed `images.txt`; `load-images.sh` is not needed then. Without `--push` the script prints local image IDs, which are not registry digests.

The scripts take the version from a git tag, and the trees in `source/` have no git history. To build from them, make each tree a repository and tag the ABFS one with the bundle's version:

```sh
V=<version>                       # the bundle's name without abfs-gke-
tar -xzf source/abfs-$V.tar.gz && tar -xzf source/abfs-casfs-*.tar.gz
C=$(ls -d abfs-casfs-*/)
for d in abfs-$V "$C"; do
  git -C "$d" init -q && git -C "$d" add -A &&
    git -C "$d" -c user.name=build -c user.email=build@localhost commit -qm source
done
git -C abfs-$V -c user.name=build -c user.email=build@localhost tag -a -m "abfs $V" v$V
abfs-$V/deploy/gke/scripts/build-images.sh --casfs "$C" --casfs-commit HEAD --push \
  europe-west4-docker.pkg.dev/example-project/abfs HEAD
```

## Security

The OSS server has no authentication and no TLS by default: any host reaching the Gateway address can read and write the whole store. The network is the only boundary:

- The Gateway address is internal and regional, and `gateway.allowGlobalAccess` is false.
- The NetworkPolicy lets only the proxy-only subnet, the health check range, the bootstrap Job and the Helm test pod reach the server pods. It needs Dataplane V2.
- Keep the VPC's firewall rules and routes so only the CI nodes and admin hosts reach the address.
- With a domain of your own, `googleLogin` adds TLS and a login with roles: [Google login](google-login.md).

- Of the pods, only the server holds Google roles while it serves: `roles/spanner.databaseUser`, `roles/bigtable.user`, and `roles/storage.objectUser` and `roles/storage.legacyBucketReader` on the bucket. `init` runs with the admin's own credentials, or with `server.init.enabled` as the account `abfs-init`: `roles/spanner.databaseUser`, `roles/storage.objectViewer`, and the custom role `abfsInit`, which can create Bigtable tables but not delete one. Its `bigtable.tables.update` also allows deleting a column family with its data and turning deletion protection off, so treat the Kubernetes service account `abfs-init` as an admin of the tables.
- The Gerrit credentials live in one Secret, mounted only into the pushers.
- In `abfs-ci`, the casfs loader (host root, and the host network with `ci.casfs.provider: daemonset` only) and the build pods run privileged; cacheman runs unprivileged, with a root init container for its directories. The server, the pushers and the bootstrap Job run without privileges in `abfs`; the pushers run as root, which the `baseline` level allows.
- All builds on a CI node read the same cache, and the kernel trusts cached content by name. The chart has one CI class, so builds that must not trust each other need a deployment of their own.
- The server's HTTP debug port listens on 127.0.0.1 only, and the pushers' `/info` port is not behind the Gateway.
