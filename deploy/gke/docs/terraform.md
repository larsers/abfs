# ABFS on GKE / Install with Terraform

For a new install. Terraform creates everything in Google Cloud. It takes the place of steps 4 to 10 and 12 of the [install](install.md), which uses `gcloud` and Config Connector. A Config Connector install stays as it is ([runbook](runbook.md#move-the-tables-to-init)).

Two Terraform roots, so that no plan for the cluster touches the data:

| Root | Creates |
| --- | --- |
| `terraform/platform` | APIs, network, Cloud NAT, the Private Service Connect endpoint, cluster, service accounts, image repository, the Gateway address |
| `terraform/backend` | the Spanner instance with an empty database, the Bigtable instance, the bucket, the access of the ABFS accounts |

The Job `abfs-init` of the chart creates the Spanner schema and the Bigtable tables.

## 1. Before you start

- [Tools](install.md#1-tools-on-the-admin-workstation) of the install, and Terraform 1.9 or later.
- Sign in: `gcloud auth login` and `gcloud auth application-default login`.
- A project owner, or the roles of [install step 2](install.md#2-access-and-project-apis) with `roles/iam.roleAdmin`, `roles/spanner.admin`, `roles/bigtable.admin` and `roles/storage.admin`. When you are not an owner, set `node_account_user`.

Names are fixed, so a project holds one install. Run every command from the release bundle root, or `deploy/gke` of the ABFS repository.

## 2. Choose the values

The steps here and on the install page use these variables; set them again in a new shell:

```sh
NAME=prod                        # your install: lower-case letters, digits, hyphens
P=example-project; REGION=europe-west4; ZONE=europe-west4-b    # as in common.tfvars
STATE=example-project-tfstate    # as in state.hcl
CLUSTER=abfs                     # cluster_name
REG=$REGION-docker.pkg.dev/$P/abfs
# For a new network. Else as in platform.tfvars; NET_P is the project of the network.
NET_P=$P; NET=abfs; PSC_IP=192.168.255.254
```

```sh
mkdir installs/$NAME && cp installs/example/* installs/$NAME/    # stops when the install exists
```

| File in `installs/<name>/` | Set |
| --- | --- |
| `common.tfvars` | project, region, zone |
| `platform.tfvars` | nothing for a new network; for an existing one its names and ranges |
| `backend.tfvars` | nothing for a new backend; for an existing one its names |
| `state.hcl` | the bucket of the Terraform state |
| `values.yaml` | release or Gerrit, fallback zones |

Git ignores your directory; keep it with your other configuration. Plan files and the state can hold secrets; do not share them. Do not rename the directory: its name is part of the state's path, and a renamed install plans everything again.

On an existing network:

- Ask its owner for the ranges. A wrong endpoint address silently takes the traffic of another host, also on premises.
- Agree on a quiet time. The new DNS zones apply to the whole network at once: for seconds, until their records exist, Google API names do not resolve there, and resolvers can keep that answer for minutes.
- Run Terraform from outside that network: it needs these names itself.

## 3. The state bucket, the first APIs and the quota

Terraform needs the bucket and the first two APIs before it can run. The quota check reads the other two:

```sh
gcloud services enable serviceusage.googleapis.com cloudresourcemanager.googleapis.com \
  compute.googleapis.com bigtableadmin.googleapis.com --project $P
gcloud storage buckets create gs://$STATE --project $P --location $REGION \
  --uniform-bucket-level-access --public-access-prevention
gcloud storage buckets update gs://$STATE --versioning
```

Then the [quota check](install.md#check-the-quota), and see that the GKE version of the release is still offered; Rapid drops versions within weeks. If it is not listed, set `gke_version` in `platform.tfvars` as [install step 3](install.md#3-gke-version-for-the-ci-nodes) says:

```sh
gcloud container get-server-config --location $REGION --project $P --flatten channels \
  --filter channels.channel=RAPID --format 'value(channels.validVersions)' | tr ';' '\n' |
  grep -x "$(sed -n '/"gke_version"/,/default/s/.*default *= "\(.*\)"/\1/p' terraform/platform/variables.tf)"
```

## 4. Plan and apply

```sh
make tf-plan INSTALL=$NAME
```

Read both plans: resources and roles. They show no prices: estimate the cost per hour from the pricing pages. By default run 3 system nodes, one Bigtable node and 100 Spanner processing units after this step, and after the chart 3 servers on 16-vCPU nodes and the pushers. A new install only creates; stop at anything else. Then:

```sh
make tf-apply INSTALL=$NAME      # applies exactly these plans
make tf-values INSTALL=$NAME     # writes installs/<name>/values-infra.yaml
```

When a plan deletes or replaces something, `tf-apply` lists it and applies nothing. If you want exactly that, add `ALLOW_DELETE=1`.

Check: `make tf-plan INSTALL=$NAME` again reports no changes for both roots.

| If it fails | Do |
| --- | --- |
| `does not exist` for a service account, or an API that is not enabled yet | wait a minute, then `tf-plan` and `tf-apply` again |
| The cluster ends in status `ERROR` | delete it with `gcloud` as in [install step 6](install.md#6-create-the-cluster), then `tf-plan` and `tf-apply` again |
| The node pool `system` ends in status `ERROR` | `gcloud container node-pools delete system --cluster $CLUSTER --project $P --region $REGION`, then `tf-plan` and `tf-apply` again |
| An organization policy forbids custom roles | set `init_bigtable_role` in `backend.tfvars` to a role that can create tables |

## 5. Cluster access, images and the namespace

```sh
gcloud container clusters get-credentials $CLUSTER --project $P --region $REGION --dns-endpoint
gcloud container clusters describe $CLUSTER --project $P --region $REGION --format 'value(locations)' | grep -w $ZONE
gcloud auth configure-docker $REGION-docker.pkg.dev
scripts/load-images.sh $REG >installs/$NAME/values-images.yaml    # from a bundle
kubectl apply -f manifests/namespace.yaml
kubectl -n abfs create secret generic gerrit-credentials --from-file=.netrc=<path to netrc>
```

The second command must print the cluster's zones. If it prints nothing, set `node_locations` in `platform.tfvars` with `$ZONE` in it, then plan and apply. For anonymous reads, create the Secret from an empty file. A source tree has no images: build and push them ([Bundle and source tree](runbook.md#bundle-and-source-tree)) and write the digests to `values-images.yaml` by hand.

For a farm of several hundred CI nodes, cap the kube-dns replicas now ([DNS at scale](prerequisites.md#dns-at-scale)).

## 6. Install the chart

Go on with [install step 14](install.md#14-install-the-chart), the tests and the seed. Wherever it passes `-f values.yaml -f values-images.yaml`, pass these three in this order:

```sh
VALUES="-f installs/$NAME/values.yaml -f installs/$NAME/values-infra.yaml -f installs/$NAME/values-images.yaml"
```

In zsh write `${=VALUES}`. Keep `docs/examples/values-smoke.yaml` last until you [seed your manifest](install.md#seed-your-manifest). The full seed starts only with `pusher.enabled: true` in `values.yaml`.

If the Job `abfs-init` fails, Helm stops before the servers start. Its log names the cause: `kubectl -n abfs logs job/abfs-init`.

## Later changes

Change a file in `installs/<name>/`, `tf-plan`, read, `tf-apply`, and `tf-values` when a name or address changed. Fixed after creation: network, Pod range, `zone` and `bigtable_cluster`. `gke_version` applies only at creation; GKE upgrades the cluster.

## Remove a throwaway install

1. Uninstall the chart as in [Teardown](runbook.md#teardown) step 1.
2. Delete the namespaces with the pusher disks. A disk that outlives the cluster stays billed:

   ```sh
   kubectl delete namespace abfs abfs-ci --ignore-not-found
   ( end=$(( $(date +%s) + 600 ))
     until pv=$(kubectl get pv -o name) && [ -z "$pv" ]; do
       [ "$(date +%s)" -ge "$end" ] && { echo "volumes are left after 10 minutes: $pv" >&2; exit 1; }
       sleep 10
     done )
   ```

3. Set `deletion_protection = false` in `common.tfvars`, plan and apply.
4. Delete the Spanner backups (the `gcloud spanner backups` command of Teardown step 4) and the objects of the bucket.
5. Destroy both roots. Read the lists before you confirm:

   ```sh
   for r in backend platform; do
     TF_DATA_DIR=$PWD/installs/$NAME/.terraform/$r terraform -chdir=terraform/$r destroy \
       -var-file=$PWD/installs/$NAME/common.tfvars -var-file=$PWD/installs/$NAME/$r.tfvars || break
   done
   ```

Never run a destroy to try out the protection: it refuses only after the access of the accounts is gone.
