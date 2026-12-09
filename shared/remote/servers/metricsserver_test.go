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

package servers_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/remote"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
	"github.com/google/abfs/shared/remote/servers"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

type meteredServer struct {
	*servers.MetricsServer
	reader *sdkmetric.ManualReader
}

func newMeteredServer(t *testing.T, backend remote.RemoteCloser) *meteredServer {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	s, err := servers.NewMetricsServer(backend, servers.MeterProviderOpt(provider))
	require.NoError(t, err, "error creating the metrics server")
	return &meteredServer{MetricsServer: s, reader: reader}
}

func collect(t *testing.T, reader *sdkmetric.ManualReader) map[string]metricdata.Aggregation {
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm), "error collecting metrics")
	got := map[string]metricdata.Aggregation{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			got[m.Name] = m.Data
		}
	}
	return got
}

// value returns the value of the series of name with the attributes kv, given
// as key and value pairs, or 0 when there is no such series.
func (s *meteredServer) value(t *testing.T, name string, kv ...string) int64 {
	var attrs []attribute.KeyValue
	for i := 0; i+1 < len(kv); i += 2 {
		attrs = append(attrs, attribute.String(kv[i], kv[i+1]))
	}
	want := attribute.NewSet(attrs...)
	data, ok := collect(t, s.reader)[name]
	if !ok {
		return 0
	}
	sum, ok := data.(metricdata.Sum[int64])
	require.True(t, ok, "%s is a sum", name)
	for _, dp := range sum.DataPoints {
		if dp.Attributes.Equals(&want) {
			return dp.Value
		}
	}
	return 0
}

func (s *meteredServer) batches(t *testing.T) (count uint64, sum int64) {
	data, ok := collect(t, s.reader)["abfs.server.headers.batch_keys"]
	if !ok {
		return 0, 0
	}
	h := data.(metricdata.Histogram[int64])
	require.Len(t, h.DataPoints, 1)
	return h.DataPoints[0].Count, h.DataPoints[0].Sum
}

func TestMetricsServer_Headers(t *testing.T) {
	require := require.New(t)
	s := newMeteredServer(t, inmemory.New())

	_, missing := testBlob("missing")
	headers, err := s.Headers(context.Background(), []remote.Hash{entities.EmptyFileHash, missing})
	require.NoError(err, "error reading Headers")
	require.True(headers[0].IsBlob())
	require.True(headers[1].IsEmpty())

	require.EqualValues(1, s.value(t, "abfs.server.requests", "method", "Headers", "result", "ok"))
	require.EqualValues(0, s.value(t, "abfs.server.active_requests", "method", "Headers"))
	require.EqualValues(1, s.value(t, "abfs.server.headers.keys", "result", "found"))
	require.EqualValues(1, s.value(t, "abfs.server.headers.keys", "result", "not_found"))
	count, sum := s.batches(t)
	require.EqualValues(1, count, "Headers calls")
	require.EqualValues(2, sum, "keys in Headers calls")
}

// failingHeaders fails Headers, which then returns no headers.
type failingHeaders struct {
	remote.RemoteCloser
}

func (failingHeaders) Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
	return nil, errors.New("backend down")
}

// A failed Headers call counts its batch, but no keys.
func TestMetricsServer_HeadersError(t *testing.T) {
	require := require.New(t)
	s := newMeteredServer(t, failingHeaders{inmemory.New()})

	_, err := s.Headers(context.Background(), []remote.Hash{entities.EmptyFileHash})
	require.Error(err)
	require.EqualValues(1, s.value(t, "abfs.server.requests", "method", "Headers", "result", "error"))
	_, ok := collect(t, s.reader)["abfs.server.headers.keys"]
	require.False(ok, "no keys counted")
	count, sum := s.batches(t)
	require.EqualValues(1, count, "Headers calls")
	require.EqualValues(1, sum, "keys in Headers calls")
}

