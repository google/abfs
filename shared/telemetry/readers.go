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
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	promexporter "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/exporters/stdout/stdoutmetric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// CardinalityLimit is the most attribute sets per instrument. It is the only
// limit for the prometheus reader, which takes no reader options.
const CardinalityLimit = 2000

const (
	// Each histogram point carries a count per bucket.
	histogramCardinalityLimit = 500
)

type readerConfig struct {
	exporters      []string
	otlpProtocol   string
	prometheusAddr string
}

// readerConfigFromEnv leaves out prometheus for a command that is not a
// daemon, since nothing scrapes a process that exits.
func readerConfigFromEnv(daemon bool) (readerConfig, error) {
	var rc readerConfig
	value := os.Getenv("OTEL_METRICS_EXPORTER")
	if strings.TrimSpace(value) == "" {
		value = "otlp"
	}
	seen := make(map[string]bool)
	for _, name := range strings.Split(value, ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		if seen[name] {
			return readerConfig{}, fmt.Errorf("metrics exporter %q is listed twice in %q", name, value)
		}
		seen[name] = true
		switch name {
		case "otlp", "console":
		case "prometheus":
			if !daemon {
				continue
			}
		case "none":
			continue
		default:
			return readerConfig{}, fmt.Errorf("unsupported metrics exporter %q in OTEL_METRICS_EXPORTER, should be otlp, prometheus, console or none", name)
		}
		rc.exporters = append(rc.exporters, name)
	}

	if slices.Contains(rc.exporters, "otlp") {
		rc.otlpProtocol = os.Getenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL")
		if rc.otlpProtocol == "" {
			rc.otlpProtocol = os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")
		}
		switch rc.otlpProtocol {
		case "":
			rc.otlpProtocol = "http/protobuf"
		case "grpc", "http/protobuf":
		default:
			return readerConfig{}, fmt.Errorf("unsupported OTLP protocol %q, should be grpc or http/protobuf", rc.otlpProtocol)
		}
	}
	if slices.Contains(rc.exporters, "prometheus") {
		rc.prometheusAddr = net.JoinHostPort(getenv("OTEL_EXPORTER_PROMETHEUS_HOST", "localhost"), getenv("OTEL_EXPORTER_PROMETHEUS_PORT", "9464"))
	}
	return rc, nil
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

type readers struct {
	readers []sdkmetric.Reader
	spaced  *spacedExporter
	servers []*prometheusServer
}

type prometheusServer struct {
	lis    net.Listener
	server *http.Server
}

func newReaders(ctx context.Context, rc readerConfig) (*readers, error) {
	r := &readers{}
	for _, name := range rc.exporters {
		if err := r.add(ctx, name, rc); err != nil {
			if serr := r.shutdown(ctx); serr != nil {
				log.Printf("Warning: metrics: failed to release metric readers: %v", serr)
			}
			return nil, err
		}
	}
	return r, nil
}

func (r *readers) add(ctx context.Context, name string, rc readerConfig) error {
	switch name {
	case "otlp":
		exporter, err := newOTLPExporter(ctx, rc.otlpProtocol)
		if err != nil {
			return err
		}
		r.spaced = newSpacedExporter(exporter)
		r.readers = append(r.readers, newPeriodicReader(r.spaced))
	case "console":
		exporter, err := stdoutmetric.New()
		if err != nil {
			return fmt.Errorf("failed to create the console metrics exporter: %w", err)
		}
		r.readers = append(r.readers, newPeriodicReader(exporter))
	case "prometheus":
		lis, err := net.Listen("tcp", rc.prometheusAddr)
		if err != nil {
			log.Printf("Warning: metrics: failed to listen on %s, continuing without the Prometheus exporter: %v", rc.prometheusAddr, err)
			return nil
		}
		reader, handler, err := newPrometheusReader()
		if err != nil {
			return errors.Join(err, lis.Close())
		}
		r.readers = append(r.readers, reader)
		r.servers = append(r.servers, &prometheusServer{
			lis: lis,
			server: &http.Server{
				Handler:      handler,
				ReadTimeout:  5 * time.Second,
				WriteTimeout: 10 * time.Second,
				IdleTimeout:  120 * time.Second,
			},
		})
	default:
		return fmt.Errorf("unsupported metrics exporter %q", name)
	}
	return nil
}

func (r *readers) start() {
	for _, s := range r.servers {
		go func() {
			if err := s.server.Serve(s.lis); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("Warning: metrics: the Prometheus server stopped: %v", err)
			}
		}()
	}
}

func (r *readers) stopServers(ctx context.Context) error {
	var errs []error
	for _, s := range r.servers {
		// Shutdown closes the listener only once Serve runs.
		if err := s.server.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("failed to stop the Prometheus server: %w", err))
		}
		if err := s.lis.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, fmt.Errorf("failed to close the Prometheus listener: %w", err))
		}
	}
	return errors.Join(errs...)
}

// shutdown releases readers that no meter provider owns.
func (r *readers) shutdown(ctx context.Context) error {
	var errs []error
	for _, reader := range r.readers {
		if err := reader.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("failed to shut down a metric reader: %w", err))
		}
	}
	errs = append(errs, r.stopServers(ctx))
	return errors.Join(errs...)
}

func newPeriodicReader(exporter sdkmetric.Exporter) *sdkmetric.PeriodicReader {
	return sdkmetric.NewPeriodicReader(exporter, sdkmetric.WithCardinalityLimitSelector(func(kind sdkmetric.InstrumentKind) (int, bool) {
		if kind == sdkmetric.InstrumentKindHistogram {
			return histogramCardinalityLimit, false
		}
		return 0, true
	}))
}

func newOTLPExporter(ctx context.Context, protocol string) (sdkmetric.Exporter, error) {
	var (
		exporter sdkmetric.Exporter
		err      error
	)
	switch protocol {
	case "grpc":
		exporter, err = otlpmetricgrpc.New(ctx)
	case "http/protobuf":
		exporter, err = otlpmetrichttp.New(ctx)
	default:
		return nil, fmt.Errorf("unsupported OTLP protocol %q", protocol)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create the OTLP metrics exporter: %w", err)
	}
	return exporter, nil
}

// newPrometheusReader serves OpenMetrics, the text format that carries
// exemplars, when the scraper asks for it.
func newPrometheusReader() (sdkmetric.Reader, http.Handler, error) {
	reg := prometheus.NewRegistry()
	reader, err := promexporter.New(promexporter.WithRegisterer(reg))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create the Prometheus exporter: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg, EnableOpenMetrics: true}))
	return reader, mux, nil
}
