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
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/metrics"
	"github.com/google/abfs/shared/metrics/otelmetrics"
	"github.com/google/abfs/shared/telemetry"
)

type fakeCmd struct {
	*TelemetryProvider
	spec CmdSpec
	exec func(ctx context.Context) error
}

func (c *fakeCmd) Spec() CmdSpec { return c.spec }

func (c *fakeCmd) RegisterFlags(*pflag.FlagSet) {}

func (c *fakeCmd) Exec(ctx context.Context, _ *pflag.FlagSet) error { return c.exec(ctx) }

func newTestCliExec(spec CmdSpec, cfg *instance.Config, exec func(ctx context.Context) error) (*CliExec, *fakeCmd) {
	cmd := &fakeCmd{spec: spec, exec: exec}
	return &CliExec{
		cliCommand:     &cliCommand{abfsCmd: cmd, spec: spec},
		configProvider: &ConfigProvider{Instance: &instance.Instance{Name: "default"}, Config: cfg},
	}, cmd
}

// keepGlobalProviders restores the global metrics and tracing providers after
// the test. The default OTel globals delegate for good to the first provider
// and propagator set, for the rest of the test binary.
func keepGlobalProviders(t *testing.T) {
	prevMeter := otel.GetMeterProvider()
	prevTracer := otel.GetTracerProvider()
	prevPropagator := otel.GetTextMapPropagator()
	prevMetrics := metrics.GetProvider()
	t.Cleanup(func() {
		if otel.GetMeterProvider() != prevMeter {
			otel.SetMeterProvider(prevMeter)
		}
		if otel.GetTracerProvider() != prevTracer {
			otel.SetTracerProvider(prevTracer)
		}
		if otel.GetTextMapPropagator() != prevPropagator {
			otel.SetTextMapPropagator(prevPropagator)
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
			c, _ := newTestCliExec(CmdSpec{Name: "run", Daemon: true, Role: telemetry.RoleCacheman},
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
// so the others neither start an exporter nor wait for one at exit. Tracing
// builds a client handler, which must not build the metric pipeline either.
func TestRun_ShortCommandExportsOnlyWhenItRecords(t *testing.T) {
	tests := []struct {
		name        string
		record      bool
		gateOn      bool
		traces      bool
		wantExports int32
	}{
		{name: "NoInstrument", gateOn: true},
		{name: "NoInstrumentTracing", gateOn: true, traces: true},
		{name: "Instrument", record: true, gateOn: true, wantExports: 1},
		{name: "InstrumentTracing", record: true, gateOn: true, traces: true, wantExports: 1},
		{name: "GateOff", record: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keepGlobalProviders(t)
			var exports, spanExports atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/metrics":
					exports.Add(1)
				case "/v1/traces":
					spanExports.Add(1)
				}
			}))
			t.Cleanup(srv.Close)
			t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
			if tt.traces {
				t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
			} else {
				t.Setenv("OTEL_TRACES_EXPORTER", "")
			}

			cfg := &instance.Config{MetricsProvider: otelmetrics.ProviderName, RecordClientMetrics: tt.gateOn}
			c, cmd := newTestCliExec(CmdSpec{Name: "version"}, cfg, func(context.Context) error {
				if tt.record {
					metrics.GetProvider().NewCounter("abfs_test_runs_total", "Test runs", nil).Inc()
				}
				return nil
			})
			start := time.Now()
			c.Run(pflag.NewFlagSet("test", pflag.ContinueOnError))
			require.Less(t, time.Since(start), 5*time.Second, "exit time")
			require.Equal(t, tt.wantExports, exports.Load(), "exports")
			require.Zero(t, spanExports.Load(), "a command starts no trace of its own")
			require.Equal(t, tt.traces, cmd.ClientHandler != nil, "client handler")
		})
	}
}

func TestCardinalityLimit_Matches(t *testing.T) {
	// The facade caps its caches below the limit the SDK applies.
	require.Equal(t, telemetry.CardinalityLimit, otelmetrics.CardinalityLimit)
}

