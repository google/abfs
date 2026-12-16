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

package casdb

import (
	"context"
	_ "embed"
	"fmt"

	"cloud.google.com/go/spanner"
)

//go:embed gcschema.sql
var gcSchemaSQL string

// GCSchemaStatements returns the DDL statements of the garbage collector
// tables in gcschema.sql.
func GCSchemaStatements() []string {
	return splitStatements(gcSchemaSQL)
}

func schemaStatements(gc bool) []string {
	stmts := SchemaStatements()
	if gc {
		stmts = append(stmts, GCSchemaStatements()...)
	}
	return stmts
}

// CheckGCSchema checks that the garbage collector tables a server uses are
// readable with their columns. AbfsGcLists is the collector's alone.
func (c *CASDB) CheckGCSchema(ctx context.Context) error {
	for _, q := range []struct{ table, columns string }{
		{"AbfsGcState", "ListLocation, ListSnapshotTime, ListComplete, ListCompleteTime, MaxGraceSeconds"},
		{"AbfsGcServers", "HeartbeatIntervalSeconds, LinkValidation, TouchLossTime, StoppedAt, MapRowLossTime"},
	} {
		err := c.dbClient.Single().Query(ctx, spanner.Statement{SQL: "SELECT " + q.columns + " FROM " + q.table + " LIMIT 1"}).Do(func(*spanner.Row) error { return nil })
		if err != nil {
			return fmt.Errorf("cannot read Spanner table %s: %w", q.table, err)
		}
	}
	return nil
}
