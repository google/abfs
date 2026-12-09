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

package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/metrics"
	"github.com/google/abfs/shared/metrics/otelmetrics"
	"github.com/google/abfs/shared/telemetry"
)

type fakeCmd struct {
	spec CmdSpec
	exec func(ctx context.Context) error
}

func (c *fakeCmd) Spec() CmdSpec { return c.spec }

func (c *fakeCmd) RegisterFlags(*pflag.FlagSet) {}

func (c *fakeCmd) Exec(ctx context.Context, _ *pflag.FlagSet) error { return c.exec(ctx) }

func newTestCliExec(spec CmdSpec, cfg *instance.Config, exec func(ctx context.Context) error) *CliExec {
	return &CliExec{
		cliCommand:     &cliCommand{abfsCmd: &fakeCmd{spec: spec, exec: exec}, spec: spec},
		configProvider: &ConfigProvider{Instance: &instance.Instance{Name: "default"}, Config: cfg},
	}
}

// keepGlobalProviders restores the global metrics providers after the test.
func keepGlobalProviders(t *testing.T) {
	prevMeter := otel.GetMeterProvider()
	prevMetrics := metrics.GetProvider()
	t.Cleanup(func() {
		if otel.GetMeterProvider() != prevMeter {
			otel.SetMeterProvider(prevMeter)
		}
		metrics.SetProvider(prevMetrics)
	})
}

func TestTelemetryConfig(t *testing.T) {
	tests := []struct {
		name     string
		provider string
		record   bool
		want     bool
	}{
		{name: "Default"},
		{name: "ProviderOnly", provider: otelmetrics.ProviderName},
		{name: "RecordOnly", record: true},
		{name: "OtherProvider", provider: "custom", record: true},
		{name: "On", provider: otelmetrics.ProviderName, record: true, want: true},
	}
	prevInstance := metrics.DefaultLabels()["abfs_instance"]
	t.Cleanup(func() { metrics.SetInstanceName(prevInstance) })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			c := newTestCliExec(CmdSpec{Name: "run", Daemon: true, Role: telemetry.RoleCacheman},
				&instance.Config{MetricsProvider: tt.provider, RecordClientMetrics: tt.record}, nil)
			cfg := c.telemetryConfig()
			require.Equal(tt.want, cfg.Metrics, "metrics on")
			require.Equal(telemetry.RoleCacheman, cfg.Role)
			require.True(cfg.Daemon)
			require.Equal("default", cfg.Instance)
		})
	}
}

func TestTelemetryAttributes(t *testing.T) {
	got := telemetryAttributes(map[string]string{
		"hostname":      "build-1",
		"version":       "0.1.23",
		"runID":         "4f7c",
		"username":      "hash",
		"abfs_instance": "default",
	})
	require.Equal(t, []attribute.KeyValue{
		attribute.String("abfs.instance", "default"),
		attribute.String("abfs.username", "hash"),
		attribute.String("host.name", "build-1"),
		attribute.String("service.version", "0.1.23"),
	}, got)
}

// A short command builds its metric pipeline only when it records a metric,
// so the others neither start an exporter nor wait for one at exit.
func TestRun_ShortCommandExportsOnlyWhenItRecords(t *testing.T) {
	tests := []struct {
		name        string
		record      bool
		gateOn      bool
		wantExports int32
	}{
		{name: "NoInstrument", gateOn: true},
		{name: "Instrument", record: true, gateOn: true, wantExports: 1},
		{name: "GateOff", record: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keepGlobalProviders(t)
			var exports atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/metrics" {
					exports.Add(1)
				}
			}))
			t.Cleanup(srv.Close)
			t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)

			cfg := &instance.Config{MetricsProvider: otelmetrics.ProviderName, RecordClientMetrics: tt.gateOn}
			c := newTestCliExec(CmdSpec{Name: "version"}, cfg, func(context.Context) error {
				if tt.record {
					metrics.GetProvider().NewCounter("abfs_test_runs_total", "Test runs", nil).Inc()
				}
				return nil
			})
			c.Run(pflag.NewFlagSet("test", pflag.ContinueOnError))
			require.Equal(t, tt.wantExports, exports.Load(), "exports")
		})
	}
}

func TestCardinalityLimit_Matches(t *testing.T) {
	// The facade caps its caches below the limit the SDK applies.
	require.Equal(t, telemetry.CardinalityLimit, otelmetrics.CardinalityLimit)
}
