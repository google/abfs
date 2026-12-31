# Protobuf

Google recommends keeping Java Protos in a separate package from hand-written Java Source, so we have a similar setup here for our Go Protos.

## First time setup

Install the compiler

``` bash
apt install -y protobuf-compiler
```

Install the go plugins, using the versions listed in the `doc.go` of the proto directory you are regenerating. For `shared/remote/grpc/proto` (`abfs.proto`):

``` bash
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.11
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.0
```

For `ares/grpc/proto` (`ares.proto`), `doc.go` lists protoc-gen-go v1.28.1 and protoc-gen-go-grpc v1.2.0.

Update your PATH so that the protoc compiler can find the plugins:

``` bash
export PATH="$PATH:$(go env GOPATH)/bin"
```

This also needs to be in your path for all future proto regeneration so you might want to add it to your shell startup script with something like below.

``` bash
echo 'export PATH="$PATH:$(go env GOPATH)/bin"' >> ~/.bashrc
```

## Regenerate after a proto file change

Run this from the proto directory (this one, or `ares/grpc/proto`):

``` bash
go generate .
```

The `go:generate` line in `doc.go` has the full `protoc` command. The `.proto`
files have no `go_package` option, because protoc-gen-go embeds it in the
generated descriptor; the Go import path is passed with `M` flags instead.
`doc.go` also lists the protoc-gen-go and protoc-gen-go-grpc versions the
checked-in code was generated with; install those versions to avoid unrelated
diffs.

## New Dependency

If you add a dependency to a third party package, you will need to modify the `protoc` command in `doc.go`. Something like below will need to be added that uses `go list` to read the directory and then passes that directory to `protoc` via the `proto_path` flag.

``` bash
# Add the module to go.mod if it isn't there yet
go get github.com/googleapis/googleapis
# This enables google proto imports by finding the path of googleapis protos from go.mod
GOOGLEAPIS_DIR=$(go list -f '{{.Dir}}' -m github.com/googleapis/googleapis)
protoc ... --proto_path=$GOOGLEAPIS_DIR ...
```
