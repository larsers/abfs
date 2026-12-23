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
> By default, the CAS server has no encryption, login or access control. Anyone who has network access to it can read and write any data. Please ensure it is firewalled appropriately. [SECURITY.md](SECURITY.md) describes how to use TLS, require a login and limit what each user can do.

Decide now whether to use [TLS](SECURITY.md#tls) and a [login](SECURITY.md#login), because every client needs other settings for them. You can add [roles](SECURITY.md#roles) to a login. Go without all three only if everything runs inside the same isolated network.

The command below starts the server without them. Their flags go before `file-based`. For TLS, [get a certificate](SECURITY.md#get-a-server-certificate) and add `--tls-cert-file <path> --tls-key-file <path>`. The output must then include "TLS enabled."

Fill in `SERVER_DIR` and start the server:

```sh
SERVER_DIR=
mkdir -p "$SERVER_DIR"
# sample rate of 1 will log every request
LOG_SAMPLE_RATE=.01
# Can use any available port, 50051 is just an example
abfs server --port 50051 --log-sample-rate $LOG_SAMPLE_RATE file-based --local-dir "$SERVER_DIR"
```

If the server requires a login, clients and git-pushers need more flags in the commands below, see [Set up clients and git-pushers](SECURITY.md#set-up-clients-and-git-pushers).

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

If the server has [roles](SECURITY.md#roles), the account of this client needs the role `admin`.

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

This can always be changed later interactively with `abfs edit config:clients/configs`.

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

    If the server has [roles](SECURITY.md#roles), `put-ref` needs the role `pusher` or `admin`.

3. Check that the ref is there. This prints the commit hash followed by `refs/heads/stable-abfs`:

    ```sh
    echo refs/heads/stable-abfs | abfs test-client get-ref -s gerrit.googlesource.com -p git-repo
    ```

To update `repo` later, repeat these steps.

## First Mount

Unfortunately git-pusher does not yet have a great way to tell when it is complete and ready for clients to start mounting the source code. This is an area we need to improve. It could take a few days for the push to complete depending on the size of your git history and the number and size of your git-pusher servers.

The easiest way is usually just to try it out on your client machine and see which projects are still missing:

```sh
MOUNT=mnt
mkdir $MOUNT
abfs mount --branch android-latest-release --tmp-ws $MOUNT
```

Projects that haven't been pushed yet are reported as `project <name>: remote branch <revision> not found in upstream <server>/<name>`, followed by a `Failing projects:` list.

A failed mount stays mounted, so unmount it before you try again:

```sh
abfs unmount -k $MOUNT
```

If you want more details, each git-pusher exposes an HTTP `/info` endpoint that returns JSON on the port we set in the git-pusher config above. You can use `jq` (`sudo apt-get install jq` or see https://jqlang.org/download/) to summarize the project info with something like below run on **each** of the git-pushers:

```sh
curl -s localhost:9998/info | jq '{
  total:   (.AllProjects | length),
  done:    ([.Projects[] | select(.State=="sleep" and .LastError=="")] | length),
  failed:  [.Projects[] | select(.LastError!="") | {Name, LastError}],
  repos:   [.Repos[] | {Name, State, LastSuccess, LastError}]
}'
```

Then it's ready when `done == total`, `failed` is empty and every repo has a `LastSuccess`.

Once your mount succeeds, you are ready to move to the [Android Developer docs](../android-dev/README.md) and try out a build before sharing with your other developers.

## Client cache

Each client keeps its objects in a local cache directory managed by cacheman. Two mechanisms keep it bounded.

**Eviction.** Objects that the CAS server also holds are tracked in an LRU. When the LRU passes 90% of `evict-threshold` (default 1 TiB, `0` turns eviction off), cacheman removes the least recently used objects until it is at 80%, in batches of up to 10,000 objects. Eviction starts on index writes, after uploads and at the maintenance pass every 3 hours. An evicted object is fetched from the server again when it is read. Set the threshold below the size of the cache disk and leave room for local-only objects (below). Global flags go before the subcommand:

```sh
abfs --evict-threshold 500GB config -w
```

**Local-only objects.** Objects that never reached the server are not evicted, since the client could not get them back. Most build outputs are uploaded together with the cache entry of their step, but some stay local: outputs of failed steps that are too big to upload with the build record, outputs of steps that run without tapping, and files hashed outside ninja steps. On a server with [roles](SECURITY.md#roles), the build outputs of users who can't store build results stay local too. When no mount has been connected to the cache directory for 15 seconds, cacheman removes local-only files that were not written or kept alive in the last hour, except files that a cache entry from the last 8 hours refers to. It waits until pending uploads are done and the server is reachable, and pauses while a mount is connected. A ref or an object that the server refuses, such as a mount record under a name of someone else, stays pending until cacheman restarts, so nothing is removed until then. After cacheman starts it first waits 60 seconds, and it runs once each time the last mount goes away, or once an hour while nothing is mounted. Reading a file does not count as keeping it alive. Set `idle-local-gc: false` to turn this off. Clients in `remote-read-only` mode clean up from the mount every 15 minutes instead, and `local-only` clients are not cleaned up.

Limits:

* Trees and other objects (two per ninjago step) are not removed.
* A cache directory shared by builds that never leave a 15 second gap is not cleaned up.
* A workspace snapshot that never reached the server loses its local-only files once it is unmounted. Mounting it again by hash still works, but reading those files fails with "No such file or directory".

`abfs cacheman stats` shows the cache. Total Size is everything in the index and LRU Size is the evictable part, so the difference is roughly the local-only data. Mounts is the number of mounts connected. The command keeps updating until you stop it.

To start over, stop cacheman, remove the whole cache directory and run `abfs init` again. `abfs cacheman clean` removes single parts of the cache.
