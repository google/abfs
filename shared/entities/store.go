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

package entities

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/google/abfs/cas/cas"
)

type TreeMeta struct {
	Sizes []int64
}

type BlobStore interface {
	OpenBlob(ctx context.Context, key Hash) (io.ReadCloser, error)
	WriteBlob(ctx context.Context, key Hash, size int64, reader io.Reader) error
}

type ObjectStore interface {
	OpenObjectFile(ctx context.Context, key Hash) (io.ReadCloser, error)
	GetObject(ctx context.Context, key Hash) ([]byte, error)
	GetTree(ctx context.Context, key Hash) ([]byte, TreeMeta, error)
	PutObject(ctx context.Context, key Hash, content []byte) error
	PutTree(ctx context.Context, key Hash, content []byte, meta TreeMeta) error
	WriteObject(ctx context.Context, key Hash, reader io.Reader) error
	ObjectHeader(ctx context.Context, key Hash) (ObjectHeader, error)
}

type MapStore interface {
	MapResults(ctx context.Context, id Hash) ([]Hash, error)
	RefreshMapResults(ctx context.Context, id Hash) error
	AddMapResult(ctx context.Context, from, to Hash) error
}

// DeepTreeGenerator is an optional interface implemented by stores that can
// request on-demand server-side DeepTree generation for a tree hash.
type DeepTreeGenerator interface {
	DeepTree(ctx context.Context, tree Hash) (Hash, error)
}

type RefStore interface {
	GetRefs(ctx context.Context, server string, project string, refs []string) ([]Hash, error)
	SearchRefs(ctx context.Context, server string, project string, refPrefix string, limit int) ([]ProjectRefHash, error)
	PutRefs(ctx context.Context, server string, project string, refs []RefHash) error
	XchgRef(ctx context.Context, server string, project string, ref string, desired Hash, current Hash) error
	XchgRefs(ctx context.Context, server string, project string, refs []RefXchg) error
}

type CASStore interface {
	BlobStore
	ObjectStore
	MapStore
	RefStore
	io.Closer
	CAS() cas.Store
	// IsObjectLocalOnly reports whether an object or blob exists in the local cache
	// and is not marked Remote.
	IsObjectLocalOnly(ctx context.Context, key Hash) (bool, error)
	StartGC(ctx context.Context) error
	HealthCheck() error
}

func FirstError(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

func CloseErrCheck(c io.Closer, err *error) {
	closeErr := c.Close()
	// Ignore os.ErrClosed so both callers and callees can safely defer closing the same resource.
	if closeErr == nil || errors.Is(closeErr, os.ErrClosed) || *err != nil {
		return
	}
	*err = closeErr
}
