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

package ninjalog

import (
	"crypto/sha1"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
)

// columnStarts returns the offsets at which each whitespace-separated column
// of line starts, considering at most n columns.
func columnStarts(line string, n int) []int {
	var starts []int
	for _, loc := range regexp.MustCompile(`\S+`).FindAllStringIndex(line, n) {
		starts = append(starts, loc[0])
	}
	return starts
}

// columnEnds returns the offsets at which each whitespace-separated column of
// line ends, considering at most n columns.
func columnEnds(line string, n int) []int {
	var ends []int
	for _, loc := range regexp.MustCompile(`\S+`).FindAllStringIndex(line, n) {
		ends = append(ends, loc[1])
	}
	return ends
}

func TestWriteEntryColumnsAligned(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), DefaultLogFileName)
	nl := New(logFile)
	require.NoError(t, nl.OpenForWrite())

	ts := time.UnixMilli(1760000000123)
	var want []LogEntry
	for i, rt := range allRunTypes {
		e := LogEntry{
			Time:       ts,
			Duration:   time.Duration(i*1234) * time.Millisecond,
			RunType:    rt,
			ReqHash:    entities.Hash(sha1.Sum([]byte("req" + string(rt)))),
			RespHash:   entities.Hash(sha1.Sum([]byte("resp" + string(rt)))),
			Target:     "out/target with spaces/" + string(rt),
			Mismatches: i * 3,
		}
		want = append(want, e)
		require.NoError(t, nl.WriteEntry(e))
	}
	require.NoError(t, nl.Close())

	data, err := os.ReadFile(logFile)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	require.Len(t, lines, 2+len(allRunTypes))
	require.Equal(t, ninjaLogHeader, lines[0])

	header := lines[1]
	require.True(t, strings.HasPrefix(header, "#"))
	require.Len(t, columnStarts(header, -1), 7, "header %q", header)

	// Left-aligned columns start where their heading starts; right-aligned
	// columns (Duration, Mismatch) end where their heading ends.
	headerStarts := columnStarts(header, 7)
	headerEnds := columnEnds(header, 7)
	for _, line := range lines[2:] {
		starts := columnStarts(line, 7)
		ends := columnEnds(line, 7)
		require.Len(t, starts, 7, "entry %q", line)
		for _, col := range []int{0, 2, 3, 4, 6} {
			require.Equal(t, headerStarts[col], starts[col], "column %d start in\n%s\n%s", col, header, line)
		}
		for _, col := range []int{1, 5} {
			require.Equal(t, headerEnds[col], ends[col], "column %d end in\n%s\n%s", col, header, line)
		}
	}

	// The aligned output still parses.
	logs, err := nl.Parse()
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Len(t, logs[0].Entries, len(want))
	for i, got := range logs[0].Entries {
		require.Equal(t, want[i].Time.UnixMilli(), got.Time.UnixMilli())
		require.InDelta(t, want[i].Duration.Seconds(), got.Duration.Seconds(), 0.001)
		require.Equal(t, want[i].RunType, got.RunType)
		require.Equal(t, want[i].ReqHash, got.ReqHash)
		require.Equal(t, want[i].RespHash, got.RespHash)
		require.Equal(t, want[i].Mismatches, got.Mismatches)
		require.Equal(t, want[i].Target, got.Target)
	}
}