func TestRun_InjectsTelemetry(t *testing.T) {
	tests := []struct {
		name       string
		role       telemetry.Role
		traces     string
		wantClient bool
		wantServer bool
	}{
		{name: "Off", role: telemetry.RoleServer},
		{name: "CommandTracing", traces: "console", wantClient: true},
		{name: "ServerTracing", role: telemetry.RoleServer, traces: "console", wantClient: true, wantServer: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			keepGlobalProviders(t)
			t.Setenv("OTEL_TRACES_EXPORTER", tt.traces)
			c, cmd := newTestCliExec(CmdSpec{Name: "run", Daemon: tt.role != telemetry.RoleCommand, Role: tt.role}, &instance.Config{}, func(context.Context) error { return nil })
			c.Run(pflag.NewFlagSet("test", pflag.ContinueOnError))
			got := cmd.TelemetryProvider
			require.NotNil(got, "the telemetry provider is injected")
			require.Equal(tt.wantClient, got.ClientHandler != nil, "client handler")
			require.Equal(tt.wantServer, got.ServerHandler != nil, "server handler")
			require.Equal(c.telemetry.ClientHandler, got.ClientHandler, "the injected client handler is the one Setup built")
			require.Equal(c.telemetry.ServerHandler, got.ServerHandler, "the injected server handler is the one Setup built")
			require.Equal(c.telemetry.ClientHandler, c.clientHandler(), "the ABFS client provider gets the same client handler")
			require.NotNil(got.TracerProvider, "tracer provider")
			if tt.traces != "" {
				require.Equal(c.telemetry.TracerProvider, got.TracerProvider, "the injected tracer provider is the one Setup built")
			}
			require.Equal(c.telemetry.MeterProvider, got.MeterProvider, "the injected meter provider is the one Setup built")
		})
	}
}

func TestRun_InjectsMeterProvider(t *testing.T) {
	require := require.New(t)
	keepGlobalProviders(t)
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	t.Setenv("OTEL_TRACES_EXPORTER", "")

	cfg := &instance.Config{MetricsProvider: otelmetrics.ProviderName, RecordClientMetrics: true}
	c, cmd := newTestCliExec(CmdSpec{Name: "run", Daemon: true, Role: telemetry.RoleServer}, cfg, func(context.Context) error { return nil })
	c.Run(pflag.NewFlagSet("test", pflag.ContinueOnError))
	require.NotNil(cmd.TelemetryProvider, "the telemetry provider is injected")
	require.IsType(&sdkmetric.MeterProvider{}, cmd.MeterProvider, "the meter provider Setup built")
	require.Equal(c.telemetry.MeterProvider, cmd.MeterProvider)
}

// Each signal that fails to set up gets its own warning, and the other one
// stays on.
func TestStartTelemetry_WarnsPerSignal(t *testing.T) {
	tests := []struct {
		name        string
		metrics     string
		traces      string
		wantWarns   []string
		wantMetrics bool
		wantTraces  bool
	}{
		{name: "BadTraces", metrics: "console", traces: "zipkin", wantWarns: []string{"failed to set up traces"}, wantMetrics: true},
		{name: "BadMetrics", metrics: "statsd", traces: "console", wantWarns: []string{"failed to set up metrics"}, wantTraces: true},
		{name: "BadBoth", metrics: "statsd", traces: "zipkin", wantWarns: []string{"failed to set up metrics", "failed to set up traces"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			keepGlobalProviders(t)
			t.Setenv("OTEL_METRICS_EXPORTER", tt.metrics)
			t.Setenv("OTEL_TRACES_EXPORTER", tt.traces)
			var logs bytes.Buffer
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			c, _ := newTestCliExec(CmdSpec{Name: "version"}, &instance.Config{MetricsProvider: otelmetrics.ProviderName, RecordClientMetrics: true}, nil)
			tel := c.startTelemetry(context.Background())
			t.Cleanup(func() { require.NoError(tel.Shutdown(context.Background())) })

			lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
			require.Len(lines, len(tt.wantWarns), "one warning per failed signal: %q", logs.String())
			for i, want := range tt.wantWarns {
				require.Contains(lines[i], "Warning: "+want)
				require.True(strings.HasSuffix(lines[i], ", continuing without that signal"), lines[i])
			}
			require.Equal(tt.wantMetrics, tel.MeterProvider != metricnoop.NewMeterProvider(), "metrics on")
			require.Equal(tt.wantTraces, tel.ClientHandler != nil, "traces on")
		})
	}
}
