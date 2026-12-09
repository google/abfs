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
	"io"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
)

// MetricsServer records request counts by result and the sizes of a
// RemoteCloser. The gRPC stats handler of the server records the latency.
type MetricsServer struct {
	server    remote.RemoteCloser
	telemetry *serverTelemetry
}

var _ remote.RemoteCloser = (*MetricsServer)(nil)

type meterProviderOpt struct {
	value metric.MeterProvider
}

// MeterProviderOpt sets the meter provider, which defaults to the global one.
func MeterProviderOpt(value metric.MeterProvider) ServerOpt {
	return meterProviderOpt{value: value}
}

// NewMetricsServer creates a new MetricsServer.
func NewMetricsServer(server remote.RemoteCloser, opts ...ServerOpt) (*MetricsServer, error) {
	var mp metric.MeterProvider
	for _, opt := range opts {
		switch o := opt.(type) {
		case meterProviderOpt:
			mp = o.value
		default:
			return nil, fmt.Errorf("unsupported option %T", o)
		}
	}
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	telemetry, err := newServerTelemetry(mp)
	if err != nil {
		return nil, err
	}
	return &MetricsServer{server: server, telemetry: telemetry}, nil
}

// errEndedEarly is the result of a GetObject stream closed before the end of
// the object, with no error and a live request.
var errEndedEarly = errors.New("object closed before its end")

// meteredReader reports the bytes, whether it reached the end and the first
// error read through it on Close.
type meteredReader struct {
	remote.ContentReadCloser
	n       int64
	eof     bool
	readErr error
	closed  bool
	onClose func(n int64, eof bool, err error)
}

func (r *meteredReader) Read(p []byte) (int, error) {
	n, err := r.ContentReadCloser.Read(p)
	r.n += int64(n)
	if errors.Is(err, io.EOF) {
		r.eof = true
	} else if err != nil && r.readErr == nil {
		r.readErr = err
	}
	return n, err
}

func (r *meteredReader) Close() error {
	err := r.ContentReadCloser.Close()
	if !r.closed && r.onClose != nil {
		r.closed = true
		r.onClose(r.n, r.eof, errors.Join(r.readErr, err))
	}
	return err
}

// Headers implements remote.RemoteProvider.
func (s *MetricsServer) Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
	s.telemetry.started(ctx, methodHeaders)
	headers, err := s.server.Headers(ctx, keys)
	s.telemetry.finished(ctx, methodHeaders, err)
	s.telemetry.lookedUp(ctx, len(keys), headers, err)
	return headers, err
}

// SHA256 implements remote.RemoteProvider.
func (s *MetricsServer) SHA256(ctx context.Context, keys []remote.Hash) ([]entities.SHA256, error) {
	s.telemetry.started(ctx, methodSHA256)
	shas, err := s.server.SHA256(ctx, keys)
	s.telemetry.finished(ctx, methodSHA256, err)
	return shas, err
}

// GetObject implements remote.RemoteProvider.
func (s *MetricsServer) GetObject(ctx context.Context, key remote.Hash) (remote.ContentReadCloser, error) {
	s.telemetry.started(ctx, methodGetObject)
	reader, err := s.server.GetObject(ctx, key)
	if err != nil {
		s.telemetry.finished(ctx, methodGetObject, err)
		return nil, err
	}
	return &meteredReader{
		ContentReadCloser: reader,
		onClose: func(n int64, eof bool, err error) {
			// A client that cancels or goes away mid-stream ends the request
			// context, which the reader does not see. Once the reader is at
			// its end, the client may cancel before Close without losing data.
			if err == nil && !eof {
				err = ctx.Err()
				if err == nil {
					err = errEndedEarly
				}
			}
			s.telemetry.transferred(ctx, directionOut, n)
			s.telemetry.finished(ctx, methodGetObject, err)
		},
	}, nil
}

// PutObject implements remote.RemoteProvider.
func (s *MetricsServer) PutObject(ctx context.Context, key remote.Hash, reader remote.ContentReadCloser) error {
	s.telemetry.started(ctx, methodPutObject)
	metered := &meteredReader{ContentReadCloser: reader}
	err := s.server.PutObject(ctx, key, metered)
	s.telemetry.transferred(ctx, directionIn, metered.n)
	s.telemetry.finished(ctx, methodPutObject, err)
	return err
}

// MapResults implements remote.RemoteProvider.
func (s *MetricsServer) MapResults(ctx context.Context, from remote.Hash) ([]remote.Hash, error) {
	s.telemetry.started(ctx, methodMapResults)
	results, err := s.server.MapResults(ctx, from)
	s.telemetry.finished(ctx, methodMapResults, err)
	return results, err
}

// AddMapResult implements remote.RemoteProvider.
func (s *MetricsServer) AddMapResult(ctx context.Context, from remote.Hash, to remote.Hash) error {
	s.telemetry.started(ctx, methodAddMapResult)
	err := s.server.AddMapResult(ctx, from, to)
	s.telemetry.finished(ctx, methodAddMapResult, err)
	return err
}

// GetRefs implements remote.RemoteProvider.
func (s *MetricsServer) GetRefs(ctx context.Context, server string, project string, refs []string) ([]remote.Hash, error) {
	s.telemetry.started(ctx, methodGetRefs)
	hashes, err := s.server.GetRefs(ctx, server, project, refs)
	s.telemetry.finished(ctx, methodGetRefs, err)
	return hashes, err
}

// SearchRefs implements remote.RemoteProvider.
func (s *MetricsServer) SearchRefs(ctx context.Context, server string, project string, refPrefix string, limit int) ([]remote.ProjectRefHash, error) {
	s.telemetry.started(ctx, methodSearchRefs)
	refs, err := s.server.SearchRefs(ctx, server, project, refPrefix, limit)
	s.telemetry.finished(ctx, methodSearchRefs, err)
	return refs, err
}

// PutRefs implements remote.RemoteProvider.
func (s *MetricsServer) PutRefs(ctx context.Context, server string, project string, refs []remote.RefHash) error {
	s.telemetry.started(ctx, methodPutRefs)
	err := s.server.PutRefs(ctx, server, project, refs)
	s.telemetry.finished(ctx, methodPutRefs, err)
	return err
}

// Mark implements remote.RemoteProvider.
func (s *MetricsServer) Mark(ctx context.Context, hash remote.Hash, key string, value string) (int64, error) {
	s.telemetry.started(ctx, methodMark)
	count, err := s.server.Mark(ctx, hash, key, value)
	s.telemetry.finished(ctx, methodMark, err)
	return count, err
}

// Version implements remote.RemoteProvider.
func (s *MetricsServer) Version(ctx context.Context) (string, error) {
	s.telemetry.started(ctx, methodVersion)
	version, err := s.server.Version(ctx)
	s.telemetry.finished(ctx, methodVersion, err)
	return version, err
}

// WhoAmI implements remote.RemoteProvider.
func (s *MetricsServer) WhoAmI(ctx context.Context) (string, error) {
	s.telemetry.started(ctx, methodWhoAmI)
	user, err := s.server.WhoAmI(ctx)
	s.telemetry.finished(ctx, methodWhoAmI, err)
	return user, err
}

// Close implements remote.RemoteCloser.
func (s *MetricsServer) Close() error {
	return s.server.Close()
}
