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

package telemetry

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric/noop"
)

// keepGlobalMeterProvider restores the global meter provider after the test.
func keepGlobalMeterProvider(t *testing.T) {
	prev := otel.GetMeterProvider()
	t.Cleanup(func() {
		if otel.GetMeterProvider() != prev {
			otel.SetMeterProvider(prev)
		}
	})
}

func TestSetup_Activation(t *testing.T) {
	tests := []struct {
		name     string
		cfg      Config
		exporter string
		disabled string
		wantOn   bool
		wantLazy bool
		wantErr  string
	}{
		{name: "MetricsOff", cfg: Config{Daemon: true}, exporter: "prometheus"},
		{name: "SDKDisabled", cfg: Config{Daemon: true, Metrics: true}, exporter: "prometheus", disabled: "TRUE"},
		{name: "SDKNotDisabled", cfg: Config{Daemon: true, Metrics: true}, exporter: "prometheus", disabled: "false", wantOn: true},
		{name: "None", cfg: Config{Daemon: true, Metrics: true}, exporter: "none"},
		{name: "Unknown", cfg: Config{Daemon: true, Metrics: true}, exporter: "otlp,statsd", wantErr: `unsupported metrics exporter "statsd"`},
		{name: "UnknownInCommand", cfg: Config{Metrics: true}, exporter: "statsd", wantErr: `unsupported metrics exporter "statsd"`},
		{name: "PrometheusSkippedInCommand", cfg: Config{Metrics: true}, exporter: "prometheus"},
		{name: "DaemonBuildsAtSetup", cfg: Config{Role: RoleCacheman, Daemon: true, Metrics: true}, exporter: "prometheus", wantOn: true},
		{name: "CommandBuildsLazily", cfg: Config{Metrics: true}, exporter: "console", wantOn: true, wantLazy: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			keepGlobalMeterProvider(t)
			t.Setenv("OTEL_METRICS_EXPORTER", tt.exporter)
			t.Setenv("OTEL_SDK_DISABLED", tt.disabled)
			t.Setenv("OTEL_EXPORTER_PROMETHEUS_PORT", "0")
			global := otel.GetMeterProvider()

			tel, err := Setup(context.Background(), tt.cfg)
			if tt.wantErr != "" {
				require.ErrorContains(err, tt.wantErr)
				require.Equal(global, otel.GetMeterProvider(), "a failed setup sets no global meter provider")
				return
			}
			require.NoError(err, "error from Setup")
			t.Cleanup(func() { require.NoError(tel.Shutdown(context.Background()), "error from Shutdown") })

			if !tt.wantOn {
				require.IsType(noop.MeterProvider{}, tel.MeterProvider)
				require.Equal(global, otel.GetMeterProvider(), "metrics off sets no global meter provider")
				return
			}
			require.Equal(tel.MeterProvider, otel.GetMeterProvider(), "metrics on sets the global meter provider")
			lazy, isLazy := tel.MeterProvider.(*lazyMeterProvider)
			require.Equal(tt.wantLazy, isLazy, "lazy meter provider")
			if isLazy {
				require.Nil(lazy.pipeline, "the pipeline is built before the first Meter call")
			}
		})
	}
}
