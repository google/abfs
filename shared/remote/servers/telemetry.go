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

package servers

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/version"
)

const scopeName = "github.com/google/abfs/shared/remote/servers"

const (
	methodKey    = attribute.Key("method")
	resultKey    = attribute.Key("result")
	directionKey = attribute.Key("direction")
)

// method, result and direction index the attribute options that
// newServerTelemetry builds once, as building them per call allocates.
type method int

const (
	methodHeaders method = iota
	methodSHA256
	methodGetObject
	methodPutObject
	methodMapResults
	methodAddMapResult
	methodGetRefs
	methodSearchRefs
	methodPutRefs
	methodMark
	methodVersion
	methodWhoAmI
	numMethods
)

var methodNames = [numMethods]string{
	"Headers", "SHA256", "GetObject", "PutObject", "MapResults", "AddMapResult",
	"GetRefs", "SearchRefs", "PutRefs", "Mark", "Version", "WhoAmI",
}

type result int

const (
	resultOK result = iota
	resultNotFound
	resultMissingLinks
	resultPermissionDenied
	resultCanceled
	resultError
	numResults
)

var resultNames = [numResults]string{"ok", "not_found", "missing_links", "permission_denied", "canceled", "error"}

type direction int

const (
	directionIn direction = iota
	directionOut
	numDirections
)

var directionNames = [numDirections]string{"in", "out"}

type methodAttributes struct {
	active  []metric.AddOption
	results [numResults][]metric.AddOption
}

type serverTelemetry struct {
	requests       metric.Int64Counter
	activeRequests metric.Int64UpDownCounter
	headersKeys    metric.Int64Counter
	batchKeys      metric.Int64Histogram
	objectIO       metric.Int64Counter

	methods    [numMethods]methodAttributes
	found      []metric.AddOption
	notFound   []metric.AddOption
	directions [numDirections][]metric.AddOption
}

func attributes(kvs ...attribute.KeyValue) []metric.AddOption {
	return []metric.AddOption{metric.WithAttributeSet(attribute.NewSet(kvs...))}
}

func newServerTelemetry(mp metric.MeterProvider) (*serverTelemetry, error) {
	m := mp.Meter(scopeName, metric.WithInstrumentationVersion(version.Version()))
	t := &serverTelemetry{}
	var errs [5]error
	t.requests, errs[0] = m.Int64Counter("abfs.server.requests",
		metric.WithUnit("{request}"),
		metric.WithDescription("Requests handled by the server, by method and result"))
	t.activeRequests, errs[1] = m.Int64UpDownCounter("abfs.server.active_requests",
		metric.WithUnit("{request}"),
		metric.WithDescription("Requests in progress"))
	t.headersKeys, errs[2] = m.Int64Counter("abfs.server.headers.keys",
		metric.WithUnit("{key}"),
		metric.WithDescription("Keys looked up by Headers, found or not found"))
	t.batchKeys, errs[3] = m.Int64Histogram("abfs.server.headers.batch_keys",
		metric.WithUnit("{key}"),
		metric.WithDescription("Keys per Headers call"),
		// The default buckets are made for milliseconds, not key counts.
		metric.WithExplicitBucketBoundaries(1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000, 10000))
	t.objectIO, errs[4] = m.Int64Counter("abfs.server.object.io",
		metric.WithUnit("By"),
		metric.WithDescription("Encoded object bytes read by PutObject and sent by GetObject"))
	if err := errors.Join(errs[:]...); err != nil {
		return nil, fmt.Errorf("failed to create the server metrics: %w", err)
	}
	for m, name := range methodNames {
		t.methods[m].active = attributes(methodKey.String(name))
		for r, result := range resultNames {
			t.methods[m].results[r] = attributes(methodKey.String(name), resultKey.String(result))
		}
	}
	t.found = attributes(resultKey.String("found"))
	t.notFound = attributes(resultKey.String("not_found"))
	for d, name := range directionNames {
		t.directions[d] = attributes(directionKey.String(name))
	}
	return t, nil
}

func (t *serverTelemetry) started(ctx context.Context, m method) {
	t.activeRequests.Add(ctx, 1, t.methods[m].active...)
}

func (t *serverTelemetry) finished(ctx context.Context, m method, err error) {
	t.requests.Add(ctx, 1, t.methods[m].results[resultOf(err)]...)
	t.activeRequests.Add(ctx, -1, t.methods[m].active...)
}

// lookedUp counts the keys of a failed Headers call in its batch only, as the
// call returns no headers.
func (t *serverTelemetry) lookedUp(ctx context.Context, keys int, headers []entities.ObjectHeader, err error) {
	t.batchKeys.Record(ctx, int64(keys))
	if err != nil {
		return
	}
	notFound := 0
	for _, header := range headers {
		if header.IsEmpty() {
			notFound++
		}
	}
	t.headersKeys.Add(ctx, int64(len(headers)-notFound), t.found...)
	t.headersKeys.Add(ctx, int64(notFound), t.notFound...)
}

func (t *serverTelemetry) transferred(ctx context.Context, d direction, n int64) {
	t.objectIO.Add(ctx, n, t.directions[d]...)
}

func resultOf(err error) result {
	// The targets of errors.As escape, so a success returns before they exist.
	if err == nil {
		return resultOK
	}
	var linkErr *remote.ErrObjectLinkValidation
	var permErr *remote.ErrPermissionDenied
	switch {
	case entities.IsNotExist(err):
		return resultNotFound
	case errors.As(err, &linkErr):
		return resultMissingLinks
	case errors.As(err, &permErr):
		return resultPermissionDenied
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return resultCanceled
	}
	// A canceled upload fails the read of the gRPC stream with a status error,
	// which does not wrap the context error.
	switch status.Code(err) {
	case codes.Canceled, codes.DeadlineExceeded:
		return resultCanceled
	default:
		return resultError
	}
}