func TestMetricsServer_GetObject(t *testing.T) {
	require := require.New(t)
	s := newMeteredServer(t, inmemory.New())

	content, key := testBlob("some content")
	encodedBytes, err := io.ReadAll(remote.NewZStdContentReader(content))
	require.NoError(err, "error encoding content")
	require.NoError(s.PutObject(context.Background(), key, remote.NewZStdContentReader(content)), "error from PutObject")
	require.EqualValues(len(encodedBytes), s.value(t, "abfs.server.object.io", "direction", "in"))
	require.EqualValues(1, s.value(t, "abfs.server.requests", "method", "PutObject", "result", "ok"))

	reader, err := s.GetObject(context.Background(), key)
	require.NoError(err, "error from GetObject")
	require.EqualValues(1, s.value(t, "abfs.server.active_requests", "method", "GetObject"), "in progress until Close")
	require.EqualValues(0, s.value(t, "abfs.server.requests", "method", "GetObject", "result", "ok"))

	got, err := io.ReadAll(reader)
	require.NoError(err, "error reading object")
	require.NoError(reader.Close(), "error closing object")
	require.NoError(reader.Close(), "error closing object twice")
	require.Equal(encodedBytes, got)
	require.Equal(remote.EncodingZStd, reader.Encoding())

	require.EqualValues(1, s.value(t, "abfs.server.requests", "method", "GetObject", "result", "ok"))
	require.EqualValues(0, s.value(t, "abfs.server.active_requests", "method", "GetObject"))
	require.EqualValues(len(encodedBytes), s.value(t, "abfs.server.object.io", "direction", "out"))
}

// failingReader fails its first read.
type failingReader struct {
	remote.ContentReadCloser
}

func (failingReader) Read([]byte) (int, error) {
	return 0, errors.New("read failed")
}

type failingObjects struct {
	remote.RemoteCloser
}

func (s failingObjects) GetObject(ctx context.Context, key remote.Hash) (remote.ContentReadCloser, error) {
	reader, err := s.RemoteCloser.GetObject(ctx, key)
	if err != nil {
		return nil, err
	}
	return failingReader{reader}, nil
}

// GetObject streams after the call returns, so its result is known at Close.
// A client that cancels after it has the whole object got what it asked for.
func TestMetricsServer_GetObjectStreamResult(t *testing.T) {
	tests := []struct {
		name    string
		backend remote.RemoteCloser
		read    bool
		cancel  bool
		want    string
	}{
		{name: "ReadError", backend: failingObjects{inmemory.New()}, read: true, want: "error"},
		{name: "DeliveredThenCanceled", backend: inmemory.New(), read: true, cancel: true, want: "ok"},
		{name: "CanceledMidStream", backend: inmemory.New(), cancel: true, want: "canceled"},
		{name: "EndedEarly", backend: inmemory.New(), want: "error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			s := newMeteredServer(t, tt.backend)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			reader, err := s.GetObject(ctx, entities.EmptyFileHash)
			require.NoError(err, "error from GetObject")
			if tt.read {
				_, _ = io.ReadAll(reader)
			}
			if tt.cancel {
				cancel()
			}
			require.NoError(reader.Close(), "error closing object")
			require.EqualValues(1, s.value(t, "abfs.server.requests", "method", "GetObject", "result", tt.want))
			require.EqualValues(0, s.value(t, "abfs.server.active_requests", "method", "GetObject"))
		})
	}
}

func newGRPCClient(t *testing.T, s remote.RemoteProvider) pb.ABFSClient {
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	pb.RegisterABFSServer(srv, abfsgrpc.NewPBServer(s))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err, "error creating the gRPC client")
	t.Cleanup(func() { _ = conn.Close() })
	return pb.NewABFSClient(conn)
}

// waitActive waits until n requests of method are in progress.
func (s *meteredServer) waitActive(t *testing.T, method string, n int64) {
	require.Eventually(t, func() bool {
		return s.value(t, "abfs.server.active_requests", "method", method) == n
	}, 10*time.Second, 10*time.Millisecond, "%d %s requests in progress", n, method)
}

