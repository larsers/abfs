# ABFS / System Admin / Security

By default, the CAS server has no encryption, login or access control. Anyone who has network access to it can read and write any data, so firewall it. This page explains how to secure the server in three steps:

| Step | What it does | Flags of `abfs server` |
| --- | --- | --- |
| [TLS](#tls) | Encrypts the traffic, and lets clients check that they talk to the right server | `--tls-cert-file`, `--tls-key-file` |
| [Login](#login) | Refuses calls without a valid ID token. Needs TLS to protect the tokens | `--auth-enabled`, `--auth-audience` |
| [Roles](#roles) | Refuses users without a role, and limits what the others can do. Needs the login | `--roles-file` |

The steps are the same for the file-based server and the GCP server. [Limit who can use the server](GCP_SERVER.md#limit-who-can-use-the-server) has more details for the GCP server. If clients already use your server, follow [Turn on TLS, login and roles on a running server](#turn-on-tls-login-and-roles-on-a-running-server).

## TLS

You should choose a transport mode that satisfies your company's security requirements. You might choose to go without TLS if you are running everything inside the same isolated network.

| | **With TLS** | **Without TLS** |
| --- | --- | --- |
| Traffic between clients, git-pushers, and CAS server | Encrypted and clients verify the server's identity | Plaintext |
| Setup | A server certificate (ideally from a CA your clients already trust) | No certificates |
| Login and roles | **None** by default (TLS doesn't identify clients). You can [require a login](#login) | **None** by default. A login needs TLS to protect the tokens |

Based on your selection, you will need to provide different initialization instructions to your developers or anyone else using an ABFS client. So you should decide before onboarding clients because existing clients would all need to modify their configuration.

If you run a reverse proxy or other similar service that terminates TLS, you would still need to instruct clients to use the "With TLS" commands in [Set up a client](README.md#set-up-a-client) and [Run git-pusher](README.md#run-git-pusher) regardless of if you run TLS on the CAS server itself or not.

### Get a server certificate

ABFS clients will trust the operating system's CA store by default. If you use a server certificate that your client machines already trust, you won't need to distribute a certificate to all of the clients. Common sources:

* Your company's internal CA (if your clients already trust it)
* A public CA such as Let's Encrypt

If none of these are available, you can use a private CA and distribute a certificate to all of your clients.

Whichever option you use, the certificate must:

* Include the hostname that clients will use in their `--remote-servers` client configuration to connect to the CAS server. It's easiest to use a fully qualified name that all clients can use instead of a short name that only works within a specific network segment.
* Be a PEM file containing the server certificate followed by any intermediate certificates, plus a PEM private key.

### Start the server with TLS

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

### Renew certificates

New connections use renewed certificate files within a minute, so the server doesn't need a restart. Replace the files with a rename, so that the server never reads a half-written one. If the new files can't be loaded, it logs a warning and keeps using the previous certificate. It also logs a warning when the certificate has less than a quarter of its lifetime left.

Running clients reload the file of a private CA, which they get with `--root-ca-file`, in the same way. To move to a new private CA, first give clients a file with both the old and the new CA certificate, then renew the server certificate, and then remove the old CA certificate.

## Login

With `--auth-enabled`, the server refuses gRPC calls that don't carry a valid Google ID token with a verified email address. It can also accept [agents](#accept-google-cloud-agents) and the users of a [company login service](#accept-a-company-login-service). Only health checks need no token. A user with a valid token can read and write everything, unless you also [give roles to users](#roles).

Use this together with TLS. Without TLS, anyone on the network path can read a token and use it until it expires.

Add these flags after `server` in the start command (and before `file-based`, or `gcp` for the [GCP server](GCP_SERVER.md#limit-who-can-use-the-server)), with the audiences to accept separated by commas:

```sh
--auth-enabled --auth-audience https://abfs.example.com
```

The server needs outbound HTTPS access to `www.googleapis.com` to fetch the keys that verify the tokens. If a fetch fails, the server logs a warning and uses the previous keys until they are 6 to 7 hours old. After that, calls fail with `identity provider unavailable`, and clients keep retrying file downloads for up to an hour. The clock of the server must be right to within a minute.

The server logs refused logins with the address of the client and the reason, for example `Refused a login from 10.0.0.7: invalid token: the server does not accept the audience ["https://other.example.com"]`. For each address and reason, it logs the first refusal and then once a minute how many followed.

### Choose the audiences

The audience of a token says which service it was made for. What to list depends on the `auth-type` of your clients and git-pushers (see [Set up clients and git-pushers](#set-up-clients-and-git-pushers)):

* **gcpsa** (service accounts): the value of `auth-audience` in the client configuration. This can be any string, such as the URL of your server, but don't use one that belongs to another service.
* **gcpuser** (Google accounts of people): the OAuth client ID that was used to create the application default credentials of the user. `auth-audience` has no effect for these clients.

> [!WARNING]
> The audience keeps out tokens that were made for other services. It does not show that a user belongs to your company:
>
> * The owner of any Google Cloud project can get a token for any audience with a service account of that project.
> * `gcloud` has a client ID of its own that all its users share. If you list it, the server accepts the `gcloud` login of any Google account.
>
> So keep the server firewalled as you would without a login. With [roles](#roles), the server also refuses users that you don't list.

If you don't know the values, start the server with `--auth-audience '*'` for a while. It then accepts tokens that were made for any service, and logs each different audience once (up to 100). Replace the `*` with the values you expect from your clients.

### Set up clients and git-pushers

Clients need `--auth-type` before the `init` part of their command in [Set up a client](README.md#set-up-a-client), with `--auth-audience` for gcpsa, or `--oidc-issuer` and `--oidc-client-id` for oidc. Git-pushers need `--auth-type gcpsa` and `--auth-audience` before the `git-pusher` part of their command in [Run git-pusher](README.md#run-git-pusher). For the machine of a developer, see [One-Time Setup](../android-dev/README.md#one-time-setup). To check the token of a client, run `abfs test-client who-am-i` on it. It prints the user, the issuer of the token, and the roles if the server has a [roles file](#roles).

Where clients get their login from:

* **oidc**: each user runs `abfs login`, see [Accept a company login service](#accept-a-company-login-service). The login is saved in `login.json`, next to the client configuration of the instance. Anyone who can read this file can use the login.
* **gcpuser**: each user runs `gcloud auth application-default login`. Signing in to Cloud Workstations in the browser is not enough, because it gives no ID token.
* **gcpsa on a VM**: the service account of the VM.
* **gcpsa on GKE**: link the Kubernetes service account of the pod to a Google service account with the annotation `iam.gke.io/gcp-service-account`. Without the link there is no ID token.
* **gcpsa outside Google Cloud**: a service account key, or a Workload Identity Federation file that was made with `--service-account`. Save it as `~/.config/gcloud/application_default_credentials.json` of the user who runs cacheman or the git-pusher.

Both gcpuser and gcpsa use the application default credentials. Cacheman and the git-pusher pick up a changed login without a restart. When a login has ended, `abfs cacheman remote-ok`, `abfs doctor` and `abfs mount` say which command to run.

### Accept Google Cloud agents

An agent with an [Agent Identity](https://docs.cloud.google.com/iam/docs/agent-identity-overview) has a SPIFFE ID instead of an email address. To accept the agents of your organization, add their trust domain:

```sh
--auth-agent-trust-domain agents.global.org-<organization ID>.system.id.goog
```

For a project without an organization, it is `agents.global.proj-<project number>.system.id.goog`. The server refuses the agents of other trust domains.

* The tokens of agents need an audience from `--auth-audience`.
* Give agents a role with an `agent:` entry in the [roles file](#roles). Without a roles file, an agent can read and write everything.
* With [roles](#roles), agents can't save named workspaces, so they mount with `--tmp-ws`. This does not apply to agents with the role `admin`, or while the roles file has `audit: true`.
* On a server with ACLs for refs (`--acl-enabled`), agents have no access to refs and can't store build results, whatever the ACLs say.
* The server doesn't check the certificate that a token of an agent can be bound to. Someone who steals a token can use it until it expires, usually for an hour.
* The server fetches the keys for these tokens from `sts.googleapis.com`.

### Accept a company login service

The server can accept people who have no Google account, if they log in at an OpenID Connect service of your company:

```sh
--auth-oidc issuer=https://login.example.com,client-id=<client ID>,domain=example.com
```

* `issuer` is the `issuer` value in `<issuer>/.well-known/openid-configuration`, with the same slash at the end or none.
* `client-id` is the ID that the service gives to ABFS. The server only accepts tokens that were made for this ID. `--auth-audience` has no effect on them, not even `*`.
* `domain` is an email domain of your company. Repeat `domain=` for each one. The server refuses users of the service with an email in another domain, also in a subdomain.

You can repeat `--auth-oidc` to accept several login services, for example while you move from one to another. The same email address is the same user in all of them and in Google.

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
3. Upgrade the clients first, because an older version can't read the new settings and then runs with defaults. If the email address of a user changes with the move, they must unmount their workspaces before it, because on a server with roles the names of workspaces follow the email address. Then stop the builds, because uploads that are still in the queue would be lost, and run on each client:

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

   If the servers run without `--auth-enabled`, `abfs login` saves the login and says that the server does not ask for one yet.
4. If the servers run without `--auth-enabled`, set up the git-pushers and other machines too, and then restart the servers with `--auth-enabled`, `--auth-audience` and `--auth-oidc`.

Git-pushers and other machines can't use `auth-type: oidc`. They stay with `gcpsa`.

Whoever can change email addresses in the login service can act as any user with an email in the listed domains, including an ABFS admin.

For an email in one of the listed domains, the server only accepts a Google account that belongs to an organization. Otherwise someone who left the company could come back with a private Google account that has the old address.

The server needs outbound HTTPS access to the issuer and to the host in `jwks_uri` of its configuration. On machines without a public address, use Cloud NAT, or set `HTTPS_PROXY` in the environment of the server. The server also starts while the login service can't be reached, and fetches its configuration and keys when the first token arrives. An outage of the service affects only its users. If the settings are wrong, the server refuses the logins and logs the reason.

## Roles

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
| `writer` | The same as `reader`, and mount, build, and save their own workspaces and snapshots |
| `ci` | The same as `writer`, and store build results for everyone, also those of [Bazel and Buildbarn](REAPI.md#access), record builds under any `--ref-prefix` that doesn't start with `user/`, and run actions on ARES |
| `pusher` | The same as `reader`, and store sources and git refs. This is the role for git-pushers |
| `admin` | Everything, including the central configuration and removing build records |

* `user:` is the email of a person or a service account.
* `domain:` is the domain of a Google Workspace or Cloud Identity organization, without its subdomains. It covers the accounts that the organization manages, which have the domain in the hosted domain (`hd`) claim of their token. It doesn't cover service accounts, or a personal Google account with an email address in the domain. List those with `user:`.

  If an organization has several domains, this claim has the primary one, even for people whose email address is in another domain. So list the primary domain. For users of a [company login service](#accept-a-company-login-service), `domain:` is the domain of their email address.
* `agent:` is the SPIFFE ID of an [agent](#accept-google-cloud-agents). With `/*` at the end, it covers all agents below that path. Matching is case-sensitive. Before you go back to a server version without `agent:` entries, remove them from the file, because that version does not start with them.
* A user or agent in several lists, or with several matching entries, has all of these roles.

The server reads a changed file within a minute. A file from a Kubernetes ConfigMap [takes longer](GCP_SERVER.md#limit-who-can-use-the-server). Replace the file with a rename, so that the server never reads a half-written one. The server doesn't start if the file is invalid. If a later change makes it invalid, the server logs a warning and keeps using the previous roles.

Before you turn this on, note that:

* Developers no longer share build results with each other. They use the results of `ci` builds, and their own stay in their local cache.
* The workers of ARES (remote execution), buildman, and everyone who runs actions on ARES need `ci`.
* Nobody can write a ref with a slash at the start or the end of its name, or with two slashes in a row, not even an admin.
* The in-memory server doesn't check the hash of an object, so use roles there only for tests.
* On a machine that mounts right after cacheman has started, such as a CI node, wait for `abfs cacheman remote-ok` first. A mount also works while the server can't be reached, but if cacheman doesn't know the name of the user yet and the server doesn't answer within 2 seconds, the mount takes the OS user name and the server refuses its records. Cacheman then logs `The server refused the record`. Unmount and mount again.

### Try roles without refusing anything

Developers, CI jobs and git-pushers need different roles. If the server is already in use, try the file first:

1. Put `audit: true` into the file and start the server with `--roles-file`. The server then allows every call, and logs a warning about this at the start and once a day.
2. Let everyone work as usual, and search the server log for `Would refuse`. The message names the user, the call and the missing role. For each user and reason, the server logs the first call and then once a minute how many followed. Except for agents, the message ends with the hosted domain of the token, or says that it has none.

   Lines about workspaces and about mount and build records are normal in the trial, for everyone who mounts. With roles, these belong to the email of a user, but the clients use the OS user name until you remove `audit: true`. For example:

   ```
   Would refuse without audit: true: permission denied on PutRefs of "refs/abfs/mount/user/kim/1766300000000000000" in project "abfs-meta": kim@example.com needs a ref below refs/abfs/mount/user/kim=example.com/, because other names belong to other users (the hosted domain of the token is "example.com")
   ```

   The same goes for `needs the role admin to read the workspaces and snapshots of others`. Don't make these users `admin`, because an admin can change everything.

   Two kinds of mounts still fail after you remove `audit: true`: those of a client that is too old to know the names of a server with roles, and those of a CI job that mounts with `--ref-prefix user/<something>`. The mount records show both. This lists the mounts of the last week:

   ```sh
   abfs test-client search-ref -p abfs-meta -r refs/abfs/mount/user |
     awk -F'[ /]' -v since="$(date -d '7 days ago' +%s%N)" '$NF > since { print $2 }' |
     while read -r hash; do abfs inspect -j "$hash"; done |
     jq -r '[.ABFSVersion, .HostName, .UserName, .MetaRefPrefix] | @tsv' | sort -u
   ```

   Upgrade the clients whose version (first column) is older than that of the server. If the last column is not `user/<name in the third column>`, the mount used `--ref-prefix`. Change such a job to a prefix that doesn't start with `user/`, such as `ci/nightly`, and give its account the role `ci`.

   Also change a `--ref-prefix` that starts with a slash, for example `/ci` to `ci`, before you remove `audit: true`, because the server then refuses the mount and build records of such a job. The list above doesn't show these mounts, but the server log has `needs a ref name without a slash at the start` for them. On the [GCP server](GCP_SERVER.md), `abfs list-builds -r /ci` finds only the old build records, and `-r ci` only the new ones.
3. Add the missing accounts to the file. For example, for `Would refuse without audit: true: permission denied on PutObject: nightly@acme-ci.iam.gserviceaccount.com needs the role writer, ci or pusher`, add `user:nightly@acme-ci.iam.gserviceaccount.com` below `ci`.

   To check a `domain:` entry, let someone from that domain mount who has no `user:` entry. If the log then has `needs the role reader, writer, ci, pusher or admin` for them, the entry does not match. Compare it with the hosted domain in that line. If the token has none, no `domain:` entry can match, so list the account with `user:`.
4. When the only `Would refuse` lines left are for calls that you want to refuse, [copy the workspaces](#move-workspaces-to-the-new-names) and remove `audit: true`.

To add an account later, search the log for `Refused` in the same way. The server doesn't log refused calls as requests.

### Move workspaces to the new names

Without roles, and with `audit: true`, a workspace belongs to the OS user name on the client. When you remove `audit: true`, it belongs to the email of the user, in lower case and with `=` in place of `@`. Users then no longer see their old workspaces, so copy them right before that:

1. Upgrade all clients and run `abfs cacheman wait -t 600 && abfs cacheman restart` on them, so that cacheman finishes its uploads before it stops. The server refuses the workspaces, the snapshot refs and the mount and build records of older clients, because they still use the OS user name.
2. Ask everyone to run `abfs unmount --all`, and to wait with new mounts until you are done. A workspace keeps its name while it is attached to a mount, and so do the build records of the mount, so the server refuses what they save later. If a mount was forgotten, its user runs `abfs ws detach` and `abfs ws attach -s local-wins <workspace>` in the mount directory after step 4. That saves its changes under the new name. In a mount of an older client this doesn't work, so copy the changes out of it.
3. As a user with the role `admin`, copy the workspaces of each user with the commands below. There are two special cases:

   * If everyone has the same OS user name, as on many cloud workstations, `abfs ws list` shows the workspaces of all users before the change. Each user then has to tell you which ones are theirs. Copy them one at a time, for example with `OLD=user/feature-a` and `NEW=kim=example.com/feature-a`.
   * If two OS users log in with the same account, their workspaces get the same new name. Don't copy both to `NEW=kim=example.com`, because then a workspace of one replaces one of the other. Copy those of the second user one at a time and rename them, for example with `OLD=build/feature-a` and `NEW=kim=example.com/build-feature-a`.

   A copy replaces a workspace with the same name, so first check that there is nothing below the new name. This must print nothing:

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

Clients with the option `gc-keepalive` also write a ref for each snapshot, `refs/abfs/snapshot/user/<name>/<hash>`, which protects it from the [garbage collection](GCP_GC.md) of the GCP server for 30 days. You don't have to copy these refs. They protect the snapshot under the old name too, and `abfs ws snapshot --restore <hash>` works as before and writes a ref under the new name. To move them anyway, run the commands of step 3 with `REFS=refs/abfs/snapshot/user`. The 30 days of the copies start on the day of the copy.

Don't copy again after users have started to work with the new names, because that puts the old content back. The old names stay on the server, and only an admin can read them.

If you stop using roles, or put `audit: true` back, the clients use the OS user name again, and users see their workspaces as they were before the copy. The newer work is still there, under the email. To bring it back, do step 3 with `OLD` and `NEW` swapped. The check then prints the workspaces from before the first copy. The newer ones replace them.

## Turn on TLS, login and roles on a running server

If the clients connect without TLS, move them to TLS first. Without it, anyone on the network path can read their tokens. A server accepts either TLS or plaintext connections, so the way depends on the server.

### Move a GCP server to TLS

Run two sets of servers during the move:

1. Start a second set of servers with TLS on another address or port. Give them the same database, tables, bucket and other flags, such as `--gc`, as the first set.
2. Set up the clients and git-pushers as in step 1 of [Turn on the login and roles](#turn-on-the-login-and-roles). Add `--remote-servers <new address>:<port> --disable-tls=false` to the settings, and `--root-ca-file` if you use a private CA.
3. Stop the servers without TLS, and go on with step 2 of [Turn on the login and roles](#turn-on-the-login-and-roles).

With garbage collection, the collector refuses to condemn and delete while the number of server hosts differs from `--expected-replicas`. If the second set runs on other hosts, change `--expected-replicas` to the number of all hosts when you start them, and to the number of remaining hosts when you have stopped the first set. If you use `--max-replicas`, raise it for that time. See [Condemn mode](GCP_GC.md#condemn-mode).

### Move a file-based server to TLS

Clients can't connect from the restart of the server until they use TLS too:

1. Stop the builds and all work in mounted workspaces, and run `abfs cacheman wait -t 600` on each client.
2. Restart the server with TLS.
3. Restart the git-pushers without `--disable-tls`, and run this on each client. If you use a private CA, add `--root-ca-file` on both, on the clients before `config`:

   ```sh
   abfs --disable-tls=false config -w && abfs cacheman restart
   ```

### Turn on the login and roles

A server without `--auth-enabled` ignores tokens, so set up the clients and git-pushers first:

1. Stop the builds on each client until this step is done, because cacheman uses the new settings at once and drops the uploads that are still in its queue. For a company login service, run the commands in [Accept a company login service](#accept-a-company-login-service). Otherwise let cacheman finish its uploads, set `auth-type`, for gcpsa also `auth-audience`, and restart cacheman:

   ```sh
   abfs cacheman wait -t 600 &&
     abfs --auth-type gcpsa --auth-audience https://abfs.example.com config -w &&
     abfs cacheman restart &&
     abfs cacheman remote-ok
   ```

   If `abfs cacheman wait` times out, nothing has changed yet. Run the commands again. It also waits for the logs of builds and for failed steps with their inputs and outputs, up to 1 GiB per build, so it can take longer after a failed build.

   Git-pushers have no cacheman. Restart them with `--auth-type gcpsa` and `--auth-audience`.
2. Restart all servers with `--auth-enabled` and `--auth-audience`, and with `--auth-oidc` if you use a company login service.

   On a client that you missed, `abfs cacheman remote-ok` now fails with `missing authorization header`. The client can only read what is in its cache, and the server refuses its uploads, so `abfs cacheman wait` fails too. To keep these uploads, restart the servers without `--auth-enabled` until you have done step 1 on the client. Otherwise do step 1 without `abfs cacheman wait`. The server then never gets the cache entries and records that the client queued since the restart of the servers. The files stay in the local cache.

   With a company login service, the first `abfs cacheman restart` on such a client fails after two minutes, because the server refuses the client. Cacheman has restarted anyway, so go on with the command after it.
3. Run `abfs test-client who-am-i` on a few clients. It prints the user that the server sees, and the issuer of the token.
4. Add `--roles-file` with `audit: true`, and go on with [Try roles without refusing anything](#try-roles-without-refusing-anything).
