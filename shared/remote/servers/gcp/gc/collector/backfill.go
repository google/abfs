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

package collector

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/bigtable"
	"golang.org/x/sync/errgroup"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

const (
	DefaultBackfillShards    = 16
	DefaultBackfillBatchSize = 500
	backfillProgressInterval = time.Minute
)

// BackfillOpts sets the scan of Backfill.
type BackfillOpts struct {
	// Start and End are lowercase hexadecimal key prefixes; empty is unbounded.
	Start, End string
	// Shards is the number of key ranges scanned in parallel.
	Shards int
	// BatchSize is the number of object rows read per request.
	BatchSize int
	// Rate limits the object rows scanned per second; 0 means no limit.
	Rate float64
	// DryRun counts the gc rows to write and writes none.
	DryRun bool
	// WriteDeadline of zero uses DefaultWriteDeadline.
	WriteDeadline time.Duration
}

// TypeCounts counts the objects of one type that a backfill handled.
type TypeCounts struct {
	// Written counts the gc rows written, or to write in a dry run.
	Written int64
	// Edges counts the edges of those rows.
	Edges int64
	// Failed counts the objects that could not be read or decoded.
	Failed int64
}

// BackfillStats reports a backfill.
type BackfillStats struct {
	Scanned int64
	// Current counts gc rows at or above the extractor version of their type.
	Current   int64
	Malformed int64
	Types     map[string]*TypeCounts
	// Done reports that the scan reached End; otherwise ResumeKey continues it.
	Done      bool
	ResumeKey string
}

// Failed returns the number of objects that could not be read or decoded.
func (s *BackfillStats) Failed() int64 {
	var n int64
	for _, c := range s.Types {
		n += c.Failed
	}
	return n
}

// Backfill writes the gc row of every object that has none or an outdated one.
// Each row gets the time of the object row, so the grace counts from the upload.
// An object that cannot be read keeps no gc row, so the next run tries it again.
func Backfill(ctx context.Context, client *bigtable.Client, objects remote.RemoteProvider, opts *BackfillOpts) (*BackfillStats, error) {
	o := *opts
	if o.Shards <= 0 {
		o.Shards = DefaultBackfillShards
	}
	if o.BatchSize <= 0 {
		o.BatchSize = DefaultBackfillBatchSize
	}
	if o.WriteDeadline <= 0 {
		o.WriteDeadline = DefaultWriteDeadline
	}
	bounds, err := splitRange(o.Start, o.End, o.Shards)
	if err != nil {
		return nil, err
	}
	writer := gc.NewEdgeWriter(client)
	writer.WriteDeadline = o.WriteDeadline
	b := &backfill{
		objectsTable: client.Open(gc.ObjectsTable),
		gcTable:      client.Open(gc.TableName),
		objects:      objects,
		writer:       writer,
		opts:         o,
		limiter:      newLimiter(o.Rate),
		stats:        BackfillStats{Types: make(map[string]*TypeCounts)},
		resume:       slices.Clone(bounds[:len(bounds)-1]),
		done:         make([]bool, len(bounds)-1),
	}

	stopProgress := make(chan struct{})
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		ticker := time.NewTicker(backfillProgressInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s := b.snapshot()
				log.Printf("GC backfill: scanned %d objects, %d current, %d failed, resume key %q", s.Scanned, s.Current, s.Failed(), s.ResumeKey)
			case <-stopProgress:
				return
			}
		}
	}()

	g, gctx := errgroup.WithContext(ctx)
	for i := range b.done {
		g.Go(func() error { return b.scanShard(gctx, i, bounds[i], bounds[i+1]) })
	}
	err = g.Wait()
	close(stopProgress)
	<-progressDone

	stats := b.snapshot()
	if err == nil && stats.Failed() > 0 {
		err = fmt.Errorf("failed to backfill the gc rows of %d objects", stats.Failed())
	}
	return &stats, err
}

type backfill struct {
	objectsTable *bigtable.Table
	gcTable      *bigtable.Table
	objects      remote.RemoteProvider
	writer       *gc.EdgeWriter
	opts         BackfillOpts
	limiter      *limiter

	mu     sync.Mutex
	stats  BackfillStats
	resume []string
	done   []bool
}

func (b *backfill) scanShard(ctx context.Context, shard int, start, end string) error {
	filter := bigtable.RowFilter(bigtable.ChainFilters(bigtable.FamilyFilter(gc.ObjectsMetaFamily), bigtable.ColumnFilter("type"), bigtable.LatestNFilter(1)))
	from := start
	for {
		if err := b.limiter.wait(ctx, b.opts.BatchSize); err != nil {
			return err
		}
		var keys, types []string
		var times []bigtable.Timestamp
		err := b.objectsTable.ReadRows(ctx, bigtable.NewRange(from, end), func(row bigtable.Row) bool {
			for _, item := range row[gc.ObjectsMetaFamily] {
				keys = append(keys, row.Key())
				types = append(types, string(item.Value))
				times = append(times, item.Timestamp)
			}
			return true
		}, filter, bigtable.LimitRows(int64(b.opts.BatchSize)))
		if err != nil {
			return fmt.Errorf("failed to scan objects from %q: %w", from, err)
		}
		if len(keys) > 0 {
			if err := b.handleBatch(ctx, keys, types, times); err != nil {
				return err
			}
		}
		last := len(keys) < b.opts.BatchSize
		b.mu.Lock()
		if len(keys) > 0 {
			// Resuming at the last key handles it again, which costs one read.
			b.resume[shard] = keys[len(keys)-1]
		}
		b.done[shard] = last
		b.mu.Unlock()
		if last {
			return nil
		}
		from = keys[len(keys)-1] + "\x00"
	}
}

