# ABFS / Android Developer

## First Run

### Prerequisites

* Ensure you have ABFS and CASFS installed from the main [README doc](../../README.md).
* Ensure that you have already set up your machine for Android development and installed the required packages, see https://source.android.com/docs/setup/start#install-packages.

### One-Time Setup

Your ABFS System Admin will provide you with the `SERVER` value that you need to use below and potentially other flags. The important part is knowing whether your client should use TLS (or not).

This `init` step will start a background ABFS cache manager (cacheman) as a systemd process on your machine.

<details>
<summary>With TLS and Certificate File</summary>

If your ABFS System Admin provided you with a certificate file, you can either add it to your system trust store or only configure it to be used by ABFS. Choose one of these options:

**Add .crt to system trust store**

```sh
sudo cp ca.crt /usr/local/share/ca-certificates/abfs-ca.crt
sudo update-ca-certificates
```

Then run the normal init command after providing the proper `SERVER` value.

```sh
SERVER=
abfs --remote-servers $SERVER:50051 init
```

**Use .crt only for abfs**

```sh
CRT_INSTALL_PATH=/etc/abfs/ca.crt
sudo install -D -m 644 ca.crt $CRT_INSTALL_PATH
```

Then run the init command providing both the `SERVER` and the `CRT_INSTALL_PATH`:

```sh
SERVER=
abfs --remote-servers $SERVER:50051 --root-ca-file $CRT_INSTALL_PATH init
```

</details>

<details>
<summary>With TLS but no Certificate File</summary>

If your ABFS System Admin instructs you to use TLS but you don't need to install a certificate, just provide the `SERVER` below and use this command:

```sh
SERVER=
abfs --remote-servers $SERVER:50051 init
```

</details>

<details>
<summary>Without TLS</summary>

If your ABFS System Admin instructs you to not use TLS, just provide the `SERVER` below and use this command:

```sh
SERVER=
abfs --remote-servers $SERVER:50051 --disable-tls init
```

</details>

If there are issues, you need to check `abfs cacheman tail` to debug and then can run `abfs cacheman restart` after attempting any fixes.

If your server needs a Google login (`auth-type: gcpuser`), run `gcloud auth application-default login`. Your company can let this login end after some hours. `abfs cacheman remote-ok` then prints `Your Google login has ended` and the command to run. cacheman uses the new login by itself, without a restart. Until then, `abfs ws` shows that your workspace is not saved.

If your server uses the login service of your company (`auth-type: oidc`), add the settings from your ABFS System Admin to the `init` command, then log in:

```sh
SERVER=
ISSUER=     # for example https://login.example.com
CLIENT_ID=
abfs --remote-servers $SERVER:50051 --auth-type oidc --oidc-issuer $ISSUER --oidc-client-id $CLIENT_ID init
abfs login
```

`abfs login` opens your browser, or prints an address to open. Over ssh or on a Cloud Workstation, the browser can't open the last page. Copy the whole address of that page, paste it into the terminal and press Enter. The command ends with `Logged in as` and your email address.

The login is renewed by itself. When it ends, `abfs cacheman remote-ok`, `abfs doctor` and `abfs mount` tell you to run `abfs login` again. cacheman uses the new login without a restart. A build that runs when the login ends can fail, so log in again before a very long one. `abfs logout` deletes the login from the machine.

### Mount

This will create a workspace named `dev` and mount it onto your machine. Any source changes you make will be persisted to the remote ABFS cache so you can unmount safely and remount at a later time. Replace `android-latest-release` with your branch name.

```sh
MOUNT=mnt
mkdir $MOUNT
abfs mount --ws dev --branch android-latest-release $MOUNT
```

