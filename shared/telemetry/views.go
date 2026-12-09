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
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// views returns the views of every meter provider. Each instrument may match
// one view at most: every matching view adds a stream of its own.
func views() []sdkmetric.View {
	return []sdkmetric.View{
		// From warm sub-millisecond calls up to large objects on slow clients.
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "rpc.server.call.duration", Scope: instrumentation.Scope{Name: otelgrpc.ScopeName}},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: []float64{
				0.00005, 0.0001, 0.00025, 0.0005,
				0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5,
				1, 2.5, 5, 10, 30,
				60, 300, 900, 3600,
			}}},
		),
		// The peer address and port differ per client connection, which makes
		// the number of series unbounded.
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "rpc.client.*", Scope: instrumentation.Scope{Name: otelgrpc.ScopeName}},
			sdkmetric.Stream{AttributeFilter: attribute.NewDenyKeysFilter("server.address", "server.port")},
		),
		// otelhttp also records server.address and server.port, and a caller may
		// add attributes of its own, so this keeps a list of bounded ones.
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "http.client.*", Scope: instrumentation.Scope{Name: otelhttp.ScopeName}},
			sdkmetric.Stream{AttributeFilter: attribute.NewAllowKeysFilter(
				"http.request.method",
				"http.response.status_code",
				"error.type",
				"network.protocol.name",
				"network.protocol.version",
				"url.scheme",
			)},
		),
	}
}
