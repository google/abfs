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

package gc

import (
	"context"
	"fmt"

	"cloud.google.com/go/bigtable"
)

// setupCheckRow never exists; the setup probes read and write it.
const setupCheckRow = "abfs-setup-check"

// CheckTables checks the table abfsgc and, unless readOnly, the family abfsgc of
// the objects table with a write that changes nothing: reads ignore an unknown family.
func CheckTables(ctx context.Context, bt *bigtable.Client, readOnly bool) error {
	if _, err := bt.Open(TableName).ReadRow(ctx, setupCheckRow); err != nil {
		return fmt.Errorf("cannot read Bigtable table %s: %w", TableName, err)
	}
	if readOnly {
		return nil
	}
	mut := bigtable.NewMutation()
	mut.DeleteCellsInColumn(ObjectsFamily, CondemnedColumn)
	if err := bt.Open(ObjectsTable).Apply(ctx, setupCheckRow, mut); err != nil {
		return fmt.Errorf("cannot use column family %s of Bigtable table %s: %w", ObjectsFamily, ObjectsTable, err)
	}
	return nil
}

// ProbeConditionalWrite sends a conditional write that changes nothing; it is not retried.
func ProbeConditionalWrite(ctx context.Context, bt *bigtable.Client) error {
	predicate := bigtable.ChainFilters(bigtable.FamilyFilter(ObjectsFamily), bigtable.ColumnFilter(CondemnedColumn))
	del := bigtable.NewMutation()
	del.DeleteCellsInColumn(ObjectsFamily, CondemnedColumn)
	mut := bigtable.NewCondMutation(predicate, del, nil)
	return bt.Open(ObjectsTable).Apply(ctx, setupCheckRow, mut)
}
