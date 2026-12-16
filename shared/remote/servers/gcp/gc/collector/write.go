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
	"io"
	"sync"
	"time"

	"cloud.google.com/go/bigtable"

	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

const (
	// DefaultWriteDeadline bounds one attempt of a collector write, library retries included.
	DefaultWriteDeadline = 30 * time.Second
	// streamRate is the bytes per second a streamed write gets on top of the deadline.
	streamRate = 8 << 20
)

// writeBudget bounds the collector writes: each attempt runs under the deadline,
// and none starts unless the lease outlives two attempts and the clock skew
// margin, so a holder that lost its renewals stops writing before a takeover.
type writeBudget struct {
	deadline time.Duration
	lease    *Lease
}

func (b writeBudget) attempt(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if b.lease != nil {
		if err := b.lease.checkWrite(b.deadline); err != nil {
			return nil, nil, err
		}
	}
	if b.deadline <= 0 {
		return ctx, func() {}, nil
	}
	actx, cancel := context.WithTimeout(ctx, b.deadline)
	return actx, cancel, nil
}

func retryWith(ctx context.Context, wait time.Duration, b writeBudget, f func(ctx context.Context) error) error {
	return gc.RetryWith(ctx, wait, b.attempt, f)
}

// stream returns the context of a streamed write, which ends after the deadline
// plus the time to send the bytes written so far at streamRate.
func (b writeBudget) stream(ctx context.Context) (_ context.Context, wrap func(w io.Writer) io.Writer, stop func(), _ error) {
	if b.lease != nil {
		if err := b.lease.checkWrite(b.deadline); err != nil {
			return nil, nil, nil, err
		}
	}
	if b.deadline <= 0 {
		return ctx, func(w io.Writer) io.Writer { return w }, func() {}, nil
	}
	sctx, cancel := context.WithCancel(ctx)
	dw := &deadlineWriter{start: time.Now(), deadline: b.deadline}
	dw.timer = time.AfterFunc(b.deadline, cancel)
	wrap = func(w io.Writer) io.Writer {
		dw.w = w
		return dw
	}
	return sctx, wrap, func() { dw.timer.Stop(); cancel() }, nil
}

type deadlineWriter struct {
	w        io.Writer
	start    time.Time
	deadline time.Duration
	n        int64
	timer    *time.Timer
}

func (w *deadlineWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	w.n += int64(n)
	w.timer.Reset(time.Until(w.start.Add(w.deadline + time.Duration(float64(w.n)/streamRate*float64(time.Second)))))
	return n, err
}

// applyBulk applies mut to rows and retries the rows that fail with a
// transient error.
func applyBulk(ctx context.Context, b writeBudget, table *bigtable.Table, rows []string, mut *bigtable.Mutation) error {
	wait := gc.FirstRetryWait
	for attempt := 1; ; attempt++ {
		muts := make([]*bigtable.Mutation, len(rows))
		for i := range muts {
			muts[i] = mut
		}
		actx, cancel, err := b.attempt(ctx)
		if err != nil {
			return err
		}
		errs, err := table.ApplyBulk(actx, rows, muts)
		cancel()
		var retry []string
		var last error
		if err != nil {
			if !gc.Retryable(ctx, err) {
				return err
			}
			retry, last = rows, err
		}
		for i, e := range errs {
			switch {
			case e == nil:
			case !gc.Retryable(ctx, e):
				return fmt.Errorf("failed to write row %s: %w", rows[i], e)
			default:
				retry, last = append(retry, rows[i]), e
			}
		}
		if len(retry) == 0 {
			return nil
		}
		if attempt == gc.WriteAttempts {
			return fmt.Errorf("%d rows failed after %d attempts: %w", len(retry), attempt, last)
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
		wait = min(2*wait, gc.MaxRetryWait)
		rows = retry
	}
}

// condApply reports in sent whether an attempt was sent, so whether the row
// may have changed.
func condApply(ctx context.Context, b writeBudget, table *bigtable.Table, row string, mut *bigtable.Mutation) (matched, sent bool, err error) {
	err = retryWith(ctx, gc.FirstRetryWait, b, func(actx context.Context) error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		sent = true
		return table.Apply(actx, row, mut, bigtable.GetCondMutationResult(&matched))
	})
	return matched, sent, err
}

func stops(ctx context.Context, err error) bool {
	return errors.Is(err, errLeaseExpiring) || (err != nil && ctx.Err() != nil)
}

type limiter struct {
	mu       sync.Mutex
	interval time.Duration
	next     time.Time
}

func newLimiter(rate float64) *limiter {
	if rate <= 0 {
		return nil
	}
	return &limiter{interval: time.Duration(float64(time.Second) / rate)}
}

func (l *limiter) wait(ctx context.Context, n int) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	now := time.Now()
	if l.next.Before(now) {
		l.next = now
	}
	at := l.next
	l.next = l.next.Add(time.Duration(n) * l.interval)
	l.mu.Unlock()

	timer := time.NewTimer(time.Until(at))
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
