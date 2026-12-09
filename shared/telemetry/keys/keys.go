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

// Package keys holds the attribute keys that more than one ABFS package uses.
package keys

import "go.opentelemetry.io/otel/attribute"

// PushFirst marks the first push of a project since git-pusher started. The
// default git-pusher sampler starts traces only for spans that carry it.
const PushFirst = attribute.Key("abfs.push.first")
