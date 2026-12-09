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

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

var detectResource = resource.New

func (r Role) serviceName() string {
	switch r {
	case RoleServer:
		return "abfs-server"
	case RoleGitPusher:
		return "abfs-git-pusher"
	case RoleCacheman:
		return "abfs-cacheman"
	default:
		return "abfs"
	}
}

// instanceID is stable across restarts for a daemon. A command gets a new id
// per process, so that two commands of one instance running at once on a host
// do not write to the same cumulative series.
func instanceID(cfg Config, host string) string {
	if !cfg.Daemon {
		return uuid.NewString()
	}
	if cfg.Instance == "" {
		return host
	}
	return host + "/" + cfg.Instance
}

// newResource describes the process. OTEL_SERVICE_NAME and
// OTEL_RESOURCE_ATTRIBUTES override the ABFS attributes, not telemetry.sdk.*.
func newResource(ctx context.Context, cfg Config) (*resource.Resource, error) {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	attrs := []attribute.KeyValue{
		semconv.ServiceName(cfg.Role.serviceName()),
		semconv.ServiceInstanceID(instanceID(cfg, host)),
	}
	attrs = append(attrs, cfg.Attributes...)
	res, err := detectResource(ctx,
		resource.WithAttributes(attrs...),
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
	)
	if errors.Is(err, resource.ErrPartialResource) {
		log.Printf("Warning: telemetry: %v", err)
		return res, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create the resource: %w", err)
	}
	return res, nil
}
