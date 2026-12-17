# Protobuf

Regenerate after a change of the proto file. Run this from this directory, with `protoc` and `protoc-gen-go` as in [the ABFS protos](../../../shared/remote/grpc/proto/README.md). `GOOGLEAPIS_DIR` is a checkout of https://github.com/googleapis/googleapis, which is only needed for imports.

```sh
GOOGLEAPIS_DIR=
REMOTE_APIS_DIR=$(go list -f '{{.Dir}}' -m github.com/bazelbuild/remote-apis)
protoc --go_out=. --go_opt=paths=source_relative \
    --proto_path=. --proto_path=$REMOTE_APIS_DIR --proto_path=$GOOGLEAPIS_DIR \
    two_phase_caching.proto
goimports -w two_phase_caching.pb.go
```
