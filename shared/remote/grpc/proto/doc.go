// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package proto contains the generated gRPC code for the ABFS service.
package proto

// abfs.proto deliberately has no go_package option: protoc-gen-go would embed it
// in the generated descriptor, pinning the module path into the .pb.go file
// where it cannot be rewritten. The import path is passed with M flags below
// instead. Generated with protoc v3.21.12, protoc-gen-go v1.36.11 and
// protoc-gen-go-grpc v1.6.0; see README.md.
//go:generate protoc --proto_path=. --go_out=. --go_opt=paths=source_relative --go_opt=Mabfs.proto=github.com/google/abfs/shared/remote/grpc/proto --go-grpc_out=. --go-grpc_opt=paths=source_relative --go-grpc_opt=Mabfs.proto=github.com/google/abfs/shared/remote/grpc/proto abfs.proto