func TestAsyncWriteEntry(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), ".ninja_log")
	nl := New(logPath)

	require.NoError(t, nl.OpenForWrite())

	const numEntries = 100
	expectedEntries := make([]LogEntry, numEntries)
	for i := 0; i < numEntries; i++ {
		var req, resp entities.Hash
		req[0] = byte(i)
		resp[0] = byte(i + 1)
		ent := LogEntry{
			Time:       time.Unix(int64(1700000000+i), int64(i*1000000)),
			Duration:   time.Duration(i) * time.Millisecond,
			RunType:    RunTypeCached,
			ReqHash:    req,
			RespHash:   resp,
			Target:     fmt.Sprintf("target-%d", i),
			Mismatches: i,
		}
		expectedEntries[i] = ent
		require.NoError(t, nl.WriteEntry(ent))
	}

	require.NoError(t, nl.Close())

	logs, err := nl.Parse()
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Len(t, logs[0].Entries, numEntries)

	for i := 0; i < numEntries; i++ {
		actual := logs[0].Entries[i]
		expected := expectedEntries[i]
		require.Equal(t, expected.Time.UnixMilli(), actual.Time.UnixMilli())
		require.Equal(t, expected.RunType, actual.RunType)
		require.Equal(t, expected.ReqHash, actual.ReqHash)
		require.Equal(t, expected.RespHash, actual.RespHash)
		require.Equal(t, expected.Target, actual.Target)
		require.Equal(t, expected.Mismatches, actual.Mismatches)
	}
}

func TestConcurrentWriteEntry(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), ".ninja_log")
	nl := New(logPath)

	require.NoError(t, nl.OpenForWrite())

	const (
		numGoroutines       = 20
		entriesPerGoroutine = 100
		totalEntries        = numGoroutines * entriesPerGoroutine
	)

	var wg sync.WaitGroup
	wg.Add(numGoroutines)

	for g := 0; g < numGoroutines; g++ {
		go func(goroutineID int) {
			defer wg.Done()
			for i := 0; i < entriesPerGoroutine; i++ {
				var req, resp entities.Hash
				req[0] = byte(goroutineID)
				resp[0] = byte(i)
				ent := LogEntry{
					Time:       time.Unix(1700000000, 0),
					Duration:   100 * time.Millisecond,
					RunType:    RunTypeLocal,
					ReqHash:    req,
					RespHash:   resp,
					Target:     fmt.Sprintf("worker-%d-target-%d", goroutineID, i),
					Mismatches: 0,
				}
				err := nl.WriteEntry(ent)
				if err != nil {
					t.Errorf("WriteEntry failed: %v", err)
				}
			}
		}(g)
	}

	wg.Wait()
	require.NoError(t, nl.Close())

	logs, err := nl.Parse()
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Len(t, logs[0].Entries, totalEntries)
}

func TestWriteEntryNotOpen(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), ".ninja_log")
	nl := New(logPath)

	ent := LogEntry{Target: "foo"}
	err := nl.WriteEntry(ent)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not open for write")
}

func TestWriteEntryAfterClose(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), ".ninja_log")
	nl := New(logPath)

	require.NoError(t, nl.OpenForWrite())
	require.NoError(t, nl.Close())

	ent := LogEntry{Target: "foo"}
	err := nl.WriteEntry(ent)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not open for write")
}

func TestCloseIdempotent(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), ".ninja_log")
	nl := New(logPath)

	// Close before open
	require.NoError(t, nl.Close())

	// Open and multiple closes
	require.NoError(t, nl.OpenForWrite())
	require.NoError(t, nl.Close())
	require.NoError(t, nl.Close())
}

func TestWriteEntryNil(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), ".ninja_log")
	nl := New(logPath)

	require.NoError(t, nl.OpenForWrite())
	require.NoError(t, nl.Close())

	logs, err := nl.Parse()
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Len(t, logs[0].Entries, 0)
}

func TestWriteEntryMutationSafe(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), ".ninja_log")
	nl := New(logPath)

	require.NoError(t, nl.OpenForWrite())

	ent := LogEntry{
		Time:     time.Unix(1700000000, 0),
		Duration: 100 * time.Millisecond,
		RunType:  RunTypeCached,
		Target:   "initial",
	}

	for i := 0; i < 50; i++ {
		ent.Target = fmt.Sprintf("target-%d", i)
		require.NoError(t, nl.WriteEntry(ent))
	}

	require.NoError(t, nl.Close())

	logs, err := nl.Parse()
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Len(t, logs[0].Entries, 50)
	for i := 0; i < 50; i++ {
		require.Equal(t, fmt.Sprintf("target-%d", i), logs[0].Entries[i].Target)
	}
}
