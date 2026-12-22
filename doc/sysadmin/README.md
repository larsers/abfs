# ABFS / System Admin

## High Level View

At its core, the ABFS remote service runs a Content-Addressable Storage (CAS) server. This server has all of the Android source code, build artifacts, and ABFS custom objects. We include the Android Source so that our ABFS objects can point to other valid objects in the CAS.

The source is pulled from your Gerrit (or other Git) host and pushed to the CAS server. Our component **Git-pusher** accomplishes this. It fetches new changes using git, pushes blobs, objects, refs, etc. to the CAS server, and sleeps before the next fetch. It supports horizontally scaling and is usually run with 3 pushers in the pool.

## First Time Setup

### Prerequisites

These instructions assume that you have installed ABFS on all of the machines you are working on. The client machine also needs CASFS installed. See the [main README doc](../../README.md) for installation instructions.

We suggest 5 machines total:

* 1 CAS server that needs a large disk. This will store a clone of your entire Android source history and also all build artifacts you produce. This initial release doesn’t contain any garbage collection features so this will need to be discarded when it is full. We run a 64 core VM with 512GB of RAM, but the CPU utilization is low and the minimum specs haven’t been tested here.  
* 3 git-pusher servers. We run 3 96 core VMs with 768GB of RAM, but again the CPU utilization is low. The initial run where they need to push your entire git history is more demanding than the maintenance running where only new changes are fetched and pushed. It’s possible to downsize the VMs after the initial push is complete, but the minimum has not been tested.  
* 1 client machine used for configuring and testing out the CAS server

<details>
<summary>CAS Server</summary>