// gRPC ends the request context of a canceled upload, and the backend reads a
// gRPC status error, not a context error.
func TestMetricsServer_PutObjectCanceledOverGRPC(t *testing.T) {
	require := require.New(t)
	s := newMeteredServer(t, inmemory.New())
	client := newGRPCClient(t, s)
	content, key := testBlob("some content")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := client.PutObject(ctx)
	require.NoError(err, "error starting PutObject")
	require.NoError(stream.Send(&pb.PutObjectRequest{Chunk: &pb.Chunk{Key: abfsgrpc.HashToBytes(key), Encoding: remote.EncodingRaw, Data: content[:4]}}))
	s.waitActive(t, "PutObject", 1)
	cancel()
	s.waitActive(t, "PutObject", 0)
	require.EqualValues(1, s.value(t, "abfs.server.requests", "method", "PutObject", "result", "canceled"))
}

// closeAfterRequest closes its objects only after the request has ended.
type closeAfterRequest struct {
	remote.RemoteCloser
}

func (s closeAfterRequest) GetObject(ctx context.Context, key remote.Hash) (remote.ContentReadCloser, error) {
	reader, err := s.RemoteCloser.GetObject(ctx, key)
	if err != nil {
		return nil, err
	}
	return remote.NewContentReaderWithCustomClose(reader, func() error {
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
		return reader.Close()
	}), nil
}

// The client stops reading at the last chunk and may cancel before the server
// closes the object.
func TestMetricsServer_GetObjectDeliveredOverGRPC(t *testing.T) {
	require := require.New(t)
	backend := inmemory.New()
	content, key := testBlob("some content")
	require.NoError(backend.PutObject(context.Background(), key, remote.NewZStdContentReader(content)), "error from PutObject")
	s := newMeteredServer(t, closeAfterRequest{backend})
	client := newGRPCClient(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := client.GetObject(ctx, &pb.GetObjectRequest{Key: abfsgrpc.HashToBytes(key)})
	require.NoError(err, "error starting GetObject")
	for {
		reply, err := stream.Recv()
		require.NoError(err, "error receiving the object")
		if reply.GetChunk().GetIsLast() {
			break
		}
	}
	cancel()
	s.waitActive(t, "GetObject", 0)
	require.EqualValues(1, s.value(t, "abfs.server.requests", "method", "GetObject", "result", "ok"))
}

// deniedServer denies every ref write, as the ACL server does.
type deniedServer struct {
	remote.RemoteCloser
}

func (deniedServer) PutRefs(ctx context.Context, server string, project string, refs []remote.RefHash) error {
	return &remote.ErrPermissionDenied{Action: "write"}
}

// cancelingServer returns the context error from Headers, wrapped as a backend would.
type cancelingServer struct {
	remote.RemoteCloser
}

func (s cancelingServer) Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
	if _, err := s.RemoteCloser.Headers(ctx, keys); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("failed to read headers: %w", ctx.Err())
}

func TestMetricsServer_Results(t *testing.T) {
	_, missing := testBlob("missing")
	tree := testTree(missing)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name    string
		backend remote.RemoteCloser
		method  string
		call    func(s *servers.MetricsServer) error
		want    string
	}{
		{
			name:    "NotFound",
			backend: inmemory.New(),
			method:  "GetObject",
			call: func(s *servers.MetricsServer) error {
				_, err := s.GetObject(context.Background(), missing)
				return err
			},
			want: "not_found",
		},
		{
			name:    "MissingLinks",
			backend: inmemory.New(),
			method:  "PutObject",
			call: func(s *servers.MetricsServer) error {
				return s.PutObject(context.Background(), objects.HashBytes(tree), remote.NewZStdContentReader(tree))
			},
			want: "missing_links",
		},
		{
			name:    "PermissionDenied",
			backend: deniedServer{inmemory.New()},
			method:  "PutRefs",
			call: func(s *servers.MetricsServer) error {
				return s.PutRefs(context.Background(), "server", "project", nil)
			},
			want: "permission_denied",
		},
		{
			name:    "Canceled",
			backend: cancelingServer{inmemory.New()},
			method:  "Headers",
			call: func(s *servers.MetricsServer) error {
				_, err := s.Headers(canceled, nil)
				return err
			},
			want: "canceled",
		},
		{
			name:    "Error",
			backend: inmemory.New(),
			method:  "WhoAmI",
			call: func(s *servers.MetricsServer) error {
				_, err := s.WhoAmI(context.Background())
				return err
			},
			want: "error",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newMeteredServer(t, tt.backend)
			require.Error(t, tt.call(s.MetricsServer))
			require.EqualValues(t, 1, s.value(t, "abfs.server.requests", "method", tt.method, "result", tt.want))
			require.EqualValues(t, 0, s.value(t, "abfs.server.active_requests", "method", tt.method))
		})
	}
}

