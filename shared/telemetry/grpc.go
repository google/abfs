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
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc/filters"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/stats"
)

// newClientHandler records no metrics: otelgrpc asks for a meter when the
// handler is built, which would build a command's lazy metric pipeline.
func newClientHandler(tp trace.TracerProvider, p propagation.TextMapPropagator) stats.Handler {
	return otelgrpc.NewClientHandler(grpcOptions(tp, noop.NewMeterProvider(), p)...)
}

func newServerHandler(tp trace.TracerProvider, mp metric.MeterProvider, p propagation.TextMapPropagator) stats.Handler {
	return otelgrpc.NewServerHandler(grpcOptions(tp, mp, p)...)
}

func grpcOptions(tp trace.TracerProvider, mp metric.MeterProvider, p propagation.TextMapPropagator) []otelgrpc.Option {
	return []otelgrpc.Option{
		otelgrpc.WithTracerProvider(tp),
		otelgrpc.WithMeterProvider(mp),
		otelgrpc.WithPropagators(p),
		otelgrpc.WithFilter(filters.None(filters.HealthCheck(), filters.ServicePrefix("grpc.reflection."))),
	}
}