func (b *backfill) handleBatch(ctx context.Context, keys, types []string, times []bigtable.Timestamp) error {
	versions := make(map[string]int64, len(keys))
	err := b.gcTable.ReadRows(ctx, bigtable.RowList(keys), func(row bigtable.Row) bool {
		// A row that does not parse is written again.
		if r, err := gc.ParseRow(row); err == nil {
			versions[row.Key()] = r.Version
		}
		return true
	}, bigtable.RowFilter(bigtable.ChainFilters(bigtable.FamilyFilter(gc.EdgesFamily), bigtable.ColumnFilter(gc.VersionColumn), bigtable.LatestNFilter(1))))
	if err != nil {
		return fmt.Errorf("failed to read the gc rows from %s: %w", keys[0], err)
	}

	stats := BackfillStats{Scanned: int64(len(keys)), Types: make(map[string]*TypeCounts)}
	for i, key := range keys {
		if v, ok := versions[key]; ok && v >= gc.RequiredVersion(types[i]) {
			stats.Current++
			continue
		}
		counts := stats.Types[types[i]]
		if counts == nil {
			counts = &TypeCounts{}
			stats.Types[types[i]] = counts
		}
		hash, edges, malformed, err := b.edges(ctx, key, types[i])
		if err != nil {
			// A stopped run handles the batch again when it resumes.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("Failed to backfill the gc row of %s (%s): %v", key, types[i], err)
			counts.Failed++
			continue
		}
		if !b.opts.DryRun {
			if err := b.writer.WriteAt(ctx, hash, types[i], edges, times[i]); err != nil {
				return err
			}
		}
		counts.Written++
		counts.Edges += int64(len(edges))
		stats.Malformed += int64(malformed)
	}
	b.mu.Lock()
	b.stats.add(&stats)
	b.mu.Unlock()
	return nil
}

func (b *backfill) edges(ctx context.Context, key, typ string) (Hash, []Hash, int, error) {
	if !entities.IsHash(key) {
		return Hash{}, nil, 0, errors.New("invalid object key")
	}
	hash := entities.NewHash(key)
	if typ == string(entities.ObjectTypeBlob) {
		return hash, nil, 0, nil
	}
	decodedType, obj, err := remote.DecodeObject(ctx, b.objects, hash)
	if err != nil {
		return hash, nil, 0, err
	}
	if string(decodedType) != typ {
		return hash, nil, 0, fmt.Errorf("content has type %q", decodedType)
	}
	edges, malformed, err := gc.Edges(typ, obj)
	return hash, edges, malformed, err
}

func (b *backfill) snapshot() BackfillStats {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := BackfillStats{Types: make(map[string]*TypeCounts)}
	s.add(&b.stats)
	s.Done = true
	for i, done := range b.done {
		if !done {
			s.Done = false
			s.ResumeKey = b.resume[i]
			break
		}
	}
	return s
}

func (s *BackfillStats) add(o *BackfillStats) {
	s.Scanned += o.Scanned
	s.Current += o.Current
	s.Malformed += o.Malformed
	for typ, c := range o.Types {
		t := s.Types[typ]
		if t == nil {
			t = &TypeCounts{}
			s.Types[typ] = t
		}
		t.Written += c.Written
		t.Edges += c.Edges
		t.Failed += c.Failed
	}
}

// splitRange returns fewer than n ranges when [start, end) is too small to split.
func splitRange(start, end string, n int) ([]string, error) {
	lo, err := keyPrefix(start, 0)
	if err != nil {
		return nil, err
	}
	hi, err := keyPrefix(end, 1<<32)
	if err != nil {
		return nil, err
	}
	if end != "" && start >= end {
		return nil, fmt.Errorf("empty key range [%q, %q)", start, end)
	}
	bounds := []string{start}
	for i := 1; i < n && hi > lo; i++ {
		b := fmt.Sprintf("%08x", lo+(hi-lo)*uint64(i)/uint64(n))
		if b > bounds[len(bounds)-1] && (end == "" || b < end) {
			bounds = append(bounds, b)
		}
	}
	return append(bounds, end), nil
}

func keyPrefix(key string, empty uint64) (uint64, error) {
	if key == "" {
		return empty, nil
	}
	if len(key) > entities.HashHexSize || strings.Trim(key, "0123456789abcdef") != "" {
		return 0, fmt.Errorf("invalid key %q: expected a lowercase hexadecimal hash or prefix", key)
	}
	p := key[:min(len(key), 8)]
	v, err := strconv.ParseUint(p+strings.Repeat("0", 8-len(p)), 16, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid key %q: %w", key, err)
	}
	return v, nil
}