// Every RemoteProvider method is counted under its own name.
func TestMetricsServer_Methods(t *testing.T) {
	require := require.New(t)
	s := newMeteredServer(t, inmemory.New())
	ctx := context.Background()
	key := entities.EmptyFileHash

	_, _ = s.SHA256(ctx, []remote.Hash{key})
	_, _ = s.MapResults(ctx, key)
	_ = s.AddMapResult(ctx, key, key)
	_, _ = s.GetRefs(ctx, "server", "project", []string{"refs/heads/main"})
	_, _ = s.SearchRefs(ctx, "server", "project", "refs/", 1)
	_ = s.PutRefs(ctx, "server", "project", nil)
	_, _ = s.Mark(ctx, key, "k", "v")
	_, _ = s.Version(ctx)
	_, _ = s.WhoAmI(ctx)

	sum := collect(t, s.reader)["abfs.server.requests"].(metricdata.Sum[int64])
	var methods []string
	for _, dp := range sum.DataPoints {
		method, _ := dp.Attributes.Value("method")
		methods = append(methods, method.AsString())
	}
	require.ElementsMatch([]string{"SHA256", "MapResults", "AddMapResult", "GetRefs", "SearchRefs", "PutRefs", "Mark", "Version", "WhoAmI"}, methods)
}

// fixedHeaders answers Headers with the same headers, so that only the
// metrics allocate.
type fixedHeaders struct {
	remote.RemoteCloser
	headers []entities.ObjectHeader
}

func (s fixedHeaders) Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
	return s.headers, nil
}

// Headers is the most frequent call, so its metrics must not allocate when
// metrics are off.
func TestMetricsServer_HeadersNoopAllocs(t *testing.T) {
	s, err := servers.NewMetricsServer(fixedHeaders{inmemory.New(), make([]entities.ObjectHeader, 10)}, servers.MeterProviderOpt(noop.NewMeterProvider()))
	require.NoError(t, err, "error creating the metrics server")
	keys := make([]remote.Hash, 10)
	allocs := testing.AllocsPerRun(100, func() { _, _ = s.Headers(context.Background(), keys) })
	require.Zero(t, allocs, "allocations per Headers call")
}

func TestNewMetricsServer_DefaultsToGlobalMeterProvider(t *testing.T) {
	require := require.New(t)
	prev := otel.GetMeterProvider()
	t.Cleanup(func() { otel.SetMeterProvider(prev) })
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(provider.Shutdown(context.Background())) })
	otel.SetMeterProvider(provider)

	s, err := servers.NewMetricsServer(inmemory.New())
	require.NoError(err, "error creating the metrics server")
	_, err = s.Version(context.Background())
	require.NoError(err, "error from Version")
	_, ok := collect(t, reader)["abfs.server.requests"]
	require.True(ok, "recorded through the global meter provider")
}

func TestNewMetricsServer_UnsupportedOption(t *testing.T) {
	_, err := servers.NewMetricsServer(inmemory.New(), servers.NoLinkValidationOpt(true))
	require.ErrorContains(t, err, "unsupported option")
}

func testBlob(content string) ([]byte, remote.Hash) {
	b := fmt.Appendf(nil, "blob %d\x00%s", len(content), content)
	return b, objects.HashBytes(b)
}

func testTree(file remote.Hash) []byte {
	body := append([]byte("100644 file.txt\x00"), file[:]...)
	return append(fmt.Appendf(nil, "tree %d\x00", len(body)), body...)
}
