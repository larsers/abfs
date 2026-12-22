# Install ABFS on GKE

For agents and people. Read this, then only the page for your step.

Run every command from this directory.

**The result:** a GKE cluster where a build pod mounts a full AOSP tree from ABFS.

## Start

1. **ABFS already runs?** Go to `docs/runbook.md`, "Upgrades", not to the steps below.
2. **An install was started before?** Ask the user for its directory `installs/<name>/`. Do not start a second install. Go on at the first step below whose check fails. `make tf-plan` shows what Google Cloud lacks, `helm get values abfs -n abfs` what the chart runs with.
3. **New install?** Ask the six questions, then follow the steps in order.

## Ask the user

1. Which project, region and network, and who approves network changes?
2. Which address ranges do connected networks use (peering, VPN, on-premises)?
3. Public AOSP or your own Gerrit? Which release or branches? Where is the credential file?
4. New backend or an existing one?
5. Which image do your builds run in?
6. What is the cost limit, and when must the work stop?

Everything else has a default; show it in the plan. Find what exists with read-only commands.

## Steps

| Step | Page | Done when |
|---|---|---|
| 1. Values, quota, plan | `docs/terraform.md` 1 to 4 | both plans only create |
| 2. Cloud resources, images, Secret | `docs/terraform.md` 4 and 5 | a second `make tf-plan` has no changes, `values-images.yaml` and the Secret exist |
| 3. Chart and smoke test | `docs/terraform.md` 6, `docs/install.md` 14 and 15 | levels 1 and 2 of step 15 pass |
| 4. Full seed | `docs/install.md`, "Seed your manifest" | no pusher fetches or shows an error |
| 5. First mount | `docs/install.md`, "Mount the full tree" | the pod lists the tree |
| 6. Steady phase | `docs/runbook.md`, "Seed and steady phase" | the pushers run on small nodes |

## Get a yes first

Before each of these, show what will be created, the access it gives and your estimate of the cost per hour. Then wait.

1. The first APIs and the state bucket, and any change to a network that others use.
2. The two saved Terraform plans, with the images, namespace and Secret. Apply exactly those plans.
3. The chart and the smoke test, levels 1 and 2.
4. The full seed: `pusher.enabled: true`. This yes also covers the switch to `steady` when the seed is done.

Anything else that writes, costs money or changes access needs its own yes. So does a changed plan, and every delete.

## Rules

- **The user signs in, not you.**
- **Stop when a check fails.** Show its output, look in `docs/troubleshooting.md`, propose a fix.
- **Pass every values file, every time,** in this order: `values.yaml`, `values-infra.yaml`, `values-images.yaml`.
- **Until approval 4, also pass `docs/examples/values-smoke.yaml` last,** and leave `pusher.enabled: false` in `values.yaml`.
- **Switch to `steady` when the seed is done.** The seed nodes cost the most.
- **Helm without `--wait`.** The pushers wait for a Job that runs after the install, so `--wait` blocks.
- **Never use `ALLOW_DELETE=1`, `terraform destroy` or `helm uninstall`** without a yes. Delete to repair only where a page says so.
- **Never show secrets:** `.netrc`, cookies, tokens, Terraform state and saved plans.
- **Stop and ask before you pass a limit of question 6.**

## Never on a running install

- Change `pusher.count`, or scale the pushers by hand.
- Change the name or parameters of the pushers' StorageClass.
- Restart cacheman while builds run on its node.
- Install client tools of another release. The CI node image must ship casfs 0.1.24 or later.
- Turn on `server.init.enabled`, or remove table objects, while Config Connector owns the tables. `docs/runbook.md`, "Move the tables to init", has the way.
- Turn on garbage collection or require the Google login outside the order in `docs/runbook.md` and `docs/google-login.md`.
- Open the Gateway address to more than CI nodes and admin hosts: by default there is no login.

## Other pages

| Question | Page |
|---|---|
| Every setting | `docs/configuration.md` |
| What the cluster and network need | `docs/prerequisites.md` |
| Large farms | `docs/sizing.md` |
| How ABFS is used, build pods | `docs/usage.md`, `docs/ci-job.md` |
| An install with Config Connector | `docs/install.md`, `docs/runbook.md` |

After a change to files here, run `make check`.