This example mounts at a path relative to the current directory, which is fine on
one machine. Hosts that share a cache should mount the workspace at the same
absolute path. See
[Mount at the same path on every host](WORKSPACES.md#mount-at-the-same-path-on-every-host).

If your tree comes from a layered manifest (includes, include groups, `remove-project`,
`extend-project`) or you add local manifests, see
[Manifests and tree layouts](../sysadmin/MANIFESTS.md).

### Build

Replace the below commands with your desired `lunch` target and build goal.

```sh
cd $MOUNT
source build/envsetup.sh
lunch aosp_cf_x86_64_only_phone-aosp_current-userdebug
m droid
```

If your Android tree sits in a subdirectory of the workspace (for example `android/`), run these
commands in that directory. See [Manifests and tree layouts](../sysadmin/MANIFESTS.md).

On Android 15 QPR1 and later and on Android 16 r1 and r2, Soong passes nsjail a bind mount
named `{ABFS_DIR}` that nothing fills in, so `lunch` would fail with `Couldn't mount '{ABFS_DIR}'`.
On those releases `abfs setup` moves `prebuilts/build-tools/linux-x86/bin/nsjail` to
`nsjail.real` in each Android tree of the workspace and puts a wrapper in its place that fills
in the ABFS cache directory, so `repo status` lists `nsjail` as changed. `repo sync` puts the
originals back while it syncs and the wrappers back after it; if the sync fails, run
`abfs setup` to wrap nsjail again.

At the beginning of your build, you should ensure `SOONG_NINJA=ninjago` and this log line from ninjago are output:

```
# example `m` output
Running product configuration...
============================================
...
SOONG_NINJA=ninjago
...
============================================
...
ninja: Starting ABFS build with ninjago to build out/soong/build.aosp_cf_x86_64_only_phone.ninja... 
```

With `m`, `ninjago` is required to use the remote cache of ABFS so you need to debug if it isn’t being used. To use Siso in place of it, see [Build with Siso](#build-with-siso). You can manually set `SOONG_NINJA=ninjago` if the automated setup isn't working.

If your target has been built before, you should have some cache hits and see a line like this printed at the end of both ninja phases:

```
# example `m` output
...
warning: ninja: Evaluation took 1m25.840705899s, fail: 0, cache: hits: 192249, misses: 0, ratio: 100.000, not looked up: 0
...
```

#### Build metadata

Android builds put `BUILD_USERNAME` and `BUILD_NUMBER` into `build.prop`, into the Kati
cache key and into binaries that carry a version symbol. Builds share these cache entries only
when both values are the same. `abfs setup` writes `vendor/abfs/vendorsetup.sh`, which
`source build/envsetup.sh` reads and which sets them (and `BUILD_HOSTNAME` and
`BUILD_DATETIME`) to fixed values unless they are already set. The values do not apply when:

* the build does not run `source build/envsetup.sh` first, for example a script that calls
  `build/soong/soong_ui.bash` directly;
* the tree has an `allowed-vendorsetup_sh-files` file that does not list
  `vendor/abfs/vendorsetup.sh`;
* the environment already sets them, for example a CI system that sets `BUILD_NUMBER` for
  every job.

In those cases, set `BUILD_USERNAME` and `BUILD_NUMBER` yourself to values that stay the same
across builds. At the end of the build, ninjago prints the values it saw and warns when
`BUILD_NUMBER` was not set, because soong_ui then derives it from the user name:

```
# example `m` output
...
ninja: Build metadata: BUILD_USERNAME=abfs-builder BUILD_NUMBER=eng
...
```

The build date and host name do not affect cache hits, so a cached `build.prop` keeps the
date and host of the build that produced it.

In containers, the container runtime sets `HOSTNAME`, and CI systems add variables for every
job. soong_ui writes the whole environment to a file that Soong analysis reads, so with
ninjago that step misses the cache whenever any variable differs.
`ignore-soong-env-avail: true` in the client config keeps that step cached. Soong then does not
notice when a variable that it reads changes, so leave the setting off when your builds change
such variables between runs.

### Build with Siso

[Siso](https://chromium.googlesource.com/build/+/refs/heads/main/siso/) can use ABFS as its cache in place of `ninjago`. The mount serves it, and the results go to the same ABFS server. You need a Siso version that has the experiment `expand-phony-trigger-inputs`, and `rbetap` on your `PATH`. `make install-client` installs only a version of it without cgo, `rbetap-no-cgo`. Run `make rbetap` to install `rbetap` next to it. Update in this order: first the ABFS servers (ask your ABFS System Admin), then `abfs` and `cacheman` on the client, and only then turn the setting on in mounts. An older server or `cacheman` cannot store the results. Restart `cacheman` after an update: a mount with the setting does not start if its `cacheman` is older than `abfs`.

Mount with `--mount-reapi`, which is a global flag and comes before `mount`, or set `mount-reapi: true` in the config file. It cannot be combined with `rbe-remote`. The mount then has a second socket, `.abfs-reapi.sock`.

```sh
abfs --mount-reapi mount --ws dev --branch android-latest-release $MOUNT
```

Start Siso in the root of the mount with these settings:

```sh
cd $MOUNT
export ABFS_MOUNTDIR=$PWD
export SISO_EXPERIMENTS=two-phase-caching,expand-phony-trigger-inputs
export SISO_TAP_COMMAND=rbetap
siso ninja \
  -abfs_endpoint=unix://$PWD/.abfs.sock \
  -reapi_address=unix://$PWD/.abfs-reapi.sock \
  -reapi_insecure \
  -re_exec_enable=false \
  -re_cache_enable_write \
  ...
```

* Leave out `-re_cache_enable_write` if the build should only use results and not store any.
* Don't set `-local_cache_enable`. Results from that cache are not checked against the mount.
* Siso must run as the same user as the mount, and the mount must see its process ID. Containers have to share the process namespace. Otherwise nothing is cached, and the log of the mount says so.
* Only steps that a Siso process connected to `.abfs-reapi.sock` started, also through other processes, are cached. Steps of other tools on the mount, or of a Siso that uses another cache, get all their reads from `rbetap`, as without the setting, and the mount keeps nothing of them.
* Steps that have a remote platform in the Siso configuration are not cached. Remove the platforms if the build has no remote execution.

Builds share results only if their Siso processes have the same environment, because it is part of each cache key. Start Siso with only the variables that it and your build need, such as `OUT_DIR`:

```sh
env -i HOME="$HOME" PATH="$PATH" \
  ABFS_MOUNTDIR="$ABFS_MOUNTDIR" \
  SISO_EXPERIMENTS="$SISO_EXPERIMENTS" \
  SISO_TAP_COMMAND="$SISO_TAP_COMMAND" \
  siso ninja ...
```

`HOME`, `USER`, `HOSTNAME`, `TOP` and `CIPD_PROXY_URL` may differ, and so may the path of the mount. All other variables count, also `PATH` and those of a login session, such as `SSH_CONNECTION` and `SHLVL`. If one build gets no hits from another, compare the environments. The log of the mount shows the hash for each Siso process.

If a step runs again and you don't know why, mount with `abfs --mount-reapi mount --debug ...`. The log of the mount then has a line for each stored result that the mount rejected, with the reason and the first path that differs. There is no line for a result that only Siso rejected. For example, the mount does not know the SHA-256 of a source file that was just edited. It then returns the result, and Siso compares the file itself. The log also tells, without `--debug`, why the result of a step was not stored.

In builds that set an OpenTelemetry meter provider, the mount counts these events:

| Metric | Labels | Value |
| --- | --- | --- |
| `abfs.mount.reapi.results_stored` | | Results of steps that were stored |
| `abfs.mount.reapi.results_refused` | `reason` | Results of steps that were not stored, such as `no_tap_record` if `rbetap` did not run, or `input_changed` |
| `abfs.mount.reapi.results_dropped` | `reason` | Stored results that a lookup did not return, such as `source` for a source file that differs, or `extra_read` for a listing or a file that Siso does not know of |
| `abfs.mount.reapi.refreshes` | | Lookups that asked the server because no result on the node matched |
| `abfs.mount.reapi.scratch_size` | | Bytes of uploads that the mount keeps on disk for the running Siso processes |
| `abfs.mount.reapi.tap_records_dropped` | | Records of what a step read and wrote that were dropped because there were too many. Their results are not stored |

Some steps run more often than with `ninjago`:

* Steps that read a file that changes while they run are not cached. A change that is undone before the step ends is not noticed.
* Steps that run in the sandbox of Siso are not cached, because the mount does not see what they read.
* Steps that read and write more than 262,144 paths, not counting the paths that the mount ignores, are not cached.
* Steps that read `out/build_date.txt` or `out/soong/build_date.txt` run again when the date changes.
* Steps that leave a file in the mount that Siso does not take for an output are not cached. Siso ignores files in `TMPDIR`, so set it to `out/soong/.temp`, as Soong does, or to a directory outside of the mount.
* If you mount again and keep the output directory, Siso downloads the outputs that it has to compare.
* If the mount stops during a build, start Siso again as well.
* Outputs from the cache are loaded when something reads them first. If the server collects garbage, set `gc-keepalive: true` for a mount that stays up for days, or use a workspace. Otherwise the server can delete outputs that the mount has not loaded yet, and reading them fails.

A file that a step deletes is not deleted when the result comes from the cache.

A step whose output depends on whether a source directory is a link (`test -L`, `cp -a`, `tar`) can get a result that was made when it was not, after the directory was replaced by a link to a directory with the same files. Siso has the same limit with any remote cache, and the mount is not told when a step looks at a directory.

### Sync

`repo` and `git` are expected to work normally. Try syncing:

```sh
repo sync
```

### Remount

Just to try out the normal flow, you can `unmount` and `remount`:

```sh
cd ..
abfs unmount $MOUNT
abfs remount --ws dev $MOUNT
```

Now your tree with all of your changes will be back. See the [Workspace docs](WORKSPACES.md) for more details.
