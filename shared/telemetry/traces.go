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
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/google/abfs/shared/telemetry/keys"
)

const defaultPushRatio = 0.01

var samplerNames = []string{
	"always_on",
	"always_off",
	"traceidratio",
	"parentbased_always_on",
	"parentbased_always_off",
	"parentbased_traceidratio",
}

type tracerConfig struct {
	exporters    []string
	otlpProtocol string
}

func tracerConfigFromEnv() (tracerConfig, error) {
	names, err := exportersFromEnv("traces", "OTEL_TRACES_EXPORTER", "", "otlp", "console")
	if err != nil {
		return tracerConfig{}, err
	}
	tc := tracerConfig{exporters: names}
	if slices.Contains(names, "otlp") {
		if tc.otlpProtocol, err = otlpProtocolFromEnv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"); err != nil {
			return tracerConfig{}, err
		}
	}
	return tc, nil
}

func newTracerProvider(ctx context.Context, res *resource.Resource, role Role, tc tracerConfig) (*sdktrace.TracerProvider, error) {
	opts := []sdktrace.TracerProviderOption{sdktrace.WithResource(res)}
	var exporters []sdktrace.SpanExporter
	for _, name := range tc.exporters {
		exporter, err := newSpanExporter(ctx, name, tc.otlpProtocol)
		if err != nil {
			for _, e := range exporters {
				err = errors.Join(err, e.Shutdown(ctx))
			}
			return nil, err
		}
		exporters = append(exporters, exporter)
		opts = append(opts, sdktrace.WithBatcher(exporter))
	}
	// The SDK reads OTEL_TRACES_SAMPLER, but WithSampler would override it. For a
	// name it does not know the SDK samples every trace, so that gets the default.
	if name := strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER"))); !slices.Contains(samplerNames, name) {
		if name != "" {
			log.Printf("Warning: traces: unknown OTEL_TRACES_SAMPLER %q, using the default sampler", name)
		}
		opts = append(opts, sdktrace.WithSampler(defaultSampler(role)))
	}
	return sdktrace.NewTracerProvider(opts...), nil
}

// The OTLP exporters read the other OTEL_EXPORTER_OTLP_* variables themselves.
func newSpanExporter(ctx context.Context, name, protocol string) (sdktrace.SpanExporter, error) {
	var (
		exporter sdktrace.SpanExporter
		err      error
	)
	switch {
	case name == "console":
		exporter, err = stdouttrace.New()
	case name == "otlp" && protocol == "grpc":
		exporter, err = otlptracegrpc.New(ctx)
	case name == "otlp" && protocol == "http/protobuf":
		exporter, err = otlptracehttp.New(ctx)
	default:
		return nil, fmt.Errorf("unsupported traces exporter %q with OTLP protocol %q", name, protocol)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create the %s span exporter: %w", name, err)
	}
	return exporter, nil
}

func newPropagator() propagation.TextMapPropagator {
	return propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})
}

// Only git-pusher starts traces of its own, for project pushes: every first
// push, the others at OTEL_TRACES_SAMPLER_ARG.
func defaultSampler(role Role) sdktrace.Sampler {
	if role != RoleGitPusher {
		return sdktrace.ParentBased(sdktrace.NeverSample())
	}
	return sdktrace.ParentBased(pushSampler{ratio: sdktrace.TraceIDRatioBased(pushRatio())})
}

// The SDK reads OTEL_TRACES_SAMPLER_ARG only together with OTEL_TRACES_SAMPLER.
func pushRatio() float64 {
	v := strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER_ARG"))
	if v == "" {
		return defaultPushRatio
	}
	ratio, err := strconv.ParseFloat(v, 64)
	// Written this way round, the check also rejects NaN.
	if err != nil || !(ratio >= 0 && ratio <= 1) {
		log.Printf("Warning: traces: OTEL_TRACES_SAMPLER_ARG %q is not a ratio between 0 and 1, using %v", v, defaultPushRatio)
		return defaultPushRatio
	}
	return ratio
}

type pushSampler struct {
	ratio sdktrace.Sampler
}

var _ sdktrace.Sampler = pushSampler{}

func (s pushSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	for _, kv := range p.Attributes {
		if kv.Key != keys.PushFirst {
			continue
		}
		if kv.Value.AsBool() {
			return sdktrace.AlwaysSample().ShouldSample(p)
		}
		return s.ratio.ShouldSample(p)
	}
	return sdktrace.NeverSample().ShouldSample(p)
}

func (s pushSampler) Description() string {
	return fmt.Sprintf("PushSampler{%s}", s.ratio.Description())
}
