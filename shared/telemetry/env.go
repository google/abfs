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
	"fmt"
	"os"
	"slices"
	"strings"
)

// exportersFromEnv parses key the same way for every signal.
func exportersFromEnv(signal, key, fallback string, known ...string) ([]string, error) {
	value := os.Getenv(key)
	if strings.TrimSpace(value) == "" {
		value = fallback
	}
	if value == "" {
		return nil, nil
	}
	var names []string
	seen := make(map[string]bool)
	for _, name := range strings.Split(value, ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		if seen[name] {
			return nil, fmt.Errorf("%s exporter %q is listed twice in %q", signal, name, value)
		}
		seen[name] = true
		if name == "none" {
			continue
		}
		if !slices.Contains(known, name) {
			return nil, fmt.Errorf("unsupported %s exporter %q in %s, should be %s or none", signal, name, key, strings.Join(known, ", "))
		}
		names = append(names, name)
	}
	return names, nil
}

func otlpProtocolFromEnv(key string) (string, error) {
	protocol := os.Getenv(key)
	if protocol == "" {
		protocol = os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")
	}
	switch protocol {
	case "":
		return "http/protobuf", nil
	case "grpc", "http/protobuf":
		return protocol, nil
	default:
		return "", fmt.Errorf("unsupported OTLP protocol %q, should be grpc or http/protobuf", protocol)
	}
}