The current release stores all source code, developer code changes, intermediate and build artifacts, etc. on a single server. This will need to be periodically wiped and started over since the contents are not garbage collected. The plan is to make this smoother in upcoming releases. There is a warning for developers in [WORKSPACES.md](../android-dev/WORKSPACES.md#not-for-permanent-source-control) that their changes should be merged or backed up to a different source control system since the ABFS server won't live forever.

Depending on your Android history, the full git-pusher source code run could take 2 TB or more. An initial full Android build can add around 150 GB with all intermediates, images, and zip files. If another ABFS build is done with the same exact source, it will take close to 0 GB incremental storage and just store some user metadata. As the source code changes, ABFS will deduplicate all of the intermediates that it can. But full builds on top of changed source code will still lead to changed images and zips. So you can still expect 25-40 GB of new data per full build that has source code changes.


</details>

### CAS server

Start the main CAS gRPC server with an existing backing directory.

To keep the CAS in Google Cloud (Spanner, Bigtable and Cloud Storage) instead of a local directory, see [GCP_SERVER.md](GCP_SERVER.md). Its garbage collection is described in [GCP_GC.md](GCP_GC.md).

> [!WARNING]
> By default, the CAS server has no authentication or authorization. Anyone who has network access to it can read and write any data. Please ensure it is firewalled appropriately. The server can also [require authentication](#require-authentication) and [limit what each user can do](#give-roles-to-users).

#### Choose a transport mode

You should choose a transport mode that satisfies your company's security requirements. You might choose to go without TLS if you are running everything inside the same isolated network. 

| | **With TLS** | **Without TLS** |
| --- | --- | --- |
| Traffic between clients, git-pushers, and CAS server | Encrypted and clients verify the server's identity | Plaintext |
| Setup | A server certificate (ideally from a CA your clients already trust) | No certificates |
| Client authentication/authorization | **None** by default (TLS doesn't identify clients). You can [require authentication](#require-authentication) | **None** by default. Authentication needs TLS to protect the tokens |

Based on your selection, you will need to provide different initialization instructions to your developers or anyone else using an ABFS client. So you should decide before onboarding clients because existing clients would all need to modify their configuration.

If you run a reverse proxy or other similar service that terminates TLS, you would still need to instruct clients to use the "With TLS" setup regardless of if you run TLS on the CAS server itself or not.

<details>
<summary>With TLS</summary>

**Get a server certificate**

ABFS clients will trust the operating system's CA store by default. If you use a server certificate that your client machines already trust, you won't need to distribute a certificate to all of the clients. Common sources:

* Your company's internal CA (if your clients already trust it)
* A public CA such as Let's Encrypt

If none of these are available, you can use a private CA and distribute a certificate to all of your clients.

Whichever option you use, the certificate must:

* Include the hostname that clients will use in their `--remote-servers` client configuration to connect to the CAS server. It's easiest to use a fully qualified name that all clients can use instead of a short name that only works within a specific network segment.
* Be a PEM file containing the server certificate followed by any intermediate certificates, plus a PEM private key.

**Start the CAS Server with TLS**

Fill in empty env vars and start the server:

```sh
TLS_CERT_FILE=
TLS_KEY_FILE=
SERVER_DIR=
mkdir -p "$SERVER_DIR"
# sample rate of 1 will log every request
LOG_SAMPLE_RATE=.01
# Can use any available port, 50051 is just an example
abfs server --port 50051 --log-sample-rate $LOG_SAMPLE_RATE --tls-cert-file "$TLS_CERT_FILE" --tls-key-file "$TLS_KEY_FILE" file-based --local-dir "$SERVER_DIR"
```

The output should include "TLS enabled." If you pass an empty `TLS_CERT_FILE` or `TLS_KEY_FILE`, it will fall back to running without TLS. If only one of them is empty, it also logs a warning.

New connections use renewed certificate files within a minute, so the server doesn't need a restart. Replace the files with a rename, so that the server never reads a half-written one. If the new files can't be loaded, it logs a warning and keeps using the previous certificate. It also logs a warning when the certificate has less than a quarter of its lifetime left.

Running clients read a changed `root-ca-file` again in the same way. To move to a new private CA, first give clients a file with both the old and the new CA certificate, then renew the server certificate, and then remove the old CA certificate.
</details>

<details>
<summary>Without TLS</summary>

> [!WARNING]
> This server has no TLS/authentication/authorization enabled

Fill in `SERVER_DIR` and start the server:

```sh
SERVER_DIR=
mkdir -p "$SERVER_DIR"
# sample rate of 1 will log every request
LOG_SAMPLE_RATE=.01
# Can use any available port, 50051 is just an example
abfs server --port 50051 --log-sample-rate $LOG_SAMPLE_RATE file-based --local-dir "$SERVER_DIR"
```

</details>

#### Health checks while serving

By default the server's gRPC health service reports `SERVING` for as long as the server runs, whatever the state of its storage. With `--health-probe-interval` the server probes its storage backend at that interval and reports `NOT_SERVING` for the overall status (service name `""`) and for the `abfs.ABFS` service while the backend fails, so that load balancers, Kubernetes readiness probes and other health checkers stop sending requests to it. Set it on every server behind a load balancer or watched by a health checker, together with `--drain-delay` (see below). It is a flag of `abfs server`, so it goes before the backend:

```sh
abfs server --port 50051 --health-probe-interval 10s --drain-delay 15s file-based --local-dir "$SERVER_DIR"
```

* A probe round runs the checks of the backend in parallel. It fails when a check returns an error or does not return within `--health-probe-timeout` (5s by default, not above the interval). A round still running when the next one is due counts as one more failure each interval, and its result is ignored when it comes. The server reports `NOT_SERVING` when `--health-probe-failures` (N, 3 by default) of the last 2N-1 rounds failed, and `SERVING` again after N rounds in a row passed. With the defaults and a 10s interval, the server reports `NOT_SERVING` 20 to 30 seconds after a backend failure starts when the checks fail at once, and up to 40 seconds after it when a check is slow or hangs; it reports `SERVING` again 20 to 30 seconds after the failure ends. A load balancer or readiness probe adds its own interval and thresholds on top.
* The file-based server checks that `--local-dir` is still the directory it started with, writes, syncs and removes a small file named `.abfs-health-probe` in it, and reads one stored object from disk. A full disk, a read-only remount, a permission change and a moved or unmounted directory fail the probe. The probe does not wait for the server's I/O limit, so a disk saturated by requests can fail it too.
* The probe of the GCP server only reads. A lost write permission or an exhausted write quota fails every upload while the probe passes.
* The in-memory server has no backend to probe. With the flag set it logs that once and keeps reporting `SERVING`.
* Servers that share a backend fail their probes together, so a backend outage marks all of them `NOT_SERVING` at once. A load balancer then has no healthy server left: depending on the product it fails every request or fails open and sends requests to every server again, and a Kubernetes Service whose pods are all not ready has no ready endpoints, so connections to it fail. For example, a Google Cloud regional internal Application Load Balancer answers HTTP 503 to every call and has no fail-open mode (see "Behavior when all backends are unhealthy" in the [health check concepts](https://docs.cloud.google.com/load-balancing/docs/health-check-concepts) and "Failover" in the [internal Application Load Balancer overview](https://docs.cloud.google.com/load-balancing/docs/l7-internal)). Running clients retry such calls under their retry policy; new client processes fail their connect check within 10 seconds with "error during health check". A failure of one backend takes the server out even when requests that do not use that backend would still work.
* With a single server and no load balancer, every new client process that does the connect check (the CLI, the `abfs mount` preflight, a git-pusher start) fails at connect with "not healthy, status was NOT_SERVING" while the backend is down. Cacheman and running mounts are not affected.
* The probe sets only the overall status and `abfs.ABFS`. A load balancer for proxied ARES traffic (`--ares-enabled`) should check the ARES service name, not the overall status.
* When a metrics provider is configured, two gauges follow the probe: `abfs_server_serving` is 1 while the server reports `SERVING` and 0 after the failure rule and from the shutdown signal on; `abfs_server_backend_up{backend}` is 1 for each backend whose check passed in the last round and 0 for one that failed or did not return in time. Every failed round logs its elapsed time and the error of each failed backend.
* On a shutdown signal the health service reports `NOT_SERVING` for good; the probe never sets it back to `SERVING`.

#### Stopping the server

The server stops gracefully on `SIGTERM` or `SIGINT` (Ctrl+C): it stops accepting connections, lets in-flight requests finish, closes its files and exits with status 0. Requests still running after `--shutdown-timeout` (25s by default) have their connections closed, and the server still exits with status 0, so a client that stopped reading or went away cannot keep the server from exiting. Size it from the time the largest transfer should be given to finish, and keep it below the time your service manager, container runtime or orchestrator waits before it kills the server. `--shutdown-timeout 0` waits for every request, however long it takes. It is a flag of `abfs server`, so it goes before the backend:

```sh
abfs server --port 50051 --shutdown-timeout 60s file-based --local-dir "$SERVER_DIR"
```

* The signal must reach the `abfs` process. If a wrapper script starts the server, start it with `exec` so that the server replaces the script.
* A repeated `SIGTERM` is ignored while the server shuts down. A `SIGINT` after the first signal makes it exit at once, without waiting for in-flight requests. Every command of the `abfs` binary (including cacheman and git-pusher) handles signals this way.
* With `--ares-enabled`, proxied ARES requests can run much longer than the default timeout; set `--shutdown-timeout` to match.
* On the first signal the server's gRPC health service reports `NOT_SERVING` for every service. Behind a load balancer or a health checker that uses it, set `--drain-delay` to keep serving new requests for that long before the server stops accepting connections, so the balancer moves traffic away first. Size it from the health check interval times the unhealthy threshold, and count it in the time your process manager waits: the delay comes before `--shutdown-timeout`. The default, `0`, starts the drain at once. A client that watches health with the streaming `Watch` call keeps its stream open until `--shutdown-timeout` closes it, so with `--shutdown-timeout 0` such a client keeps the server from exiting.

#### Server metrics

The server's request, health and latency metrics are listed under Server in [Observability](OBSERVABILITY.md#server).

The CAS server can also be a remote cache for Bazel, see [REAPI.md](REAPI.md).

#### Require authentication

With `--auth-enabled`, the server refuses gRPC calls that don't carry a valid Google ID token with a verified email address. It can also accept [agents](#accept-google-cloud-agents) and the users of a [company login service](#accept-a-company-login-service). Only health checks need no token. A user with a valid token can read and write everything, unless you also [give roles to users](#give-roles-to-users).

Use this together with TLS. Without TLS, anyone on the network path can read a token and use it until it expires.

Add these flags after `server` in the start command (and before `gcp` for the [GCP server](GCP_SERVER.md#limit-who-can-use-the-server)), with the audiences to accept separated by commas:

```sh
--auth-enabled --auth-audience https://abfs.example.com
```

The audience of a token says which service it was made for. What to list depends on the `auth-type` of your clients and git-pushers:

* **gcpsa**: the value of `auth-audience` in the client configuration. This can be any string, such as the URL of your server, but don't use one that belongs to another service.
* **gcpuser**: the OAuth client ID that was used to create the application default credentials of the user. `auth-audience` has no effect for these clients.

> [!WARNING]
> The audience keeps out tokens that were made for other services. It does not show that a user belongs to your company:
>
> * The owner of any Google Cloud project can get a token for any audience with a service account of that project.
> * `gcloud` has a client ID of its own that all its users share. If you list it, the server accepts the `gcloud` login of any Google account.
>
> So keep the server firewalled as you would without authentication. With [roles](#give-roles-to-users), the server also refuses users that you don't list.

If you don't know the values, start the server with `--auth-audience '*'` for a while. It then accepts tokens that were made for any service, and logs each different audience once (up to 100). Replace the `*` with the values you expect from your clients.

The server needs outbound HTTPS access to `www.googleapis.com` to fetch the keys that verify the tokens. If a fetch fails, it logs a warning and uses the previous keys until they are 6 to 7 hours old. After that, calls fail with `identity provider unavailable`, and clients keep retrying file downloads for up to an hour. The clock of the server must be right to within a minute.

The clients and git-pushers need `--auth-type`, and `--auth-audience` for gcpsa, before the `init` or `git-pusher` part of their commands below. To check the token of a client, run `abfs test-client who-am-i` on it. It prints the user, the issuer of the token, and the roles if the server has a [roles file](#give-roles-to-users).

The server logs refused logins with the address of the client and the reason, for example `Refused a login from 10.0.0.7: invalid token: the server does not accept the audience ["https://other.example.com"]`. It logs the first one of a kind and then once a minute how many followed.

##### Accept Google Cloud agents

An agent with an [Agent Identity](https://docs.cloud.google.com/iam/docs/agent-identity-overview) has a SPIFFE ID instead of an email address. To accept the agents of your organization, add their trust domain:

```sh
--auth-agent-trust-domain agents.global.org-<organization ID>.system.id.goog
```

For a project without an organization, it is `agents.global.proj-<project number>.system.id.goog`. The server refuses the agents of other trust domains.

* The tokens of agents need an audience from `--auth-audience`.
* Give agents a role with an `agent:` entry in the [roles file](#give-roles-to-users). Without a roles file, an agent can read and write everything.
* With [roles](#give-roles-to-users), agents can't save named workspaces, so they mount with `--tmp-ws`. This does not apply to agents with the role `admin`, or while the roles file has `audit: true`.
* With `--acl-enabled`, agents have no access to refs and can't store build results, whatever the ACLs say.
* The server doesn't check the certificate that a token of an agent can be bound to. Someone who steals a token can use it until it expires, usually for an hour.
* The server fetches the keys for these tokens from `sts.googleapis.com`.

##### Accept a company login service

The server can accept people who have no Google account, if they log in at an OpenID Connect service of your company:

```sh
--auth-oidc issuer=https://login.example.com,client-id=<client ID>,domain=example.com
```

* `issuer` is the `issuer` value in `<issuer>/.well-known/openid-configuration`, with the same slash at the end or none.
* `client-id` is the ID that the service gives to ABFS. The server only accepts tokens that were made for this ID. `--auth-audience` has no effect on them, not even `*`.
* `domain` is an email domain of your company. Repeat `domain=` for each one. The server refuses users of the service with an email in another domain, also in a subdomain.

You can repeat the flag, for example while you move from one service to another. The same email address is the same user in all of them and in Google.

At the login service, register an application for ABFS:

* Use a registration of its own, for a public client (a native or desktop application without a secret). Give it no permission for other services.
* Register the redirect address `http://localhost:8917/`, with the slash at the end. `abfs login` receives the login there. If users need another port, register that address too, and they run `abfs login --port <port>`.
* Allow the authorization code flow, the scopes `openid`, `email` and `offline_access`, and refresh tokens. Without a refresh token, users have to log in again when their ID token expires. `abfs login` doesn't send `prompt=consent`, which a few services need for a refresh token.
* The ID token must have the `email` claim. The server refuses a token whose `email_verified` claim is false.
* The ID token must be signed with a key pair, for example with RS256. The server doesn't accept a shared secret (HS256).
* Someone who leaves the company keeps access until their token expires, so let ID tokens expire after about an hour.

| | Entra ID | Okta | Keycloak |
| --- | --- | --- | --- |
| Application | Single tenant, platform "Mobile and desktop applications" | OIDC, "Native Application" | OpenID Connect, "Client authentication" off, "Standard flow" on |
| Redirect address | Entra ignores the port | Must match exactly | Must match |
| Refresh token | Nothing to set | Turn on the grant type "Refresh Token" | Users need the realm role `offline_access`, which they have by default |
| Login ends without use | After about 90 days, for guests from other organizations often after 12 hours | After 7 days by default | After 30 days by default |
| Email | An account without an email address can't log in | | "Email verified" must be on for the user |
| `issuer` | `https://login.microsoftonline.com/<tenant ID>/v2.0` | `https://<Okta domain>`, or `https://<Okta domain>/oauth2/<server ID>` | `https://<host>/realms/<realm>` |

To move clients to the login service:

1. Register ABFS at the service.
2. If the servers already run with `--auth-enabled`, add `--auth-oidc` to all of them. Google logins keep working.
3. Upgrade the clients first, because an older version can't read the new settings and then runs with defaults. Then run on each client:

   ```sh
   ISSUER=     # for example https://login.example.com
   CLIENT_ID=
   abfs cacheman wait -t 600 &&
     abfs cacheman restart &&
     abfs --auth-type oidc --oidc-issuer $ISSUER --oidc-client-id $CLIENT_ID config -w &&
     abfs login &&
     abfs cacheman remote-ok
   ```

   The restart comes first, because a cacheman of the older version loses its settings when it reads the new ones.

   A user whose email address changes with this must unmount their workspaces first, because the names of workspaces on the server can follow the email address.
4. If the servers run without `--auth-enabled`, turn it on now, together with `--auth-oidc`. Until then, `abfs login` says that the server doesn't ask for a login.

Git-pushers and other machines can't use `auth-type: oidc`. They stay with `gcpsa`.

Whoever can change email addresses in the login service can act as any user with an email in the listed domains, including an ABFS admin.

Google accounts keep working. For an email in one of the listed domains, the server then only accepts a Google account that belongs to an organization. Otherwise someone who left the company could come back with a private Google account that has the old address.

The server needs outbound HTTPS access to the issuer and to the host in `jwks_uri` of its configuration. On machines without a public address, use Cloud NAT, or set `HTTPS_PROXY` in the environment of the server. The server starts without the service and asks it when the first token comes. While the service is away, only its users are affected. If the settings are wrong, the server refuses the logins and logs the reason.

Where clients get their login from:

* **oidc**: each user runs `abfs login`, see [Accept a company login service](#accept-a-company-login-service). The login is in `login.json` next to the client config of the instance. Everyone who can read the files of the user can use it.
* **gcpuser**: each user runs `gcloud auth application-default login`. Signing in to Cloud Workstations in the browser is not enough, because it gives no ID token.
* **gcpsa on a VM**: the service account of the VM.
* **gcpsa on GKE**: link the Kubernetes service account of the pod to a Google service account with the annotation `iam.gke.io/gcp-service-account`. Without the link there is no ID token.
* **gcpsa outside Google Cloud**: a service account key, or a Workload Identity Federation file that was made with `--service-account`. Save it as `~/.config/gcloud/application_default_credentials.json` of the user who runs cacheman.

The other types read the application default credentials. cacheman and the git-pusher read a changed login by themselves and need no restart. When a login has ended, `abfs cacheman remote-ok`, `abfs doctor` and `abfs mount` say which command to run.

#### Give roles to users

With `--roles-file`, the server refuses users without a role, and limits what the others can do. The flag needs `--auth-enabled` and names a YAML file on the server:

```yaml
# audit: true      # only log what the server would refuse
reader:            # for example a dashboard that collects statistics
  - user:dashboard@acme-tools.iam.gserviceaccount.com
writer:            # developers, and builds of unreviewed code
  - domain:example.com
  - user:presubmit@acme-ci.iam.gserviceaccount.com
ci:                # builds of reviewed code
  - user:release-build@acme-ci.iam.gserviceaccount.com
pusher:
  - user:git-pusher@acme-abfs.iam.gserviceaccount.com
admin:
  - user:kim@example.com
```

An agent that only reads code gets `reader`, and one that builds gets `writer`:

```yaml
reader:
  - agent:spiffe://agents.global.org-123456789012.system.id.goog/resources/aiplatform/projects/9876543210/*
writer:
  - agent:spiffe://agents.global.org-123456789012.system.id.goog/resources/container/projects/9876543210/locations/europe-west4/clusters/agents/ns/fixer/sa/fixer
```

| Role | What it allows |
| --- | --- |
| `reader` | Read files, build results, git refs and build records, but not the workspaces and snapshots of others |
| `writer` | The same as `reader`, and mount, build, and save own workspaces and snapshots |
| `ci` | The same as `writer`, and store build results for everyone, also those of [Bazel and Buildbarn](REAPI.md#access), record builds under any `--ref-prefix` that doesn't start with `user/`, and run actions on ARES |
| `pusher` | The same as `reader`, and store sources and git refs. This is the role for git-pushers |
| `admin` | Everything, including the central configuration and removing build records |

* `user:` is the email of a person or a service account.
* `domain:` is the domain of a Google Workspace or Cloud Identity organization, without its subdomains. It covers the accounts that the organization manages, which have the domain in the hosted domain (`hd`) claim of their token. It doesn't cover service accounts, or a personal Google account with an email address in the domain. List those with `user:`.

  An organization with several domains has its primary domain in this claim, also for people with an email address in another one. So `domain:` must name the primary domain. For users of a [company login service](#accept-a-company-login-service), it is the domain of their email address.
* `agent:` is the SPIFFE ID of an [agent](#accept-google-cloud-agents). With `/*` at the end, it covers all agents below that path. Upper and lower case count. Before you go back to a server version without `agent:` entries, remove them from the file, because that version does not start with them.
* A user or agent in several lists, or with several matching entries, has all of these roles.

The server reads a changed file within a minute. A file from a Kubernetes ConfigMap [takes longer](GCP_SERVER.md#limit-who-can-use-the-server). Replace the file with a rename, so that the server never reads a half-written one. The server doesn't start with a file that has a mistake. If a mistake gets into the file later, the server logs a warning and keeps using the previous roles.

Before you turn this on, note that:

* Developers no longer share build results with each other. They use the results of `ci` builds, and their own stay in their local cache.
* ARES workers, buildman, and everyone who runs actions on ARES need `ci`.
* Nobody can write a ref with a slash at the start or the end of its name, or with two slashes in a row, not even an admin.
* The in-memory server doesn't check the hash of an object, so use roles there only for tests.

**Try it without refusing anything**

1. Put `audit: true` into the file and start the server with `--roles-file`. The server then allows every call, and logs a warning about this at the start and once a day.
2. Let everyone work as usual, and search the server log for `Would refuse`. The message names the user, the call and the missing role. For each user and missing role, the server logs the first call and then once a minute how many followed. The end of the message has the hosted domain of the token.

   Lines about workspaces and about mount and build records are normal in the trial, for everyone who mounts. With roles, these belong to the email of a user, but the clients use the OS user name until you remove `audit: true`. For example:

   ```
   Would refuse without audit: true: permission denied on PutRefs of "refs/abfs/mount/user/kim/1766300000000000000" in project "abfs-meta": kim@example.com needs a ref below refs/abfs/mount/user/kim=example.com/, because other names belong to other users (the hosted domain of the token is "example.com")
   ```

   The same goes for `needs the role admin to read the workspaces and snapshots of others`. Don't make these users `admin`, because an admin can change everything.

   Two of these cases do fail later: a client that is too old to know the names of a server with roles, and a CI job that mounts with `--ref-prefix user/<something>`. The records of the mounts show both. This lists the mounts of the last week:

   ```sh
   abfs test-client search-ref -p abfs-meta -r refs/abfs/mount/user |
     awk -F'[ /]' -v since="$(date -d '7 days ago' +%s%N)" '$NF > since { print $2 }' |
     while read -r hash; do abfs inspect -j "$hash"; done |
     jq -r '[.ABFSVersion, .HostName, .UserName, .MetaRefPrefix] | @tsv' | sort -u
   ```

   Upgrade the clients whose version in the first column is older than the one that you installed. If the last column is not `user/` and the name in the third column, the mount used `--ref-prefix`. Change such a job to a prefix that doesn't start with `user/`, such as `ci/nightly`, and give its account the role `ci`.

   Also change a `--ref-prefix` that starts with a slash, for example `/ci` to `ci`, before you remove `audit: true`, because the server then refuses the mount and build records of such a job. The list above doesn't show these mounts, but the server log has `needs a ref name without a slash at the start` for them. On the [GCP server](GCP_SERVER.md), `abfs list-builds -r /ci` finds only the old build records, and `-r ci` only the new ones.
3. Add the missing accounts to the file. For example, for `Would refuse without audit: true: permission denied on PutObject: nightly@acme-ci.iam.gserviceaccount.com needs the role writer, ci or pusher`, add `user:nightly@acme-ci.iam.gserviceaccount.com` below `ci`.

   To check a `domain:` entry, let someone from that domain mount who has no `user:` entry. If the log then has `needs the role reader, writer, ci, pusher or admin` for them, the entry does not match. Compare it with the hosted domain in that line. If the token has none, no `domain:` entry can match, so list the account with `user:`.
4. When only calls are left that you want to refuse, [copy the workspaces](#move-workspaces-to-the-new-names) and remove `audit: true`.

To add an account later, search the log for `Refused` in the same way. Refused calls don't appear in the request log.

##### Move workspaces to the new names

Without roles, and with `audit: true`, a workspace belongs to the OS user name on the client. When you remove `audit: true`, it belongs to the email of the user, in lower case and with `=` in place of `@`. Users then no longer see their old workspaces, so copy them right before that:

1. Upgrade all clients and run `abfs cacheman wait -t 600 && abfs cacheman restart` on them, so that cacheman finishes its uploads before it stops. The server refuses the workspaces, the snapshot refs and the mount and build records of older clients, because they still use the OS user name.
2. Ask everyone to run `abfs unmount --all`, and to wait with new mounts until you are done. A workspace keeps its name while it is attached to a mount, and so do the build records of the mount, so the server refuses what they save later. If a mount was forgotten, run `abfs ws detach` and `abfs ws attach -s local-wins <workspace>` in it after step 4. That saves its changes under the new name. In a mount of an older client this doesn't work, so copy the changes out of it.
3. As a user with the role `admin`, copy the workspaces of each user. A copy replaces a workspace with the same name, so first check that there is nothing below the new name. This must print nothing:

   ```sh
   OLD=kim             # the OS user name
   NEW=kim=example.com # the email with = in place of @
   REFS=refs/abfs/ws/user
   abfs test-client search-ref -s default-server -p abfs-meta -r "$REFS/$NEW"
   ```

   Then copy:

   ```sh
   abfs test-client search-ref -s default-server -p abfs-meta -r "$REFS/$OLD" |
     sed -nE "s#^abfs-meta ([0-9a-f]+) $REFS/$OLD(/|\$)#\1 $REFS/$NEW\2#p" |
     abfs test-client put-ref -s default-server -p abfs-meta
   ```

   `put-ref` skips a workspace with a space in its name and prints `expected a pair of hash and reference`. Its user can first make a copy with another name with `abfs ws clone`.
4. Remove `audit: true`. After two minutes, or four with a ConfigMap, `abfs ws list` shows the copies.

If everyone has the same OS user name, as on many cloud workstations, `abfs ws list` shows the workspaces of all users before the change. Each user then has to tell you which ones are theirs. Copy them one at a time, for example with `OLD=user/feature-a` and `NEW=kim=example.com/feature-a`.

If two OS users log in with the same account, their workspaces get the same new name. Don't copy both to `NEW=kim=example.com`, because then a workspace of one replaces one of the other. Copy those of the second user one at a time and rename them, for example with `OLD=build/feature-a` and `NEW=kim=example.com/build-feature-a`.

Clients with the option `gc-keepalive` also write a ref for each snapshot, `refs/abfs/snapshot/user/<name>/<hash>`, which protects it from the [garbage collection](GCP_GC.md) of the GCP server for 30 days. You don't have to copy these refs. They protect the snapshot under the old name too, and `abfs ws snapshot --restore <hash>` works as before and writes a ref under the new name. To move them anyway, run the commands of step 3 with `REFS=refs/abfs/snapshot/user`. The copies then count from the day of the copy.

Don't copy again after users have started to work with the new names, because that puts the old content back. The old names stay on the server, and only an admin can read them.

If you stop using roles, or put `audit: true` back, the clients use the OS user name again, and users see their workspaces as they were before the copy. The newer work is still there, under the email. To bring it back, make the same copy with `OLD` and `NEW` exchanged. The check then prints the workspaces from before the copy, which the newer ones replace.

On a machine that mounts right after cacheman has started, such as a CI node, wait for `abfs cacheman remote-ok` first. A mount also works without the server, but if cacheman doesn't know the name of the user yet and the server doesn't answer within 2 seconds, the mount takes the OS user name and the server refuses its records. Cacheman then logs `The server refused the record`. Unmount and mount again.

### Configuration

Some configuration of ABFS is still done through command-line flags, but we are trying to move everything to use configuration stored in the CAS itself for dynamic update purposes. We call this feature Hashpaths and you can read more in the [Hashpath code comments](../../shared/hashpath/README.md).

#### Set up a client

The bootstrapping process could use some improvements here, but you currently need an abfs client configured to write these hashpaths. So start by running `init` on your client machine to set up the background cache manager (cacheman) systemd service:

<details>
<summary>With TLS</summary>

If you used a private CA, also pass `--root-ca-file` with the absolute path to the certificate file before the `init` part of the command.

If clients connect with TLS through `--tunnel-ports`, they connect to `localhost`, so also pass `--tls-server-name` with a name that is in the certificate of every remote server.

```sh
SERVER= # must match a name in the certificate
abfs --remote-servers $SERVER:50051 init
```

</details>
<details>
<summary>Without TLS</summary>

```sh
SERVER=
abfs --remote-servers $SERVER:50051 --disable-tls init
```

</details>

Ensure the below exits successfully, which shows that it has a connection to the CAS server. It prints `retrying...` while cacheman is still starting.

```sh
abfs cacheman remote-ok
# 0 exit code means connected
echo $?
```

If there are issues, you need to inspect `abfs cacheman tail` and debug.

#### Create required Hashpaths

This is run on the client you set up above.

Create the main config ref for storing hashpaths

```sh
abfs edit --add config:.
```

Replace the default values in the YAML below and then run this command to create the git-pusher config. Read about the many configuration options in the [git-pusher doc](../../gitpusher/README.md).

> [!WARNING]
> By default, git-pusher sleeps for 1 minute between runs of `git fetch` for every project in your manifest file. Ensure your Gerrit host can handle this increase in traffic.

* **port**: Git-pusher assumes it is running inside of a firewalled network, and will listen on the specified `port` below on all interfaces without TLS. Exclude the port and it won't listen on HTTP.
* **fetch-ref-spec**: By default, git-pusher will fetch and push all refs for every project in the provided manifest file. This is great if you want a complete history and the ability to mount based on any branch, tag, or change. But it isn't great if you only care about limited branches and minimizing disk usage by the CAS Server. See the comment in the YAML below if you want to include a **fetch-ref-spec** to limit the branches fetched and pushed.

```sh
abfs edit -a --stdin config:git-pusher/default << 'EOF'
name: default
pushers-count: 3 # replace with your count
defaults:
    port: 9998 # HTTP listening port for info and debug

pushers:
  - name: pusher-0 # each pusher's --instance name (defaults to `hostname` output)
  - name: pusher-1
  - name: pusher-2

repos:
  - manifest:
      url: https://android.googlesource.com/platform/manifest
      files:
        - branch: android-latest-release
          file: default.xml
    # uncomment the below 3 lines and use your manifest's default revision instead of "android17-release" if you only want limited branches pushed
    # project-defaults:
    #   fetch-ref-spec:
    #     - +refs/heads/android17-release:refs/heads/android17-release
EOF
```

### Git-pusher servers

This is run on each of the git-pusher servers.

#### Authentication with git

For authentication, git-pusher will use the git binary at `/usr/bin/git` (this can be changed with the `--git-bin` flag). This binary needs to be able to read your git repos via your global git configuration. So ensure you have set it up and run a test `git clone` to see if that works.

For example, to authenticate against a Gerrit instance as a Google user, you would visit the `/new-password` page e.g. https://android.googlesource.com/new-password. It then gives you a command to write a `~/.gitcookies` file and configures `git` to use it.

#### Run git-pusher

On each of your git-pusher servers, run the following:

<details>
<summary>With TLS</summary>

If you used a private CA, also pass `--root-ca-file` with the certificate path before the `git-pusher` part of the command.

```sh
PUSHER_DIR=
SERVER= # must match a name in the certificate
mkdir -p "$PUSHER_DIR"
# pass --instance <name> after `git-pusher` if you don't want to use the default of `hostname` output
# this will produce a lot of logs
abfs --remote-servers $SERVER:50051 git-pusher --storage-path $PUSHER_DIR
```

</details>
<details>
<summary>Without TLS</summary>

```sh
PUSHER_DIR=
SERVER=
mkdir -p "$PUSHER_DIR"
# pass --instance <name> after `git-pusher` if you don't want to use the default of `hostname` output
# this will produce a lot of logs
abfs --remote-servers $SERVER:50051 --disable-tls git-pusher --storage-path $PUSHER_DIR
```

</details>

#### Seed progress

To follow the seed in your monitoring system with the git-pusher metrics, see [Seed progress](OBSERVABILITY.md#seed-progress). To check that a branch can be mounted, use `abfs ready` (see [First Mount](#first-mount)).

### Default Client Configuration

This is run on the client you set up above.

Every client running abfs has their own configuration file. This is written by their initial `abfs init` and can be viewed and edited with `abfs config` flags and subcommands. However, most clients connected to your CAS server should be using the same configuration, so we have this feature to manage most of the configuration centrally.

Don't put `disable-tls`, `root-ca-file`, `tls-server-name`, `auth-type`, `auth-audience`, `oidc-issuer` or `oidc-client-id` into this central configuration. Clients must already set these flags with correct values locally to be able to connect to the server and download this config. Clients ignore `oidc-issuer` and `oidc-client-id` from it, so that nobody can send users to a false login page.

Replace the `manifest-server:` and any other needed values below for your setup. On your client machine, run the following:

```sh
abfs edit --add --stdin config:clients/configs << 'EOF'
# Applies to all clients
- select:
  config:
    manifest-scheme: https
    # replace with your gerrit host if not using AOSP
    manifest-server: android.googlesource.com
    manifest-project-name: platform/manifest
    git-prefetching: false
    concurrent-uploads: 200
    sync.auto-setup: true
    force-workspaces: true
    setup.psi-mem: 0
    # shouldn't be needed with 26Q4 release when build/soong/soong.environment.available is more deterministic
    ignore-soong-env-avail: true
EOF
```

`sync.auto-setup` makes every mount, remount and `repo sync` run `abfs setup`, which installs
the ABFS build hooks in each Android tree of the workspace. If your manifest puts Android in a
subdirectory or holds more than one Android tree, read [Manifests and tree layouts](MANIFESTS.md).

This can always be changed later interactively with `abfs edit config:clients/configs`.

If your manifest layers lists with `remove-project`, `extend-project` or include groups, or
your builds mount another entry file than `default.xml`, see
[Manifests and tree layouts](MANIFESTS.md) for the client and git-pusher setup.

### When the server is unavailable

Clients wait for a server that is stopped or restarting, or whose address does not answer, so a server restart does not fail the builds, mounted workspaces and git-pushers that use it:

* Calls to the server keep trying for up to `server-wait-timeout` (1 minute by default), counted from the first failed call to that server. After that, calls fail with `server unreachable for ...`, without trying while gRPC knows the server is down, until the server answers again. Set it with `--server-wait-timeout` or in the client configuration; `0` makes calls fail after gRPC's own retries, about 7 seconds.
* `server-wait-timeout` is kept below `fetch-timeout` (2 minutes by default); a larger value is reduced to half of `fetch-timeout`. To wait longer, raise both.
* A download that is cut continues where it stopped once the server is back. The server sends the object again from its start and the client skips what it already has, which takes time for very large objects.
* An upload that cannot start waits like any other call. An upload that is cut while it runs starts over: cacheman sends it again with a pause that grows after each failure, up to 10 minutes, so `abfs cacheman wait` can take that long after the server is back; git-pusher sends it again on its next cycle, every minute by default; a command that uploads directly, such as `abfs --no-local-cache push`, fails and has to be run again.
* In a mounted workspace, reads of files that are not cached yet wait for the server. After `server-wait-timeout` they fail with an I/O error until the server is back. Files already cached can still be read, and writes are not affected.
* After the server is back, clients reconnect within about 5 seconds. When the server's address drops packets instead of refusing connections, for example while its machine restarts, each attempt to connect takes up to 20 seconds, and noticing the server's return takes up to about 25 seconds.
* Clients notice a server that is gone when its connections are closed or refused, as when the server process stops or its machine restarts. They also notice a server that stops answering without closing them, as when its machine crashes or loses its network or the server process hangs: a client sends gRPC keepalive pings while a call is open and nothing has arrived from the server for 30 seconds, and closes the connection when a ping gets no answer within 20 seconds or, on Linux, when data it sent stays unacknowledged for 20 seconds. Calls then wait for the server as described above, so they fail about 1.5 to 2.5 minutes after the server stopped answering. A client whose own address changes, for example a laptop that moves to another network, also closes its connection after about 20 seconds and connects again from the new address. A network stall of more than 20 seconds with data in flight also closes the connection.
* A call that is waiting when the server comes back at the same address after more than `server-wait-timeout`, for example after its machine restarted, fails. Without pings it waited until the restarted server reset the old connection, often several minutes, and then completed.
* The 20 second limit uses a Linux socket option on the client's connection. On other systems, and with `--tunnel-ports`, where that connection goes to a local SSH tunnel that always acknowledges data, a silent server is noticed by the pings, within about 50 seconds.
* Upgrade servers before clients. The server accepts pings as often as every 10 seconds; older servers accept one every 5 minutes. When such a server writes nothing on an open call for about 1.5 to 2 minutes, it closes the connection with `too_many_pings` and the call fails or is sent again (with ARES, a long proxied `Execute` up to 5 times), and each time the client halves how often it pings that server, until the client restarts.
* A server whose process runs but whose request handlers are stuck still answers pings, so calls to it are not ended early. With `--ares-enabled`, the connections from the CAS server to ARES send no pings.
* `abfs mount` and other commands that check the server when they start fail while it is unreachable, also within `server-wait-timeout`. cacheman starts without the server and connects once it is back.
* If cacheman itself restarts, the mount refuses writes until cacheman runs again, whether or not the server is reachable.
* With several `--remote-servers`, objects are spread over the servers and an unreachable server affects only its share of them. All refs are kept on one of the servers, so ref calls wait for that one.

### Push repo

This is run on the client you set up above.

To enable faster source control operations, ABFS requires a slightly patched version of the [`repo` tool](https://gerrit.googlesource.com/git-repo). The patches enable `repo` to use the content-addressable feature of ABFS to speed up some operations. We store the patched version of `repo` inside the ABFS CAS server so that it can be cloned when developers mount a workspace. This will guide you through the initial seeding steps to patch `repo` and push it into the CAS.

1. Clone `repo` and apply the ABFS patches to it:

    ```sh
    abfs repo-setup
    ```

    It prints the directory of the patched clone, e.g. `Repository patched successfully in /tmp/repo-setup-1234567890`, followed by the commands for the next step.

2. Enter the `REPO_DIR` value below. Then push the patched clone to the CAS server and point `stable-abfs` at it:

    ```sh
    REPO_DIR= # the directory printed by abfs repo-setup
    abfs --no-local-cache push -r "$REPO_DIR"
    echo "$(git -C "$REPO_DIR" rev-parse HEAD) refs/heads/stable-abfs" | abfs test-client put-ref -s gerrit.googlesource.com -p git-repo
    ```

    If the server has [roles](#give-roles-to-users), `put-ref` needs the role `pusher` or `admin`.

3. Check that the ref is there. This prints the commit hash followed by `refs/heads/stable-abfs`:

    ```sh
    echo refs/heads/stable-abfs | abfs test-client get-ref -s gerrit.googlesource.com -p git-repo
    ```

The patches apply to a fixed `repo` commit, so these steps give the same `repo` code every time. A newer ABFS release can move that commit; repeat these steps after upgrading to update `repo`.

[Manifests and tree layouts](MANIFESTS.md) lists the manifest elements ABFS applies and the
known limits of `repo sync` and `repo-hooks` inside a mount.

### Metrics

Export of metrics is off by default. [Observability](OBSERVABILITY.md) describes how to turn it on, the metrics of each component and suggested alerts.

### Traces

Traces of git-pusher pushes and the server calls they make are described under Traces in [Observability](OBSERVABILITY.md#traces).

## First Mount

It could take a few days for the push to complete depending on the size of your git history and the number and size of your git-pusher servers. `abfs ready` tells you when a manifest branch can be mounted. It reads the manifest from the ABFS server, resolves every project the same way `abfs mount` does, and lists the projects that are still missing:

```sh
abfs ready -b android-latest-release
```

It exits 0 when every project resolves, 1 when something is still missing and 2 on other errors. Add `--wait` to check again every 30 seconds until the branch is ready or `--timeout` (one hour by default) runs out, and `--json` for a report that scripts can read.

For each missing project it reads the git-pusher config (the same `config:git-pusher/default` hash-path as git-pusher, or `--pusher-config`) and the project's push status, and gives the cause:

| Cause | Meaning |
|---|---|
| `not pushed yet` | git-pusher has not pushed this revision yet; the detail gives the last push it reported for the project, which can lag by up to 20 minutes |
| `last push failed` | the last push of the project failed; the detail has the error |
| `manifest not in the git-pusher config` | no `repos` entry has this manifest |
| `branch not in the git-pusher config` | no `manifest.files` entry of that repo has this file and the branch, or a branch pattern that matches it, and git-pusher has not pushed the project for another file yet |
| `excluded by the git-pusher config` | an override with `exclude: true` matches the project |
| `invalid fetch-ref-spec in the git-pusher config` | git-pusher rejects the project's `fetch-ref-spec`, so it pushes nothing of that repo |
| `outside the git-pusher fetch-ref-spec` | the project's `fetch-ref-spec` does not fetch this revision |

The config causes only go away when the config changes. When nothing else in the config could still push the revision, the report marks the cause as blocked (`"blocked": true` in `--json`) and `--wait` stops at once. That is not the case when the config has more than one repo or a `projects` entry for the project, when the branch is not in `manifest.files` (another file may list the project), or for a revision that could be a tag (git also fetches tags that point into fetched branches).

Once it reports ready, mount the branch:

```sh
MOUNT=mnt
mkdir $MOUNT
abfs mount --branch android-latest-release --tmp-ws $MOUNT
```

A failed mount unmounts itself. If its error says that the unmount failed too, unmount it before you try again:

```sh
abfs unmount -k $MOUNT
```

### Mounting from CI

A manifest branch keeps moving while you build. To build exactly what was checked, write the pinned manifest with `-o` and mount that file:

```sh
abfs ready -b android-latest-release --wait --timeout 2h -o pinned.xml
abfs mount -b android-latest-release -f pinned.xml --tmp-ws $MOUNT
```

Some things to know:

- `abfs ready` writes `pinned.xml` only when the branch is ready, and removes it when not, so a later step cannot mount an old file.
- Pass the same `-b` and `-g` to both commands, and do not pass `--local-manifest-dir` with a pinned file.
- If the branch uses a manifest file other than `default.xml`, pass it to `abfs ready` with `--branch-file` and mount the pinned file. Without `-f` or `-h`, `abfs mount` reads the file that `--branch-file` names (default `default.xml`), with or without `--tmp-ws` and `--ws`; with `-f` or `-h` it reads the pinned manifest and ignores `--branch-file`.
- A ref can resolve before git-pusher has written its deep tree helper objects. The mount then builds them itself, which is slower.

`abfs ready` can report a branch as not ready while a mount would still work in a few cases:

- It takes `-b` as a branch name under `refs/heads/`. Tags and commit hashes are not accepted.
- `abfs mount --fallback-to-git` clones projects that are missing from ABFS with git.
- With `--tmp-ws` or `--ws`, an exclude in `-g` wins over a later include (`-g -tools,tools`), so the mount can select fewer projects.

### Release branches

To push new release branches without a config change, list them in `manifest.files` with a branch pattern. A pattern has one `*`, as in a git refspec, and `*` also matches `/`. Add one entry per manifest file name:

```yaml
repos:
  - manifest:
      url: https://android.googlesource.com/platform/manifest
      files:
        - branch: main
          file: default.xml
        - branch: release/*
          file: default.xml
        - branch: release/*
          file: release.xml # for release branches whose manifest has another name
```

Every `check-interval` (60 seconds by default) each git-pusher fetches every branch of the manifest repository and reads the file on each matching branch that has it. When a release branch is created:

1. Within one `check-interval`, git-pusher adds the projects that only the new branch's manifest lists and starts pushing them; the first push of a project takes as long as its history. Projects it already pushes fetch the new branch on their next run (`push-interval`, 60 seconds by default) if their `fetch-ref-spec` covers it.
2. Wait for the branch, pin it and mount the pinned file:

   ```sh
   abfs ready -b release/2026-11 --branch-file release.xml --wait --timeout 2h -o pinned.xml
   abfs mount -b release/2026-11 -f pinned.xml --tmp-ws $MOUNT
   ```

Some things to know:

- A narrowed `fetch-ref-spec` has to cover the release branches too, for the projects and for the manifest project, which also gets `project-defaults`. Otherwise `abfs ready` reports `outside the git-pusher fetch-ref-spec`.
- A pattern pushes the projects of every branch it matches, and each check reads the manifest of every matching branch. Keep patterns to the branches you build.
- A deleted branch, a missing file or a manifest that fails to parse is skipped: the projects that only it listed stop being pushed, and what is already on the server stays. The other files are read as before. `Skipped` in `/info` lists them per repo.
- When two files list one project with different URLs, the first file in `files` decides, and the other URL is listed in `Skipped`.
- A change to `files` takes effect without restarting git-pusher or any project's pusher. A change to `project-defaults` or to an override restarts the pushers of the projects whose fetch settings it changes.

### git-pusher status

If you want more details, each git-pusher exposes an HTTP `/info` endpoint that returns JSON on the port we set in the git-pusher config above. Each git-pusher reports only its own share of the projects. You can use `jq` (`sudo apt-get install jq` or see https://jqlang.org/download/) to summarize the project info with something like below run on **each** of the git-pushers:

```sh
curl -s localhost:9998/info | jq '{
  total:   (.AllProjects | length),
  done:    ([.Projects[] | select(.State=="sleep" and .LastError=="")] | length),
  failed:  [.Projects[] | select(.LastError!="") | {Name, LastError}],
  repos:   [.Repos[] | {Name, State, LastSuccess, LastError, Skipped}]
}'
```

`failed` lists the projects whose last push failed on that git-pusher, with the error.

Build hosts and CI jobs that share a cache should mount the workspace at the same absolute path, or they share fewer cache entries and can replay links into another host's workspace. See [Mount at the same path on every host](../android-dev/WORKSPACES.md#mount-at-the-same-path-on-every-host).

Once your mount succeeds, you are ready to move to the [Android Developer docs](../android-dev/README.md) and try out a build before sharing with your other developers.

## Client cache

Each client keeps its objects in a local cache directory managed by cacheman. Two mechanisms keep it bounded.

**Eviction.** Objects that the CAS server also holds are tracked in an LRU. When the LRU passes 90% of `evict-threshold` (default 1 TiB, `0` turns eviction off), cacheman removes the least recently used objects until it is at 80%, in batches of up to 10,000 objects. Eviction starts on index writes, after uploads and at the maintenance pass every 3 hours. An evicted object is fetched from the server again when it is read. Set the threshold below the size of the cache disk and leave room for local-only objects (below). Global flags go before the subcommand:

```sh
abfs --evict-threshold 500GB config -w
```

**Local-only objects.** Objects that never reached the server are not evicted, since the client could not get them back. Most build outputs are uploaded together with the cache entry of their step, but some stay local: outputs of failed steps that are too big to upload with the build record, outputs of steps that run without tapping, and files hashed outside ninja steps. On a server with [roles](#give-roles-to-users), the build outputs of users who can't store build results stay local too. When no mount has been connected to the cache directory for 15 seconds, cacheman removes local-only files that were not written or kept alive in the last hour, except files that a cache entry from the last 8 hours refers to. It waits until pending uploads are done and the server is reachable, and pauses while a mount is connected. A ref or an object that the server refuses, such as a mount record under a name of someone else, stays pending until cacheman restarts, so nothing is removed until then. After cacheman starts it first waits 60 seconds, and it runs once each time the last mount goes away, or once an hour while nothing is mounted. Reading a file does not count as keeping it alive. Set `idle-local-gc: false` to turn this off. Clients in `remote-read-only` mode clean up from the mount every 15 minutes instead, and `local-only` clients are not cleaned up.

Limits:

* Trees and other objects (two per ninjago step) are not removed.
* A cache directory shared by builds that never leave a 15 second gap is not cleaned up.
* A workspace snapshot that never reached the server loses its local-only files once it is unmounted. Mounting it again by hash still works, but reading those files fails with "No such file or directory".

`abfs cacheman stats` shows the cache. Total Size is everything in the index and LRU Size is the evictable part, so the difference is roughly the local-only data. Mounts is the number of mounts connected. The command keeps updating until you stop it.

To start over, stop cacheman, remove the whole cache directory and run `abfs init` again. `abfs cacheman clean` removes single parts of the cache.
