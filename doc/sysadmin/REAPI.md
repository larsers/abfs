# ABFS as a Bazel Remote Cache

The ABFS server can serve the cache services of the [Remote Execution API](https://github.com/bazelbuild/remote-apis). Bazel then stores its build outputs in the same CAS as your source code.

## Start the server

Add `--reapi-enabled` to your server command. It is off by default.

```sh
SERVER_DIR=
abfs server --port 50051 --reapi-enabled file-based --local-dir "$SERVER_DIR"
```

The cache uses the same port, TLS setup and access checks as the ABFS service. See the [System Admin doc](README.md#cas-server) for the other server flags.

## Run Bazel

You need Bazel 8.7.0 or later in the 8 series, or 9.2.0 or later. Older versions don't support Git SHA-1, the hash that ABFS uses.

```sh
SERVER=
bazel --digest_function=GITSHA1 build \
  --remote_cache=grpc://$SERVER:50051 \
  --remote_instance_name=my-project \
  //...
```

* `--digest_function` is a startup option, so it goes before `build`.
* Use `grpcs://` if clients connect with TLS.
* Results are separate for each `--remote_instance_name`. The files themselves are shared.
* Add `--remote_download_outputs=toplevel` or `--remote_download_outputs=minimal` to leave outputs on the server.

Or put the options in `.bazelrc`:

```
startup --digest_function=GITSHA1
build --remote_cache=grpc://abfs.example.com:50051
build --remote_instance_name=my-project
```

## Build on an ABFS mount

Bazel can take file hashes from the mount. A fully cached build then reads no source file.

```sh
bazel --digest_function=GITSHA1 \
  --unix_digest_hash_attribute_name=user.casfs_bin_hash \
  build --remote_cache=grpc://$SERVER:50051 --remote_instance_name=my-project //...
```

Both options before `build` are startup options.

The build fails if another program has a changed source file mapped for writing at that moment. Close that program and build again.

## Access

> [!WARNING]
> Without ACLs, every client that can reach the server can store results, and other builds will use them. Only run it on a trusted network.

With `--auth-enabled --acl-enabled`, a user needs the right to write map results to store build results. Reading them doesn't need that right.

## Disk space

The file-based server never deletes anything. Plan the disk for a cache that keeps growing. A GCP server can remove old results with its [garbage collector](GCP_GC.md#root-classes).

## Limits

The server refuses:

* Results with a nonzero exit code
* Plain SHA-1 and SHA-256 digests
* Compressed blobs, so leave cache compression off in Bazel

Bazel 9.3.3 has these limits with Git SHA-1:

* It crashes when it uploads an output directory (`declare_directory`) that was built locally.
* It crashes when it has to hash a file above 2 GB itself. This doesn't happen when its output base is on the ABFS mount, which you set with the startup option `--output_user_root`.
* It can download a cached file above 2 GB only with `--remote_verify_downloads=false`.

The server is only the cache and doesn't run build actions.
