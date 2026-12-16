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
	"testing"

	"github.com/stretchr/testify/require"
)

// An attempt that ended at its deadline is transient while the run lives,
// whether the library returns a status or the plain context error.
func TestRetryable_AttemptDeadline(t *testing.T) {
	live := context.Background()
	done, cancel := context.WithCancel(context.Background())
	cancel()
	require.True(t, Retryable(live, context.DeadlineExceeded))
	require.True(t, Retryable(live, fmt.Errorf("failed to write: %w", context.DeadlineExceeded)))
	require.False(t, Retryable(done, context.DeadlineExceeded))
	require.False(t, Retryable(live, context.Canceled))
}
