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
	"slices"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	promexporter "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/version"
)

// recordAll calls every domain method once, so that every instrument has a
// point.
func recordAll(tel *serverTelemetry) {
	ctx := context.Background()
	tel.started(ctx, methodHeaders)
	tel.finished(ctx, methodHeaders, nil)
	tel.lookedUp(ctx, 2, []entities.ObjectHeader{{}, {}}, nil)
	tel.transferred(ctx, directionIn, 10)
}

func attributeKeys(set attribute.Set) []string {
	var keys []string
	for _, kv := range set.ToSlice() {
		keys = append(keys, string(kv.Key))
	}
	return keys
}

func TestServerTelemetry_Instruments(t *testing.T) {
	require := require.New(t)
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(provider.Shutdown(context.Background())) })
	tel, err := newServerTelemetry(provider)
	require.NoError(err, "error creating the server instruments")
	recordAll(tel)

	var rm metricdata.ResourceMetrics
	require.NoError(reader.Collect(context.Background(), &rm), "error collecting metrics")
	require.Len(rm.ScopeMetrics, 1)
	scope := rm.ScopeMetrics[0].Scope
	require.Equal("github.com/google/abfs/shared/remote/servers", scope.Name)
	require.Equal(version.Version(), scope.Version)

	type want struct {
		unit      string
		monotonic bool
		histogram bool
		keys      []string
	}
	wants := map[string]want{
		"abfs.server.requests":           {unit: "{request}", monotonic: true, keys: []string{"method", "result"}},
		"abfs.server.active_requests":    {unit: "{request}", keys: []string{"method"}},
		"abfs.server.headers.keys":       {unit: "{key}", monotonic: true, keys: []string{"result"}},
		"abfs.server.headers.batch_keys": {unit: "{key}", histogram: true},
		"abfs.server.object.io":          {unit: "By", monotonic: true, keys: []string{"direction"}},
	}
	got := map[string]bool{}
	for _, m := range rm.ScopeMetrics[0].Metrics {
		w, ok := wants[m.Name]
		require.True(ok, "unexpected metric %s", m.Name)
		got[m.Name] = true
		require.Equal(w.unit, m.Unit, "unit of %s", m.Name)
		require.NotEmpty(m.Description, "description of %s", m.Name)
		switch data := m.Data.(type) {
		case metricdata.Sum[int64]:
			require.False(w.histogram, "%s is a sum", m.Name)
			require.Equal(w.monotonic, data.IsMonotonic, "monotonic %s", m.Name)
			require.Equal(metricdata.CumulativeTemporality, data.Temporality, "temporality of %s", m.Name)
			for _, dp := range data.DataPoints {
				require.Equal(w.keys, attributeKeys(dp.Attributes), "attribute keys of %s", m.Name)
			}
		case metricdata.Histogram[int64]:
			require.True(w.histogram, "%s is a histogram", m.Name)
			require.Len(data.DataPoints, 1)
			dp := data.DataPoints[0]
			require.Empty(attributeKeys(dp.Attributes), "attribute keys of %s", m.Name)
			require.Equal([]float64{1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000, 10000}, dp.Bounds, "buckets of %s", m.Name)
		default:
			t.Fatalf("%s has data of type %T", m.Name, m.Data)
		}
	}
	require.Len(got, len(wants), "metrics recorded")
}

// The Prometheus names are part of the interface for dashboards and alerts.
func TestServerTelemetry_PrometheusNames(t *testing.T) {
	require := require.New(t)
	reg := prometheus.NewRegistry()
	exporter, err := promexporter.New(promexporter.WithRegisterer(reg))
	require.NoError(err, "error creating the Prometheus exporter")
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter))
	t.Cleanup(func() { require.NoError(provider.Shutdown(context.Background())) })
	tel, err := newServerTelemetry(provider)
	require.NoError(err, "error creating the server instruments")
	recordAll(tel)

	families, err := reg.Gather()
	require.NoError(err, "error gathering")
	got := map[string][]string{}
	for _, f := range families {
		var labels []string
		for _, l := range f.GetMetric()[0].GetLabel() {
			if name := l.GetName(); name != "otel_scope_name" && name != "otel_scope_version" && name != "otel_scope_schema_url" {
				labels = append(labels, name)
			}
		}
		slices.Sort(labels)
		got[f.GetName()] = labels
	}
	delete(got, "target_info")
	require.Equal(map[string][]string{
		"abfs_server_requests_total":        {"method", "result"},
		"abfs_server_active_requests":       {"method"},
		"abfs_server_headers_keys_total":    {"result"},
		"abfs_server_headers_batch_keys":    nil,
		"abfs_server_object_io_bytes_total": {"direction"},
	}, got)
}

func TestResultOf(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "OK", want: "ok"},
		{name: "NotFound", err: fmt.Errorf("failed to read: %w", entities.ErrEntryNotFound), want: "not_found"},
		{name: "MissingLinks", err: &remote.ErrObjectLinkValidation{}, want: "missing_links"},
		{name: "PermissionDenied", err: fmt.Errorf("failed to put refs: %w", &remote.ErrPermissionDenied{Action: "write"}), want: "permission_denied"},
		{name: "Canceled", err: fmt.Errorf("failed to read: %w", context.Canceled), want: "canceled"},
		{name: "DeadlineExceeded", err: context.DeadlineExceeded, want: "canceled"},
		{name: "StatusCanceled", err: fmt.Errorf("failed to read: %w", status.Error(codes.Canceled, "context canceled")), want: "canceled"},
		{name: "StatusDeadlineExceeded", err: status.Error(codes.DeadlineExceeded, "deadline exceeded"), want: "canceled"},
		{name: "StatusInternal", err: status.Error(codes.Internal, "internal"), want: "error"},
		{name: "Error", err: errors.New("disk full"), want: "error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, resultNames[resultOf(tt.err)])
		})
	}
}
