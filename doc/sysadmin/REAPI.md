# ABFS as a Bazel Remote Cache

The ABFS server can serve the cache services of the [Remote Execution API](https://github.com/bazelbuild/remote-apis). Bazel then stores its build outputs in the same CAS as your source code.

## Start the server

First run `abfs server gcp init`, also on an existing database. It creates the Bigtable tables that the cache needs. Then add `--reapi-enabled` to your server command. It is off by default.

```sh
PROJECT=
INSTANCE=
BUCKET=
abfs server gcp init --project $PROJECT --instance $INSTANCE --bucket $BUCKET
abfs server --port 50051 --reapi-enabled gcp --project $PROJECT --instance $INSTANCE --bucket $BUCKET
```

The cache uses the same port, TLS setup and access checks as the ABFS service. See the [GCP server doc](GCP_SERVER.md) for the other server flags.

### Memory

On top of what the server needs for ABFS clients, the cache has three memory budgets: 2 GiB for uploads, 1 GiB to cut large files and 1 GiB for reads that hold a whole blob in memory. A batch read counts twice the size of its blobs, because gRPC copies them for the response, and an action result or an output directory tree counts its size. Requests above these limits wait. Decoders are not counted, as for the reads of ABFS clients: each read of a stored blob holds about 3 MiB for its decoder while it runs. A ByteStream read takes nothing from the budgets and holds its decoder for as long as the client reads, so size the server memory for the number of downloads that run at once.

### Local disk

The server keeps each upload that Bazel sends by SHA-256 in a temporary file until it is complete, if it is above 1 MiB. Files that Buildbarn stores in chunks need no temporary file. Give the server enough local disk for all large uploads that run at the same time, up to 128 per server. The files go to the directory in `TMPDIR`, or to `/tmp`. Make sure that this directory is on a disk and not in memory.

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
* It can't download a cached file above 2 GB to a local disk. If its output base is on the ABFS mount, it can with `--remote_verify_downloads=false`.

Use SHA-256 if one of them affects your build.

## Remote execution with Buildbarn

[Buildbarn](https://github.com/buildbarn) can run the build steps and keep all its data in ABFS. Use the address of the ABFS server for `chunkStorage`, `chunkMappingStorage` and the action cache in the configuration of its scheduler and workers. Bazel uses ABFS as its `--remote_cache` and the Buildbarn scheduler as its `--remote_executor`.

Buildbarn moves files of about 4 MB (4,063,232 bytes) or more in chunks of about 2 MB:

* When a worker stores a large output, the server joins the chunks. ABFS clients and Bazel see one file.
* When a worker reads a large file that has no chunks yet, the server cuts it. The first read of such a file takes longer.

The chunks are a second copy of the file. The [garbage collector](GCP_GC.md#root-classes) removes them some time after their last use. Without it they stay, so plan storage for two copies of each large file that a build step reads or writes.

Recommended settings:

* Set `cdcParameterCache` next to `chunkStorage` in the configuration of Buildbarn. Without it, Buildbarn asks the server for its capabilities each time it reads a file.
* Set `chunkMappingCache` and `chunkCache` in the same place, above all for workers with a virtual build directory (FUSE or NFS). Without them, such a worker asks the server for the list of chunks and for a whole chunk each time a build step reads a part of a large file.
* Keep the entries of `chunkMappingCache` for minutes. The garbage collector can remove chunks that Buildbarn still remembers after days.
* `chunkCache` holds up to about 4 MB per entry in memory. Choose its `cacheSize`, the number of entries, to fit the worker.
* Set `--remote_retries=20` in Bazel. By default, Bazel gives up after about 3 seconds, and a restart of the ABFS server fails the build. With 20 retries, the build survives about a minute without the server.
* Leave `--experimental_remote_cache_chunking` off in Bazel. Bazel 9.3.3 uses older calls for it that the server doesn't have, and uploads of large files then fail.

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
* Lists of more than 100,000 chunks, so a Buildbarn worker can't store an output above about 200 GB

The in-memory and file-based servers support only Git SHA-1 and don't work with Buildbarn, because they don't cut files.

The server is only the cache and doesn't run build actions.
