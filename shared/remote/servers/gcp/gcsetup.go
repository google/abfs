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
	"slices"

	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

type tableFamilies = struct {
	name     string
	families []string
}

var gcBigtableTables = []tableFamilies{
	{"objects", []string{gc.ObjectsFamily}},
	{gc.TableName, []string{gc.EdgesFamily, gc.TouchFamily}},
}

func serverTables(withGC bool) []tableFamilies {
	tables := slices.Clone(bigtableTables)
	if !withGC {
		return tables
	}
	for _, extra := range gcBigtableTables {
		i := slices.IndexFunc(tables, func(t tableFamilies) bool { return t.name == extra.name })
		if i < 0 {
			tables = append(tables, extra)
			continue
		}
		tables[i].families = append(slices.Clone(tables[i].families), extra.families...)
	}
	return tables
}
