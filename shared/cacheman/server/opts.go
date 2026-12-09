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

package server

import (
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc/stats"
)

// Opt is an option for New.
type Opt any

type clientHandlerOpt struct {
	handler stats.Handler
}

// ClientHandlerOpt installs h on the connections to the ABFS servers.
func ClientHandlerOpt(h stats.Handler) Opt {
	return clientHandlerOpt{handler: h}
}

type meterProviderOpt struct {
	provider metric.MeterProvider
}

// MeterProviderOpt makes cacheman record its metrics with mp instead of the global meter
// provider. A nil mp keeps the global one.
func MeterProviderOpt(mp metric.MeterProvider) Opt {
	return meterProviderOpt{provider: mp}
}
