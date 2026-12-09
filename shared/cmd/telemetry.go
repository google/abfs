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
	"log"
	"slices"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"

	"github.com/google/abfs/shared/metrics"
	"github.com/google/abfs/shared/metrics/otelmetrics"
	"github.com/google/abfs/shared/telemetry"
)

// startTelemetry leaves metrics off on a setup error, as an unknown metrics
// provider does.
func (c *CliExec) startTelemetry(ctx context.Context) func(context.Context) error {
	tel, err := telemetry.Setup(ctx, c.telemetryConfig())
	if err != nil {
		log.Printf("Warning: metrics: %v, continuing without metrics", err)
		return func(context.Context) error { return nil }
	}
	return tel.Shutdown
}

func (c *CliExec) telemetryConfig() telemetry.Config {
	configProvider, _ := c.newConfigProvider()
	cfg := telemetry.Config{
		Role:    c.spec.Role,
		Daemon:  c.spec.Daemon,
		Metrics: configProvider.Config.MetricsProvider == otelmetrics.ProviderName && configProvider.Config.RecordClientMetrics,
	}
	if configProvider.Instance != nil {
		cfg.Instance = configProvider.Instance.Name
		// The default labels include the instance name.
		metrics.SetInstanceName(cfg.Instance)
	}
	cfg.Attributes = telemetryAttributes(metrics.DefaultLabels())
	return cfg
}

// telemetryAttributes leaves out the run id, since in the resource it would
// start new series on every run.
func telemetryAttributes(labels map[string]string) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	for k, v := range labels {
		switch k {
		case "runID":
		case "hostname":
			attrs = append(attrs, semconv.HostName(v))
		case "version":
			attrs = append(attrs, semconv.ServiceVersion(v))
		default:
			attrs = append(attrs, attribute.String("abfs."+strings.TrimPrefix(k, "abfs_"), v))
		}
	}
	slices.SortFunc(attrs, func(a, b attribute.KeyValue) int { return strings.Compare(string(a.Key), string(b.Key)) })
	return attrs
}
