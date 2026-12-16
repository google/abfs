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

package gcp

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const metricsScope = "github.com/google/abfs/shared/remote/servers/gcp"

func (s *GCPServer) registerGCMetrics() (metric.Registration, error) {
	meter := otel.Meter(metricsScope)
	rescues, err := meter.Int64ObservableCounter("abfs.gcp.gc.rescues",
		metric.WithDescription("Condemned objects that a server call rescued, by call and object type"))
	if err != nil {
		return nil, err
	}
	lost, err := meter.Int64ObservableCounter("abfs.gcp.gc.rescues_lost",
		metric.WithDescription("Condemned objects that the collector deleted before a server call could rescue them, by call"))
	if err != nil {
		return nil, err
	}
	failures, err := meter.Int64ObservableCounter("abfs.gcp.gc.rescue_failures",
		metric.WithDescription("Rescues of condemned objects that failed, so that the server call failed, by call"))
	if err != nil {
		return nil, err
	}
	touches, err := meter.Int64ObservableCounter("abfs.gcp.gc.touches",
		metric.WithDescription("Touches of objects and map rows, by kind and result: written, dropped because the buffer was full (about half full for map rows), or failed"))
	if err != nil {
		return nil, err
	}
	expiries, err := meter.Int64ObservableCounter("abfs.gcp.cache.ttl_expiries",
		metric.WithDescription("Cache lookups that found an entry older than the cache TTL, by cache"))
	if err != nil {
		return nil, err
	}
	dropped, err := meter.Int64ObservableCounter("abfs.gcp.gc.map_results_dropped",
		metric.WithDescription("Map results not returned because their object, or the request of a deep tree or digest map, is missing"))
	if err != nil {
		return nil, err
	}
	heartbeats, err := meter.Int64ObservableCounter("abfs.gcp.gc.heartbeat_failures",
		metric.WithDescription("Failed writes of the server heartbeat"))
	if err != nil {
		return nil, err
	}
	g := &s.gcHooks
	return meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		for p := range numRescuePaths {
			callName := attribute.String("call", rescuePathNames[p])
			for t, typ := range rescueTypes {
				o.ObserveInt64(rescues, g.rescues[p][t].Load(), metric.WithAttributes(callName, attribute.String("type", typ)))
			}
			call := metric.WithAttributes(callName)
			o.ObserveInt64(lost, g.rescuesLost[p].Load(), call)
			o.ObserveInt64(failures, g.rescueFailures[p].Load(), call)
		}
		if g.toucher != nil {
			st := g.toucher.Stats()
			for _, c := range []struct {
				kind, result string
				n            int64
			}{
				{"object", "written", st.Written}, {"object", "dropped", st.Dropped}, {"object", "failed", st.Failed},
				{"map_row", "written", st.MapRowsWritten}, {"map_row", "dropped", st.MapRowsDropped}, {"map_row", "failed", st.MapRowsFailed},
			} {
				o.ObserveInt64(touches, c.n, metric.WithAttributes(attribute.String("kind", c.kind), attribute.String("result", c.result)))
			}
		}
		o.ObserveInt64(expiries, g.headerExpiries.Load(), metric.WithAttributes(attribute.String("cache", "headers")))
		o.ObserveInt64(expiries, g.contentExpiries.Load(), metric.WithAttributes(attribute.String("cache", "content")))
		o.ObserveInt64(dropped, g.mapResultsDropped.Load())
		o.ObserveInt64(heartbeats, g.heartbeatFailures.Load())
		return nil
	}, rescues, lost, failures, touches, expiries, dropped, heartbeats)
}
