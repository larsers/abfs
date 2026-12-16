# ABFS as a Bazel Remote Cache

The ABFS server can serve the cache services of the [Remote Execution API](https://github.com/bazelbuild/remote-apis). Bazel then stores its build outputs in the same CAS as your source code.

## Start the server

First run `abfs server gcp init`, also on an existing database. It creates the Bigtable table that the cache needs. Then add `--reapi-enabled` to your server command. It is off by default.

```sh
PROJECT=
INSTANCE=
BUCKET=
abfs server gcp init --project $PROJECT --instance $INSTANCE --bucket $BUCKET
abfs server --port 50051 --reapi-enabled gcp --project $PROJECT --instance $INSTANCE --bucket $BUCKET
```

The cache uses the same port, TLS setup and access checks as the ABFS service. See the [GCP server doc](GCP_SERVER.md) for the other server flags.

### Local disk

The server keeps each SHA-256 upload above 1 MiB in a temporary file until it is complete. Give the server enough local disk for all large uploads that run at the same time, up to 128 per server. The files go to the directory in `TMPDIR`, or to `/tmp`. Make sure that this directory is on a disk and not in memory.

## Run Bazel

```sh
SERVER=
bazel build \
  --remote_cache=grpc://$SERVER:50051 \
  --remote_instance_name=my-project \
  //...
```

* Use `grpcs://` if clients connect with TLS.
* `--remote_timeout` limits each whole upload or download, 60 seconds by default. Raise it if your build has files of more than about 1 GB, for example `--remote_timeout=600`.
* Results are separate for each `--remote_instance_name`. The files themselves are shared.
* Add `--remote_download_outputs=toplevel` or `--remote_download_outputs=minimal` to leave outputs on the server.

Or put the options in `.bazelrc`:

```
build --remote_cache=grpc://abfs.example.com:50051
build --remote_instance_name=my-project
```

Bazel uses SHA-256 by default, and this is the right choice for most builds. ABFS names files by Git SHA-1. The server learns the SHA-256 hash of a file when a client uploads it, so a file that is already in ABFS is uploaded once more. It is not stored twice.

## Build on an ABFS mount

With Git SHA-1, Bazel can take file hashes from the mount. A fully cached build then reads no source file, and files that are already in ABFS are not uploaded.

```sh
bazel --digest_function=GITSHA1 \
  --unix_digest_hash_attribute_name=user.casfs_bin_hash \
  build --remote_cache=grpc://$SERVER:50051 --remote_instance_name=my-project //...
```

Both options before `build` are startup options. In `.bazelrc` they go on a `startup` line.

You need Bazel 8.7.0 or later in the 8 series, or 9.2.0 or later. Older versions don't support Git SHA-1.

Builds with SHA-256 and builds with Git SHA-1 don't share results.

The build fails if another program has a changed source file mapped for writing at that moment. Close that program and build again.

Bazel 9.3.3 has these limits with Git SHA-1:

* It crashes when it uploads an output directory (`declare_directory`) that was built locally.
* It crashes when it has to hash a file above 2 GB itself. This doesn't happen when its output base is on the ABFS mount, which you set with the startup option `--output_user_root`.
* It can download a cached file above 2 GB only with `--remote_verify_downloads=false`.

Use SHA-256 if one of them affects your build.

## Access

> [!WARNING]
> Without ACLs, every client that can reach the server can store results, and other builds will use them. Only run it on a trusted network.

With `--auth-enabled --acl-enabled`, a user needs the right to write map results to store build results. Reading them doesn't need that right.

## Disk space

The server deletes nothing by itself. Its [garbage collector](GCP_GC.md#root-classes) removes results and blobs that no build used for a while.

## Limits

The server refuses:

* Results with a nonzero exit code
* Digests other than SHA-256 and Git SHA-1
* Compressed blobs, so leave cache compression off in Bazel

The in-memory and file-based servers support only Git SHA-1.

The server is only the cache and doesn't run build actions.
