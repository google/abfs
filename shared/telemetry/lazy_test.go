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
	"testing"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// countingBuilder builds pipelines on reader and counts the builds.
type countingBuilder struct {
	reader *sdkmetric.ManualReader
	err    error
	builds int
}

func (b *countingBuilder) build() (*meterPipeline, error) {
	b.builds++
	if b.err != nil {
		return nil, b.err
	}
	return &meterPipeline{provider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(b.reader)), readers: &readers{}}, nil
}

func TestLazyMeterProvider_BuildsOnFirstMeter(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	b := &countingBuilder{reader: sdkmetric.NewManualReader()}
	l := newLazyMeterProvider(b.build)
	require.Zero(b.builds, "built before the first Meter call")

	c, err := l.Meter("a").Int64Counter("calls")
	require.NoError(err, "error creating counter")
	l.Meter("b")
	require.Equal(1, b.builds, "builds")
	c.Add(ctx, 1)

	var rm metricdata.ResourceMetrics
	require.NoError(b.reader.Collect(ctx, &rm), "error collecting")
	require.Len(rm.ScopeMetrics, 1, "the counter is recorded on the built provider")
	require.NoError(l.shutdown(ctx), "error from shutdown")
	require.ErrorIs(b.reader.Collect(ctx, &rm), sdkmetric.ErrReaderShutdown, "shutdown leaves the provider running")
}

func TestLazyMeterProvider_ShutdownWithoutMeter(t *testing.T) {
	b := &countingBuilder{reader: sdkmetric.NewManualReader()}
	l := newLazyMeterProvider(b.build)
	require.NoError(t, l.shutdown(context.Background()), "error from shutdown")
	l.Meter("late")
	require.Zero(t, b.builds, "builds")
}

func TestLazyMeterProvider_BuildFailure(t *testing.T) {
	require := require.New(t)
	logs := captureLog(t)
	b := &countingBuilder{err: errors.New("no exporter")}
	l := newLazyMeterProvider(b.build)

	c, err := l.Meter("a").Int64Counter("calls")
	require.NoError(err, "a failed build returns a working no-op meter")
	c.Add(context.Background(), 1)
	l.Meter("b")
	require.Equal(1, b.builds, "builds")
	require.Contains(logs.String(), "no exporter")
	require.NoError(l.shutdown(context.Background()), "error from shutdown")
}
