# ABFS on GKE / Google login

By default, everyone who reaches the Gateway address can use the store. This page turns on TLS and Google logins.

- Clients use port 443 of the Gateway, with a certificate that Google renews. Traffic behind the Gateway stays plain.
- The server refuses calls without a Google login and a role (`doc/sysadmin/README.md`, "Give roles to users"). Pods log in as their service account, people with `gcloud`.
- Every pod in `abfs-ci` can act as `abfs-cacheman`, so all builds have the role `ci`.

## What you need

- Images whose `abfs` knows the flag `--tls-server-name`.
- A domain with a public DNS zone, and `roles/certificatemanager.owner`.
- CA certificates (`ca-certificates`) in the build image.
- Warning: clusters of one project share the Workload Identity pool `<project>.svc.id.goog`. In a second cluster, pods with the same namespace and account name get the same roles. Whoever has `roles/iam.serviceAccountTokenCreator` on the project can act as each of these accounts, `admin` included.

## Prepare

This changes nothing for a running install. In bash, set the variables of [install](install.md#before-you-start), and `H=abfs.example.com`.

**1. Certificate.**

```sh
gcloud services enable certificatemanager.googleapis.com --project $P
gcloud certificate-manager dns-authorizations create abfs --domain $H --location $REGION --project $P
gcloud certificate-manager dns-authorizations describe abfs --location $REGION --project $P \
  --format 'value(dnsResourceRecord.name, dnsResourceRecord.data)'
```

Create a CNAME record with this name and data in the public zone, and keep it. If the zone has CAA records, allow `pki.goog`. Then:

```sh
gcloud certificate-manager certificates create abfs --domains $H --dns-authorizations abfs \
  --location $REGION --project $P
gcloud certificate-manager certificates describe abfs --location $REGION --project $P --format 'value(managed.state)'
```

Check: `ACTIVE`, after minutes, sometimes hours. Google does not retry after `FAILED`: `describe` shows the reason under `managed`. Fix it, delete the certificate and create it again.

**2. DNS for people.** Create an A record for `$H` with the address in `gateway.vip`. Pods don't need it. Check on a laptop: `getent hosts abfs.example.com` prints it.

**3. Google accounts of the pods.** With Terraform, set `google_login = true` in `platform.tfvars`, then `make tf-plan` and `make tf-apply` ([Later changes](terraform.md#later-changes)). With Config Connector, list `components/google-login` in your overlay. Then:

```sh
kubectl apply -k kcc/overlays/<name> && kubectl -n abfs wait --for=condition=Ready --all gcp --timeout=30m
```

**4. Values.** Add this to your `values.yaml`, not to a file of its own: an upgrade without it opens the server again. Don't upgrade yet. `domain:` is the primary domain of your Google organization.

```yaml
googleLogin:
  enabled: true
  required: false
  hostname: abfs.example.com
  roles:
    writer: ["domain:example.com"]
    admin: ["user:kim@example.com"]
```

## New install

Set `required: true` and go on with [install](install.md#13-chart-values-and-the-gerrit-secret). Set `serviceAccountName: abfs-build` in your CI job templates. After `helm test`, check the login of a CI node:

```sh
kubectl -n abfs-ci exec <cacheman pod> -- abfs -i ci test-client who-am-i
```

It shows `abfs-cacheman@...` and the role `ci`. Then [people log in](#people).

## Switch a running install

Clients come first, the server last. Set `F="-f values.yaml -f values-images.yaml"`. With `ci.capacityBuffer`, turn it off until step 3 is done, because a suspended node keeps its old cacheman.

**1. Build pods.** Create the Kubernetes accounts, then set `serviceAccountName: abfs-build` in your CI job templates. Without it, `abfs ready` waits up to 2 hours on new CI nodes after the next step. If your build pods already have an account that is linked to a Google account, keep it, and add `user:<that Google account>` to `roles.reader`.

```sh
helm template abfs chart/abfs -n abfs $F --show-only templates/google-login-serviceaccounts.yaml |
  kubectl apply --server-side --field-manager=helm -f -
```

Check: a build passes.

**2. Both ports.** The server still accepts everyone. Running builds continue. New CI nodes and the pushers use port 443 from now on, which can take 10 minutes to work, so do this when few builds start.

```sh
helm upgrade abfs chart/abfs -n abfs $F --timeout 30m
helm test abfs -n abfs
```

Check: both tests end `Succeeded`, and the pushers are ready. If port 443 still fails after 10 minutes, set `enabled: false`, upgrade, delete the cacheman pods with the account `abfs-cacheman` (step 3 lists them), and look for the cause in [Errors](#errors).

**3. New cacheman pods.** Recycle every CI node as in [Upgrades](runbook.md#upgrades): cordon it, wait until its builds end, run `abfs -i ci cacheman wait -t 600` in its cacheman pod, delete the pod, uncordon the node.

```sh
kubectl -n abfs-ci get pods -l app.kubernetes.io/component=cacheman -o custom-columns=\
NODE:.spec.nodeName,ACCOUNT:.spec.serviceAccountName,READY:.status.containerStatuses[0].ready
```

Check: every line shows `abfs-cacheman` and `true`, and a new build passes.

**4. People** [log in](#people).

**5. Close the door.** Repeat the check of step 3: old cacheman pods and clients on port 50051 stop working now. Set `required: true` and `audit: true`, so that the server only logs who has no role:

```sh
helm upgrade abfs chart/abfs -n abfs $F --timeout 30m
kubectl -n abfs rollout status deploy/abfs-server --timeout 60m
helm test abfs -n abfs
kubectl -n abfs logs -l app.kubernetes.io/component=server --tail=-1 | grep 'Would refuse'
```

Check: the tests succeed, and `who-am-i` in a cacheman pod shows the role `ci`, as in [New install](#new-install). Let people and CI work for a while, and add roles for those who are missing. Lines about workspaces and mount records are normal. Then move saved workspaces (`doc/sysadmin/README.md`, "Move workspaces to the new names"), set `audit: false`, and upgrade again.

## People

Everyone runs this once, in a terminal of the Workstation or laptop:

```sh
gcloud auth application-default login
abfs --remote-servers abfs.example.com:443 --tunnel-ports 0 --disable-tls=false --auth-type gcpuser config -w
abfs init && abfs cacheman restart
```

If ABFS is set up already, stop builds and run `abfs cacheman wait -t 600` first. Check: `abfs cacheman remote-ok` exits 0. It doesn't check your role. Once the server requires a login, `abfs test-client who-am-i` shows your email and roles.

## Later

- **Roles:** change `roles` and upgrade. Servers follow within minutes. If their log says `still using the previous one`, the file has a mistake, and people you removed still get in. `audit: true` only logs what the roles would refuse: **every Google account that reaches the address then has full access**, so use it for a short trial.
- **Admin commands:** a cacheman pod can't write source refs any more. An `admin` runs such commands on their own client, without `-i ci`.
- **Own certificate:** for the certificate, use `certificates create abfs --certificate-file <pem> --private-key-file <pem> --location $REGION`, from a public CA.

## Go back

- `required: false` and an upgrade open the server again; builds continue. People then see their workspaces under the old names (`doc/sysadmin/README.md`, same section).
- To remove TLS too, pause CI, wait until all builds have ended, and run `abfs -i ci cacheman wait -t 600` in every cacheman pod, because port 443 closes at once and queued uploads would be lost. Set `enabled: false`, upgrade, delete all cacheman pods, resume. People repeat their commands with `<vip>:50051 --disable-tls --auth-type none`. Keep the images: older ones can't read the settings left on the CI nodes.

## Errors

| Message | Cause |
| --- | --- |
| `unknown flag: --tls-server-name` | images without the login |
| `The metadata server has no service account` | `serviceAccountName` or the accounts are missing |
| `missing authorization header` | an old cacheman pod, or a person without login |
| `needs the role` | no entry in `roles` |
| `signed by unknown authority` | no CA certificates in the image, or a private CA |
| `certificate is valid for ..., not ...` | `hostname` differs from the certificate |
| Gateway: certificate `not found` | wrong name, project or region |
