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
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// WriteAttempts bounds the attempts of one write. The wait between them doubles
// from FirstRetryWait up to MaxRetryWait.
const (
	WriteAttempts  = 6
	FirstRetryWait = 100 * time.Millisecond
	MaxRetryWait   = 2 * time.Second
)

// Attempt returns the context of one attempt of a write, or an error when no
// attempt may start.
type Attempt func(ctx context.Context) (context.Context, context.CancelFunc, error)

func attemptDeadline(d time.Duration) Attempt {
	return func(ctx context.Context) (context.Context, context.CancelFunc, error) {
		if d <= 0 {
			return ctx, func() {}, nil
		}
		actx, cancel := context.WithTimeout(ctx, d)
		return actx, cancel, nil
	}
}

// Retry calls f with the retries of the collector writes.
func Retry(ctx context.Context, f func() error) error {
	return RetryWith(ctx, FirstRetryWait, attemptDeadline(0), func(context.Context) error { return f() })
}

// RetryWith calls f again after a transient error, each time with the context
// that attempt returns.
func RetryWith(ctx context.Context, wait time.Duration, attempt Attempt, f func(ctx context.Context) error) error {
	for n := 1; ; n++ {
		actx, cancel, err := attempt(ctx)
		if err != nil {
			return err
		}
		err = f(actx)
		cancel()
		if err == nil || n == WriteAttempts || !Retryable(ctx, err) {
			return err
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return err
		}
		wait = min(2*wait, MaxRetryWait)
	}
}

// Retryable reports whether err is transient; an attempt deadline is while ctx lives.
func Retryable(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.Aborted, codes.DeadlineExceeded, codes.ResourceExhausted:
		return true
	}
	return false
}
